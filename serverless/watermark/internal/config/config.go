package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPort                = "8080"
	DefaultMetricsPort         = "9090"
	DefaultCapabilityAudience  = "numan-watermark"
	DefaultCapabilityAlg       = "ed25519"
	DefaultMaxCapabilityTTLSec = int64(3600)
	DefaultClockSkewSec        = int64(60)
	DefaultLeaseBlockSize      = int64(1000)
	DefaultLeaseRefillRatio    = 0.20
	DefaultCanonicalCacheTTL   = 5 * time.Minute
	DefaultCanonicalCacheMax   = 50000
	DefaultMaxSourceImageBytes = int64(25 << 20) // 25 MiB
	DefaultAVIFQuality         = 65
	DefaultAVIFSpeed           = 5
	DefaultWorkerTimeout       = 5 * time.Second
	DefaultAsyncQueueSize      = 2048
)

// Config holds strictly isolated runtime configuration for the standalone watermark service.
// It deliberately excludes all database DSNs, Redis, MongoDB, JWT, and client HMAC credentials.
type Config struct {
	Port        string
	MetricsPort string
	LogLevel    string

	// Multi-datacenter locality identity (must match local worker-ingest).
	DatacenterID string

	// Capability verification material (Ed25519 public keys by default; optional HMAC fallback).
	CapabilityAlg         string
	CapabilityAudience    string
	CapabilityPublicKeys  map[string]string // kid -> base64/hex Ed25519 public key
	CapabilityHMACKeys    map[string]string // kid -> secret (only if CapabilityAlg == "hmac-sha256")
	MaxCapabilityTTLSec   int64
	MaxClockSkewSec       int64
	RequireStrictETag     bool

	// Local datacenter worker-ingest client configuration.
	WorkerIngestURL     string
	WorkerIngestKeyID   string
	WorkerIngestSecret  string
	WorkerIngestTimeout time.Duration
	LeaseBlockSize      int64
	LeaseRefillRatio    float64
	CanonicalCacheTTL   time.Duration
	CanonicalCacheMax   int
	AsyncQueueSize      int

	// Isolated read-only MinIO/S3 source image storage.
	MinioEndpoint       string
	MinioBucketName     string
	MinioAccessKey      string
	MinioSecretKey      string
	MinioUseSSL         bool
	MaxSourceImageBytes int64

	// AVIF encoding tuning.
	AVIFQuality int
	AVIFSpeed   int
}

// LoadFromEnv loads and validates all runtime configuration from environment variables.
func LoadFromEnv() (*Config, error) {
	return LoadFromLookup(os.Getenv)
}

