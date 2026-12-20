package ncps

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/nix-community/go-nix/pkg/narinfo/signature"
	"github.com/robfig/cron/v3"
	"github.com/rs/zerolog"
	"github.com/sysbot/go-netrc"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"golang.org/x/sync/errgroup"

	entnarfile "github.com/kalbasit/ncps/ent/narfile"
	s3config "github.com/kalbasit/ncps/pkg/s3"
	localstorage "github.com/kalbasit/ncps/pkg/storage/local"
	storageS3 "github.com/kalbasit/ncps/pkg/storage/s3"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	netpprof "net/http/pprof"

	"github.com/kalbasit/ncps/pkg/analytics"
	"github.com/kalbasit/ncps/pkg/cache"
	"github.com/kalbasit/ncps/pkg/cache/upstream"
	"github.com/kalbasit/ncps/pkg/config"
	"github.com/kalbasit/ncps/pkg/database"
	"github.com/kalbasit/ncps/pkg/helper"
	"github.com/kalbasit/ncps/pkg/lock"
	"github.com/kalbasit/ncps/pkg/lock/local"
	"github.com/kalbasit/ncps/pkg/lock/redis"
	"github.com/kalbasit/ncps/pkg/maxprocs"
	"github.com/kalbasit/ncps/pkg/otel"
	"github.com/kalbasit/ncps/pkg/prometheus"
	"github.com/kalbasit/ncps/pkg/server"
	"github.com/kalbasit/ncps/pkg/storage"
	"github.com/kalbasit/ncps/pkg/storage/chunk"
)

var (
	// ErrCacheMaxSizeRequired is returned if --cache-lru-schedule was given but not --cache-max-size.
	ErrCacheMaxSizeRequired = errors.New("--cache-max-size is required when --cache-lru-schedule is specified")

	// ErrStorageConfigRequired is returned if neither local nor S3 storage is configured.
	ErrStorageConfigRequired = errors.New("either --cache-storage-local or --cache-storage-s3-bucket is required")

	ErrS3ConfigIncomplete = errors.New(
		"S3 requires --cache-storage-s3-endpoint, --cache-storage-s3-access-key-id, and --cache-storage-s3-secret-access-key",
	)

	// ErrStorageConflict is returned if both local and S3 storage are configured.
	ErrStorageConflict = errors.New("cannot use both --cache-storage-local and --cache-storage-s3-bucket")

	// ErrUpstreamCacheRequired is returned if no upstream cache is configured.
	ErrUpstreamCacheRequired = errors.New("at least one --cache-upstream-url is required")

	// ErrRedisAddrsRequired is returned when Redis backend is selected but no addresses are provided.
	ErrRedisAddrsRequired = errors.New("--cache-lock-backend=redis requires --cache-redis-addrs to be set")

	// ErrUnknownLockBackend is returned when an unknown lock backend is specified.
	ErrUnknownLockBackend = errors.New("unknown lock backend")

	// ErrCDCCleanupScheduleRequired is returned when CDC lazy cleanup schedule is not provided.
	//nolint:lll
	ErrCDCCleanupScheduleRequired = errors.New("--cache-cdc-lazy-cleanup-schedule is required when CDC lazy chunking is enabled")

	// ErrCDCLazyRecoveryScheduleRequired is returned when CDC lazy recovery schedule is not provided.
	ErrCDCLazyRecoveryScheduleRequired = errors.New(
		"--cache-cdc-lazy-recovery-schedule is required when CDC is enabled",
	)

	// ErrStagingRetentionNonPositive is returned when in-flight staging is enabled
	// with a non-positive retention grace period.
	ErrStagingRetentionNonPositive = errors.New("--cache-inflight-staging-retention must be greater than 0")

	// ErrStagingPartSizeNonPositive is returned when in-flight staging is enabled
	// with a non-positive part size.
	ErrStagingPartSizeNonPositive = errors.New("--cache-inflight-staging-part-size must be greater than 0")
)

const (
	lockBackendLocal = "local"
	lockBackendRedis = "redis"

	storageTypeLocal = "local"
	storageTypeS3    = "s3"

	storageModeCDC   = "cdc"
	storageModeWhole = "whole"

	configValueTrue = "true"
)

