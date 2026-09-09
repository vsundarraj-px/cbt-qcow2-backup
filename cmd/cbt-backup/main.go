// Command cbt-backup backs up and restores block-mode PVCs using CSI changed
// block tracking (KEP-3314), storing the result as a qcow2 chain in S3.
//
// See specs/001-cbt-qcow2-backup/contracts/cli.md for the command contract.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/iterator"
	snapclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/purestorage/cbt-qcow2-backup/internal/backup"
	"github.com/purestorage/cbt-qcow2-backup/internal/cas"
	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
	"github.com/purestorage/cbt-qcow2-backup/internal/restore"
)

const (
	exitOK          = 0
	exitFailure     = 1
	exitUsage       = 2
	exitNoCBT       = 3
	exitChainBroken = 4
)

func main() {
	os.Exit(run())
}

func run() int {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if len(os.Args) < 2 {
		usage()
		return exitUsage
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	var result any

	switch os.Args[1] {
	case "backup":
		result, err = cmdBackup(ctx, os.Args[2:], log)
	case "restore":
		result, err = cmdRestore(ctx, os.Args[2:], log)
	case "inspect":
		result, err = cmdInspect(ctx, os.Args[2:], log)
	case "-h", "--help", "help":
		usage()
		return exitOK
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		return exitUsage
	}

	if err != nil {
		log.Error("failed", "err", err)
		switch {
		case errors.Is(err, backup.ErrCBTUnsupported):
			return exitNoCBT
		case errors.Is(err, backup.ErrChainBroken), errors.Is(err, objstore.ErrChecksumMismatch):
			return exitChainBroken
		default:
			return exitFailure
		}
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		log.Error("encode result", "err", err)
		return exitFailure
	}
	return exitOK
}

func usage() {
	fmt.Fprint(os.Stderr, `cbt-backup — CBT-driven qcow2 backup for block-mode PVCs

  cbt-backup backup   --snapshot NAME --source-pvc NAME --backup-set ID [flags]
  cbt-backup restore  --backup-set ID [--index N] [flags]
  cbt-backup inspect  --backup-set ID [flags]

Run a subcommand with -h for its flags.

Backup format (--format): qcow2 (default) or cas (content-addressed dedup).
  restore/inspect auto-detect the format from the backup set's manifest.

Backup store (--store): s3 (default) or nfs.
  s3  — S3_ACCESS_KEY / S3_SECRET_KEY (env only, never flags) + --s3-* flags.
  nfs — --nfs-path pointing at a mounted NFS share (+ optional --nfs-prefix).
`)
}

// ---- backup ---------------------------------------------------------------

func cmdBackup(ctx context.Context, argv []string, log *slog.Logger) (any, error) {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)

	cfg := backup.Config{Log: log}
	fs.StringVar(&cfg.DevicePath, "device", env("CBT_DEVICE", "/data"),
		"raw block device provisioned from the snapshot")
	fs.StringVar(&cfg.ScratchDir, "scratch", env("CBT_SCRATCH", "/scratch"), "working directory")
	fs.StringVar(&cfg.Namespace, "namespace", env("POD_NAMESPACE", ""), "namespace of the VolumeSnapshot")
	fs.StringVar(&cfg.Snapshot, "snapshot", env("CBT_SNAPSHOT", ""), "VolumeSnapshot name to back up")
	fs.StringVar(&cfg.SourcePVC, "source-pvc", env("CBT_SOURCE_PVC", ""), "source PVC name, recorded in the manifest")
	fs.StringVar(&cfg.BackupSetID, "backup-set", env("CBT_BACKUP_SET", ""), "backup set ID")
	fs.BoolVar(&cfg.ForceFull, "full", envBool("CBT_FULL", false), "force a full backup (requires a new backup set ID)")
	fs.StringVar(&cfg.SAName, "service-account", env("POD_SERVICE_ACCOUNT", ""), "ServiceAccount to mint the audience token for")
	fs.StringVar(&cfg.SANamespace, "sa-namespace", env("POD_NAMESPACE", ""), "namespace of that ServiceAccount")
	fs.StringVar(&cfg.CSIDriver, "csi-driver", env("CBT_CSI_DRIVER", ""), "CSI driver name (default: from the VolumeSnapshotContent)")
	fs.IntVar(&cfg.ClusterSize, "cluster-size", envInt("CBT_CLUSTER_SIZE", 65536), "qcow2 cluster size for a new backup set")
	fs.Int64Var(&cfg.ChunkSize, "chunk-size", int64(envInt("CBT_CHUNK_SIZE", 4<<20)), "max bytes per NBD request")
	maxResults := fs.Int("max-results", 0, "max_results per CBT stream message; 0 lets the driver decide")
	fs.BoolVar(&cfg.LiteralZeroes, "literal-zeroes", false,
		"write real zero buffers instead of WRITE_ZEROES|NO_HOLE (fallback for an untrusted qemu build)")
	fs.BoolVar(&cfg.RequireCBT, "require-cbt", envBool("CBT_REQUIRE", false),
		"fail if the driver has no SnapshotMetadataService instead of falling back to a full device scan")
	fs.StringVar(&cfg.Compression, "compress", env("CBT_COMPRESS", "zstd"),
		"compress the qcow2 object before upload: zstd | none")
	fs.StringVar(&cfg.Format, "format", env("CBT_FORMAT", "qcow2"),
		"backup format: qcow2 | cas (content-addressed dedup, specs/002-cas-dedup)")
	fs.Int64Var(&cfg.DedupChunkSize, "dedup-chunk-size", int64(envInt("CBT_DEDUP_CHUNK_SIZE", 256<<10)),
		"cas: dedup chunk size, immutable per backup set (distinct from --chunk-size / NBD request size)")
	fs.Int64Var(&cfg.PackSize, "pack-size", int64(envInt("CBT_PACK_SIZE", 256<<20)),
		"cas: target pack object size (clamped 128-512 MiB)")
	fs.BoolVar(&cfg.Bloom, "bloom", envBool("CBT_BLOOM", true),
		"cas: enable the Bloom filter dedup accelerator")
	fs.IntVar(&cfg.SyntheticFullEvery, "synthetic-full-every", envInt("CBT_SYNTHETIC_FULL_EVERY", 0),
		"cas: after N increments since the last full, write a merged synthetic full to re-anchor the chain (0 = never)")

	store := addStoreFlags(fs)
	_ = fs.Parse(argv)
	cfg.MaxResults = int32(*maxResults)

	for name, v := range map[string]string{
		"--namespace": cfg.Namespace, "--snapshot": cfg.Snapshot,
		"--source-pvc": cfg.SourcePVC, "--backup-set": cfg.BackupSetID,
		"--service-account": cfg.SAName,
	} {
		if v == "" {
			return nil, fmt.Errorf("%s is required", name)
		}
	}
	// iterator.Args.Validate rejects one without the other.
	if cfg.SANamespace == "" {
		cfg.SANamespace = cfg.Namespace
	}

	switch cfg.Compression {
	case "", "none":
		cfg.Compression = "none"
	case "zstd":
	default:
		return nil, fmt.Errorf("--compress must be zstd or none, got %q", cfg.Compression)
	}

	switch cfg.Format {
	case "", "qcow2":
		cfg.Format = "qcow2"
	case "cas":
		if cfg.DedupChunkSize <= 0 {
			return nil, fmt.Errorf("--dedup-chunk-size must be > 0")
		}
		const minPack, maxPack = 128 << 20, 512 << 20
		if cfg.PackSize < minPack || cfg.PackSize > maxPack {
			return nil, fmt.Errorf("--pack-size must be between %d and %d bytes", minPack, maxPack)
		}
	default:
		return nil, fmt.Errorf("--format must be qcow2 or cas, got %q", cfg.Format)
	}

	restCfg, err := kubeConfig()
	if err != nil {
		return nil, err
	}
	if cfg.Clients, err = iterator.BuildClients(restCfg); err != nil {
		return nil, fmt.Errorf("build CBT clients: %w", err)
	}
	if cfg.Snaps, err = snapclient.NewForConfig(restCfg); err != nil {
		return nil, fmt.Errorf("build snapshot client: %w", err)
	}
	if cfg.Store, err = store.build(); err != nil {
		return nil, err
	}
	log.Info("backup store", "backend", store.kind, "format", cfg.Format)

	if cfg.Format == "cas" {
		bs, ok := cfg.Store.(cas.Blobstore)
		if !ok {
			return nil, fmt.Errorf("selected store does not support the cas format")
		}
		return cas.Backup(ctx, cas.Config{
			DevicePath: cfg.DevicePath, ScratchDir: cfg.ScratchDir, Namespace: cfg.Namespace,
			Snapshot: cfg.Snapshot, SourcePVC: cfg.SourcePVC, BackupSetID: cfg.BackupSetID,
			ForceFull: cfg.ForceFull, SAName: cfg.SAName, SANamespace: cfg.SANamespace, CSIDriver: cfg.CSIDriver,
			ChunkSize: cfg.DedupChunkSize, PackSize: cfg.PackSize, MaxResults: cfg.MaxResults,
			Bloom: cfg.Bloom, RequireCBT: cfg.RequireCBT, SyntheticFullEvery: cfg.SyntheticFullEvery,
			Clients: cfg.Clients, Snaps: cfg.Snaps, Store: bs, Log: log,
		})
	}
	return backup.Run(ctx, cfg)
}

