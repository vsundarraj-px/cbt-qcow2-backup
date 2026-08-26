package objstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/purestorage/cbt-qcow2-backup/internal/manifest"
)

func newTestFS(t *testing.T) *FSStore {
	t.Helper()
	s, err := NewFS(FSConfig{Root: t.TempDir(), Prefix: "cbt-backups"})
	if err != nil {
		t.Fatalf("NewFS: %v", err)
	}
	return s
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestNewFSRejectsBadRoot(t *testing.T) {
	if _, err := NewFS(FSConfig{Root: ""}); err == nil {
		t.Fatal("empty root should error")
	}
	if _, err := NewFS(FSConfig{Root: filepath.Join(t.TempDir(), "does-not-exist")}); err == nil {
		t.Fatal("missing root should error")
	}
	// A regular file is not a valid mount point.
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFS(FSConfig{Root: f}); err == nil {
		t.Fatal("file root should error")
	}
}

func TestFSKeyScheme(t *testing.T) {
	s := newTestFS(t)
	if got, want := s.Key("set-1", "00000-full.qcow2"), "cbt-backups/set-1/00000-full.qcow2"; got != want {
		t.Fatalf("Key = %q, want %q", got, want)
	}
}

func TestFSPutGetRoundTrip(t *testing.T) {
	s := newTestFS(t)
	ctx := context.Background()

	content := []byte("the quick brown fox\x00\x00zeroes and data")
	src := filepath.Join(t.TempDir(), "local.qcow2")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}

	key := s.Key("set-1", "00000-full.qcow2")
	size, sum, err := s.PutFile(ctx, key, src)
	if err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if size != int64(len(content)) {
		t.Fatalf("size = %d, want %d", size, len(content))
	}
	if sum != sha256Hex(content) {
		t.Fatalf("sum = %s, want %s", sum, sha256Hex(content))
	}

	// The object must land at the key path, and no temp files may be left behind.
	if _, err := os.Stat(s.fullPath(key)); err != nil {
		t.Fatalf("object not at key path: %v", err)
	}
	assertNoTempFiles(t, filepath.Dir(s.fullPath(key)))

	ok, err := s.Exists(ctx, key)
	if err != nil || !ok {
		t.Fatalf("Exists = %v, %v; want true, nil", ok, err)
	}

	// Download with the correct checksum succeeds and returns the bytes verbatim.
	dst := filepath.Join(t.TempDir(), "restored.qcow2")
	if err := s.GetFileVerified(ctx, key, dst, sum); err != nil {
		t.Fatalf("GetFileVerified: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("round-trip content mismatch")
	}
}

func TestFSChecksumMismatchRemovesPartial(t *testing.T) {
	s := newTestFS(t)
	ctx := context.Background()

	src := filepath.Join(t.TempDir(), "local.qcow2")
	if err := os.WriteFile(src, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := s.Key("set-1", "00000-full.qcow2")
	if _, _, err := s.PutFile(ctx, key, src); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "restored.qcow2")
	err := s.GetFileVerified(ctx, key, dst, strings.Repeat("0", 64))
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("want ErrChecksumMismatch, got %v", err)
	}
	if _, statErr := os.Stat(dst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("partial download should have been removed, stat err = %v", statErr)
	}
}

func TestFSGetManifestMissing(t *testing.T) {
	s := newTestFS(t)
	_, err := s.GetManifest(context.Background(), "no-such-set")
	if !errors.Is(err, ErrNoManifest) {
		t.Fatalf("want ErrNoManifest, got %v", err)
	}
}

func TestFSManifestRoundTrip(t *testing.T) {
	s := newTestFS(t)
	ctx := context.Background()

	m := manifest.New("set-1", "ns", "db-pvc", "hostpath.csi.k8s.io", 10<<20, 65536)
	if err := m.Append(manifest.Entry{
		Index:               0,
		Kind:                manifest.KindFull,
		ObjectKey:           "00000-full.qcow2",
		SnapshotName:        "snap-0",
		SnapshotHandle:      "snapid-0",
		VolumeCapacityBytes: 10 << 20,
		BlockMetadataType:   "FIXED_LENGTH",
		SHA256:              strings.Repeat("a", 64),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	if err := s.PutManifest(ctx, m); err != nil {
		t.Fatalf("PutManifest: %v", err)
	}
	got, err := s.GetManifest(ctx, "set-1")
	if err != nil {
		t.Fatalf("GetManifest: %v", err)
	}
	if got.BackupSetID != "set-1" || len(got.Entries) != 1 || got.Entries[0].SnapshotHandle != "snapid-0" {
		t.Fatalf("round-trip manifest mismatch: %+v", got)
	}
	assertNoTempFiles(t, filepath.Dir(s.fullPath(s.Key("set-1", manifestName))))
}

func TestFSRemoveIsIdempotent(t *testing.T) {
	s := newTestFS(t)
	ctx := context.Background()
	// Removing an absent object is a no-op, not an error -- Remove only ever
	// cleans up orphans.
	if err := s.Remove(ctx, s.Key("set-1", "gone.qcow2")); err != nil {
		t.Fatalf("Remove of missing object should be nil, got %v", err)
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".cbt-") {
			t.Fatalf("leftover temp file %q in %s", e.Name(), dir)
		}
	}
}
