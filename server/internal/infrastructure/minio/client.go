package minio

import (
	"context"
	"os"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	// MinioClient est le pool Hot principal (médias actifs utilisateurs & assets publics).
	MinioClient *minio.Client
	// MinioColdClient est le pool Cold (stockage froid / archives opérationnelles).
	MinioColdClient *minio.Client
	// MinioLegalVaultClient est le pool coffre-fort isolé réservé exclusivement aux médias binaires
	// placés sous legal_hold judiciaire ou retrait gravement illicite (LCEN / DSA).
	MinioLegalVaultClient *minio.Client
	// MinioBillingVaultClient is the dedicated isolated 4th MinIO pool reserved exclusively for
	// immutable 10-year financial archives (invoices FAC-YYYY-XXXXXX & credit notes AVO-YYYY-XXXXXX).
	MinioBillingVaultClient *minio.Client
)

// MinioConfig regroupe la configuration résolue pour l'initialisation d'un client S3/MinIO.
type MinioConfig struct {
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	BucketName      string
	UseSSL          bool
}

// ResolveMinioConfig résout la configuration MinIO Hot depuis l'environnement.
// Priorité des credentials (principe du moindre privilège K8s -> fallback dev Compose) :
// 1. S3_ACCESS_KEY / S3_SECRET_KEY (utilisateur applicatif restreint injecté par api.yaml / worker.yaml)
// 2. MINIO_ACCESS_KEY / MINIO_SECRET_KEY (convention service watermark)
// 3. MINIO_ROOT_USER / MINIO_ROOT_PASSWORD (fallback local docker-compose.dev.yml)
func ResolveMinioConfig() MinioConfig {
	endpoint := strings.TrimSpace(os.Getenv("MINIO_ENDPOINT"))

	accessKeyID := firstNonEmptyEnv("S3_ACCESS_KEY", "MINIO_ACCESS_KEY", "MINIO_ROOT_USER")
	secretAccessKey := firstNonEmptyEnv("S3_SECRET_KEY", "MINIO_SECRET_KEY", "MINIO_ROOT_PASSWORD")

	bucketName := strings.TrimSpace(os.Getenv("MINIO_BUCKET_NAME"))
	if bucketName == "" {
		bucketName = "numan-bucket"
	}

	useSSL := strings.EqualFold(firstNonEmptyEnv("S3_USE_SSL", "MINIO_USE_SSL", "USE_SSL"), "true")

	return MinioConfig{
		Endpoint:        endpoint,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		BucketName:      bucketName,
		UseSSL:          useSSL,
	}
}

// ResolveMinioColdConfig résout la configuration du pool MinIO Cold depuis l'environnement.
func ResolveMinioColdConfig() MinioConfig {
	endpoint := strings.TrimSpace(os.Getenv("MINIO_COLD_ENDPOINT"))
	accessKeyID := firstNonEmptyEnv("MINIO_COLD_ACCESS_KEY", "MINIO_COLD_ROOT_USER")
	secretAccessKey := firstNonEmptyEnv("MINIO_COLD_SECRET_KEY", "MINIO_COLD_ROOT_PASSWORD")

	bucketName := strings.TrimSpace(os.Getenv("MINIO_COLD_BUCKET_NAME"))
	if bucketName == "" {
		bucketName = "numan-cold"
	}

	useSSL := strings.EqualFold(firstNonEmptyEnv("MINIO_COLD_USE_SSL", "S3_USE_SSL"), "true")

	return MinioConfig{
		Endpoint:        endpoint,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		BucketName:      bucketName,
		UseSSL:          useSSL,
	}
}

