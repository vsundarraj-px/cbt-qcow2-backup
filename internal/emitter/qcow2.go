// Package emitter implements iterator.IteratorEmitter for the CBT stream.
//
// This is where changed-block metadata becomes actual I/O, and where every
// safety property in the constitution is enforced. Read the validation in
// SnapshotMetadataIteratorRecord before changing anything here.
package emitter

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/api"
	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/iterator"

	"github.com/purestorage/cbt-qcow2-backup/internal/nbd"
)

// BlockWriter is the subset of *nbd.Client the emitter needs. Kept as an
// interface so tests can record the exact write sequence.
type BlockWriter interface {
	Pwrite(p []byte, offset int64) error
	WriteZeroes(offset, length int64) error
	Flush() error
}

var _ BlockWriter = (*nbd.Client)(nil)

// Stats is the accounting a run reports and the manifest records.
type Stats struct {
	Records      int
	ExtentCount  int64
	BytesFromCBT int64 // sum of extent sizes reported by the driver
	BytesWritten int64 // non-zero data actually sent
	ZeroBytes    int64 // sent as WRITE_ZEROES
}

// Qcow2Emitter copies the extents named by the CBT stream from a raw block
// device into a qcow2 image served over NBD.
type Qcow2Emitter struct {
	// Src is the raw block device provisioned from the snapshot being backed up.
	Src io.ReaderAt

	// Dst is the qemu-nbd export for the target qcow2.
	Dst BlockWriter

	// SrcSizeBytes is the size of Src, checked against the capacity the driver
	// reports. Zero disables the check (tests only).
	SrcSizeBytes int64

	// ChunkSize caps a single read/write. Zero uses nbd.MaxChunk.
	ChunkSize int64

	// DetectZeroes turns all-zero chunks into WRITE_ZEROES. Disabling it is
	// always correct, just wasteful.
	DetectZeroes bool

	// Progress, if set, is called after each record with the byte cursor.
	Progress func(cursor, capacity int64, s Stats)

	stats    Stats
	cursor   int64 // end offset of the last extent fully written
	capacity int64
	mdType   api.BlockMetadataType
	seenAny  bool
	buf      []byte
}

// New builds an emitter with the usual defaults.
func New(src io.ReaderAt, srcSize int64, dst BlockWriter, chunkSize int64) *Qcow2Emitter {
	if chunkSize <= 0 {
		chunkSize = nbd.MaxChunk
	}
	return &Qcow2Emitter{
		Src:          src,
		Dst:          dst,
		SrcSizeBytes: srcSize,
		ChunkSize:    chunkSize,
		DetectZeroes: true,
	}
}

// Stats returns the running totals.
func (e *Qcow2Emitter) Stats() Stats { return e.stats }

// Cursor is the end offset of the last fully written extent. It is the value to
// pass as iterator.Args.StartingOffset when resuming an interrupted run.
func (e *Qcow2Emitter) Cursor() int64 { return e.cursor }

// VolumeCapacityBytes is the capacity the driver reported, valid after the first
// record.
func (e *Qcow2Emitter) VolumeCapacityBytes() int64 { return e.capacity }

// BlockMetadataType is the metadata style the driver used.
func (e *Qcow2Emitter) BlockMetadataType() api.BlockMetadataType { return e.mdType }

// SnapshotMetadataIteratorRecord implements iterator.IteratorEmitter.
//
// Every tuple is validated before it reaches a syscall. The proto documents
// these guarantees; a driver bug that breaks one would otherwise become an
// out-of-bounds read or a corrupt image, so we check rather than trust.
// Constitution principle III.
func (e *Qcow2Emitter) SnapshotMetadataIteratorRecord(recordNumber int, md iterator.IteratorMetadata) error {
	if !e.seenAny {
		if md.VolumeCapacityBytes <= 0 {
			return fmt.Errorf("emitter: driver reported volume capacity %d", md.VolumeCapacityBytes)
		}
		if md.BlockMetadataType != api.BlockMetadataType_FIXED_LENGTH &&
			md.BlockMetadataType != api.BlockMetadataType_VARIABLE_LENGTH {
			return fmt.Errorf("emitter: driver reported unusable block metadata type %v", md.BlockMetadataType)
		}
		if e.SrcSizeBytes > 0 && e.SrcSizeBytes != md.VolumeCapacityBytes {
			return fmt.Errorf(
				"emitter: source device is %d bytes but the driver reports a %d byte volume; "+
					"the temp PVC was provisioned at the wrong size",
				e.SrcSizeBytes, md.VolumeCapacityBytes)
		}
		e.capacity = md.VolumeCapacityBytes
		e.mdType = md.BlockMetadataType
		e.seenAny = true
	} else {
		// Both fields are required to be identical in every message of the stream.
		if md.VolumeCapacityBytes != e.capacity {
			return fmt.Errorf("emitter: volume capacity changed mid-stream: %d then %d",
				e.capacity, md.VolumeCapacityBytes)
		}
		if md.BlockMetadataType != e.mdType {
			return fmt.Errorf("emitter: block metadata type changed mid-stream: %v then %v",
				e.mdType, md.BlockMetadataType)
		}
	}

	for i, bm := range md.BlockMetadata {
		if bm == nil {
			return fmt.Errorf("emitter: record %d entry %d is nil", recordNumber, i)
		}
		if bm.SizeBytes <= 0 {
			return fmt.Errorf("emitter: record %d entry %d has size %d", recordNumber, i, bm.SizeBytes)
		}
		if bm.ByteOffset < 0 {
			return fmt.Errorf("emitter: record %d entry %d has offset %d", recordNumber, i, bm.ByteOffset)
		}
		end := bm.ByteOffset + bm.SizeBytes
		if end < 0 || end > e.capacity {
			return fmt.Errorf("emitter: record %d entry %d spans [%d,%d) past capacity %d",
				recordNumber, i, bm.ByteOffset, end, e.capacity)
		}
		// The proto guarantees strictly increasing, non-overlapping ranges
		// across the whole stream, not just within a message.
		if bm.ByteOffset < e.cursor {
			return fmt.Errorf("emitter: record %d entry %d offset %d overlaps or regresses before cursor %d",
				recordNumber, i, bm.ByteOffset, e.cursor)
		}

		if err := e.copyExtent(bm.ByteOffset, bm.SizeBytes); err != nil {
			return fmt.Errorf("emitter: extent [%d,%d): %w", bm.ByteOffset, end, err)
		}

		e.cursor = end
		e.stats.ExtentCount++
		e.stats.BytesFromCBT += bm.SizeBytes
	}

	e.stats.Records = recordNumber
	if e.Progress != nil {
		e.Progress(e.cursor, e.capacity, e.stats)
	}
	return nil
}