// parseNetrcFile parses the netrc file and returns the parsed netrc object.
func parseNetrcFile(netrcPath string) (*netrc.Netrc, error) {
	file, err := os.Open(netrcPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	n, err := netrc.Parse(file)
	if err != nil {
		return nil, fmt.Errorf("error parsing netrc file: %w", err)
	}

	return n, nil
}

func serveCommand(
	userDirs userDirectories,
	flagSources flagSourcesFn,
	registerShutdown registerShutdownFn,
) *cli.Command {
	return &cli.Command{
		Name:    "serve",
		Aliases: []string{"s"},
		Usage:   "serve the nix binary cache over http",
		Action:  serveAction(registerShutdown),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "cache-allow-delete-verb",
				Usage:   "Whether to allow the DELETE verb to delete narInfo and nar files",
				Sources: flagSources("cache.allow-delete-verb", "CACHE_ALLOW_DELETE_VERB"),
			},
			&cli.BoolFlag{
				Name:    "cache-allow-put-verb",
				Usage:   "Whether to allow the PUT verb to push narInfo and nar files directly",
				Sources: flagSources("cache.allow-put-verb", "CACHE_ALLOW_PUT_VERB"),
			},
			&cli.StringFlag{
				Name: "cache-get-token",
				Usage: "Bearer token required to access GET and HEAD routes. When set, requests without a " +
					"matching Authorization: Bearer <token> header are rejected with 401 Unauthorized. " +
					"/healthz and /metrics are always exempt.",
				Sources: flagSources("cache.get-token", "CACHE_GET_TOKEN"),
			},
			&cli.StringFlag{
				Name:     "cache-hostname",
				Usage:    "The hostname of the cache server",
				Sources:  flagSources("cache.hostname", "CACHE_HOSTNAME"),
				Required: true,
			},
			&cli.StringFlag{
				Name:    flagNameStorageLocal,
				Usage:   flagUsageStorageLocal,
				Sources: flagSources("cache.storage.local", "CACHE_STORAGE_LOCAL"),
			},
			// S3 Storage flags
			&cli.StringFlag{
				Name:    flagNameS3Bucket,
				Usage:   flagUsageS3Bucket,
				Sources: flagSources("cache.storage.s3.bucket", "CACHE_STORAGE_S3_BUCKET"),
			},
			&cli.StringFlag{
				Name:    flagNameS3Endpoint,
				Usage:   "S3-compatible endpoint URL with scheme (e.g., https://s3.amazonaws.com or http://garage:3900)",
				Sources: flagSources("cache.storage.s3.endpoint", "CACHE_STORAGE_S3_ENDPOINT"),
			},
			&cli.StringFlag{
				Name:    flagNameS3Region,
				Usage:   flagUsageS3Region,
				Sources: flagSources("cache.storage.s3.region", "CACHE_STORAGE_S3_REGION"),
			},
			&cli.StringFlag{
				Name:    flagNameS3AccessKeyID,
				Usage:   flagUsageS3AccessKeyID,
				Sources: flagSources("cache.storage.s3.access-key-id", "CACHE_STORAGE_S3_ACCESS_KEY_ID"),
			},
			&cli.StringFlag{
				Name:    flagNameS3SecretKey,
				Usage:   flagUsageS3SecretKey,
				Sources: flagSources("cache.storage.s3.secret-access-key", "CACHE_STORAGE_S3_SECRET_ACCESS_KEY"),
			},
			&cli.BoolFlag{
				Name:    flagNameS3ForcePathStyle,
				Usage:   "Force path-style S3 addressing (required for self-hosted S3 servers like Garage; optional for AWS S3)",
				Sources: flagSources("cache.storage.s3.force-path-style", "CACHE_STORAGE_S3_FORCE_PATH_STYLE"),
			},
			// CDC Flags
			&cli.BoolFlag{
				Name:    "cache-cdc-enabled",
				Usage:   "Enable Content-Defined Chunking (CDC) for deduplication (experimental)",
				Sources: flagSources("cache.cdc.enabled", "CACHE_CDC_ENABLED"),
			},
			&cli.Uint32Flag{
				Name:    "cache-cdc-min",
				Usage:   "Minimum chunk size for CDC in bytes",
				Sources: flagSources("cache.cdc.min", "CACHE_CDC_MIN"),
				Value:   16384,
			},
			&cli.Uint32Flag{
				Name:    "cache-cdc-avg",
				Usage:   "Average chunk size for CDC in bytes",
				Sources: flagSources("cache.cdc.avg", "CACHE_CDC_AVG"),
				Value:   65536,
			},
			&cli.Uint32Flag{
				Name:    "cache-cdc-max",
				Usage:   "Maximum chunk size for CDC in bytes",
				Sources: flagSources("cache.cdc.max", "CACHE_CDC_MAX"),
				Value:   262144,
			},
			&cli.BoolFlag{
				Name:    "cache-cdc-lazy-chunking-enabled",
				Usage:   "Enable lazy chunking: store compressed NAR first, chunk in background (default: false)",
				Sources: flagSources("cache.cdc.lazy-chunking-enabled", "CACHE_CDC_LAZY_CHUNKING_ENABLED"),
				Value:   false,
			},
			&cli.IntFlag{
				Name:    "cache-cdc-background-workers",
				Usage:   "Number of background workers for lazy chunking (default: number of CPUs)",
				Sources: flagSources("cache.cdc.background-workers", "CACHE_CDC_BACKGROUND_WORKERS"),
				Value:   runtime.NumCPU(),
			},
			&cli.DurationFlag{
				Name:    "cache-cdc-delete-delay",
				Usage:   "Delay before deleting compressed NAR files after chunking completes (default: 24h)",
				Sources: flagSources("cache.cdc.delete-delay", "CACHE_CDC_DELETE_DELAY"),
				Value:   24 * time.Hour,
			},
			&cli.StringFlag{
				Name:    "cache-cdc-lazy-recovery-schedule",
				Usage:   "Cron schedule for recovering stuck CDC NARs (default: @every 5m)",
				Sources: flagSources("cache.cdc.lazy-recovery-schedule", "CACHE_CDC_LAZY_RECOVERY_SCHEDULE"),
				Value:   "@every 5m",
				Validator: func(s string) error {
					_, err := cron.ParseStandard(s)

					return err
				},
			},
			&cli.IntFlag{
				Name:    "cache-cdc-lazy-recovery-batch-size",
				Usage:   "Maximum number of stuck NARs to process per recovery cron run (default: 100)",
				Sources: flagSources("cache.cdc.lazy-recovery-batch-size", "CACHE_CDC_LAZY_RECOVERY_BATCH_SIZE"),
				Value:   100,
			},
			&cli.StringFlag{
				Name:    "cache-cdc-lazy-cleanup-schedule",
				Usage:   "Cron schedule for cleaning up deleted NAR files after lazy chunking (default: @every 1h)",
				Sources: flagSources("cache.cdc.lazy-cleanup-schedule", "CACHE_CDC_LAZY_CLEANUP_SCHEDULE"),
				Value:   "@every 1h",
				Validator: func(s string) error {
					_, err := cron.ParseStandard(s)

					return err
				},
			},
			&cli.StringFlag{
				Name:     flagNameDBURL,
				Usage:    flagUsageDBURL,
				Sources:  flagSources("cache.database-url", "CACHE_DATABASE_URL"),
				Required: true,
			},
			&cli.IntFlag{
				Name:    flagNameDBMaxOpenConns,
				Usage:   "Maximum number of open connections to the database (0 = use database-specific defaults)",
				Sources: flagSources("cache.database.pool.max-open-conns", "CACHE_DATABASE_POOL_MAX_OPEN_CONNS"),
			},
			&cli.IntFlag{
				Name:    flagNameDBMaxIdleConns,
				Usage:   "Maximum number of idle connections in the pool (0 = use database-specific defaults)",
				Sources: flagSources("cache.database.pool.max-idle-conns", "CACHE_DATABASE_POOL_MAX_IDLE_CONNS"),
			},
			&cli.StringFlag{
				Name: "cache-max-size",
				//nolint:lll
				Usage:   "The maximum size of the store. It can be given with units such as 5K, 10G etc. Supported units: B, K, M, G, T",
				Sources: flagSources("cache.max-size", "CACHE_MAX_SIZE"),
				Validator: func(s string) error {
					_, err := helper.ParseSize(s)

					return err
				},
			},
			&cli.StringFlag{
				Name: "cache-lru-schedule",
				//nolint:lll
				Usage:   "The cron spec for cleaning the store. Refer to https://pkg.go.dev/github.com/robfig/cron/v3#hdr-Usage for documentation",
				Sources: flagSources("cache.lru.schedule", "CACHE_LRU_SCHEDULE"),
				Validator: func(s string) error {
					_, err := cron.ParseStandard(s)

					return err
				},
			},
			&cli.StringFlag{
				Name:    "cache-lru-schedule-timezone",
				Usage:   "The name of the timezone to use for the cron",
				Sources: flagSources("cache.lru.timezone", "CACHE_LRU_SCHEDULE_TZ"),
				Value:   "Local",
			},
			&cli.StringFlag{
				Name: "cache-secret-key-path",
				Usage: "The path to the secret key used for signing cached paths. " +
					"If set, it will be stored in the database if different.",
				Sources: flagSources("cache.secret-key-path", "CACHE_SECRET_KEY_PATH"),
			},
			&cli.BoolFlag{
				Name:    "cache-sign-narinfo",
				Usage:   "Whether to sign narInfo files or passthru as-is from upstream",
				Sources: flagSources("cache.sign-narinfo", "CACHE_SIGN_NARINFO"),
				Value:   true,
			},
			&cli.BoolFlag{
				Name: "cache-require-trusted-signature",
				Usage: "Reject narinfos uploaded via PUT that do not carry a signature trusted " +
					"by the configured trusted upload keys (--cache-trusted-upload-key), fail-closed. " +
					"Default off.",
				Sources: flagSources("cache.require-trusted-signature", "CACHE_REQUIRE_TRUSTED_SIGNATURE"),
				Value:   false,
			},
			&cli.StringSliceFlag{
				Name: "cache-trusted-upload-key",
				Usage: "Set to a nix-format name:base64 public key authorizing PUT uploads when " +
					"--cache-require-trusted-signature is enabled (repeatable). Independent of the " +
					"upstream public keys.",
				Sources: flagSources("cache.trusted-upload-keys", "CACHE_TRUSTED_UPLOAD_KEYS"),
			},
			&cli.StringFlag{
				Name:    "cache-temp-path",
				Usage:   "The path to the temporary directory that is used by the cache to download NAR files",
				Sources: flagSources("cache.temp-path", "CACHE_TEMP_PATH"),
				Value:   os.TempDir(),
			},
			&cli.StringSliceFlag{
				Name:    "cache-upstream-url",
				Usage:   "Set to URL (with scheme) for each upstream cache",
				Sources: flagSources("cache.upstream.urls", "CACHE_UPSTREAM_URLS"),
				// TODO: Once --upstream-cache is removed, mark this as required and
				// remove the custom validation block below.
				// Required: true,
			},
			&cli.StringSliceFlag{
				Name:    "cache-upstream-public-key",
				Usage:   "Set to host:public-key for each upstream cache",
				Sources: flagSources("cache.upstream.public-keys", "CACHE_UPSTREAM_PUBLIC_KEYS"),
			},
			&cli.DurationFlag{
				Name:    "cache-upstream-dialer-timeout",
				Usage:   "Timeout for establishing TCP connections to upstream caches (e.g., 3s, 5s, 10s)",
				Sources: flagSources("cache.upstream.dialer-timeout", "CACHE_UPSTREAM_DIALER_TIMEOUT"),
				Value:   3 * time.Second,
			},
			&cli.DurationFlag{
				Name:    "cache-upstream-response-header-timeout",
				Usage:   "Timeout for waiting for upstream server's response headers (e.g., 3s, 5s, 10s)",
				Sources: flagSources("cache.upstream.response-header-timeout", "CACHE_UPSTREAM_RESPONSE_HEADER_TIMEOUT"),
				Value:   3 * time.Second,
			},
			&cli.StringFlag{
				Name:    "netrc-file",
				Usage:   "Path to netrc file for upstream authentication",
				Sources: flagSources("cache.netrc-file", "NETRC_FILE"),
				Value:   filepath.Join(userDirs.homeDir, ".netrc"),
			},
			&cli.StringFlag{
				Name:    "server-addr",
				Usage:   "The address of the server",
				Sources: flagSources("server.addr", "SERVER_ADDR"),
				Value:   ":8501",
			},
			&cli.StringFlag{
				Name:    "pprof-addr",
				Usage:   "Address to listen on for pprof profiling endpoints (e.g. :6060). Empty disables pprof.",
				Sources: flagSources("pprof.addr", "PPROF_ADDR"),
				Value:   "",
			},

			// Redis Configuration (optional - for distributed locking in HA deployments)
			&cli.StringSliceFlag{
				Name:    flagNameRedisAddrs,
				Usage:   "Redis server addresses for distributed locking (e.g., localhost:6379). If not set, local locks are used.",
				Sources: flagSources("cache.redis.addrs", "CACHE_REDIS_ADDRS"),
			},
			&cli.StringFlag{
				Name:    flagNameRedisUsername,
				Usage:   "Redis username for authentication (for Redis ACL)",
				Sources: flagSources("cache.redis.username", "CACHE_REDIS_USERNAME"),
			},
			&cli.StringFlag{
				Name:    flagNameRedisPassword,
				Usage:   "Redis password for authentication",
				Sources: flagSources("cache.redis.password", "CACHE_REDIS_PASSWORD"),
			},
			&cli.IntFlag{
				Name:    flagNameRedisDB,
				Usage:   "Redis database number (0-15)",
				Sources: flagSources("cache.redis.db", "CACHE_REDIS_DB"),
				Value:   0,
			},
			&cli.BoolFlag{
				Name:    flagNameRedisTLS,
				Usage:   "Use TLS for Redis connection",
				Sources: flagSources("cache.redis.use-tls", "CACHE_REDIS_USE_TLS"),
			},
			&cli.IntFlag{
				Name:    flagNameRedisPoolSize,
				Usage:   flagUsageRedisPoolSize,
				Sources: flagSources("cache.redis.pool-size", "CACHE_REDIS_POOL_SIZE"),
				Value:   10,
			},

			&cli.StringFlag{
				Name:    flagNameLockBackend,
				Usage:   flagUsageLockBackend,
				Sources: flagSources("cache.lock.backend", "CACHE_LOCK_BACKEND"),
				Value:   "local",
			},
			// Lock Configuration
			&cli.StringFlag{
				Name:    flagNameLockRedisKeyPrefix,
				Usage:   flagUsageLockRedisKeyPrefix,
				Sources: flagSources("cache.lock.redis.key-prefix", "CACHE_LOCK_REDIS_KEY_PREFIX"),
				Value:   "ncps:lock:",
			},
			&cli.DurationFlag{
				Name:    flagNameLockDownloadTTL,
				Usage:   flagUsageLockDownloadTTL,
				Sources: flagSources("cache.lock.download-lock-ttl", "CACHE_LOCK_DOWNLOAD_TTL"),
				Value:   5 * time.Minute,
			},
			&cli.DurationFlag{
				Name:    flagNameLockLRUTTL,
				Usage:   flagUsageLockLRUTTL,
				Sources: flagSources("cache.lock.lru-lock-ttl", "CACHE_LOCK_LRU_TTL"),
				Value:   30 * time.Minute,
			},
			&cli.DurationFlag{
				Name:    "cache-download-poll-timeout",
				Usage:   "Timeout for polling storage when waiting for download completion by another server",
				Sources: flagSources("cache.download.poll-timeout", "CACHE_DOWNLOAD_POLL_TIMEOUT"),
				Value:   30 * time.Second,
			},
			&cli.DurationFlag{
				Name: "cache-cdc-chunk-wait-timeout",
				Usage: "Max time progressive CDC streaming waits for the next chunk before failing the " +
					"transfer. Keep it below your reverse-proxy gateway timeout so a stalled chunk on " +
					"high-latency storage surfaces as a retryable error instead of a gateway 504.",
				Sources: flagSources("cache.cdc.chunk-wait-timeout", "CACHE_CDC_CHUNK_WAIT_TIMEOUT"),
				Value:   30 * time.Second,
			},
			&cli.DurationFlag{
				Name: "cache-storage-stat-timeout",
				Usage: "Max time the NAR read path waits on a storage presence probe before treating " +
					"presence as undetermined. Keep it below your reverse-proxy read timeout: on a hard " +
					"NFS mount a single uncancellable stat has been measured blocking ~57s, long enough " +
					"for the proxy to abort the response mid-body and hand the client a truncated 200. " +
					"Set to 0 to disable the bound and restore unbounded waiting.",
				Sources: flagSources("cache.storage.stat-timeout", "CACHE_STORAGE_STAT_TIMEOUT"),
				Value:   5 * time.Second,
			},
			// In-flight NAR staging flags (change serve-whole-nar-in-flight).
			&cli.BoolFlag{
				Name: "cache-inflight-staging-enabled",
				Usage: "Serve a NAR cross-pod while it is still downloading by staging it to shared " +
					"storage as part-objects once another replica waits for it. Off by default; only " +
					"active with a distributed (Redis) lock. An HA-safe alternative to CDC.",
				Sources: flagSources("cache.inflight-staging.enabled", "CACHE_INFLIGHT_STAGING_ENABLED"),
				Value:   false,
			},
			&cli.DurationFlag{
				Name: "cache-inflight-staging-retention",
				Usage: "Grace period to retain in-flight staging part-objects after the NAR's final " +
					"representation is committed, so in-flight readers drain before reclamation.",
				Sources: flagSources("cache.inflight-staging.retention", "CACHE_INFLIGHT_STAGING_RETENTION"),
				Value:   5 * time.Minute,
			},
			&cli.IntFlag{
				Name: "cache-inflight-staging-part-size",
				Usage: "Size in bytes of each in-flight staging part-object (transport unit, distinct " +
					"from CDC chunk sizes).",
				Sources: flagSources("cache.inflight-staging.part-size", "CACHE_INFLIGHT_STAGING_PART_SIZE"),
				Value:   8 << 20,
			},
			&cli.IntFlag{
				Name:    flagNameLockMaxRetries,
				Usage:   flagUsageLockMaxRetries,
				Sources: flagSources("cache.lock.retry.max-attempts", "CACHE_LOCK_RETRY_MAX_ATTEMPTS"),
				Value:   3,
			},
			&cli.DurationFlag{
				Name:    flagNameLockInitialDelay,
				Usage:   flagUsageLockInitialDelay,
				Sources: flagSources("cache.lock.retry.initial-delay", "CACHE_LOCK_RETRY_INITIAL_DELAY"),
				Value:   100 * time.Millisecond,
			},
			&cli.DurationFlag{
				Name:    flagNameLockMaxDelay,
				Usage:   flagUsageLockMaxDelay,
				Sources: flagSources("cache.lock.retry.max-delay", "CACHE_LOCK_RETRY_MAX_DELAY"),
				Value:   2 * time.Second,
			},
			&cli.BoolFlag{
				Name:    flagNameLockJitter,
				Usage:   flagUsageLockJitter,
				Sources: flagSources("cache.lock.retry.jitter", "CACHE_LOCK_RETRY_JITTER"),
				Value:   true,
			},
			&cli.BoolFlag{
				Name:    flagNameLockAllowDegraded,
				Usage:   flagUsageLockAllowDegraded,
				Sources: flagSources("cache.lock.allow-degraded-mode", "CACHE_LOCK_ALLOW_DEGRADED_MODE"),
			},

			// DEPRECATED FLAGS BELOW

			&cli.StringFlag{
				Name:    "cache-data-path",
				Usage:   "DEPRECATED: Use --cache-storage-local instead.",
				Sources: flagSources("cache.data-path", "CACHE_DATA_PATH"),
			},
			&cli.StringSliceFlag{
				Name:    "upstream-cache",
				Usage:   "DEPRECATED: Use --cache-upstream-url instead.",
				Sources: flagSources("cache.upstream.caches", "UPSTREAM_CACHES"),
			},
			&cli.StringSliceFlag{
				Name:    "upstream-public-key",
				Usage:   "DEPRECATED: Use --cache-upstream-public-key instead.",
				Sources: cli.EnvVars("UPSTREAM_PUBLIC_KEYS"),
			},
			&cli.DurationFlag{
				Name:    "upstream-dialer-timeout",
				Usage:   "DEPRECATED: Use --cache-upstream-dialer-timeout instead.",
				Sources: cli.EnvVars("UPSTREAM_DIALER_TIMEOUT"),
				Value:   3 * time.Second,
			},
			&cli.DurationFlag{
				Name:    "upstream-response-header-timeout",
				Usage:   "DEPRECATED: Use --cache-upstream-response-header-timeout instead.",
				Sources: cli.EnvVars("UPSTREAM_RESPONSE_HEADER_TIMEOUT"),
				Value:   3 * time.Second,
			},
		},
	}
}

