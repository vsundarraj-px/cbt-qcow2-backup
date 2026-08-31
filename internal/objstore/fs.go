// POSIX-directory backend for Store, used for an NFS share mounted into the pod.
// See objstore.go for the shared contract.
//
// The pod mounts the NFS export as an ordinary volume (an `nfs` volume or an
// NFS-backed PVC) and points --nfs-path at the mount. This package treats it as
// a plain directory tree: <root>/<prefix>/<backupSetID>/{manifest.json,NNNNN-*.qcow2}.
// Keeping the NFS mount as an infrastructure concern -- rather than embedding an
// NFS client -- mirrors how S3 endpoints and credentials stay outside the binary,
// and it inherits the kernel's mature NFS client for free.
package objstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"

	"github.com/purestorage/cbt-qcow2-backup/internal/manifest"
)

type FSConfig struct {
	// Root is the directory the NFS share is mounted at. It must already exist.
	Root string
	// Prefix is an optional sub-path under Root, analogous to the S3 prefix.
	Prefix string
}

type FSStore struct {
	root   string
	prefix string
}

var _ Store = (*FSStore)(nil)

func NewFS(cfg FSConfig) (*FSStore, error) {
	if cfg.Root == "" {
		return nil, fmt.Errorf("objstore: --nfs-path is required for the nfs store")
	}
	// The mount must already be present. Creating it would mask a misconfigured
	// or unmounted share, which is exactly the failure we want to be loud.
	fi, err := os.Stat(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("objstore: nfs path %s: %w", cfg.Root, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("objstore: nfs path %s is not a directory", cfg.Root)
	}
	return &FSStore{root: cfg.Root, prefix: cfg.Prefix}, nil
}

// Key builds the full object key for a name inside a backup set. It matches the
// S3 backend's key scheme so a manifest is portable between backends.
func (s *FSStore) Key(backupSetID, name string) string {
	return path.Join(s.prefix, backupSetID, name)
}

// fullPath maps an opaque key to an on-disk path under root. filepath.FromSlash
// keeps keys (always '/'-separated) correct on any OS.
func (s *FSStore) fullPath(key string) string {
	return filepath.Join(s.root, filepath.FromSlash(key))
}

// GetManifest returns ErrNoManifest if the backup set does not exist.
func (s *FSStore) GetManifest(ctx context.Context, backupSetID string) (*manifest.Manifest, error) {
	p := s.fullPath(s.Key(backupSetID, manifestName))
	b, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoManifest
		}
		return nil, fmt.Errorf("objstore: read %s: %w", p, err)
	}
	return manifest.Unmarshal(b)
}

func (s *FSStore) PutManifest(ctx context.Context, m *manifest.Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	b, err := m.MarshalIndent()
	if err != nil {
		return err
	}
	p := s.fullPath(s.Key(m.BackupSetID, manifestName))
	if _, err := s.writeAtomic(ctx, p, bytes.NewReader(b), nil); err != nil {
		return err
	}
	return nil
}

// Exists reports whether an object is present.
func (s *FSStore) Exists(ctx context.Context, key string) (bool, error) {
	_, err := os.Stat(s.fullPath(key))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("objstore: stat %s: %w", key, err)
}

// PutFile copies a local file onto the share atomically and returns its size and
// hex SHA-256. The hash is computed during the copy: unlike the S3 client, we
// control the single pass here, so there is no retry that could re-read the
// source and corrupt a streamed hash.
func (s *FSStore) PutFile(ctx context.Context, key, localPath string) (size int64, sum string, err error) {
	src, err := os.Open(localPath)
	if err != nil {
		return 0, "", fmt.Errorf("objstore: open %s: %w", localPath, err)
	}
	defer src.Close()

	h := sha256.New()
	n, err := s.writeAtomic(ctx, s.fullPath(key), src, h)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// GetFileVerified copies an object off the share into localPath and checks it
// against wantSHA256. See Store.GetFileVerified for the contract.
func (s *FSStore) GetFileVerified(ctx context.Context, key, localPath, wantSHA256 string) error {
	p := s.fullPath(key)
	src, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("objstore: %s not found on the share: %w", key, err)
		}
		return fmt.Errorf("objstore: open %s: %w", p, err)
	}
	defer src.Close()
	if err := downloadVerified(localPath, ctxReader{ctx, src}, wantSHA256); err != nil {
		return fmt.Errorf("objstore: %s: %w", key, err)
	}
	return nil
}

// Remove deletes an object. A missing object is not an error -- this is only
// ever called to clean up an orphan.
func (s *FSStore) Remove(ctx context.Context, key string) error {
	if err := os.Remove(s.fullPath(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("objstore: remove %s: %w", key, err)
	}
	return nil
}

// ---- byte / ranged accessors (used by the CAS format) ---------------------
//
// Additive helpers for internal/cas; not part of the qcow2 Store interface. A
// missing object surfaces as os.ErrNotExist (os.ReadFile/os.Open already do).

// PutBytes writes an object from memory, atomically.
func (s *FSStore) PutBytes(ctx context.Context, key string, data []byte) error {
	if _, err := s.writeAtomic(ctx, s.fullPath(key), bytes.NewReader(data), nil); err != nil {
		return err
	}
	return nil
}

// GetBytes reads a whole object into memory.
func (s *FSStore) GetBytes(ctx context.Context, key string) ([]byte, error) {
	b, err := os.ReadFile(s.fullPath(key))
	if err != nil {
		return nil, fmt.Errorf("objstore: read %s: %w", key, err)
	}
	return b, nil
}

// GetRange reads [off, off+length) of an object.
func (s *FSStore) GetRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	f, err := os.Open(s.fullPath(key))
	if err != nil {
		return nil, fmt.Errorf("objstore: open %s: %w", key, err)
	}
	defer f.Close()
	b := make([]byte, length)
	if _, err := f.ReadAt(b, off); err != nil {
		return nil, fmt.Errorf("objstore: read %s [%d,%d): %w", key, off, off+length, err)
	}
	return b, nil
}

// writeAtomic writes r to dst via a temp file in the same directory, fsync, then
// rename. A reader observing dst therefore sees either the old object or the
// complete new one, never a half-written image -- which is what lets a crashed
// or re-run backup converge (constitution IV). If h is non-nil the bytes are
// also fed to it, so a caller can hash in the same pass.
func (s *FSStore) writeAtomic(ctx context.Context, dst string, r io.Reader, h hash.Hash) (int64, error) {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("objstore: create dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".cbt-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("objstore: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	var w io.Writer = tmp
	if h != nil {
		w = io.MultiWriter(tmp, h)
	}
	n, err := io.Copy(w, ctxReader{ctx, r})
	if err != nil {
		return 0, fmt.Errorf("objstore: write %s: %w", dst, err)
	}
	// Durability before the rename is visible: an fsync'd temp plus a rename is
	// the standard crash-safe replace. Matters more on NFS, where a lost write
	// can otherwise surface as a silently truncated backup object.
	if err := tmp.Sync(); err != nil {
		return 0, fmt.Errorf("objstore: fsync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("objstore: close %s: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return 0, fmt.Errorf("objstore: chmod %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, fmt.Errorf("objstore: commit %s: %w", dst, err)
	}
	committed = true

	// Best-effort: fsync the directory so the rename itself survives a crash.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return n, nil
}
