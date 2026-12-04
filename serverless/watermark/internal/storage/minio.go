package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	ErrObjectNotFound  = errors.New("storage object not found")
	ErrObjectTooLarge  = errors.New("storage object exceeds memory limit")
	ErrETagMismatch    = errors.New("storage object ETag mismatch")
)

// SourceObject holds the in-memory bytes and object version/ETag read from MinIO/S3.
type SourceObject struct {
	Data      []byte
	ETag      string
	VersionID string
}

// Reader abstracts read-only access to the source media bucket.
type Reader interface {
	GetObject(ctx context.Context, objectKey string, expectedETag string, strictETag bool) (*SourceObject, error)
}

// MinioReader is an isolated, read-only MinIO/S3 client wrapper owned by the standalone watermark service.
type MinioReader struct {
	client   *minio.Client
	bucket   string
	maxBytes int64
}

// NewMinioReader constructs a read-only MinIO/S3 reader with strict size caps.
func NewMinioReader(endpoint, accessKey, secretKey, bucket string, useSSL bool, maxBytes int64) (*MinioReader, error) {
	if strings.TrimSpace(endpoint) == "" || strings.TrimSpace(bucket) == "" {
		return nil, errors.New("minio endpoint and bucket are required")
	}
	cli, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
	})
	if err != nil {
		return nil, fmt.Errorf("init minio client: %w", err)
	}
	return NewMinioReaderWithClient(cli, bucket, maxBytes), nil
}

// NewMinioReaderWithClient wraps an existing *minio.Client (useful for unit tests).
func NewMinioReaderWithClient(cli *minio.Client, bucket string, maxBytes int64) *MinioReader {
	if maxBytes <= 0 {
		maxBytes = 25 << 20
	}
	return &MinioReader{
		client:   cli,
		bucket:   bucket,
		maxBytes: maxBytes,
	}
}

// GetObject downloads an object completely into RAM (Zero Disk) with bounded memory limits.
//   - If expectedETag begins with "etag:", the object's S3 ETag is ALWAYS strictly verified.
//   - If strictETag is true, expectedETag MUST be a real S3 ETag (not empty and not a synthetic
//     "v1:<timestamp>" version marker) and MUST match the object's S3 ETag, otherwise ErrETagMismatch.
func (r *MinioReader) GetObject(ctx context.Context, objectKey string, expectedETag string, strictETag bool) (*SourceObject, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("storage client not initialized")
	}
	obj, err := r.client.GetObject(ctx, r.bucket, objectKey, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("open object: %w", err)
	}
	defer func() { _ = obj.Close() }()

	stat, err := obj.Stat()
	if err != nil {
		errResp := minio.ToErrorResponse(err)
		if errResp.Code == "NoSuchKey" || errResp.StatusCode == 404 {
			return nil, ErrObjectNotFound
		}
		return nil, fmt.Errorf("stat object: %w", err)
	}
	if stat.Size > r.maxBytes {
		return nil, ErrObjectTooLarge
	}

	normalizedETag := normalizeETag(stat.ETag)
	trimmedExpected := strings.TrimSpace(expectedETag)
	if strings.HasPrefix(trimmedExpected, "etag:") {
		want := normalizeETag(strings.TrimPrefix(trimmedExpected, "etag:"))
		if want == "" || normalizedETag == "" || !strings.EqualFold(want, normalizedETag) {
			return nil, ErrETagMismatch
		}
	} else if strictETag {
		// In strict ETag mode, synthetic "v1:<timestamp>" metadata versions cannot satisfy S3 ETag binding.
		if trimmedExpected == "" || strings.HasPrefix(trimmedExpected, "v1:") {
			return nil, ErrETagMismatch
		}
		want := normalizeETag(trimmedExpected)
		if want == "" || normalizedETag == "" || !strings.EqualFold(want, normalizedETag) {
			return nil, ErrETagMismatch
		}
	}

	limited := io.LimitReader(obj, r.maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read object stream: %w", err)
	}
	if int64(len(data)) > r.maxBytes {
		return nil, ErrObjectTooLarge
	}

	return &SourceObject{
		Data:      data,
		ETag:      normalizedETag,
		VersionID: stat.VersionID,
	}, nil
}

func normalizeETag(v string) string {
	return strings.Trim(strings.TrimSpace(v), `"`)
}