// ---- restore --------------------------------------------------------------

func cmdRestore(ctx context.Context, argv []string, log *slog.Logger) (any, error) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)

	cfg := restore.Config{Log: log}
	fs.StringVar(&cfg.DevicePath, "device", env("CBT_DEVICE", "/data"), "target raw block device")
	fs.StringVar(&cfg.ScratchDir, "scratch", env("CBT_SCRATCH", "/scratch"), "working directory; must hold the whole chain")
	fs.StringVar(&cfg.BackupSetID, "backup-set", env("CBT_BACKUP_SET", ""), "backup set ID")
	fs.IntVar(&cfg.Index, "index", -1, "chain entry to restore to (default: head)")
	noZero := fs.Bool("no-zero-target", false,
		"omit -S 0; only safe when the target device is known to be zeroed")
	fs.BoolVar(&cfg.Verify, "verify", true, "check each object's sha256 against the manifest")

	store := addStoreFlags(fs)
	_ = fs.Parse(argv)
	cfg.ZeroTarget = !*noZero

	if cfg.BackupSetID == "" {
		return nil, fmt.Errorf("--backup-set is required")
	}

	built, err := store.build()
	if err != nil {
		return nil, err
	}
	format := detectFormat(ctx, built, cfg.BackupSetID)
	log.Info("restore store", "backend", store.kind, "format", format)

	if format == "cas" {
		bs, ok := built.(cas.Blobstore)
		if !ok {
			return nil, fmt.Errorf("selected store does not support the cas format")
		}
		return cas.Restore(ctx, cas.RestoreConfig{
			DevicePath: cfg.DevicePath, BackupSetID: cfg.BackupSetID, Index: cfg.Index,
			ZeroTarget: cfg.ZeroTarget, Verify: cfg.Verify, Store: bs, Log: log,
		})
	}
	cfg.Store = built
	return restore.Run(ctx, cfg)
}

