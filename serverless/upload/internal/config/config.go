package config

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime configuration for the standalone serverless/upload service.
type Config struct {
	Port                 string
	MinioEndpoint        string
	MinioAccessKey       string
	MinioSecretKey       string
	MinioUseSSL          bool
	MinioBucketName      string
	UploadHMACSecret     []byte
	MaxBodyBytes         int64
	DefaultMaxPixels     int
	DefaultMaxWidth      int
	DefaultAvifQuality   int
	DefaultAvifSpeed     int
	ShutdownGraceSeconds int
}

// LoadFromEnv loads and validates configuration from environment variables.
func LoadFromEnv() (*Config, error) {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}

	endpoint := strings.TrimSpace(os.Getenv("MINIO_ENDPOINT"))
	if endpoint == "" {
		return nil, errors.New("MINIO_ENDPOINT is required")
	}

	accessKey := strings.TrimSpace(os.Getenv("MINIO_ACCESS_KEY"))
	secretKey := strings.TrimSpace(os.Getenv("MINIO_SECRET_KEY"))
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("MINIO_ACCESS_KEY and MINIO_SECRET_KEY are required")
	}

	bucket := strings.TrimSpace(os.Getenv("MINIO_BUCKET_NAME"))
	if bucket == "" {
		bucket = "numan-private"
	}

	hmacSecret := strings.TrimSpace(os.Getenv("UPLOAD_HMAC_SECRET"))
	if len(hmacSecret) < 16 {
		return nil, errors.New("UPLOAD_HMAC_SECRET must be at least 16 characters")
	}

	return &Config{
		Port:                 port,
		MinioEndpoint:        endpoint,
		MinioAccessKey:       accessKey,
		MinioSecretKey:       secretKey,
		MinioUseSSL:          strings.EqualFold(strings.TrimSpace(os.Getenv("MINIO_USE_SSL")), "true"),
		MinioBucketName:      bucket,
		UploadHMACSecret:     []byte(hmacSecret),
		MaxBodyBytes:         parseInt64Env("UPLOAD_MAX_BODY_BYTES", 25<<20),
		DefaultMaxPixels:     parseIntEnv("MEDIA_MAX_PIXELS", 2000*2000),
		DefaultMaxWidth:      parseIntEnv("MEDIA_MAX_WIDTH", 1920),
		DefaultAvifQuality:   parseIntEnv("MEDIA_AVIF_QUALITY", 65),
		DefaultAvifSpeed:     parseIntEnv("MEDIA_AVIF_SPEED", 5),
		ShutdownGraceSeconds: parseIntEnv("SHUTDOWN_GRACE_SECONDS", 15),
	}, nil
}

func parseIntEnv(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func parseInt64Env(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}
