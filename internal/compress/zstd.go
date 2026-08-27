// Package compress wraps whole-file zstd compression of backup objects.
//
// We compress the qcow2 as an opaque byte stream, not with qcow2's native
// compression. `qemu-img convert -c` re-derives cluster allocation and, when the
// target has no backing file (our case), collapses explicit zero clusters into
// holes -- which would silently reintroduce the DESIGN.md §5.1 stale-parent bug
// on a rebased delta. Compressing the finished file byte-for-byte preserves the
// qcow2 exactly, including every WRITE_ZEROES|NO_HOLE zero cluster, and still
// shrinks the allocated data and metadata.
package compress

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

// Name is the compression identifier recorded in the manifest.
const Name = "zstd"

// ctxReader aborts a long copy promptly when ctx is cancelled -- a full backup
// can be terabytes.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Compress zstd-compresses srcPath into dstPath and returns the compressed size.
// On any error the partial destination is removed.
func Compress(ctx context.Context, srcPath, dstPath string) (int64, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, fmt.Errorf("compress: open %s: %w", srcPath, err)
	}
	defer in.Close()

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("compress: create %s: %w", dstPath, err)
	}
	cleanup := func() { _ = out.Close(); _ = os.Remove(dstPath) }

	enc, err := zstd.NewWriter(out, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		cleanup()
		return 0, fmt.Errorf("compress: init zstd: %w", err)
	}
	if _, err := io.Copy(enc, ctxReader{ctx, in}); err != nil {
		_ = enc.Close()
		cleanup()
		return 0, fmt.Errorf("compress: encode %s: %w", srcPath, err)
	}
	if err := enc.Close(); err != nil {
		cleanup()
		return 0, fmt.Errorf("compress: finish zstd stream: %w", err)
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return 0, fmt.Errorf("compress: fsync %s: %w", dstPath, err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dstPath)
		return 0, fmt.Errorf("compress: close %s: %w", dstPath, err)
	}

	fi, err := os.Stat(dstPath)
	if err != nil {
		return 0, fmt.Errorf("compress: stat %s: %w", dstPath, err)
	}
	return fi.Size(), nil
}

// Decompress zstd-decompresses srcPath into dstPath. On any error the partial
// destination is removed. zstd is self-checking, so a corrupt stream fails here
// rather than yielding a silently-wrong qcow2.
func Decompress(ctx context.Context, srcPath, dstPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("compress: open %s: %w", srcPath, err)
	}
	defer in.Close()

	dec, err := zstd.NewReader(ctxReader{ctx, in})
	if err != nil {
		return fmt.Errorf("compress: init zstd reader: %w", err)
	}
	defer dec.Close()

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("compress: create %s: %w", dstPath, err)
	}
	if _, err := io.Copy(out, dec); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return fmt.Errorf("compress: decode %s: %w", srcPath, err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return fmt.Errorf("compress: fsync %s: %w", dstPath, err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("compress: close %s: %w", dstPath, err)
	}
	return nil
}