func serveAction(registerShutdown registerShutdownFn) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		logger := zerolog.Ctx(ctx).With().Str("cmd", "serve").Logger()

		ctx = logger.WithContext(ctx)

		ctx, cancel := context.WithCancel(ctx)

		g, ctx := errgroup.WithContext(ctx)

		defer func() {
			if err := g.Wait(); err != nil {
				logger.Error().Err(err).Msg("error returned from g.Wait()")
			}
		}()

		// NOTE: Reminder that defer statements run last to first so the first
		// thing that happens here is the context is canceled which triggers the
		// errgroup 'g' to start exiting.
		defer cancel()

		g.Go(func() error {
			return maxprocs.AutoMaxProcs(ctx, 30*time.Second, logger)
		})

		dbClient, err := createDatabaseClient(cmd)
		if err != nil {
			zerolog.Ctx(ctx).
				Error().
				Err(err).
				Msg("error creating database client")

			return err
		}

		registerShutdown("database client", func(_ context.Context) error { return dbClient.Close() })

		locker, rwLocker, err := getLockers(ctx, cmd)
		if err != nil {
			zerolog.Ctx(ctx).
				Error().
				Err(err).
				Msg("error creating the lockers")

			return err
		}

		extraResourceAttrs, err := detectExtraResourceAttrs(ctx, cmd, dbClient, rwLocker)
		if err != nil {
			logger.
				Error().
				Err(err).
				Msg("error detecting extra resource attributes")

			return err
		}

		otelResource, err := otel.NewResource(
			ctx,
			cmd.Root().Name,
			Version,
			semconv.SchemaURL,
			extraResourceAttrs...,
		)
		if err != nil {
			logger.
				Error().
				Err(err).
				Msg("error creating a new otel resource")

			return err
		}

		// The Prometheus exporter is a reader on the single meter provider that
		// SetupOTelSDK installs (and shuts down), so every instrument — including
		// those created at package init — reaches both exporters when both are
		// enabled.
		var metricReaders []sdkmetric.Reader

		if cmd.Root().Bool("prometheus-enabled") {
			gatherer, reader, err := prometheus.NewReader()
			if err != nil {
				return fmt.Errorf("error setting up Prometheus metrics: %w", err)
			}

			metricReaders = append(metricReaders, reader)

			server.SetPrometheusGatherer(gatherer)

			logger.
				Info().
				Msg("Prometheus metrics enabled at /metrics")
		}

		otelShutdown, err := otel.SetupOTelSDK(
			ctx,
			cmd.Root().Bool("otel-enabled"),
			cmd.Root().String("otel-grpc-url"),
			otelResource,
			metricReaders...,
		)
		if err != nil {
			return err
		}

		registerShutdown("open telemetry", otelShutdown)

		// Prime all counter instruments to zero now that the global meter
		// provider is installed, so documented counters (e.g.
		// ncps_nar_served_total) are exposed at /metrics from startup instead of
		// only appearing after the first event (GitHub issue #1337). When no
		// metrics exporter is configured this is a harmless no-op.
		if cmd.Root().Bool("otel-enabled") || cmd.Root().Bool("prometheus-enabled") {
			cache.PrimeMetrics(ctx)
			lock.PrimeMetrics(ctx)
			PrimeMetrics(ctx)
		}

		if pprofAddr := cmd.String("pprof-addr"); pprofAddr != "" {
			pprofMux := http.NewServeMux()
			pprofMux.HandleFunc("/debug/pprof/", netpprof.Index)
			pprofMux.HandleFunc("/debug/pprof/cmdline", netpprof.Cmdline)
			pprofMux.HandleFunc("/debug/pprof/profile", netpprof.Profile)
			pprofMux.HandleFunc("/debug/pprof/symbol", netpprof.Symbol)
			pprofMux.HandleFunc("/debug/pprof/trace", netpprof.Trace)

			pprofServer := &http.Server{
				Addr:              pprofAddr,
				Handler:           pprofMux,
				ReadHeaderTimeout: 10 * time.Second,
			}

			go func() {
				if err := pprofServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					logger.Error().Err(err).Msg("pprof server error")
				}
			}()

			registerShutdown("pprof", pprofServer.Shutdown)

			logger.Info().Str("pprof_addr", pprofAddr).Msg("pprof profiling enabled")
		}

		analyticsReporter := analytics.Ctx(ctx) // get the noop reporter
		if cmd.Bool("analytics-reporting-enabled") || cmd.Bool("analytics-reporting-samples") {
			analyticsResource, err := analytics.NewResource(
				ctx,
				cmd.Root().Name,
				Version,
				semconv.SchemaURL,
				extraResourceAttrs...,
			)
			if err != nil {
				logger.
					Error().
					Err(err).
					Msg("error creating a new analytics resource")

				return err
			}

			analyticsReporter, err = analytics.New(
				ctx,
				dbClient,
				analyticsResource,
				cmd.Bool("analytics-reporting-samples"),
			)
			if err != nil {
				zerolog.Ctx(ctx).
					Error().
					Err(err).
					Msg("error creating a new analytics reporter")

				return err
			}

			registerShutdown("analytics", analyticsReporter.Shutdown)
		}

		// add the reporter to the context
		ctx = analyticsReporter.WithContext(ctx)

		netrcData, err := parseNetrcFile(cmd.String("netrc-file"))
		if err != nil {
			logger.Warn().Err(err).Msg("failed to parse netrc file, proceeding without netrc authentication")
		}

		ucs, err := getUpstreamCaches(ctx, cmd, netrcData)
		if err != nil {
			return fmt.Errorf("error computing the upstream caches: %w", err)
		}

		cache, err := createCache(ctx, cmd, dbClient, locker, rwLocker, ucs)
		if err != nil {
			return err
		}

		// register the cache metrics
		if err := cache.RegisterUpstreamMetrics(analyticsReporter.GetMeter()); err != nil {
			zerolog.Ctx(ctx).
				Error().
				Err(err).
				Msg("error registering the cache metrics in the analytics reporter")

			return err
		}

		// report boot-up
		record := log.Record{}
		record.SetTimestamp(time.Now())
		record.SetSeverity(log.SeverityInfo)
		record.SetBody(attribute.StringValue("NCPS Started"))

		analyticsReporter.GetLogger().Emit(ctx, record)

		srv := server.New(cache)
		srv.SetDeletePermitted(cmd.Bool("cache-allow-delete-verb"))
		srv.SetGetToken(cmd.String("cache-get-token"))
		srv.SetPutPermitted(cmd.Bool("cache-allow-put-verb"))

		server := &http.Server{
			BaseContext:       func(net.Listener) context.Context { return ctx },
			Addr:              cmd.String("server-addr"),
			Handler:           srv,
			ReadHeaderTimeout: 10 * time.Second,
		}

		logger.Info().
			Str("server_addr", cmd.String("server-addr")).
			Msg("Server started")

		if err := server.ListenAndServe(); err != nil {
			return fmt.Errorf("error starting the HTTP listener: %w", err)
		}

		return nil
	}
}

