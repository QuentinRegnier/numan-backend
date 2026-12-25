package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/upload/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeUploader struct {
	uploaded bool
	bucket   string
	path     string
	data     []byte
}

func (f *fakeUploader) EnsureAndPutBlob(_ context.Context, bucket, storagePath string, payload []byte, _ string) (bool, error) {
	f.bucket = bucket
	f.path = storagePath
	f.data = append([]byte(nil), payload...)
	return f.uploaded, nil
}

func signTestUpload(secret []byte, ts, ownerID, mediaID string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", ts, ownerID, mediaID)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestHandleUpload_EndToEnd(t *testing.T) {
	secret := []byte("test-upload-hmac-secret-32-bytes!!")
	uploader := &fakeUploader{uploaded: true}
	now := time.Unix(1700000000, 0)
	svc := &Service{
		cfg: &config.Config{
			MinioBucketName:    "test-bucket",
			UploadHMACSecret:   secret,
			MaxBodyBytes:       10 << 20,
			DefaultMaxPixels:   10000,
			DefaultMaxWidth:    1920,
			DefaultAvifQuality: 65,
			DefaultAvifSpeed:   5,
		},
		uploader: uploader,
		logger:   slog.Default(),
		nowFn:    func() time.Time { return now },
	}

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var pngBuf bytes.Buffer
	require.NoError(t, png.Encode(&pngBuf, img))

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "test.png")
	require.NoError(t, err)
	_, err = fw.Write(pngBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	ts := "1700000000"
	req.Header.Set("X-Owner-ID", "42")
	req.Header.Set("X-Media-ID", "9001")
	req.Header.Set("X-Upload-Timestamp", ts)
	req.Header.Set("X-Upload-Signature", signTestUpload(secret, ts, "42", "9001"))

	w := httptest.NewRecorder()
	svc.routes().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp uploadResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "avif", resp.Format)
	assert.Equal(t, 8, resp.Width)
	assert.Equal(t, 8, resp.Height)
	assert.True(t, resp.UploadedToS3)
	assert.NotEmpty(t, resp.SHA256)
	assert.Equal(t, "test-bucket", uploader.bucket)
	assert.Equal(t, resp.StoragePath, uploader.path)
	assert.NotEmpty(t, uploader.data)
}

func TestHandleUpload_RejectsInvalidHMAC(t *testing.T) {
	svc := &Service{
		cfg: &config.Config{
			UploadHMACSecret: []byte("test-upload-hmac-secret-32-bytes!!"),
			MaxBodyBytes:     10 << 20,
		},
		logger: slog.Default(),
		nowFn:  time.Now,
	}

	req := httptest.NewRequest(http.MethodPost, "/upload", nil)
	req.Header.Set("X-Owner-ID", "42")
	req.Header.Set("X-Media-ID", "9001")
	req.Header.Set("X-Upload-Timestamp", "1700000000")
	req.Header.Set("X-Upload-Signature", "deadbeef")

	w := httptest.NewRecorder()
	svc.routes().ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
