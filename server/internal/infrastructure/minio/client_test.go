package minio

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func clearMinioEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"MINIO_ENDPOINT",
		"S3_ACCESS_KEY", "S3_SECRET_KEY",
		"MINIO_ACCESS_KEY", "MINIO_SECRET_KEY",
		"MINIO_ROOT_USER", "MINIO_ROOT_PASSWORD",
		"MINIO_BUCKET_NAME",
		"S3_USE_SSL", "MINIO_USE_SSL", "USE_SSL",
	} {
		t.Setenv(key, "")
	}
}

func TestResolveMinioConfig_PrefersS3LeastPrivilegeKeys(t *testing.T) {
	clearMinioEnv(t)
	t.Setenv("MINIO_ENDPOINT", "minio-hot:9000")
	t.Setenv("S3_ACCESS_KEY", "app-access")
	t.Setenv("S3_SECRET_KEY", "app-secret")
	t.Setenv("MINIO_ACCESS_KEY", "wm-access")
	t.Setenv("MINIO_SECRET_KEY", "wm-secret")
	t.Setenv("MINIO_ROOT_USER", "root-user")
	t.Setenv("MINIO_ROOT_PASSWORD", "root-pass")
	t.Setenv("MINIO_BUCKET_NAME", "custom-bucket")
	t.Setenv("S3_USE_SSL", "true")

	cfg := ResolveMinioConfig()
	assert.Equal(t, "minio-hot:9000", cfg.Endpoint)
	assert.Equal(t, "app-access", cfg.AccessKeyID)
	assert.Equal(t, "app-secret", cfg.SecretAccessKey)
	assert.Equal(t, "custom-bucket", cfg.BucketName)
	assert.True(t, cfg.UseSSL)
}

func TestResolveMinioConfig_FallbacksToMinioAccessThenRoot(t *testing.T) {
	clearMinioEnv(t)
	t.Setenv("MINIO_ACCESS_KEY", "wm-access")
	t.Setenv("MINIO_SECRET_KEY", "wm-secret")
	t.Setenv("MINIO_ROOT_USER", "root-user")
	t.Setenv("MINIO_ROOT_PASSWORD", "root-pass")

	cfg := ResolveMinioConfig()
	assert.Equal(t, "wm-access", cfg.AccessKeyID)
	assert.Equal(t, "wm-secret", cfg.SecretAccessKey)
	assert.Equal(t, "numan-bucket", cfg.BucketName)
	assert.False(t, cfg.UseSSL)

	clearMinioEnv(t)
	t.Setenv("MINIO_ROOT_USER", "root-user")
	t.Setenv("MINIO_ROOT_PASSWORD", "root-pass")

	cfgRoot := ResolveMinioConfig()
	assert.Equal(t, "root-user", cfgRoot.AccessKeyID)
	assert.Equal(t, "root-pass", cfgRoot.SecretAccessKey)
}

func TestResolveMinioColdAndLegalVaultConfigs(t *testing.T) {
	for _, k := range []string{
		"MINIO_COLD_ENDPOINT", "MINIO_COLD_ACCESS_KEY", "MINIO_COLD_SECRET_KEY", "MINIO_COLD_BUCKET_NAME", "MINIO_COLD_USE_SSL",
		"MINIO_LEGAL_VAULT_ENDPOINT", "MINIO_LEGAL_VAULT_ACCESS_KEY", "MINIO_LEGAL_VAULT_SECRET_KEY", "MINIO_LEGAL_VAULT_BUCKET_NAME", "MINIO_LEGAL_VAULT_USE_SSL",
		"LEGAL_VAULT_WRITER_ACCESS_KEY", "LEGAL_VAULT_WRITER_SECRET_KEY",
		"LEGAL_VAULT_PURGER_ACCESS_KEY", "LEGAL_VAULT_PURGER_SECRET_KEY",
		"APP_ENV", "ENV", "GIN_MODE", "MINIO_LEGAL_VAULT_DEV_FALLBACK_HOT",
	} {
		t.Setenv(k, "")
	}

	t.Setenv("MINIO_COLD_ENDPOINT", "minio-cold:9000")
	t.Setenv("MINIO_COLD_ACCESS_KEY", "cold-key")
	t.Setenv("MINIO_COLD_SECRET_KEY", "cold-sec")
	t.Setenv("MINIO_COLD_USE_SSL", "true")

	cold := ResolveMinioColdConfig()
	assert.Equal(t, "minio-cold:9000", cold.Endpoint)
	assert.Equal(t, "cold-key", cold.AccessKeyID)
	assert.Equal(t, "cold-sec", cold.SecretAccessKey)
	assert.Equal(t, "numan-cold", cold.BucketName)
	assert.True(t, cold.UseSSL)

	t.Setenv("MINIO_LEGAL_VAULT_ENDPOINT", "minio-legal-vault:9000")
	t.Setenv("LEGAL_VAULT_WRITER_ACCESS_KEY", "vault-writer")
	t.Setenv("LEGAL_VAULT_WRITER_SECRET_KEY", "vault-secret")

	vault := ResolveMinioLegalVaultConfig()
	assert.Equal(t, "minio-legal-vault:9000", vault.Endpoint)
	assert.Equal(t, "vault-writer", vault.AccessKeyID)
	assert.Equal(t, "vault-secret", vault.SecretAccessKey)
	assert.Equal(t, "numan-legal-vault", vault.BucketName)
	assert.False(t, vault.UseSSL)

	// Graceful degradation when endpoints are empty in dev mode
	t.Setenv("MINIO_COLD_ENDPOINT", "")
	t.Setenv("MINIO_LEGAL_VAULT_ENDPOINT", "")
	assert.NoError(t, InitMinioCold())
	assert.Nil(t, MinioColdClient)
	assert.NoError(t, InitMinioLegalVault())
	assert.Nil(t, MinioLegalVaultClient)

	// Production mode with REQUIRED=true must return an error rather than calling Fatal
	t.Setenv("GIN_MODE", "release")
	t.Setenv("MINIO_COLD_REQUIRED", "true")
	t.Setenv("MINIO_LEGAL_VAULT_REQUIRED", "true")
	assert.Error(t, InitMinioCold())
	assert.Error(t, InitMinioLegalVault())
}