// parseTrustedUploadKeys parses operator-supplied nix-format `name:base64`
// public keys into the signature.PublicKey form used to verify PUT uploads. It
// returns an error on the first malformed entry so a typo fails startup rather
// than silently producing a key set that rejects every upload.
func parseTrustedUploadKeys(raw []string) ([]signature.PublicKey, error) {
	keys := make([]signature.PublicKey, 0, len(raw))

	for _, r := range raw {
		// An empty CACHE_TRUSTED_UPLOAD_KEYS env var can yield a [""] slice;
		// skip blanks so a templated/empty deployment does not fail startup.
		if r == "" {
			continue
		}

		pk, err := signature.ParsePublicKey(r)
		if err != nil {
			return nil, fmt.Errorf("error parsing trusted upload key %q: %w", r, err)
		}

		keys = append(keys, pk)
	}

	return keys, nil
}

func getUpstreamCaches(ctx context.Context, cmd *cli.Command, netrcData *netrc.Netrc) ([]*upstream.Cache, error) {
	// Handle backward compatibility for upstream flags (deprecated)
	deprecatedUpstreamCache := cmd.StringSlice("upstream-cache")
	upstreamURL := cmd.StringSlice("cache-upstream-url")
	deprecatedPublicKey := cmd.StringSlice("upstream-public-key")
	upstreamPublicKey := cmd.StringSlice("cache-upstream-public-key")
	deprecatedDialerTimeout := cmd.Duration("upstream-dialer-timeout")
	dialerTimeout := cmd.Duration("cache-upstream-dialer-timeout")
	deprecatedResponseHeaderTimeout := cmd.Duration("upstream-response-header-timeout")
	responseHeaderTimeout := cmd.Duration("cache-upstream-response-header-timeout")

	// Show deprecation warning for upstream-cache
	if len(deprecatedUpstreamCache) > 0 {
		zerolog.Ctx(ctx).Warn().
			Msg("--upstream-cache is deprecated, please use --cache-upstream-url instead")

		if len(upstreamURL) > 0 {
			zerolog.Ctx(ctx).Warn().
				Msg("Both --upstream-cache and --cache-upstream-url are set; ignoring the deprecated --upstream-cache")
		} else {
			// Use deprecated value if new one is not set
			upstreamURL = deprecatedUpstreamCache
		}
	}

	// This block is a workaround the fact that --cache-upstream-url cannot be
	// marked as required in order to support the deprecated flag
	// --upstream-cache.
	// TODO: Remove this block and the custom error once the --cache-upstream-url
	// flag is marked as required above.
	{
		// Filter out empty upstream URLs before validation.
		var validUpstreamURLs []string

		for _, u := range upstreamURL {
			if u != "" {
				validUpstreamURLs = append(validUpstreamURLs, u)
			}
		}

		upstreamURL = validUpstreamURLs

		// Validate that at least one upstream cache is configured
		if len(upstreamURL) == 0 {
			return nil, ErrUpstreamCacheRequired
		}
	}

	// Show deprecation warning for upstream-public-key
	if len(deprecatedPublicKey) > 0 {
		zerolog.Ctx(ctx).Warn().
			Msg("--upstream-public-key is deprecated, please use --cache-upstream-public-key instead")

		if len(upstreamPublicKey) > 0 {
			zerolog.Ctx(ctx).Warn().
				Msg("Both --upstream-public-key and --cache-upstream-public-key are set; " +
					"ignoring the deprecated --upstream-public-key")
		} else {
			// Use deprecated value if new one is not set
			upstreamPublicKey = deprecatedPublicKey
		}
	}

	// Show deprecation warning for upstream-dialer-timeout
	// Only warn if the value differs from the default (3s)
	if deprecatedDialerTimeout != 3*time.Second {
		zerolog.Ctx(ctx).Warn().
			Msg("--upstream-dialer-timeout is deprecated, please use --cache-upstream-dialer-timeout instead")

		if dialerTimeout != 3*time.Second {
			zerolog.Ctx(ctx).Warn().
				Msg("Both --upstream-dialer-timeout and --cache-upstream-dialer-timeout are set; " +
					"ignoring the deprecated --upstream-dialer-timeout")
		} else {
			// Use deprecated value if new one is not set
			dialerTimeout = deprecatedDialerTimeout
		}
	}

	// Show deprecation warning for upstream-response-header-timeout
	// Only warn if the value differs from the default (3s)
	if deprecatedResponseHeaderTimeout != 3*time.Second {
		zerolog.Ctx(ctx).Warn().
			Msg("--upstream-response-header-timeout is deprecated, " +
				"please use --cache-upstream-response-header-timeout instead")

		if responseHeaderTimeout != 3*time.Second {
			zerolog.Ctx(ctx).Warn().
				Msg("Both --upstream-response-header-timeout and --cache-upstream-response-header-timeout are set; " +
					"ignoring the deprecated --upstream-response-header-timeout")
		} else {
			// Use deprecated value if new one is not set
			responseHeaderTimeout = deprecatedResponseHeaderTimeout
		}
	}

	ucs := make([]*upstream.Cache, 0, len(upstreamURL))

	for _, us := range upstreamURL {
		u, err := url.Parse(us)
		if err != nil {
			return nil, fmt.Errorf("error parsing --cache-upstream-url=%q: %w", us, err)
		}

		// Build options for this upstream cache
		opts := &upstream.Options{
			DialerTimeout:         dialerTimeout,
			ResponseHeaderTimeout: responseHeaderTimeout,
		}

		// Find public keys for this upstream
		rx := regexp.MustCompile(fmt.Sprintf(`^%s-[0-9]+:[A-Za-z0-9+/=]+$`, regexp.QuoteMeta(u.Host)))
		for _, pubKey := range upstreamPublicKey {
			if rx.MatchString(pubKey) {
				opts.PublicKeys = append(opts.PublicKeys, pubKey)
			}
		}

		// Get credentials for this hostname
		if netrcData != nil {
			if machine := netrcData.FindMachine(u.Hostname()); machine != nil {
				opts.NetrcCredentials = &upstream.NetrcCredentials{
					Username: machine.Login,
					Password: machine.Password,
				}
			}
		}

		uc, err := upstream.New(ctx, u, opts)
		if err != nil {
			return nil, fmt.Errorf("error creating a new upstream cache: %w", err)
		}

		ucs = append(ucs, uc)
	}

	return ucs, nil
}