// ResolveMinioLegalVaultConfig résout la configuration du pool isolé MinIO Legal Vault.
func ResolveMinioLegalVaultConfig() MinioConfig {
	endpoint := strings.TrimSpace(os.Getenv("MINIO_LEGAL_VAULT_ENDPOINT"))
	accessKeyID := firstNonEmptyEnv(
		"MINIO_LEGAL_VAULT_ACCESS_KEY",
		"LEGAL_VAULT_PURGER_ACCESS_KEY",
		"LEGAL_VAULT_WRITER_ACCESS_KEY",
		"MINIO_LEGAL_VAULT_ROOT_USER",
	)
	secretAccessKey := firstNonEmptyEnv(
		"MINIO_LEGAL_VAULT_SECRET_KEY",
		"LEGAL_VAULT_PURGER_SECRET_KEY",
		"LEGAL_VAULT_WRITER_SECRET_KEY",
		"MINIO_LEGAL_VAULT_ROOT_PASSWORD",
	)

	bucketName := strings.TrimSpace(os.Getenv("MINIO_LEGAL_VAULT_BUCKET_NAME"))
	if bucketName == "" {
		bucketName = "numan-legal-vault"
	}

	useSSL := strings.EqualFold(firstNonEmptyEnv("MINIO_LEGAL_VAULT_USE_SSL", "S3_USE_SSL"), "true")

	return MinioConfig{
		Endpoint:        endpoint,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		BucketName:      bucketName,
		UseSSL:          useSSL,
	}
}

// LegalVaultBucketName retourne le nom effectif du bucket Legal Vault.
func LegalVaultBucketName() string {
	return ResolveMinioLegalVaultConfig().BucketName
}

// ResolveMinioBillingVaultConfig resolves configuration for the dedicated isolated MinIO Billing Vault pool.
func ResolveMinioBillingVaultConfig() MinioConfig {
	endpoint := strings.TrimSpace(os.Getenv("MINIO_BILLING_VAULT_ENDPOINT"))
	accessKeyID := firstNonEmptyEnv(
		"MINIO_BILLING_VAULT_ACCESS_KEY",
		"BILLING_VAULT_WRITER_ACCESS_KEY",
		"MINIO_BILLING_VAULT_ROOT_USER",
	)
	secretAccessKey := firstNonEmptyEnv(
		"MINIO_BILLING_VAULT_SECRET_KEY",
		"BILLING_VAULT_WRITER_SECRET_KEY",
		"MINIO_BILLING_VAULT_ROOT_PASSWORD",
	)

	bucketName := strings.TrimSpace(os.Getenv("MINIO_BILLING_VAULT_BUCKET_NAME"))
	if bucketName == "" {
		bucketName = "numan-billing-vault"
	}

	useSSL := strings.EqualFold(firstNonEmptyEnv("MINIO_BILLING_VAULT_USE_SSL", "S3_USE_SSL"), "true")

	return MinioConfig{
		Endpoint:        endpoint,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		BucketName:      bucketName,
		UseSSL:          useSSL,
	}
}

// BillingVaultBucketName returns the effective bucket name for the dedicated MinIO Billing Vault.
func BillingVaultBucketName() string {
	return ResolveMinioBillingVaultConfig().BucketName
}

func isProductionMode() bool {
	env := strings.ToLower(strings.TrimSpace(firstNonEmptyEnv("APP_ENV", "ENV", "GIN_MODE")))
	return env == "production" || env == "prod" || env == "release"
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// InitMinio initialise le client MinIO Hot (obligatoire) puis les pools Cold et Legal Vault.
func InitMinio() error {
	ctx := context.Background()
	cfg := ResolveMinioConfig()

	var err error
	MinioClient, err = minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		return numan_error.Errorf("minio hot client init failed: %w", err)
	}

	exists, err := MinioClient.BucketExists(ctx, cfg.BucketName)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMinIO).Bucket(cfg.BucketName).Msg("minio_hot_bucket_check_failed")
	} else if !exists {
		numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Bucket(cfg.BucketName).Msg("minio_hot_bucket_missing")
	} else {
		numan_log.Info(ctx).Dep(numan_log.DepMinIO).Bucket(cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("minio_hot_connected")
	}

	if errCold := InitMinioCold(); errCold != nil {
		return errCold
	}
	if errVault := InitMinioLegalVault(); errVault != nil {
		return errVault
	}
	if errBillingVault := InitMinioBillingVault(); errBillingVault != nil {
		return errBillingVault
	}
	return nil
}

