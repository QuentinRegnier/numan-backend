package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validEnvMap() map[string]string {
	return map[string]string{
		"PORT":                             "8080",
		"METRICS_PORT":                     "9090",
		"DATACENTER_ID":                    "fr-par",
		"WORKER_INGEST_URL":                "http://worker-ingest-fr-par:8081",
		"WATERMARK_CAPABILITY_ALG":         "ed25519",
		"WATERMARK_CAPABILITY_PUBLIC_KEYS": "wm-v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"WATERMARK_WORKER_INGEST_KEY_ID":   "ingest-v1",
		"WATERMARK_WORKER_INGEST_KEYS":     "ingest-v1:super-secret-ingest-key-0123456789",
		"MINIO_ENDPOINT":                   "minio-hot:9000",
		"MINIO_BUCKET_NAME":                "numan-bucket",
		"WATERMARK_S3_ACCESS_KEY":          "wm-ro-user",
		"WATERMARK_S3_SECRET_KEY":          "wm-ro-pass",
	}
}

func TestLoadFromLookup_ValidAndKeyRing(t *testing.T) {
	env := validEnvMap()
	cfg, err := LoadFromLookup(func(k string) string { return env[k] })
	require.NoError(t, err)
	assert.Equal(t, "fr-par", cfg.DatacenterID)
	assert.Equal(t, "http://worker-ingest-fr-par:8081", cfg.WorkerIngestURL)
	assert.Equal(t, "ingest-v1", cfg.WorkerIngestKeyID)
	assert.Equal(t, "super-secret-ingest-key-0123456789", cfg.WorkerIngestSecret)
	assert.Equal(t, "wm-ro-user", cfg.MinioAccessKey)
}

func TestLoadFromLookup_ValidationFailures(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(m map[string]string)
	}{
		{"missing datacenter", func(m map[string]string) { delete(m, "DATACENTER_ID") }},
		{"missing worker url", func(m map[string]string) { delete(m, "WORKER_INGEST_URL") }},
		{"invalid worker url", func(m map[string]string) { m["WORKER_INGEST_URL"] = "ftp://bad" }},
		{"missing public keys", func(m map[string]string) { delete(m, "WATERMARK_CAPABILITY_PUBLIC_KEYS") }},
		{"port collision", func(m map[string]string) { m["METRICS_PORT"] = "8080" }},
		{"short ingest secret", func(m map[string]string) { m["WATERMARK_WORKER_INGEST_KEYS"] = "ingest-v1:short" }},
		{"missing s3 creds", func(m map[string]string) { delete(m, "WATERMARK_S3_ACCESS_KEY") }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnvMap()
			tc.mutate(env)
			_, err := LoadFromLookup(func(k string) string { return env[k] })
			assert.Error(t, err)
		})
	}
}