func getStorageConfig(ctx context.Context, cmd *cli.Command) (string, *s3config.Config, error) {
	deprecatedDataPath := cmd.String("cache-data-path")
	localDataPath := cmd.String("cache-storage-local")
	s3Bucket := cmd.String("cache-storage-s3-bucket")

	// Show deprecation warning if old flag is used
	if deprecatedDataPath != "" {
		zerolog.Ctx(ctx).Warn().
			Msg("--cache-data-path is deprecated, please use --cache-storage-local instead")

		if localDataPath != "" {
			zerolog.Ctx(ctx).Warn().
				Msg("Both --cache-data-path and --cache-storage-local are set; ignoring the deprecated --cache-data-path")
		} else {
			// Use deprecated value if new one is not set
			localDataPath = deprecatedDataPath
		}
	}

	if localDataPath != "" && s3Bucket != "" {
		return "", nil, ErrStorageConflict
	}

	if localDataPath == "" && s3Bucket == "" {
		return "", nil, ErrStorageConfigRequired
	}

	if localDataPath != "" {
		return localDataPath, nil, nil
	}

	s3Cfg := &s3config.Config{
		Bucket:          s3Bucket,
		Region:          cmd.String("cache-storage-s3-region"),
		Endpoint:        cmd.String("cache-storage-s3-endpoint"),
		AccessKeyID:     cmd.String("cache-storage-s3-access-key-id"),
		SecretAccessKey: cmd.String("cache-storage-s3-secret-access-key"),
		ForcePathStyle:  cmd.Bool("cache-storage-s3-force-path-style"),
	}

	if err := s3config.ValidateConfig(*s3Cfg); err != nil {
		return "", nil, err
	}

	return "", s3Cfg, nil
}

//nolint:staticcheck // deprecated: migration support
func getStorageBackend(
	ctx context.Context,
	cmd *cli.Command,
) (storage.ConfigStore, storage.NarInfoStore, storage.NarStore, error) {
	localDataPath, s3Cfg, err := getStorageConfig(ctx, cmd)
	if err != nil {
		return nil, nil, nil, err
	}

	switch {
	case localDataPath != "":
		return createLocalStorage(ctx, localDataPath)

	case s3Cfg != nil:
		return createS3Storage(ctx, *s3Cfg)

	default:
		// This should never happen because getStorageConfig returns an error if neither is set
		return nil, nil, nil, ErrStorageConfigRequired
	}
}

