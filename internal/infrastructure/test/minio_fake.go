package test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/internal/domain/numan_log"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// FakeMinioServer simule un stockage objet compatible S3 en mémoire RAM.
type FakeMinioServer struct {
	Server  *httptest.Server
	mu      sync.RWMutex
	Buckets map[string]map[string][]byte
}

// SetupTestMinio lance le serveur HTTP local et retourne un client minio configuré.
func SetupTestMinio(t *testing.T) (*FakeMinioServer, *minio.Client) {
	t.Helper()

	fakeS3 := &FakeMinioServer{
		Buckets: make(map[string]map[string][]byte),
	}

	// Lancement du serveur HTTP en mémoire
	fakeS3.Server = httptest.NewServer(http.HandlerFunc(fakeS3.handleRequest))
	t.Cleanup(func() {
		fakeS3.Server.Close()
	})

	// Extraction du port généré aléatoirement (ex: 127.0.0.1:54321)
	endpoint := strings.TrimPrefix(fakeS3.Server.URL, "http://")

	// Injection du client MinIO pointant vers le Fake local
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4("TEST_ACCESS_KEY", "TEST_SECRET_KEY", ""),
		Secure: false, // Obligatoire car httptest.Server n'a pas de certificat valide par défaut
	})
	if err != nil {
		t.Fatalf("Impossible d'initialiser le client MinIO de test: %v", err)
	}

	return fakeS3, client
}

// SeedObject permet d'injecter des données (ex: une image AVIF) directement en RAM avant le test.
func (f *FakeMinioServer) SeedObject(bucket, key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Buckets[bucket] == nil {
		f.Buckets[bucket] = make(map[string][]byte)
	}
	f.Buckets[bucket][key] = data
}

// handleRequest intercepte les appels S3 (REST) et répond depuis la RAM.
func (f *FakeMinioServer) handleRequest(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	// Format S3 basique : /{bucket}/{key}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		http.Error(w, "Bad Request: Missing bucket", http.StatusBadRequest)
		return
	}
	bucket := parts[0]

	// Simulation du HEAD (BucketExists / ObjectExists)
	if r.Method == http.MethodHead {
		w.Header().Set("ETag", "\"d41d8cd98f00b204e9800998ecf8427e\"")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.WriteHeader(http.StatusOK)
		return
	}

	// Requête sur le bucket (ex: GetBucketLocation ou BucketExists)
	if r.Method == http.MethodGet && (len(parts) == 1 || parts[1] == "") {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		if _, err := fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`); err != nil {
			numan_log.Debug(r.Context()).Err(err).Str("bucket", bucket).Msg("FakeMinioServer failed to write bucket location response")
		}
		return
	}

	// Simulation du GET Object (ex: utilisé par le Watermark Service)
	if r.Method == http.MethodGet && len(parts) == 2 {
		key := parts[1]

		bucketData, ok := f.Buckets[bucket]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			if _, err := fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code></Error>`); err != nil {
				numan_log.Debug(r.Context()).Err(err).Str("bucket", bucket).Msg("FakeMinioServer failed to write NoSuchBucket response")
			}
			return
		}

		data, ok := bucketData[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			if _, err := fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code></Error>`); err != nil {
				numan_log.Debug(r.Context()).Err(err).Str("bucket", bucket).Str("key", key).Msg("FakeMinioServer failed to write NoSuchKey response")
			}
			return
		}

		w.Header().Set("ETag", "\"d41d8cd98f00b204e9800998ecf8427e\"")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if _, err := io.Copy(w, bytes.NewReader(data)); err != nil {
			numan_log.Debug(r.Context()).Err(err).Str("bucket", bucket).Str("key", key).Msg("FakeMinioServer failed to stream object body")
		}
		return
	}

	// Simulation du PUT Object (ex: si le worker sauvegarde le média généré)
	if r.Method == http.MethodPut && len(parts) == 2 {
		f.mu.RUnlock() // Switch to Write Lock
		f.mu.Lock()
		if f.Buckets[bucket] == nil {
			f.Buckets[bucket] = make(map[string][]byte)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			f.mu.Unlock()
			f.mu.RLock() // Restore Read Lock for defer
			numan_log.Debug(r.Context()).Err(err).Str("bucket", bucket).Str("key", parts[1]).Msg("FakeMinioServer failed to read PUT request body")
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") ||
			strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
			data = decodeAWSChunkedPayload(data)
		}
		f.Buckets[bucket][parts[1]] = data
		f.mu.Unlock()
		f.mu.RLock() // Restore Read Lock for defer

		w.Header().Set("ETag", "\"d41d8cd98f00b204e9800998ecf8427e\"")
		w.WriteHeader(http.StatusOK)
		return
	}

	// Simulation du DELETE Object (ex: RemovePhysicalMedia ou Rollback S3)
	if r.Method == http.MethodDelete && len(parts) == 2 {
		f.mu.RUnlock() // Switch to Write Lock
		f.mu.Lock()
		if f.Buckets[bucket] != nil {
			delete(f.Buckets[bucket], parts[1])
		}
		f.mu.Unlock()
		f.mu.RLock() // Restore Read Lock for defer

		w.WriteHeader(http.StatusNoContent)
		return
	}

	http.Error(w, "Method Not Allowed in FakeS3", http.StatusMethodNotAllowed)
}

func decodeAWSChunkedPayload(raw []byte) []byte {
	var out bytes.Buffer
	rest := raw
	for len(rest) > 0 {
		lineEnd := bytes.Index(rest, []byte("\r\n"))
		if lineEnd < 0 {
			return raw
		}
		header := string(rest[:lineEnd])
		semi := strings.IndexByte(header, ';')
		sizeHex := header
		if semi >= 0 {
			sizeHex = header[:semi]
		}
		chunkSize, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
		if err != nil {
			return raw
		}
		rest = rest[lineEnd+2:]
		if chunkSize == 0 {
			break
		}
		if int64(len(rest)) < chunkSize {
			out.Write(rest)
			break
		}
		out.Write(rest[:chunkSize])
		rest = rest[chunkSize:]
		if bytes.HasPrefix(rest, []byte("\r\n")) {
			rest = rest[2:]
		}
	}
	return out.Bytes()
}