// InitMinioCold initialise le pool MinIO Cold si configuré.
// En développement local, une absence de configuration dégrade gracieusement avec un avertissement.
func InitMinioCold() error {
	ctx := context.Background()
	cfg := ResolveMinioColdConfig()
	if cfg.Endpoint == "" {
		if isProductionMode() && strings.EqualFold(os.Getenv("MINIO_COLD_REQUIRED"), "true") {
			return numan_error.New("MINIO_COLD_ENDPOINT missing while MINIO_COLD_REQUIRED=true in production")
		}
		numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Msg("minio_cold_disabled_unconfigured")
		MinioColdClient = nil
		return nil
	}

	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		if isProductionMode() {
			return numan_error.Errorf("minio cold client init failed in production: %w", err)
		}
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMinIO).Msg("minio_cold_init_failed_dev_degraded")
		MinioColdClient = nil
		return nil
	}
	MinioColdClient = client
	numan_log.Info(ctx).Dep(numan_log.DepMinIO).Bucket(cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("minio_cold_connected")
	return nil
}

// InitMinioLegalVault initialise le pool isolé MinIO Legal Vault (médias binaires sous legal_hold / illicites).
// En production (si configuré ou MINIO_LEGAL_VAULT_REQUIRED=true), toute erreur est fatale.
// En mode dev, une absence de configuration dégrade gracieusement (ou bascule explicitement vers Hot si MINIO_LEGAL_VAULT_DEV_FALLBACK_HOT=true).
func InitMinioLegalVault() error {
	ctx := context.Background()
	cfg := ResolveMinioLegalVaultConfig()
	if cfg.Endpoint == "" {
		if isProductionMode() && strings.EqualFold(os.Getenv("MINIO_LEGAL_VAULT_REQUIRED"), "true") {
			return numan_error.New("MINIO_LEGAL_VAULT_ENDPOINT missing while MINIO_LEGAL_VAULT_REQUIRED=true in production")
		}
		if !isProductionMode() && strings.EqualFold(os.Getenv("MINIO_LEGAL_VAULT_DEV_FALLBACK_HOT"), "true") && MinioClient != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Msg("minio_legal_vault_dev_fallback_hot")
			MinioLegalVaultClient = MinioClient
			return nil
		}
		numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Msg("minio_legal_vault_disabled_unconfigured")
		MinioLegalVaultClient = nil
		return nil
	}

	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		if isProductionMode() {
			return numan_error.Errorf("minio legal vault client init failed in production: %w", err)
		}
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMinIO).Msg("minio_legal_vault_init_failed_dev_degraded")
		MinioLegalVaultClient = nil
		return nil
	}
	MinioLegalVaultClient = client
	numan_log.Info(ctx).Dep(numan_log.DepMinIO).Bucket(cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("minio_legal_vault_connected")
	return nil
}

// InitMinioBillingVault initializes the dedicated isolated 4th MinIO pool for 10-year financial archives.
// Never shares or reuses MinioLegalVaultClient. In production, fails closed by default unless
// MINIO_BILLING_VAULT_REQUIRED is explicitly set to "false".
func InitMinioBillingVault() error {
	ctx := context.Background()
	cfg := ResolveMinioBillingVaultConfig()
	if cfg.Endpoint == "" {
		requiredRaw := strings.TrimSpace(os.Getenv("MINIO_BILLING_VAULT_REQUIRED"))
		if isProductionMode() && !strings.EqualFold(requiredRaw, "false") {
			return numan_error.New("MINIO_BILLING_VAULT_ENDPOINT missing in production (set MINIO_BILLING_VAULT_REQUIRED=false only to explicitly disable)")
		}
		if !isProductionMode() && strings.EqualFold(os.Getenv("MINIO_BILLING_VAULT_DEV_FALLBACK_HOT"), "true") && MinioClient != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Msg("minio_billing_vault_dev_fallback_hot")
			MinioBillingVaultClient = MinioClient
			return nil
		}
		numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Msg("minio_billing_vault_disabled_unconfigured")
		MinioBillingVaultClient = nil
		return nil
	}

	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		if isProductionMode() {
			return numan_error.Errorf("minio billing vault client init failed in production: %w", err)
		}
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMinIO).Msg("minio_billing_vault_init_failed_dev_degraded")
		MinioBillingVaultClient = nil
		return nil
	}
	MinioBillingVaultClient = client
	numan_log.Info(ctx).Dep(numan_log.DepMinIO).Bucket(cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("minio_billing_vault_connected")
	return nil
}