//nolint:staticcheck // deprecated: migration support
func createLocalStorage(
	ctx context.Context,
	dataPath string,
) (storage.ConfigStore, storage.NarInfoStore, storage.NarStore, error) {
	localStore, err := localstorage.New(ctx, dataPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error creating a new local store at %q: %w", dataPath, err)
	}

	zerolog.Ctx(ctx).Info().Str("path", dataPath).Msg("using local storage")

	// Check if the narinfo directory exists
	exist, err := localStore.HasNarinfoDir()
	if err != nil {
		zerolog.Ctx(ctx).Error().Err(err).Msg("failed to check for local narinfo directory")
	} else if exist {
		zerolog.Ctx(ctx).
			Warn().
			Str("component", "storage").
			Str("action_required", "Migrate narinfo to database").
			Str("instructions", "Run `ncps migrate-narinfo --help`").
			Msg("Local 'narinfo' directory detected. File-based narinfo storage" +
				" is deprecated and will be removed in the next release.")
	}

	return localStore, localStore, localStore, nil
}

//nolint:staticcheck // deprecated: migration support
func createS3Storage(
	ctx context.Context,
	s3Cfg s3config.Config,
) (storage.ConfigStore, storage.NarInfoStore, storage.NarStore, error) {
	ctx = zerolog.Ctx(ctx).
		With().
		Str("bucket", s3Cfg.Bucket).
		Str("endpoint", s3Cfg.Endpoint).
		Bool("force_path_style", s3Cfg.ForcePathStyle).
		Logger().
		WithContext(ctx)

	zerolog.Ctx(ctx).Debug().Msg("creating S3 storage")

	s3Store, err := storageS3.New(ctx, s3Cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error creating a new S3 store: %w", err)
	}

	zerolog.Ctx(ctx).Info().Msg("using S3 storage")

	// Check if the narinfo directory exists
	exist, err := s3Store.HasNarinfoDir(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Error().Err(err).Msg("failed to check for S3 narinfo directory")
	} else if exist {
		zerolog.Ctx(ctx).
			Warn().
			Str("component", "storage").
			Str("action_required", "Migrate narinfo to database").
			Str("instructions", "Run `ncps migrate-narinfo --help`").
			Msg("S3 'narinfo' directory detected. S3-based narinfo storage" +
				" is deprecated and will be removed in the next release.")
	}

	return s3Store, s3Store, s3Store, nil
}

func createDatabaseClient(cmd *cli.Command) (*database.Client, error) {
	dbURL := cmd.String("cache-database-url")

	// Build pool configuration from flags
	var poolCfg *database.PoolConfig

	maxOpen := cmd.Int("cache-database-pool-max-open-conns")

	maxIdle := cmd.Int("cache-database-pool-max-idle-conns")
	if maxOpen > 0 || maxIdle > 0 {
		poolCfg = &database.PoolConfig{
			MaxOpenConns: maxOpen,
			MaxIdleConns: maxIdle,
		}
	}

	dbClient, err := database.Open(dbURL, poolCfg)
	if err != nil {
		// Avoid embedding dbURL — it may contain user:password credentials.
		return nil, fmt.Errorf("error opening the database: %w", err)
	}

	return dbClient, nil
}

func getChunkStorageBackend(ctx context.Context, cmd *cli.Command, locker lock.Locker) (chunk.Store, error) {
	localDataPath, s3Cfg, err := getStorageConfig(ctx, cmd)
	if err != nil {
		return nil, err
	}

	switch {
	case localDataPath != "":
		// Use {localDataPath}/store as base for chunks to match other stores
		return chunk.NewLocalStore(filepath.Join(localDataPath, "store"))
	case s3Cfg != nil:
		return chunk.NewS3Store(ctx, *s3Cfg, locker)
	default:
		// This should never happen because getStorageConfig returns an error if neither is set
		return nil, ErrStorageConfigRequired
	}
}

// initCDCDrainMode handles drain mode startup: CDC was previously enabled but is now disabled.
// It counts remaining chunked NARs and either auto-completes the drain (clearing the stored
// config when none remain) or initializes the chunk store read-only for in-progress drain.
func initCDCDrainMode(
	ctx context.Context,
	cmd *cli.Command,
	locker lock.Locker,
	c *cache.Cache,
	cfg *config.Config,
	dbClient *database.Client,
) error {
	chunkedCount, err := dbClient.Ent().NarFile.Query().
		Where(entnarfile.TotalChunksGT(0)).
		Count(ctx)
	if err != nil {
		return fmt.Errorf("error querying chunked NAR count for drain mode detection: %w", err)
	}

	if chunkedCount == 0 {
		if err := cfg.DeleteCDCConfig(ctx); err != nil {
			return fmt.Errorf("error clearing CDC config after drain completion: %w", err)
		}

		zerolog.Ctx(ctx).Info().Msg("CDC drain complete: all NARs migrated, stored config cleared")

		return nil
	}

	chunkStore, err := getChunkStorageBackend(ctx, cmd, locker)
	if err != nil {
		return fmt.Errorf("error creating chunk storage backend for CDC drain mode: %w", err)
	}

	c.SetChunkStore(chunkStore)

	zerolog.Ctx(ctx).Warn().
		Int("chunked_nar_count", chunkedCount).
		Msg("CDC disabled with chunked NARs remaining; drain mode active; run migrate-chunks-to-nar")

	return nil
}

