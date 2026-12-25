package storage

import (
	"bytes"
	"context"
	"net/http"

	miniogo "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Uploader abstracts idempotent content-addressed blob storage on S3/MinIO.
type Uploader interface {
	EnsureAndPutBlob(ctx context.Context, bucket, storagePath string, payload []byte, contentType string) (uploaded bool, err error)
}

// MinioUploader implements Uploader backed by MinIO/S3.
type MinioUploader struct {
	client *miniogo.Client
}

// NewMinioUploader initializes a MinIO client.
func NewMinioUploader(endpoint, accessKey, secretKey string, useSSL bool) (*MinioUploader, error) {
	client, err := miniogo.New(endpoint, &miniogo.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
	})
	if err != nil {
		return nil, err
	}
	return &MinioUploader{client: client}, nil
}

// EnsureAndPutBlob checks if the content-addressed object already exists and uploads it only if missing.
func (m *MinioUploader) EnsureAndPutBlob(ctx context.Context, bucket, storagePath string, payload []byte, contentType string) (bool, error) {
	_, err := m.client.StatObject(ctx, bucket, storagePath, miniogo.StatObjectOptions{})
	if err == nil {
		return false, nil
	}
	errResp := miniogo.ToErrorResponse(err)
	if errResp.StatusCode != 0 && errResp.StatusCode != http.StatusNotFound && errResp.Code != "NoSuchKey" && errResp.Code != "NoSuchBucket" {
		return false, err
	}

	_, err = m.client.PutObject(
		ctx,
		bucket,
		storagePath,
		bytes.NewReader(payload),
		int64(len(payload)),
		miniogo.PutObjectOptions{ContentType: contentType},
	)
	if err != nil {
		return false, err
	}
	return true, nil
}
