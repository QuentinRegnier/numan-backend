package minio

import (
	"context"
	"os"
	"strings"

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
func InitMinio() {
	ctx := context.Background()
	cfg := ResolveMinioConfig()

	var err error
	MinioClient, err = minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		numan_log.Fatal(ctx).Err(err).Msg("Impossible d'initialiser le client MinIO Hot")
	}

	exists, err := MinioClient.BucketExists(ctx, cfg.BucketName)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Str("bucket", cfg.BucketName).Msg("Connexion MinIO Hot établie, mais impossible de vérifier le bucket")
	} else if !exists {
		numan_log.Warn(ctx).Str("bucket", cfg.BucketName).Msg("Le bucket MinIO Hot n'existe pas encore.")
	} else {
		numan_log.Info(ctx).Str("bucket", cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("Connexion MinIO Hot réussie et bucket vérifié")
	}

	InitMinioCold()
	InitMinioLegalVault()
}

// InitMinioCold initialise le pool MinIO Cold si configuré.
// En développement local, une absence de configuration dégrade gracieusement avec un avertissement.
func InitMinioCold() {
	ctx := context.Background()
	cfg := ResolveMinioColdConfig()
	if cfg.Endpoint == "" {
		if isProductionMode() && strings.EqualFold(os.Getenv("MINIO_COLD_REQUIRED"), "true") {
			numan_log.Fatal(ctx).Msg("MINIO_COLD_ENDPOINT manquant alors que MINIO_COLD_REQUIRED=true en production")
		}
		numan_log.Warn(ctx).Msg("MinIO Cold non configuré (MINIO_COLD_ENDPOINT vide) : pool Cold désactivé.")
		MinioColdClient = nil
		return
	}

	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		if isProductionMode() {
			numan_log.Fatal(ctx).Err(err).Msg("Impossible d'initialiser le client MinIO Cold en production")
		}
		numan_log.Warn(ctx).Err(err).Msg("Échec d'initialisation du client MinIO Cold (mode dégradé dev)")
		MinioColdClient = nil
		return
	}
	MinioColdClient = client
	numan_log.Info(ctx).Str("bucket", cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("Client MinIO Cold initialisé")
}

// InitMinioLegalVault initialise le pool isolé MinIO Legal Vault (médias binaires sous legal_hold / illicites).
// En production (si configuré ou MINIO_LEGAL_VAULT_REQUIRED=true), toute erreur est fatale.
// En mode dev, une absence de configuration dégrade gracieusement (ou bascule explicitement vers Hot si MINIO_LEGAL_VAULT_DEV_FALLBACK_HOT=true).
func InitMinioLegalVault() {
	ctx := context.Background()
	cfg := ResolveMinioLegalVaultConfig()
	if cfg.Endpoint == "" {
		if isProductionMode() && strings.EqualFold(os.Getenv("MINIO_LEGAL_VAULT_REQUIRED"), "true") {
			numan_log.Fatal(ctx).Msg("MINIO_LEGAL_VAULT_ENDPOINT manquant alors que MINIO_LEGAL_VAULT_REQUIRED=true en production")
		}
		if !isProductionMode() && strings.EqualFold(os.Getenv("MINIO_LEGAL_VAULT_DEV_FALLBACK_HOT"), "true") && MinioClient != nil {
			numan_log.Warn(ctx).Msg("MinIO Legal Vault non configuré : fallback explicite sur MinIO Hot activé (dev uniquement).")
			MinioLegalVaultClient = MinioClient
			return
		}
		numan_log.Warn(ctx).Msg("MinIO Legal Vault non configuré (MINIO_LEGAL_VAULT_ENDPOINT vide) : coffre-fort médias désactivé.")
		MinioLegalVaultClient = nil
		return
	}

	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		if isProductionMode() {
			numan_log.Fatal(ctx).Err(err).Msg("Impossible d'initialiser le client MinIO Legal Vault en production")
		}
		numan_log.Warn(ctx).Err(err).Msg("Échec d'initialisation du client MinIO Legal Vault (mode dégradé dev)")
		MinioLegalVaultClient = nil
		return
	}
	MinioLegalVaultClient = client
	numan_log.Info(ctx).Str("bucket", cfg.BucketName).Bool("ssl", cfg.UseSSL).Msg("Client MinIO Legal Vault initialisé")
}