func createCache(
	ctx context.Context,
	cmd *cli.Command,
	dbClient *database.Client,
	locker lock.Locker,
	rwLocker lock.RWLocker,
	ucs []*upstream.Cache,
) (*cache.Cache, error) {
	configStore, narInfoStore, narStore, err := getStorageBackend(ctx, cmd)
	if err != nil {
		return nil, err
	}

	hostName := cmd.String("cache-hostname")
	if hostName == "" {
		hostName = "localhost"
	}

	c, err := cache.New(
		ctx,
		hostName,
		dbClient,
		configStore,
		narInfoStore,
		narStore,
		cmd.String("cache-secret-key-path"),
		locker,
		rwLocker,
		cmd.Duration("cache-lock-download-ttl"),
		cmd.Duration("cache-download-poll-timeout"),
		cmd.Duration("cache-lock-lru-ttl"),
	)
	if err != nil {
		return nil, fmt.Errorf("error creating a new cache: %w", err)
	}

	if err := c.SetTempDir(cmd.String("cache-temp-path")); err != nil {
		return nil, fmt.Errorf("error setting cache temp dir: %w", err)
	}

	c.SetCacheSignNarinfo(cmd.Bool("cache-sign-narinfo"))

	cfg := config.New(dbClient, rwLocker)

	// Configure CDC
	cdcEnabled := cmd.Bool("cache-cdc-enabled")
	cdcMin := cmd.Uint32("cache-cdc-min")
	cdcAvg := cmd.Uint32("cache-cdc-avg")
	cdcMax := cmd.Uint32("cache-cdc-max")

	// If CDC size flags not provided, load from database
	// (handles commands like migrate-nar-to-chunks that don't expose CDC flags)
	if cdcMin == 0 && cdcAvg == 0 && cdcMax == 0 {
		var err error

		cdcEnabledWasSet := cmd.IsSet("cache-cdc-enabled")

		cdcEnabled, cdcMin, cdcAvg, cdcMax, err = loadCDCConfigFromDB(ctx, cfg, cdcEnabled, cdcEnabledWasSet)
		if err != nil {
			return nil, err
		}
	}

	// Capture stored CDC state before validation so drain mode can be detected afterward.
	storedEnabledStr, storedEnabledErr := cfg.GetCDCEnabled(ctx)
	storedWasEnabled := false

	if storedEnabledErr == nil {
		storedWasEnabled = storedEnabledStr == configValueTrue
	} else if !errors.Is(storedEnabledErr, config.ErrConfigNotFound) {
		return nil, fmt.Errorf("failed to read stored CDC enabled state: %w", storedEnabledErr)
	}

	if err := cfg.ValidateOrStoreCDCConfig(ctx, cdcEnabled, cdcMin, cdcAvg, cdcMax); err != nil {
		return nil, fmt.Errorf("CDC configuration validation failed: %w", err)
	}

	zerolog.Ctx(ctx).
		Info().
		Bool("cdc-enabled", cdcEnabled).
		Uint32("cdc-min", cdcMin).
		Uint32("cdc-avg", cdcAvg).
		Uint32("cdc-max", cdcMax).
		Msg("configuring Content-Defined-Chunking (CDC)")

	if err := c.SetCDCConfiguration(cdcEnabled, cdcMin, cdcAvg, cdcMax); err != nil {
		return nil, fmt.Errorf("error configuring CDC: %w", err)
	}

	c.SetChunkWaitTimeout(cmd.Duration("cache-cdc-chunk-wait-timeout"))

	c.SetStatTimeout(cmd.Duration("cache-storage-stat-timeout"))

	// Configure lazy chunking
	cdcLazyChunkingEnabled := cmd.Bool("cache-cdc-lazy-chunking-enabled")

	cdcBackgroundWorkers := cmd.Int("cache-cdc-background-workers")

	zerolog.Ctx(ctx).
		Info().
		Bool("lazy-cdc", cdcLazyChunkingEnabled).
		Int("lazy-cdc-workers", cdcBackgroundWorkers).
		Msg("configuring lazy Content-Defined-Chunking (CDC)")

	c.SetCDCLazyChunking(cdcLazyChunkingEnabled, cdcBackgroundWorkers)

	// Configure in-flight NAR staging (change serve-whole-nar-in-flight). Staging
	// is only meaningful with a distributed locker, since a single-instance
	// deployment can never have a cross-pod waiter; the cache guards on this too.
	stagingBackend, _ := determineEffectiveLockBackend(cmd)
	stagingDistributed := stagingBackend == lockBackendRedis
	inflightStagingEnabled := cmd.Bool("cache-inflight-staging-enabled")
	stagingRetention := cmd.Duration("cache-inflight-staging-retention")
	stagingPartSize := cmd.Int("cache-inflight-staging-part-size")

	// Fail fast on invalid staging parameters rather than booting with a
	// nonsensical configuration. Only enforced when the feature is enabled, so
	// disabled deployments are unaffected by the flag defaults.
	if inflightStagingEnabled {
		if stagingRetention <= 0 {
			return nil, ErrStagingRetentionNonPositive
		}

		if stagingPartSize <= 0 {
			return nil, ErrStagingPartSizeNonPositive
		}
	}

	zerolog.Ctx(ctx).
		Info().
		Bool("inflight-staging-enabled", inflightStagingEnabled).
		Bool("distributed-lock", stagingDistributed).
		Dur("inflight-staging-retention", stagingRetention).
		Int("inflight-staging-part-size", stagingPartSize).
		Msg("configuring in-flight NAR staging")

	c.SetInflightStaging(
		inflightStagingEnabled,
		stagingRetention,
		int64(stagingPartSize),
		stagingDistributed,
	)

	// Configure Chunk Store.
	//
	// Full CDC mode: chunk store initialized with write gate on.
	// Drain mode (storedWasEnabled && !cdcEnabled): CDC was previously active; chunked NARs may
	// still exist. Initialize the chunk store for reads only (cdcEnabled=false keeps the write
	// gate off). If no chunked NARs remain, clear the stored config and start fully disabled.
	if cdcEnabled {
		chunkStore, err := getChunkStorageBackend(ctx, cmd, locker)
		if err != nil {
			return nil, fmt.Errorf("error creating chunk storage backend: %w", err)
		}

		c.SetChunkStore(chunkStore)
	} else if storedWasEnabled {
		if err := initCDCDrainMode(ctx, cmd, locker, c, cfg, dbClient); err != nil {
			return nil, err
		}
	}

	c.AddUpstreamCaches(ctx, ucs...)

	uploadKeys, err := parseTrustedUploadKeys(cmd.StringSlice("cache-trusted-upload-key"))
	if err != nil {
		return nil, err
	}

	c.SetCacheTrustedUploadKeys(uploadKeys)
	c.SetCacheRequireTrustedSignature(cmd.Bool("cache-require-trusted-signature"))

	// Trigger the health-checker to speed-up the boot but do not wait for the check to complete.
	c.GetHealthChecker().Trigger()

	var loc *time.Location

	if cronTimezone := cmd.String("cache-lru-schedule-timezone"); cronTimezone != "" {
		var err error

		loc, err = time.LoadLocation(cronTimezone)
		if err != nil {
			return nil, fmt.Errorf("error parsing the timezone %q: %w", cronTimezone, err)
		}
	}

	zerolog.Ctx(ctx).
		Info().
		Str("time_zone", loc.String()).
		Msg("setting up the cache timezone location")

	c.SetupCron(ctx, loc)

	lruScheduleStr := cmd.String("cache-lru-schedule")

	if lruScheduleStr != "" {
		maxSizeStr := cmd.String("cache-max-size")
		if maxSizeStr == "" {
			return nil, ErrCacheMaxSizeRequired
		}

		maxSize, err := helper.ParseSize(maxSizeStr)
		if err != nil {
			return nil, fmt.Errorf("error parsing the size: %w", err)
		}

		zerolog.Ctx(ctx).
			Info().
			Uint64("max-size", maxSize).
			Msg("setting up the cache max-size")

		c.SetMaxSize(maxSize)

		schedule, err := cron.ParseStandard(lruScheduleStr)
		if err != nil {
			return nil, fmt.Errorf("error parsing the cron spec %q: %w", lruScheduleStr, err)
		}

		c.AddLRUCronJob(ctx, schedule)
	}

	// Add CDC delayed cleanup cron job when lazy chunking is enabled
	if cdcEnabled && cdcLazyChunkingEnabled {
		// Configure CDC delete delay for lazy chunking
		cdcDeleteDelay := cmd.Duration("cache-cdc-delete-delay")
		c.SetCDCDeleteDelay(cdcDeleteDelay)

		cdcCleanupScheduleStr := cmd.String("cache-cdc-lazy-cleanup-schedule")

		if cdcCleanupScheduleStr == "" {
			return nil, ErrCDCCleanupScheduleRequired
		}

		cdcCleanupSchedule, err := cron.ParseStandard(cdcCleanupScheduleStr)
		if err != nil {
			return nil, fmt.Errorf("error parsing CDC cleanup cron spec: %w", err)
		}

		zerolog.Ctx(ctx).
			Info().
			Str("cleanup-schedule", cdcCleanupScheduleStr).
			Dur("delay-delete", cdcDeleteDelay).
			Msg("setting up cleanup cron job")

		c.AddCDCDeletedCleanupCronJob(ctx, cdcCleanupSchedule)
	}

	if err := addCDCRecoveryCronJob(ctx, cmd, c, cdcEnabled, cdcLazyChunkingEnabled); err != nil {
		return nil, err
	}

	// Periodic in-flight staging GC: reclaims completed staging past its retention
	// grace and orphaned staging whose holder died. Only meaningful when staging is
	// active (enabled + distributed locker).
	if inflightStagingEnabled && stagingDistributed {
		zerolog.Ctx(ctx).
			Info().
			Msg("setting up in-flight staging GC cron job")

		c.AddInflightStagingGCCronJob(ctx, cron.Every(time.Minute))
	}

	c.StartCron(ctx)

	return c, nil
}

func addCDCRecoveryCronJob(
	ctx context.Context,
	cmd *cli.Command,
	c *cache.Cache,
	cdcEnabled bool,
	cdcLazyChunkingEnabled bool,
) error {
	if !cdcEnabled {
		return nil
	}

	// Recover lazy whole-file rows and stale in-progress CDC chunking rows without
	// blocking startup. Some non-server CLI commands reuse createCache but do not
	// define this serve-only schedule flag, so skip the cron unless configured.
	lazyRecoveryScheduleStr := cmd.String("cache-cdc-lazy-recovery-schedule")
	if lazyRecoveryScheduleStr == "" {
		if cdcLazyChunkingEnabled {
			return ErrCDCLazyRecoveryScheduleRequired
		}

		zerolog.Ctx(ctx).
			Debug().
			Msg("CDC recovery cron schedule is not configured; skipping recovery cron job")

		return nil
	}

	lazyRecoverySchedule, err := cron.ParseStandard(lazyRecoveryScheduleStr)
	if err != nil {
		return fmt.Errorf("error parsing CDC lazy recovery cron spec: %w", err)
	}

	lazyRecoveryBatchSize := cmd.Int("cache-cdc-lazy-recovery-batch-size")

	zerolog.Ctx(ctx).
		Info().
		Str("recovery-schedule", lazyRecoveryScheduleStr).
		Int("batch-size", lazyRecoveryBatchSize).
		Msg("setting up CDC recovery cron job")

	c.AddCDCLazyRecoveryCronJob(ctx, lazyRecoverySchedule, lazyRecoveryBatchSize)

	return nil
}