// detectFormat peeks a backup set's manifest.json and returns "cas" or "qcow2"
// (the default). It never errors: if the manifest is absent or unreadable, the
// selected format's own path reports the problem downstream.
func detectFormat(ctx context.Context, store objstore.Store, backupSetID string) string {
	bs, ok := store.(cas.Blobstore)
	if !ok {
		return "qcow2"
	}
	b, err := bs.GetBytes(ctx, bs.Key(backupSetID, cas.ManifestObject))
	if err != nil {
		return "qcow2"
	}
	var probe struct {
		Format string `json:"format"`
	}
	if json.Unmarshal(b, &probe) == nil && probe.Format == "cas" {
		return "cas"
	}
	return "qcow2"
}

// ---- inspect --------------------------------------------------------------

func cmdInspect(ctx context.Context, argv []string, _ *slog.Logger) (any, error) {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	backupSet := fs.String("backup-set", env("CBT_BACKUP_SET", ""), "backup set ID")
	sf := addStoreFlags(fs)
	_ = fs.Parse(argv)

	if *backupSet == "" {
		return nil, fmt.Errorf("--backup-set is required")
	}
	store, err := sf.build()
	if err != nil {
		return nil, err
	}
	// GetManifest validates the invariants on load, so a malformed chain fails
	// here with exit 4 rather than at restore time.
	if detectFormat(ctx, store, *backupSet) == "cas" {
		bs, ok := store.(cas.Blobstore)
		if !ok {
			return nil, fmt.Errorf("selected store does not support the cas format")
		}
		return cas.LoadManifest(ctx, bs, *backupSet)
	}
	return store.GetManifest(ctx, *backupSet)
}

