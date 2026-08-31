package cas

import "context"

// Blobstore is the subset of the object store the CAS format needs. Both
// *objstore.S3Store and *objstore.FSStore satisfy it structurally, so CAS stays
// backend-independent without importing objstore (no cycle) and without touching
// the qcow2 objstore.Store interface.
type Blobstore interface {
	// Key builds the full object key for a name inside a backup set. CAS keeps
	// everything (recipes, packs, index, bloom, manifest) under the set prefix
	// in v1 (set-scoped dedup).
	Key(backupSetID, name string) string

	Exists(ctx context.Context, key string) (bool, error)
	PutBytes(ctx context.Context, key string, data []byte) error
	GetBytes(ctx context.Context, key string) ([]byte, error)
	GetRange(ctx context.Context, key string, off, length int64) ([]byte, error)
	PutFile(ctx context.Context, key, localPath string) (size int64, sum string, err error)
	Remove(ctx context.Context, key string) error
}