// LoadFromLookup loads and validates configuration using a custom lookup function (for testing).
func LoadFromLookup(getenv func(string) string) (*Config, error) {
	cfg := &Config{
		Port:                 getStringDefault(getenv, "PORT", DefaultPort),
		MetricsPort:          getStringDefault(getenv, "METRICS_PORT", DefaultMetricsPort),
		LogLevel:             getStringDefault(getenv, "LOG_LEVEL", "info"),
		DatacenterID:         strings.ToLower(strings.TrimSpace(getenv("DATACENTER_ID"))),
		CapabilityAlg:        strings.ToLower(getStringDefault(getenv, "WATERMARK_CAPABILITY_ALG", DefaultCapabilityAlg)),
		CapabilityAudience:   getStringDefault(getenv, "WATERMARK_CAPABILITY_AUDIENCE", DefaultCapabilityAudience),
		CapabilityPublicKeys: parseKeyRing(getenv("WATERMARK_CAPABILITY_PUBLIC_KEYS")),
		CapabilityHMACKeys:   parseKeyRing(getenv("WATERMARK_CAPABILITY_HMAC_KEYS")),
		MaxCapabilityTTLSec:  getInt64Default(getenv, "WATERMARK_CAPABILITY_MAX_TTL_SECONDS", DefaultMaxCapabilityTTLSec),
		MaxClockSkewSec:      getInt64Default(getenv, "WATERMARK_CAPABILITY_CLOCK_SKEW_SECONDS", DefaultClockSkewSec),
		RequireStrictETag:    strings.EqualFold(strings.TrimSpace(getenv("WATERMARK_REQUIRE_STRICT_ETAG")), "true"),
		WorkerIngestURL:      strings.TrimRight(strings.TrimSpace(getenv("WORKER_INGEST_URL")), "/"),
		WorkerIngestKeyID:    strings.TrimSpace(getenv("WATERMARK_WORKER_INGEST_KEY_ID")),
		WorkerIngestSecret:   strings.TrimSpace(getenv("WATERMARK_WORKER_INGEST_SECRET")),
		WorkerIngestTimeout:  time.Duration(getInt64Default(getenv, "WORKER_INGEST_TIMEOUT_MS", int64(DefaultWorkerTimeout/time.Millisecond))) * time.Millisecond,
		LeaseBlockSize:       getInt64Default(getenv, "WATERMARK_LEASE_BLOCK_SIZE", DefaultLeaseBlockSize),
		LeaseRefillRatio:     DefaultLeaseRefillRatio,
		CanonicalCacheTTL:    time.Duration(getInt64Default(getenv, "WATERMARK_CANONICAL_CACHE_TTL_SECONDS", int64(DefaultCanonicalCacheTTL/time.Second))) * time.Second,
		CanonicalCacheMax:    int(getInt64Default(getenv, "WATERMARK_CANONICAL_CACHE_MAX_ENTRIES", DefaultCanonicalCacheMax)),
		AsyncQueueSize:       int(getInt64Default(getenv, "WATERMARK_ASYNC_EVENT_QUEUE_SIZE", DefaultAsyncQueueSize)),
		MinioEndpoint:        strings.TrimSpace(getenv("MINIO_ENDPOINT")),
		MinioBucketName:      strings.TrimSpace(getenv("MINIO_BUCKET_NAME")),
		MinioAccessKey:       firstNonEmpty(getenv("WATERMARK_S3_ACCESS_KEY"), getenv("MINIO_ACCESS_KEY"), getenv("S3_ACCESS_KEY")),
		MinioSecretKey:       firstNonEmpty(getenv("WATERMARK_S3_SECRET_KEY"), getenv("MINIO_SECRET_KEY"), getenv("S3_SECRET_KEY")),
		MinioUseSSL:          strings.EqualFold(strings.TrimSpace(getenv("USE_SSL")), "true") || strings.EqualFold(strings.TrimSpace(getenv("S3_USE_SSL")), "true"),
		MaxSourceImageBytes:  getInt64Default(getenv, "WATERMARK_MAX_SOURCE_IMAGE_BYTES", DefaultMaxSourceImageBytes),
		AVIFQuality:          int(getInt64Default(getenv, "WATERMARK_AVIF_QUALITY", DefaultAVIFQuality)),
		AVIFSpeed:            int(getInt64Default(getenv, "WATERMARK_AVIF_SPEED", DefaultAVIFSpeed)),
	}

	// Support key-ring form for worker-ingest secret when WATERMARK_WORKER_INGEST_KEYS is injected
	// alongside WATERMARK_WORKER_INGEST_KEY_ID (zero-downtime rotation).
	if cfg.WorkerIngestSecret == "" {
		ring := parseKeyRing(getenv("WATERMARK_WORKER_INGEST_KEYS"))
		if cfg.WorkerIngestKeyID != "" {
			if sec, ok := ring[cfg.WorkerIngestKeyID]; ok {
				cfg.WorkerIngestSecret = sec
			}
		} else if len(ring) == 1 {
			for k, v := range ring {
				cfg.WorkerIngestKeyID = k
				cfg.WorkerIngestSecret = v
			}
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate enforces fail-closed invariants on all configuration fields.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if err := validatePort("PORT", c.Port); err != nil {
		return err
	}
	if err := validatePort("METRICS_PORT", c.MetricsPort); err != nil {
		return err
	}
	if c.Port == c.MetricsPort {
		return errors.New("PORT and METRICS_PORT must be distinct")
	}
	if c.DatacenterID == "" {
		return errors.New("DATACENTER_ID is required for multi-datacenter locality")
	}
	if len(c.DatacenterID) > 64 {
		return errors.New("DATACENTER_ID must be <= 64 characters")
	}

	switch c.CapabilityAlg {
	case "ed25519":
		if len(c.CapabilityPublicKeys) == 0 {
			return errors.New("WATERMARK_CAPABILITY_PUBLIC_KEYS is required when WATERMARK_CAPABILITY_ALG=ed25519")
		}
	case "hmac-sha256":
		if len(c.CapabilityHMACKeys) == 0 {
			return errors.New("WATERMARK_CAPABILITY_HMAC_KEYS is required when WATERMARK_CAPABILITY_ALG=hmac-sha256")
		}
	default:
		return fmt.Errorf("unsupported WATERMARK_CAPABILITY_ALG %q (must be ed25519 or hmac-sha256)", c.CapabilityAlg)
	}

	if c.CapabilityAudience == "" {
		return errors.New("WATERMARK_CAPABILITY_AUDIENCE must not be empty")
	}
	if c.MaxCapabilityTTLSec <= 0 || c.MaxCapabilityTTLSec > 86400 {
		return errors.New("WATERMARK_CAPABILITY_MAX_TTL_SECONDS must be between 1 and 86400")
	}
	if c.MaxClockSkewSec < 0 || c.MaxClockSkewSec > 300 {
		return errors.New("WATERMARK_CAPABILITY_CLOCK_SKEW_SECONDS must be between 0 and 300")
	}

	if c.WorkerIngestURL == "" {
		return errors.New("WORKER_INGEST_URL is required (e.g. http://worker-ingest:8081)")
	}
	parsedURL, err := url.Parse(c.WorkerIngestURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return fmt.Errorf("WORKER_INGEST_URL %q must be a valid http(s) URL", c.WorkerIngestURL)
	}
	if c.WorkerIngestKeyID == "" {
		return errors.New("WATERMARK_WORKER_INGEST_KEY_ID is required")
	}
	if len(c.WorkerIngestSecret) < 16 {
		return errors.New("WATERMARK_WORKER_INGEST_SECRET (or active entry in WATERMARK_WORKER_INGEST_KEYS) must be at least 16 characters")
	}
	if c.WorkerIngestTimeout <= 0 || c.WorkerIngestTimeout > 60*time.Second {
		return errors.New("WORKER_INGEST_TIMEOUT_MS must be between 1ms and 60000ms")
	}
	if c.LeaseBlockSize <= 0 || c.LeaseBlockSize > 1_000_000 {
		return errors.New("WATERMARK_LEASE_BLOCK_SIZE must be between 1 and 1000000")
	}

	if c.MinioEndpoint == "" {
		return errors.New("MINIO_ENDPOINT is required")
	}
	if c.MinioBucketName == "" {
		return errors.New("MINIO_BUCKET_NAME is required")
	}
	if c.MinioAccessKey == "" || c.MinioSecretKey == "" {
		return errors.New("read-only MinIO credentials (WATERMARK_S3_ACCESS_KEY/WATERMARK_S3_SECRET_KEY) are required")
	}
	if c.MaxSourceImageBytes <= 0 || c.MaxSourceImageBytes > 100<<20 {
		return errors.New("WATERMARK_MAX_SOURCE_IMAGE_BYTES must be between 1 and 100MiB")
	}
	if c.AVIFQuality < 1 || c.AVIFQuality > 100 {
		return errors.New("WATERMARK_AVIF_QUALITY must be between 1 and 100")
	}
	if c.AVIFSpeed < 0 || c.AVIFSpeed > 10 {
		return errors.New("WATERMARK_AVIF_SPEED must be between 0 and 10")
	}
	return nil
}

func validatePort(name, raw string) error {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%s %q must be a valid TCP port (1..65535)", name, raw)
	}
	return nil
}

func getStringDefault(getenv func(string) string, key, def string) string {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	return v
}

func getInt64Default(getenv func(string) string, key string, def int64) int64 {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// parseKeyRing parses comma-separated "kid:value" pairs (whitespace-trimmed).
func parseKeyRing(raw string) map[string]string {
	out := make(map[string]string)
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		idx := strings.IndexByte(item, ':')
		if idx <= 0 || idx >= len(item)-1 {
			continue
		}
		kid := strings.TrimSpace(item[:idx])
		val := strings.TrimSpace(item[idx+1:])
		if kid != "" && val != "" {
			out[kid] = val
		}
	}
	return out
}
