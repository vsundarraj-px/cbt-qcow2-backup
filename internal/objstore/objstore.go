// Package objstore is the backup store abstraction.
//
// A backup set is a manifest plus a set of write-once qcow2 objects addressed
// by an opaque key. Two backends implement the same contract:
//
//   - s3.go — an S3-compatible bucket (production default).
//   - fs.go — a POSIX directory, typically an NFS share mounted into the pod.
//
// Backup objects are immutable once written; only manifest.json is mutated, and
// its read-modify-write has no locking -- one writer per backup set is assumed.
// See plan.md Complexity Tracking.
package objstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/purestorage/cbt-qcow2-backup/internal/manifest"
)

// ErrNoManifest means the backup set does not exist yet -- the caller should
// take a full backup.
var ErrNoManifest = errors.New("objstore: manifest not found")

// ErrChecksumMismatch means a downloaded object does not match the manifest.
var ErrChecksumMismatch = errors.New("objstore: sha256 mismatch")

// manifestName is the object name of a backup set's chain manifest, relative to
// the set prefix. Both backends address it through Key(backupSetID, manifestName).
const manifestName = "manifest.json"

// Store is a backup backend. Callers depend only on this interface; main.go
// selects the concrete backend from flags. Implementations must treat every
// object except manifest.json as write-once, and must not corrupt an existing
// object on a failed write (both backends stage and commit atomically).
type Store interface {
	// Key builds the full object key for a name inside a backup set. It is the
	// value stored in a manifest Entry's ObjectKey once the set prefix is added.
	Key(backupSetID, name string) string

	// GetManifest returns ErrNoManifest if the backup set does not exist.
	GetManifest(ctx context.Context, backupSetID string) (*manifest.Manifest, error)
	PutManifest(ctx context.Context, m *manifest.Manifest) error

	// Exists reports whether an object is present.
	Exists(ctx context.Context, key string) (bool, error)

	// PutFile uploads a local file and returns its size and hex SHA-256.
	PutFile(ctx context.Context, key, localPath string) (size int64, sum string, err error)

	// GetFileVerified downloads an object into localPath and checks it against
	// wantSHA256. An empty wantSHA256 skips the check. On mismatch the partial
	// file is removed and ErrChecksumMismatch is returned.
	GetFileVerified(ctx context.Context, key, localPath, wantSHA256 string) error

	// Remove deletes an object. Used only to clean up an orphan after a failed
	// run, so a missing object is not an error.
	Remove(ctx context.Context, key string) error
}

// ctxReader makes an io.Reader abort promptly when ctx is cancelled. A restore
// or an NFS copy can move terabytes; without this a cancelled context would not
// interrupt the transfer until it finished.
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

// downloadVerified streams src into localPath, hashing as it goes, then checks
// the result against wantSHA256 (empty skips the check). On any error, or a
// checksum mismatch, the partial file is removed. Shared by both backends.
func downloadVerified(localPath string, src io.Reader, wantSHA256 string) error {
	f, err := os.OpenFile(localPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("objstore: create %s: %w", localPath, err)
	}

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), src); err != nil {
		f.Close()
		_ = os.Remove(localPath)
		return fmt.Errorf("objstore: download into %s: %w", localPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(localPath)
		return fmt.Errorf("objstore: close %s: %w", localPath, err)
	}

	if wantSHA256 != "" {
		if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA256 {
			_ = os.Remove(localPath)
			return fmt.Errorf("%w: %s: manifest says %s, downloaded %s",
				ErrChecksumMismatch, localPath, wantSHA256, got)
		}
	}
	return nil
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", fmt.Errorf("objstore: open %s for hashing: %w", p, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("objstore: hash %s: %w", p, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
