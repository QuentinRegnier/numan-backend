package test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// FakeMinioServer simule un stockage objet compatible S3 en mémoire RAM.
type FakeMinioServer struct {
	Server    *httptest.Server
	mu        sync.RWMutex
	Buckets   map[string]map[string][]byte
	FailKeys  map[string]bool
	ListCalls atomic.Int64
	StatCalls atomic.Int64
	DelCalls  atomic.Int64
}

// TestMinioPools regroupe les 4 pools MinIO isolés (Hot, Cold, Legal Vault, Billing Vault) pour les tests d'intégration.
type TestMinioPools struct {
	Hot          *FakeMinioServer
	Cold         *FakeMinioServer
	LegalVault   *FakeMinioServer
	BillingVault *FakeMinioServer
}

// SetupTestMinio lance le serveur HTTP local et retourne un client minio configuré.
func SetupTestMinio(t *testing.T) (*FakeMinioServer, *minio.Client) {
	t.Helper()

	fakeS3 := &FakeMinioServer{
		Buckets:  make(map[string]map[string][]byte),
		FailKeys: make(map[string]bool),
	}

	fakeS3.Server = httptest.NewServer(http.HandlerFunc(fakeS3.handleRequest))
	t.Cleanup(func() {
		fakeS3.Server.Close()
	})

	endpoint := strings.TrimPrefix(fakeS3.Server.URL, "http://")

	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4("TEST_ACCESS_KEY", "TEST_SECRET_KEY", ""),
		Secure: false,
	})
	if err != nil {
		t.Fatalf("Impossible d'initialiser le client MinIO de test: %v", err)
	}

	return fakeS3, client
}

// SetupTestMinioPools configure 4 serveurs FakeMinioServer indépendants pour Hot, Cold, Legal Vault et Billing Vault,
// les injecte dans infraMinio.MinioClient / MinioColdClient / MinioLegalVaultClient / MinioBillingVaultClient, et les restaure via t.Cleanup.
func SetupTestMinioPools(t *testing.T) *TestMinioPools {
	t.Helper()

	origHot := infraMinio.MinioClient
	origCold := infraMinio.MinioColdClient
	origVault := infraMinio.MinioLegalVaultClient
	origBillingVault := infraMinio.MinioBillingVaultClient

	hotFake, hotClient := SetupTestMinio(t)
	coldFake, coldClient := SetupTestMinio(t)
	vaultFake, vaultClient := SetupTestMinio(t)
	billingVaultFake, billingVaultClient := SetupTestMinio(t)

	infraMinio.MinioClient = hotClient
	infraMinio.MinioColdClient = coldClient
	infraMinio.MinioLegalVaultClient = vaultClient
	infraMinio.MinioBillingVaultClient = billingVaultClient

	t.Cleanup(func() {
		infraMinio.MinioClient = origHot
		infraMinio.MinioColdClient = origCold
		infraMinio.MinioLegalVaultClient = origVault
		infraMinio.MinioBillingVaultClient = origBillingVault
	})

	return &TestMinioPools{
		Hot:          hotFake,
		Cold:         coldFake,
		LegalVault:   vaultFake,
		BillingVault: billingVaultFake,
	}
}