// SnapshotMetadataIteratorDone implements iterator.IteratorEmitter. It is called
// only when the stream completed without error.
func (e *Qcow2Emitter) SnapshotMetadataIteratorDone(numberRecords int) error {
	e.stats.Records = numberRecords
	if err := e.Dst.Flush(); err != nil {
		return fmt.Errorf("emitter: final flush: %w", err)
	}
	return nil
}

func (e *Qcow2Emitter) copyExtent(offset, size int64) error {
	chunk := e.ChunkSize
	if chunk <= 0 {
		chunk = nbd.MaxChunk
	}
	if int64(len(e.buf)) < chunk {
		e.buf = make([]byte, chunk)
	}

	for size > 0 {
		n := size
		if n > chunk {
			n = chunk
		}
		b := e.buf[:n]

		// ReadAt is required to return an error for a short read, so a partial
		// read cannot be mistaken for success.
		if _, err := e.Src.ReadAt(b, offset); err != nil {
			return fmt.Errorf("read %d bytes at %d from source device: %w", n, offset, err)
		}

		if err := e.writeChunk(b, offset); err != nil {
			return err
		}

		offset += n
		size -= n
	}
	return nil
}

// writeChunk applies the zero-detection write decision for one already-read
// buffer at offset. It is the single place the WRITE_ZEROES-vs-WRITE choice is
// made, so the CBT and full-scan paths inherit the §5 correctness rules
// identically.
//
// Never skip a zero chunk. A range that reads as zeros means it was zeroed;
// skipping it would leave a parent's data visible once the image is rebased at
// restore. research.md R3, DESIGN.md §5.2.
func (e *Qcow2Emitter) writeChunk(b []byte, offset int64) error {
	n := int64(len(b))
	if e.DetectZeroes && isZero(b) {
		if err := e.Dst.WriteZeroes(offset, n); err != nil {
			return fmt.Errorf("write zeroes %d bytes at %d: %w", n, offset, err)
		}
		e.stats.ZeroBytes += n
	} else {
		if err := e.Dst.Pwrite(b, offset); err != nil {
			return fmt.Errorf("write %d bytes at %d: %w", n, offset, err)
		}
		e.stats.BytesWritten += n
	}
	return nil
}

// FullScan copies the entire device into the qcow2. It is the fallback for a
// driver with no SnapshotMetadataService: with no changed-block source there is
// nothing to diff against, so the only correct result is a full backup that
// reads every byte -- effectively a `dd` of the snapshot device through the same
// zero-detecting write path as the CBT emitter.
//
// It can only produce a full (chain entry 0). There is no delta to compute, so
// the caller must not invoke it against an existing chain.
func (e *Qcow2Emitter) FullScan(ctx context.Context) error {
	if e.SrcSizeBytes <= 0 {
		return fmt.Errorf("emitter: full scan needs a known source size, got %d", e.SrcSizeBytes)
	}
	// Present the same post-run state the CBT path leaves behind, so the caller
	// reads capacity and cursor the same way regardless of source.
	e.capacity = e.SrcSizeBytes
	e.mdType = api.BlockMetadataType_FIXED_LENGTH
	e.seenAny = true

	chunk := e.ChunkSize
	if chunk <= 0 {
		chunk = nbd.MaxChunk
	}
	if int64(len(e.buf)) < chunk {
		e.buf = make([]byte, chunk)
	}

	for offset := int64(0); offset < e.capacity; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := chunk
		if rem := e.capacity - offset; rem < n {
			n = rem
		}
		b := e.buf[:n]

		if _, err := e.Src.ReadAt(b, offset); err != nil {
			return fmt.Errorf("emitter: full scan read %d bytes at %d: %w", n, offset, err)
		}
		if err := e.writeChunk(b, offset); err != nil {
			return fmt.Errorf("emitter: full scan chunk [%d,%d): %w", offset, offset+n, err)
		}

		offset += n
		e.cursor = offset
		e.stats.ExtentCount++
		e.stats.BytesFromCBT += n
		e.stats.Records = int(e.stats.ExtentCount)
		if e.Progress != nil {
			e.Progress(e.cursor, e.capacity, e.stats)
		}
	}

	if err := e.Dst.Flush(); err != nil {
		return fmt.Errorf("emitter: full scan final flush: %w", err)
	}
	return nil
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// DeviceSize returns the size of an open block device or regular file.
//
// Seeking to the end works for both on Linux; for a block device the kernel
// reports the device size rather than a file length.
func DeviceSize(f *os.File) (int64, error) {
	n, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("emitter: determine size of %s: %w", f.Name(), err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("emitter: rewind %s: %w", f.Name(), err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("emitter: %s reports size %d; is it a block device?", f.Name(), n)
	}
	return n, nil
}