// ---- shared ---------------------------------------------------------------

// storeFlags binds the flags for every backup-store backend. Only the flags for
// the backend named by --store are consulted; the rest are ignored, so a job
// spec can set both S3 and NFS values and switch backends with one flag.
type storeFlags struct {
	kind string
	s3   objstore.S3Config
	fs   objstore.FSConfig
}

func addStoreFlags(fs *flag.FlagSet) *storeFlags {
	sf := &storeFlags{
		s3: objstore.S3Config{
			AccessKey: os.Getenv("S3_ACCESS_KEY"),
			SecretKey: os.Getenv("S3_SECRET_KEY"),
		},
	}
	fs.StringVar(&sf.kind, "store", env("CBT_STORE", "s3"), "backup store backend: s3 | nfs")

	fs.StringVar(&sf.s3.Endpoint, "s3-endpoint", env("S3_ENDPOINT", ""), "S3 endpoint host:port")
	fs.StringVar(&sf.s3.Bucket, "s3-bucket", env("S3_BUCKET", ""), "bucket")
	fs.StringVar(&sf.s3.Prefix, "s3-prefix", env("S3_PREFIX", "cbt-backups"), "key prefix")
	fs.StringVar(&sf.s3.Region, "s3-region", env("S3_REGION", "us-east-1"), "region")
	fs.BoolVar(&sf.s3.Insecure, "s3-insecure", envBool("S3_INSECURE", false), "use plain HTTP")

	// NFS: the share is mounted into the pod as an ordinary volume; we only need
	// the mount path and an optional key prefix underneath it.
	fs.StringVar(&sf.fs.Root, "nfs-path", env("CBT_NFS_PATH", ""),
		"directory where the NFS share is mounted (for --store nfs)")
	fs.StringVar(&sf.fs.Prefix, "nfs-prefix", env("CBT_NFS_PREFIX", "cbt-backups"),
		"key prefix under --nfs-path")
	return sf
}

func (sf *storeFlags) build() (objstore.Store, error) {
	switch sf.kind {
	case "s3":
		return objstore.NewS3(sf.s3)
	case "nfs", "fs":
		return objstore.NewFS(sf.fs)
	default:
		return nil, fmt.Errorf("unknown --store %q (want s3 or nfs)", sf.kind)
	}
}

func kubeConfig() (*rest.Config, error) {
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		cfg, err := clientcmd.BuildConfigFromFlags("", kc)
		if err != nil {
			return nil, fmt.Errorf("load kubeconfig %s: %w", kc, err)
		}
		return cfg, nil
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("no KUBECONFIG and not running in-cluster: %w", err)
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
