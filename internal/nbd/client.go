// Package nbd implements the minimal subset of the NBD client protocol needed to
// push changed blocks into a qcow2 image served by qemu-nbd: fixed-newstyle
// handshake via NBD_OPT_GO, then WRITE, WRITE_ZEROES, FLUSH and DISC.
//
// One request is in flight at a time. That is deliberate for a first
// implementation -- see specs/001-cbt-qcow2-backup/research.md R6. If throughput
// becomes the constraint, either add a request window here or switch to the
// libnbd Go bindings, which give proper AIO.
package nbd

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	magicNBD      uint64 = 0x4e42444d41474943 // "NBDMAGIC"
	magicIHaveOpt uint64 = 0x49484156454f5054 // "IHAVEOPT"
	magicOptReply uint64 = 0x3e889045565a9
	magicRequest  uint32 = 0x25609513
	magicReply    uint32 = 0x67446698

	// Handshake flags sent by the server.
	flagFixedNewstyle uint16 = 1 << 0
	flagNoZeroes      uint16 = 1 << 1

	// Client flags.
	clientFixedNewstyle uint32 = 1 << 0
	clientNoZeroes      uint32 = 1 << 1

	// Options.
	optAbort uint32 = 2
	optGo    uint32 = 7

	// Option reply types.
	repACK      uint32 = 1
	repINFO     uint32 = 3
	repErrorBit uint32 = 1 << 31

	// Info types.
	infoExport uint16 = 0

	// Transmission flags advertised by the server.
	tflagHasFlags        uint16 = 1 << 0
	tflagReadOnly        uint16 = 1 << 1
	tflagSendFlush       uint16 = 1 << 2
	tflagSendWriteZeroes uint16 = 1 << 6

	// Commands.
	cmdWrite       uint16 = 1
	cmdDisc        uint16 = 2
	cmdFlush       uint16 = 3
	cmdWriteZeroes uint16 = 6

	// Command flags.
	//
	// NO_HOLE is load-bearing for correctness, not an optimisation. Without it
	// the server is granted BDRV_REQ_MAY_UNMAP and qcow2 may deallocate the
	// cluster rather than mark it as an explicit zero cluster. That reads back
	// as zeros in the standalone image -- and falls through to the parent's
	// stale data once the image is rebased onto its backing file at restore.
	// See research.md R3.
	cmdFlagNoHole uint16 = 1 << 1

	// MaxChunk is the largest single request we will issue. The NBD spec
	// recommends servers accept at least 32 MiB; we stay well under.
	MaxChunk int64 = 4 << 20

	handshakeTimeout = 30 * time.Second

	// DefaultIOTimeout bounds one request/reply exchange. Generous, because a
	// 4 MiB write into a cold qcow2 on slow scratch can genuinely take seconds.
	DefaultIOTimeout = 5 * time.Minute
)

// Client is a synchronous NBD client. It is safe for concurrent use, but calls
// serialise on a single connection.
type Client struct {
	conn   net.Conn
	mu     sync.Mutex
	handle uint64

	size   int64
	tflags uint16

	// MaxChunk overrides the package default when non-zero. Set it before the
	// first write; changing it afterwards is not safe.
	MaxChunk int64

	// LiteralZeroes disables WRITE_ZEROES and writes real zero buffers instead.
	// Escape hatch for a server whose NO_HOLE handling is not trusted.
	LiteralZeroes bool

	// IOTimeout bounds a single request/reply exchange. Without it a wedged
	// server blocks the read of the reply header forever.
	IOTimeout time.Duration

	zeroOnce sync.Once
	zeroBuf  []byte
}

// Dial connects to an NBD server and negotiates the named export.
// network/address are passed to net.Dial; for qemu-nbd on a unix socket use
// ("unix", "/scratch/nbd.sock"). An empty export name selects the default export.
func Dial(ctx context.Context, network, address, export string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("nbd: dial %s://%s: %w", network, address, err)
	}

	c := &Client{conn: conn, IOTimeout: DefaultIOTimeout}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	}
	if err := c.handshake(export); err != nil {
		// Tell the server we are abandoning negotiation rather than just
		// dropping the socket.
		_ = c.sendOption(optAbort, nil)
		conn.Close()
		return nil, err
	}
	// Clear the handshake deadline; command() sets a per-request one.
	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

// Size is the export size in bytes, from NBD_INFO_EXPORT.
func (c *Client) Size() int64 { return c.size }

// CanWriteZeroes reports whether the server advertised NBD_FLAG_SEND_WRITE_ZEROES.
func (c *Client) CanWriteZeroes() bool { return c.tflags&tflagSendWriteZeroes != 0 }

// CanFlush reports whether the server advertised NBD_FLAG_SEND_FLUSH.
func (c *Client) CanFlush() bool { return c.tflags&tflagSendFlush != 0 }

