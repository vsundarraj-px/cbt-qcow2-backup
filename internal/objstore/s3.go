// S3-compatible backend for Store. See objstore.go for the shared contract.
package objstore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/purestorage/cbt-qcow2-backup/internal/manifest"
)

type S3Config struct {
	Endpoint  string
	Bucket    string
	Prefix    string
	Region    string
	AccessKey string
	SecretKey string
	Insecure  bool
}

type S3Store struct {
	cli    *minio.Client
	bucket string
	prefix string
}

var _ Store = (*S3Store)(nil)

func NewS3(cfg S3Config) (*S3Store, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, fmt.Errorf("objstore: --s3-endpoint and --s3-bucket are required")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("objstore: credentials are required (S3_ACCESS_KEY / S3_SECRET_KEY)")
	}
	cli, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: !cfg.Insecure,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, fmt.Errorf("objstore: client: %w", err)
	}
	return &S3Store{cli: cli, bucket: cfg.Bucket, prefix: cfg.Prefix}, nil
}

// Key builds the full object key for a name inside a backup set.
func (s *S3Store) Key(backupSetID, name string) string {
	return path.Join(s.prefix, backupSetID, name)
}

// GetManifest returns ErrNoManifest if the backup set does not exist.
func (s *S3Store) GetManifest(ctx context.Context, backupSetID string) (*manifest.Manifest, error) {
	key := s.Key(backupSetID, manifestName)
	obj, err := s.cli.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("objstore: get %s: %w", key, err)
	}
	defer obj.Close()

	b, err := io.ReadAll(obj)
	if err != nil {
		// minio-go defers the request until first read, so a missing object
		// surfaces here. Test the status code, not the code string: a missing
		// bucket says NoSuchBucket and some gateways say NotFound.
		if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
			return nil, ErrNoManifest
		}
		return nil, fmt.Errorf("objstore: read %s: %w", key, err)
	}
	return manifest.Unmarshal(b)
}

func (s *S3Store) PutManifest(ctx context.Context, m *manifest.Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	b, err := m.MarshalIndent()
	if err != nil {
		return err
	}
	key := s.Key(m.BackupSetID, manifestName)
	_, err = s.cli.PutObject(ctx, s.bucket, key, bytes.NewReader(b), int64(len(b)),
		minio.PutObjectOptions{ContentType: "application/json"})
	if err != nil {
		return fmt.Errorf("objstore: put %s: %w", key, err)
	}
	return nil
}

// Exists reports whether an object is present.
func (s *S3Store) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.cli.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("objstore: stat %s: %w", key, err)
	}
	return true, nil
}

// PutFile uploads a local file and returns its size and hex SHA-256.
//
// The hash is computed in a separate pass rather than while streaming, because
// minio-go may retry a part and re-read the reader, which would corrupt a
// single-pass hash. Two passes over local scratch is a cheap price for a
// checksum we can actually trust.
func (s *S3Store) PutFile(ctx context.Context, key, localPath string) (size int64, sum string, err error) {
	fi, err := os.Stat(localPath)
	if err != nil {
		return 0, "", fmt.Errorf("objstore: stat %s: %w", localPath, err)
	}
	size = fi.Size()

	sum, err = hashFile(localPath)
	if err != nil {
		return 0, "", err
	}

	f, err := os.Open(localPath)
	if err != nil {
		return 0, "", fmt.Errorf("objstore: open %s: %w", localPath, err)
	}
	defer f.Close()

	_, err = s.cli.PutObject(ctx, s.bucket, key, f, size, minio.PutObjectOptions{
		ContentType: "application/octet-stream",
		// 64 MiB parts keeps the part count reasonable for multi-TiB fulls.
		PartSize: 64 << 20,
		UserMetadata: map[string]string{
			"sha256": sum,
		},
	})
	if err != nil {
		return 0, "", fmt.Errorf("objstore: put %s: %w", key, err)
	}
	return size, sum, nil
}

// GetFileVerified downloads an object and checks it against wantSHA256.
// See Store.GetFileVerified for the contract.
func (s *S3Store) GetFileVerified(ctx context.Context, key, localPath, wantSHA256 string) error {
	obj, err := s.cli.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return fmt.Errorf("objstore: get %s: %w", key, err)
	}
	defer obj.Close()
	// minio-go defers the request to first read; a get error therefore surfaces
	// inside downloadVerified, which removes the partial file for us.
	if err := downloadVerified(localPath, ctxReader{ctx, obj}, wantSHA256); err != nil {
		return fmt.Errorf("objstore: %s: %w", key, err)
	}
	return nil
}

// Remove deletes an object. Used only to clean up an orphan after a failed run.
func (s *S3Store) Remove(ctx context.Context, key string) error {
	return s.cli.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}

// ---- byte / ranged accessors (used by the CAS format) ---------------------
//
// These are additive helpers for internal/cas; the qcow2 Store interface does
// not include them. A missing object surfaces as os.ErrNotExist so callers can
// test with errors.Is uniformly across backends.

// PutBytes writes an object from memory.
func (s *S3Store) PutBytes(ctx context.Context, key string, data []byte) error {
	_, err := s.cli.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		return fmt.Errorf("objstore: put %s: %w", key, err)
	}
	return nil
}

// GetBytes reads a whole object into memory. Returns os.ErrNotExist if absent.
func (s *S3Store) GetBytes(ctx context.Context, key string) ([]byte, error) {
	obj, err := s.cli.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("objstore: get %s: %w", key, err)
	}
	defer obj.Close()
	b, err := io.ReadAll(obj)
	if err != nil {
		if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("objstore: %s: %w", key, os.ErrNotExist)
		}
		return nil, fmt.Errorf("objstore: read %s: %w", key, err)
	}
	return b, nil
}

// GetRange reads [off, off+length) of an object -- used to pull one chunk out of
// a pack without downloading the whole pack.
func (s *S3Store) GetRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	opts := minio.GetObjectOptions{}
	if err := opts.SetRange(off, off+length-1); err != nil {
		return nil, fmt.Errorf("objstore: set range %s: %w", key, err)
	}
	obj, err := s.cli.GetObject(ctx, s.bucket, key, opts)
	if err != nil {
		return nil, fmt.Errorf("objstore: get %s [%d,%d): %w", key, off, off+length, err)
	}
	defer obj.Close()
	b := make([]byte, length)
	if _, err := io.ReadFull(obj, b); err != nil {
		return nil, fmt.Errorf("objstore: read %s [%d,%d): %w", key, off, off+length, err)
	}
	return b, nil
}