// SeedObject permet d'injecter des données (ex: une image AVIF) directement en RAM avant le test.
func (f *FakeMinioServer) SeedObject(bucket, key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Buckets[bucket] == nil {
		f.Buckets[bucket] = make(map[string][]byte)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	f.Buckets[bucket][key] = cp
}

// SetFailKey injecte ou retire une erreur S3 simulée sur la suppression d'une clé spécifique.
func (f *FakeMinioServer) SetFailKey(key string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailKeys == nil {
		f.FailKeys = make(map[string]bool)
	}
	if fail {
		f.FailKeys[key] = true
	} else {
		delete(f.FailKeys, key)
	}
}

// HasObject retourne vrai si la clé est présente dans le bucket.
func (f *FakeMinioServer) HasObject(bucket, key string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.Buckets[bucket] == nil {
		return false
	}
	_, ok := f.Buckets[bucket][key]
	return ok
}

// GetObjectBytes retourne une copie des octets stockés pour (bucket, key).
func (f *FakeMinioServer) GetObjectBytes(bucket, key string) ([]byte, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.Buckets[bucket] == nil {
		return nil, false
	}
	data, ok := f.Buckets[bucket][key]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, true
}

type s3DeleteRequest struct {
	XMLName xml.Name `xml:"Delete"`
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

type s3DeleteResult struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
	Deleted []struct {
		Key string `xml:"Key"`
	} `xml:"Deleted"`
	Errors []struct {
		Key     string `xml:"Key"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

type s3ListBucketResult struct {
	XMLName     xml.Name        `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name        string          `xml:"Name"`
	Prefix      string          `xml:"Prefix"`
	KeyCount    int             `xml:"KeyCount"`
	MaxKeys     int             `xml:"MaxKeys"`
	IsTruncated bool            `xml:"IsTruncated"`
	Contents    []s3ObjectEntry `xml:"Contents"`
}

type s3ObjectEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

// handleRequest intercepte les appels S3 (REST) et répond depuis la RAM.
func (f *FakeMinioServer) handleRequest(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		http.Error(w, "Bad Request: Missing bucket", http.StatusBadRequest)
		return
	}
	bucket := parts[0]
	query := r.URL.Query()

	// Simulation du HEAD (BucketExists / StatObject)
	if r.Method == http.MethodHead {
		if len(parts) == 2 && parts[1] != "" {
			f.StatCalls.Add(1)
			bucketData, ok := f.Buckets[bucket]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			data, ok := bucketData[parts[1]]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		}
		w.Header().Set("ETag", "\"d41d8cd98f00b204e9800998ecf8427e\"")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.WriteHeader(http.StatusOK)
		return
	}

	// Simulation du POST /{bucket}?delete (RemoveObjects multi-object delete)
	if r.Method == http.MethodPost && query.Has("delete") {
		f.DelCalls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Failed to read delete body", http.StatusBadRequest)
			return
		}
		var delReq s3DeleteRequest
		if err := xml.Unmarshal(body, &delReq); err != nil {
			http.Error(w, "Invalid XML delete payload", http.StatusBadRequest)
			return
		}

		res := s3DeleteResult{}
		f.mu.RUnlock()
		f.mu.Lock()
		for _, obj := range delReq.Objects {
			if f.FailKeys[obj.Key] {
				res.Errors = append(res.Errors, struct {
					Key     string `xml:"Key"`
					Code    string `xml:"Code"`
					Message string `xml:"Message"`
				}{
					Key:     obj.Key,
					Code:    "InternalError",
					Message: "injected S3 failure",
				})
				continue
			}
			if f.Buckets[bucket] != nil {
				delete(f.Buckets[bucket], obj.Key)
			}
			res.Deleted = append(res.Deleted, struct {
				Key string `xml:"Key"`
			}{Key: obj.Key})
		}
		f.mu.Unlock()
		f.mu.RLock()

		out, _ := xml.Marshal(res)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(xml.Header))
		_, _ = w.Write(out)
		return
	}

	// Requête GET sur le bucket : GetBucketLocation vs ListObjects / ListObjectsV2
	if r.Method == http.MethodGet && (len(parts) == 1 || parts[1] == "") {
		if query.Has("location") || (!query.Has("list-type") && !query.Has("prefix") && !query.Has("max-keys")) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			if _, err := fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`); err != nil {
				numan_log.Debug(r.Context()).Err(err).Dep(numan_log.DepMinIO).Bucket(bucket).Msg("test_fake_minio_location_write_failed")
			}
			return
		}

		f.ListCalls.Add(1)
		prefix := query.Get("prefix")
		var keys []string
		if bucketData, ok := f.Buckets[bucket]; ok {
			for k := range bucketData {
				if prefix == "" || strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
		}
		sort.Strings(keys)

		listRes := s3ListBucketResult{
			Name:        bucket,
			Prefix:      prefix,
			KeyCount:    len(keys),
			MaxKeys:     1000,
			IsTruncated: false,
		}
		for _, k := range keys {
			listRes.Contents = append(listRes.Contents, s3ObjectEntry{
				Key:          k,
				LastModified: "2026-01-01T00:00:00.000Z",
				ETag:         "\"d41d8cd98f00b204e9800998ecf8427e\"",
				Size:         int64(len(f.Buckets[bucket][k])),
				StorageClass: "STANDARD",
			})
		}

		out, _ := xml.Marshal(listRes)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(xml.Header))
		_, _ = w.Write(out)
		return
	}

	// Simulation du GET Object (ex: Watermark Service / CopyToLegalVault)
	if r.Method == http.MethodGet && len(parts) == 2 {
		key := parts[1]

		bucketData, ok := f.Buckets[bucket]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			if _, err := fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code></Error>`); err != nil {
				numan_log.Debug(r.Context()).Err(err).Dep(numan_log.DepMinIO).Bucket(bucket).Msg("test_fake_minio_no_such_bucket_write_failed")
			}
			return
		}

		data, ok := bucketData[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			if _, err := fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code></Error>`); err != nil {
				numan_log.Debug(r.Context()).Err(err).Dep(numan_log.DepMinIO).Bucket(bucket).Str("key", key).Msg("test_fake_minio_no_such_key_write_failed")
			}
			return
		}

		w.Header().Set("ETag", "\"d41d8cd98f00b204e9800998ecf8427e\"")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if _, err := io.Copy(w, bytes.NewReader(data)); err != nil {
			numan_log.Debug(r.Context()).Err(err).Dep(numan_log.DepMinIO).Bucket(bucket).Str("key", key).Msg("test_fake_minio_stream_body_failed")
		}
		return
	}

	// Simulation du PUT Object & CopyObject
	if r.Method == http.MethodPut && len(parts) == 2 {
		copySource := r.Header.Get("X-Amz-Copy-Source")
		if copySource != "" {
			decoded, err := url.PathUnescape(strings.TrimPrefix(copySource, "/"))
			if err != nil {
				http.Error(w, "Invalid copy source", http.StatusBadRequest)
				return
			}
			srcParts := strings.SplitN(decoded, "/", 2)
			if len(srcParts) != 2 {
				http.Error(w, "Invalid copy source", http.StatusBadRequest)
				return
			}
			srcBucket, srcKey := srcParts[0], srcParts[1]
			srcData, ok := f.Buckets[srcBucket][srcKey]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code></Error>`)
				return
			}
			cp := make([]byte, len(srcData))
			copy(cp, srcData)

			f.mu.RUnlock()
			f.mu.Lock()
			if f.Buckets[bucket] == nil {
				f.Buckets[bucket] = make(map[string][]byte)
			}
			f.Buckets[bucket][parts[1]] = cp
			f.mu.Unlock()
			f.mu.RLock()

			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag><LastModified>2026-01-01T00:00:00.000Z</LastModified></CopyObjectResult>`)
			return
		}

		f.mu.RUnlock()
		f.mu.Lock()
		if f.Buckets[bucket] == nil {
			f.Buckets[bucket] = make(map[string][]byte)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			f.mu.Unlock()
			f.mu.RLock()
			numan_log.Debug(r.Context()).Err(err).Dep(numan_log.DepMinIO).Bucket(bucket).Str("key", parts[1]).Msg("test_fake_minio_put_body_read_failed")
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") ||
			strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
			data = decodeAWSChunkedPayload(data)
		}
		f.Buckets[bucket][parts[1]] = data
		f.mu.Unlock()
		f.mu.RLock()

		w.Header().Set("ETag", "\"d41d8cd98f00b204e9800998ecf8427e\"")
		w.WriteHeader(http.StatusOK)
		return
	}

	// Simulation du DELETE Object unitaire
	if r.Method == http.MethodDelete && len(parts) == 2 {
		f.DelCalls.Add(1)
		if f.FailKeys[parts[1]] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>injected S3 failure</Message></Error>`)
			return
		}
		f.mu.RUnlock()
		f.mu.Lock()
		if f.Buckets[bucket] != nil {
			delete(f.Buckets[bucket], parts[1])
		}
		f.mu.Unlock()
		f.mu.RLock()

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