func (c *Client) handshake(export string) error {
	var m uint64
	if err := binary.Read(c.conn, binary.BigEndian, &m); err != nil {
		return fmt.Errorf("nbd: read NBDMAGIC: %w", err)
	}
	if m != magicNBD {
		return fmt.Errorf("nbd: bad initial magic %#x", m)
	}
	if err := binary.Read(c.conn, binary.BigEndian, &m); err != nil {
		return fmt.Errorf("nbd: read IHAVEOPT: %w", err)
	}
	if m != magicIHaveOpt {
		return fmt.Errorf("nbd: server is oldstyle (magic %#x); qemu-nbd must not be started with --oldstyle", m)
	}

	var hsFlags uint16
	if err := binary.Read(c.conn, binary.BigEndian, &hsFlags); err != nil {
		return fmt.Errorf("nbd: read handshake flags: %w", err)
	}
	if hsFlags&flagFixedNewstyle == 0 {
		return fmt.Errorf("nbd: server does not support fixed newstyle negotiation")
	}

	// Only echo back flags the server advertised -- the spec forbids setting
	// a client flag the server did not offer.
	clientFlags := clientFixedNewstyle
	if hsFlags&flagNoZeroes != 0 {
		clientFlags |= clientNoZeroes
	}
	if err := binary.Write(c.conn, binary.BigEndian, clientFlags); err != nil {
		return fmt.Errorf("nbd: send client flags: %w", err)
	}

	// NBD_OPT_GO payload: u32 name length, name, u16 number of info requests (0).
	payload := make([]byte, 0, 4+len(export)+2)
	payload = binary.BigEndian.AppendUint32(payload, uint32(len(export)))
	payload = append(payload, export...)
	payload = binary.BigEndian.AppendUint16(payload, 0)

	if err := c.sendOption(optGo, payload); err != nil {
		return err
	}

	sawExport := false
	for {
		optNum, repType, data, err := c.readOptionReply()
		if err != nil {
			return err
		}
		if optNum != optGo {
			return fmt.Errorf("nbd: reply for unexpected option %d", optNum)
		}
		switch {
		case repType&repErrorBit != 0:
			msg := string(data)
			if msg == "" {
				msg = fmt.Sprintf("reply type %#x", repType)
			}
			return fmt.Errorf("nbd: NBD_OPT_GO rejected: %s", msg)
		case repType == repINFO:
			if len(data) < 2 {
				return fmt.Errorf("nbd: short NBD_REP_INFO (%d bytes)", len(data))
			}
			if binary.BigEndian.Uint16(data[0:2]) != infoExport {
				continue // some other info type; ignore
			}
			if len(data) < 12 {
				return fmt.Errorf("nbd: short NBD_INFO_EXPORT (%d bytes)", len(data))
			}
			c.size = int64(binary.BigEndian.Uint64(data[2:10]))
			c.tflags = binary.BigEndian.Uint16(data[10:12])
			sawExport = true
		case repType == repACK:
			if !sawExport {
				return fmt.Errorf("nbd: server acknowledged NBD_OPT_GO without sending NBD_INFO_EXPORT")
			}
			if c.tflags&tflagHasFlags == 0 {
				return fmt.Errorf("nbd: server did not set NBD_FLAG_HAS_FLAGS")
			}
			if c.tflags&tflagReadOnly != 0 {
				return fmt.Errorf("nbd: export is read-only")
			}
			return nil
		default:
			// Unknown non-error reply; keep reading until ACK or error.
		}
	}
}

func (c *Client) sendOption(opt uint32, payload []byte) error {
	hdr := make([]byte, 0, 16+len(payload))
	hdr = binary.BigEndian.AppendUint64(hdr, magicIHaveOpt)
	hdr = binary.BigEndian.AppendUint32(hdr, opt)
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(len(payload)))
	hdr = append(hdr, payload...)
	if _, err := c.conn.Write(hdr); err != nil {
		return fmt.Errorf("nbd: send option %d: %w", opt, err)
	}
	return nil
}

func (c *Client) readOptionReply() (opt, repType uint32, data []byte, err error) {
	var hdr [20]byte
	if _, err = io.ReadFull(c.conn, hdr[:]); err != nil {
		return 0, 0, nil, fmt.Errorf("nbd: read option reply header: %w", err)
	}
	if m := binary.BigEndian.Uint64(hdr[0:8]); m != magicOptReply {
		return 0, 0, nil, fmt.Errorf("nbd: bad option reply magic %#x", m)
	}
	opt = binary.BigEndian.Uint32(hdr[8:12])
	repType = binary.BigEndian.Uint32(hdr[12:16])
	n := binary.BigEndian.Uint32(hdr[16:20])
	if n > 4<<20 {
		return 0, 0, nil, fmt.Errorf("nbd: implausible option reply length %d", n)
	}
	if n > 0 {
		data = make([]byte, n)
		if _, err = io.ReadFull(c.conn, data); err != nil {
			return 0, 0, nil, fmt.Errorf("nbd: read option reply body: %w", err)
		}
	}
	return opt, repType, data, nil
}

func (c *Client) maxChunk() int64 {
	if c.MaxChunk > 0 {
		return c.MaxChunk
	}
	return MaxChunk
}