func loadCDCConfigFromDB(
	ctx context.Context,
	cfg *config.Config,
	currentEnabled bool,
	wasExplicitlySet bool,
) (enabled bool, minSize, avgSize, maxSize uint32, err error) {
	enabled = currentEnabled

	cdcEnabledStr, err := cfg.GetCDCEnabled(ctx)
	if err != nil {
		if errors.Is(err, config.ErrConfigNotFound) {
			return enabled, 0, 0, 0, nil
		}

		return false, 0, 0, 0, err
	}

	if cdcEnabledStr != configValueTrue {
		return enabled, 0, 0, 0, nil
	}

	// CDC is configured in the database.
	// If the flag wasn't explicitly set on the command line, adopt the database value.
	// If the user explicitly passed --cache-cdc-enabled=false, keep it as-is so
	// ValidateOrStoreCDCConfig will clear the stored config and allow the transition.
	if !wasExplicitlySet {
		enabled = true
	}

	parseCDCValue := func(name, s string) uint32 {
		v, parseErr := strconv.ParseUint(s, 10, 32)
		if parseErr != nil {
			zerolog.Ctx(ctx).Warn().Err(parseErr).Str("name", name).Str("value", s).
				Msg("failed to parse CDC value from database")

			return 0
		}

		return uint32(v)
	}

	cdcMinStr, err := cfg.GetCDCMin(ctx)
	if err != nil && !errors.Is(err, config.ErrConfigNotFound) {
		return false, 0, 0, 0, fmt.Errorf("error loading CDC min value from database: %w", err)
	}

	cdcAvgStr, err := cfg.GetCDCAvg(ctx)
	if err != nil && !errors.Is(err, config.ErrConfigNotFound) {
		return false, 0, 0, 0, fmt.Errorf("error loading CDC avg value from database: %w", err)
	}

	cdcMaxStr, err := cfg.GetCDCMax(ctx)
	if err != nil && !errors.Is(err, config.ErrConfigNotFound) {
		return false, 0, 0, 0, fmt.Errorf("error loading CDC max value from database: %w", err)
	}

	return enabled, parseCDCValue("min", cdcMinStr), parseCDCValue("avg", cdcAvgStr), parseCDCValue("max", cdcMaxStr), nil
}

func detectExtraResourceAttrs(
	ctx context.Context,
	cmd *cli.Command,
	dbClient *database.Client,
	rwLocker lock.RWLocker,
) ([]attribute.KeyValue, error) {
	var attrs []attribute.KeyValue

	// 1. Identify Database Type
	dbURL := cmd.String("cache-database-url")

	dbType, err := database.DetectFromDatabaseURL(dbURL)
	if err != nil {
		return nil, fmt.Errorf("error detecting the database type: %w", err)
	}

	attrs = append(attrs, attribute.String("ncps.db_type", dbType.String()))

	// 2. Identify Lock Type
	// Use shared helper to determine effective backend (including backward compatibility)
	backend, _ := determineEffectiveLockBackend(cmd)

	attrs = append(attrs, attribute.String("ncps.lock_type", backend))

	// 3. Set the cluster UUID
	clusterUUID, err := getOrSetClusterUUID(ctx, dbClient, rwLocker)
	if err != nil {
		return nil, err
	}

	attrs = append(attrs, attribute.String("ncps.cluster_uuid", clusterUUID))

	// 4. Add storage type
	localDataPath, s3Cfg, err := getStorageConfig(ctx, cmd)
	if err != nil {
		return nil, err
	}

	if localDataPath != "" {
		attrs = append(attrs, attribute.String("ncps.storage_type", storageTypeLocal))
	} else if s3Cfg != nil {
		attrs = append(attrs, attribute.String("ncps.storage_type", storageTypeS3))
	}

	// 5. Add storage mode
	if cmd.Bool("cache-cdc-enabled") {
		attrs = append(attrs, attribute.String("ncps.storage_mode", storageModeCDC))
	} else {
		attrs = append(attrs, attribute.String("ncps.storage_mode", storageModeWhole))
	}

	return attrs, nil
}

func getOrSetClusterUUID(ctx context.Context, dbClient *database.Client, rwLocker lock.RWLocker) (string, error) {
	c := config.New(dbClient, rwLocker)

	cu, err := c.GetClusterUUID(ctx)
	if err != nil {
		if errors.Is(err, config.ErrConfigNotFound) {
			return setClusterUUID(ctx, c)
		}

		return "", err
	}

	return cu, nil
}

func setClusterUUID(ctx context.Context, c *config.Config) (string, error) {
	cu := uuid.New().String()
	if err := c.SetClusterUUID(ctx, cu); err != nil {
		return "",
			fmt.Errorf("error setting the new cluster UUID: %w", err)
	}

	return cu, nil
}

// determineEffectiveLockBackend determines the effective lock backend to use
// based on the configured flags and backward compatibility logic.
// Returns the backend name and the list of valid Redis addresses.
func determineEffectiveLockBackend(cmd *cli.Command) (backend string, validRedisAddrs []string) {
	backend = cmd.String("cache-lock-backend")

	// Check for legacy Redis configuration (backward compatibility)
	redisAddrs := cmd.StringSlice("cache-redis-addrs")

	// Filter out empty addresses
	for _, addr := range redisAddrs {
		if addr != "" {
			validRedisAddrs = append(validRedisAddrs, addr)
		}
	}

	// If Redis addresses are set but backend is not explicitly specified, use Redis
	// This maintains backward compatibility with existing deployments
	if len(validRedisAddrs) > 0 && backend == lockBackendLocal {
		backend = lockBackendRedis
	}

	return backend, validRedisAddrs
}

func getLockers(
	ctx context.Context,
	cmd *cli.Command,
) (
	locker lock.Locker,
	rwLocker lock.RWLocker,
	err error,
) {
	allowDegradedMode := cmd.Bool("cache-lock-allow-degraded-mode")

	// Build retry configuration (common to all distributed backends)
	retryCfg := lock.RetryConfig{
		MaxAttempts:  cmd.Int("cache-lock-retry-max-attempts"),
		InitialDelay: cmd.Duration("cache-lock-retry-initial-delay"),
		MaxDelay:     cmd.Duration("cache-lock-retry-max-delay"),
		Jitter:       cmd.Bool("cache-lock-retry-jitter"),
	}

	// Determine effective lock backend (including backward compatibility)
	backend, validRedisAddrs := determineEffectiveLockBackend(cmd)

	// Log deprecation warning if backward compatibility was triggered
	if len(validRedisAddrs) > 0 && cmd.String("cache-lock-backend") == lockBackendLocal {
		zerolog.Ctx(ctx).Warn().
			Msg("--cache-redis-addrs is set but --cache-lock-backend is 'local'. " +
				"Please explicitly set --cache-lock-backend=redis. " +
				"Defaulting to Redis for backward compatibility.")
	}

	switch backend {
	case lockBackendRedis:
		// Validate that Redis addresses are set
		if len(validRedisAddrs) == 0 {
			return nil, nil, ErrRedisAddrsRequired
		}

		// Redis configured - use distributed locks
		redisCfg := redis.Config{
			Addrs:     validRedisAddrs,
			Username:  cmd.String("cache-redis-username"),
			Password:  cmd.String("cache-redis-password"),
			DB:        cmd.Int("cache-redis-db"),
			UseTLS:    cmd.Bool("cache-redis-use-tls"),
			PoolSize:  cmd.Int("cache-redis-pool-size"),
			KeyPrefix: cmd.String("cache-lock-redis-key-prefix"),
		}

		locker, err = redis.NewLocker(ctx, redisCfg, retryCfg, allowDegradedMode)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating Redis locker: %w", err)
		}

		rwLocker, err = redis.NewRWLocker(ctx, redisCfg, retryCfg, allowDegradedMode)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating Redis RW locker: %w", err)
		}

		zerolog.Ctx(ctx).Info().
			Strs("addrs", redisCfg.Addrs).
			Msg("distributed locking enabled with Redis")

	case lockBackendLocal:
		// No distributed backend - use local locks (single-instance mode)
		locker = local.NewLocker()
		rwLocker = local.NewRWLocker()

		zerolog.Ctx(ctx).
			Info().
			Msg("using local locks (single-instance mode)")

	default:
		return nil, nil, fmt.Errorf("%w: %s (must be 'local' or 'redis')",
			ErrUnknownLockBackend, backend)
	}

	return locker, rwLocker, nil
}