// Pwrite writes p at the given byte offset, splitting into MaxChunk requests.
func (c *Client) Pwrite(p []byte, offset int64) error {
	if offset < 0 {
		return fmt.Errorf("nbd: negative offset %d", offset)
	}
	if end := offset + int64(len(p)); end > c.size {
		return fmt.Errorf("nbd: write [%d,%d) exceeds export size %d", offset, end, c.size)
	}
	max := c.maxChunk()
	for len(p) > 0 {
		n := int64(len(p))
		if n > max {
			n = max
		}
		if err := c.command(cmdWrite, 0, offset, uint32(n), p[:n]); err != nil {
			return err
		}
		p = p[n:]
		offset += n
	}
	return nil
}

// WriteZeroes zeroes [offset, offset+length).
//
// It always sets NBD_CMD_FLAG_NO_HOLE so the server records explicit zeroes
// rather than deallocating. If the server did not advertise WRITE_ZEROES, or
// LiteralZeroes is set, it falls back to writing a real zero buffer.
func (c *Client) WriteZeroes(offset, length int64) error {
	if length <= 0 {
		return nil
	}
	if offset < 0 {
		return fmt.Errorf("nbd: negative offset %d", offset)
	}
	if end := offset + length; end > c.size {
		return fmt.Errorf("nbd: zero [%d,%d) exceeds export size %d", offset, end, c.size)
	}

	max := c.maxChunk()

	if c.LiteralZeroes || !c.CanWriteZeroes() {
		c.zeroOnce.Do(func() { c.zeroBuf = make([]byte, max) })
		for length > 0 {
			n := length
			if n > max {
				n = max
			}
			if err := c.command(cmdWrite, 0, offset, uint32(n), c.zeroBuf[:n]); err != nil {
				return err
			}
			offset += n
			length -= n
		}
		return nil
	}

	for length > 0 {
		n := length
		if n > max {
			n = max
		}
		if err := c.command(cmdWriteZeroes, cmdFlagNoHole, offset, uint32(n), nil); err != nil {
			return err
		}
		offset += n
		length -= n
	}
	return nil
}

// Flush asks the server to commit everything written so far.
//
// An export without NBD_FLAG_SEND_FLUSH is an error rather than a silent no-op:
// qemu-nbd runs with --cache=writeback, so a backup that cannot flush could
// report success with data still sitting in the page cache.
func (c *Client) Flush() error {
	if !c.CanFlush() {
		return fmt.Errorf("nbd: export does not support FLUSH; cannot guarantee data is durable")
	}
	return c.command(cmdFlush, 0, 0, 0, nil)
}

// Close sends NBD_CMD_DISC and closes the connection. It is safe to call twice.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	// Best effort: DISC has no reply, and the server may already be gone.
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	hdr := c.header(cmdDisc, 0, 0, 0, c.handle+1)
	_, _ = c.conn.Write(hdr[:])
	err := c.conn.Close()
	c.conn = nil
	return err
}

func (c *Client) header(cmd, flags uint16, offset int64, length uint32, handle uint64) [28]byte {
	var h [28]byte
	binary.BigEndian.PutUint32(h[0:4], magicRequest)
	binary.BigEndian.PutUint16(h[4:6], flags)
	binary.BigEndian.PutUint16(h[6:8], cmd)
	binary.BigEndian.PutUint64(h[8:16], handle)
	binary.BigEndian.PutUint64(h[16:24], uint64(offset))
	binary.BigEndian.PutUint32(h[24:28], length)
	return h
}

func (c *Client) command(cmd, flags uint16, offset int64, length uint32, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return fmt.Errorf("nbd: connection closed")
	}

	if c.IOTimeout > 0 {
		if err := c.conn.SetDeadline(time.Now().Add(c.IOTimeout)); err != nil {
			return fmt.Errorf("nbd: set deadline: %w", err)
		}
	}

	c.handle++
	h := c.handle
	hdr := c.header(cmd, flags, offset, length, h)

	if _, err := c.conn.Write(hdr[:]); err != nil {
		return fmt.Errorf("nbd: write request header (cmd %d off %d len %d): %w", cmd, offset, length, err)
	}
	if len(data) > 0 {
		if _, err := c.conn.Write(data); err != nil {
			return fmt.Errorf("nbd: write request payload (off %d len %d): %w", offset, length, err)
		}
	}

	var rep [16]byte
	if _, err := io.ReadFull(c.conn, rep[:]); err != nil {
		return fmt.Errorf("nbd: read reply (cmd %d off %d len %d): %w", cmd, offset, length, err)
	}
	if m := binary.BigEndian.Uint32(rep[0:4]); m != magicReply {
		// A structured-reply magic here would mean the server negotiated
		// structured replies, which we never request.
		return fmt.Errorf("nbd: bad reply magic %#x", m)
	}
	if errno := binary.BigEndian.Uint32(rep[4:8]); errno != 0 {
		return fmt.Errorf("nbd: server error %d on cmd %d at offset %d length %d", errno, cmd, offset, length)
	}
	if got := binary.BigEndian.Uint64(rep[8:16]); got != h {
		return fmt.Errorf("nbd: reply handle mismatch: want %d got %d", h, got)
	}
	return nil
}
