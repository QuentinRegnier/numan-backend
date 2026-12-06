package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/codec"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/config"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/observability"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/storage"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/workerclient"
	"github.com/gen2brain/avif"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memStorage struct {
	objs map[string]*storage.SourceObject
}

func (m *memStorage) GetObject(_ context.Context, objectKey string, expectedETag string, strictETag bool) (*storage.SourceObject, error) {
	obj, ok := m.objs[objectKey]
	if !ok {
		return nil, storage.ErrObjectNotFound
	}
	if strictETag && (expectedETag == "" || expectedETag[:3] == "v1:") {
		return nil, storage.ErrETagMismatch
	}
	return obj, nil
}

type stubWorkerAPI struct {
	canonicalID  int64
	resolveErr   error
	resolveCalls int
}

func (s *stubWorkerAPI) AllocateLease(_ context.Context, blockSize int64) (*workerclient.LeaseResponse, error) {
	return &workerclient.LeaseResponse{
		LeaseID:      "lease-e2e",
		DatacenterID: "fr-par",
		StartID:      5000,
		EndID:        5000 + blockSize - 1,
		IssuedAt:     time.Now().UTC().Format(time.RFC3339),
		ExpiresAt:    time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}, nil
}

func (s *stubWorkerAPI) ResolveDelivery(_ context.Context, req workerclient.ResolveRequest) (*workerclient.ResolveResponse, error) {
	s.resolveCalls++
	if s.resolveErr != nil {
		return nil, s.resolveErr
	}
	id := s.canonicalID
	if id == 0 {
		id = req.CandidateWatermarkID
	}
	return &workerclient.ResolveResponse{WatermarkID: id, DatacenterID: "fr-par", Status: 1, CreatedNew: true}, nil
}

func (s *stubWorkerAPI) SendRenderEvent(_ context.Context, _ workerclient.RenderEventRequest) error {
	return nil
}

func TestService_EndToEndCapabilityWatermarkAndFailClosed(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	verifier, err := auth.NewEd25519Verifier(map[string]string{
		"wm-v1": base64.StdEncoding.EncodeToString(pub),
	}, config.DefaultCapabilityAudience, 3600, 60)
	require.NoError(t, err)

	// Prepare 128x128 textured colored AVIF in memory.
	src := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			src.SetRGBA(x, y, color.RGBA{
				R: uint8(190 + (x % 20)),
				G: uint8(60 + (y % 20)),
				B: uint8(35 + ((x + y) % 15)),
				A: 255,
			})
		}
	}
	var avifBuf bytes.Buffer
	require.NoError(t, avif.Encode(&avifBuf, src, avif.Options{Quality: 80, Speed: 8}))

	var logBuf bytes.Buffer
	logger := observability.NewLogger(&logBuf, "info", "fr-par")
	metrics := observability.NewMetrics("fr-par")
	workerStub := &stubWorkerAPI{canonicalID: 987654321}
	coord, err := workerclient.NewCoordinator(workerStub, 100, 0.2, time.Minute, 100, 16, metrics, logger)
	require.NoError(t, err)
	defer coord.Close()

	svc := &Service{
		cfg: &config.Config{
			DatacenterID: "fr-par",
			AVIFQuality:  70,
			AVIFSpeed:    6,
		},
		verifier:    verifier,
		storage:     &memStorage{objs: map[string]*storage.SourceObject{"users/42/photo.avif": {Data: avifBuf.Bytes(), ETag: "abc"}}},
		coordinator: coord,
		metrics:     metrics,
		logger:      logger,
		nowFn:       time.Now,
	}

	now := time.Now().UTC()
	claims := auth.CapabilityClaims{
		Version:     auth.CapabilityVersionV1,
		Audience:    config.DefaultCapabilityAudience,
		Method:      http.MethodGet,
		MediaID:     101,
		ObjectKey:   "users/42/photo.avif",
		ObjectETag:  "v1:1700000000000",
		AuthorID:    42,
		RecipientID: 99,
		ContextType: auth.ContextTypePost,
		ContextID:   500,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Unix() + 300,
		KeyID:       "wm-v1",
		JTI:         "unique-jti-0001",
	}
	rawClaims, _ := json.Marshal(claims)
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawClaims)
	sigB64 := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(payloadB64)))
	capToken := payloadB64 + "." + sigB64

	mux := svc.Handler()

	// 1. Valid request -> 200 OK + security headers + decodable 61-bit BCH5 watermark ID.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/process?cap="+capToken, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "image/avif", rec.Header().Get("Content-Type"))
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))

	outImg, err := avif.Decode(bytes.NewReader(rec.Body.Bytes()))
	require.NoError(t, err)
	decoded, err := codec.ExtractWatermarkID(outImg)
	require.NoError(t, err)
	assert.Equal(t, int64(987654321), decoded.WatermarkID)

	// 2. Logs must NEVER contain the raw capability token.
	assert.NotContains(t, logBuf.String(), capToken)

	// 3. Worker-ingest failure on a new uncached scope -> 503 fail-closed (never renders unresolved ID).
	workerStub.resolveErr = errors.New("worker down")
	claims.RecipientID = 100
	rawClaims2, _ := json.Marshal(claims)
	p2 := base64.RawURLEncoding.EncodeToString(rawClaims2)
	cap2 := p2 + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(p2)))
	recFail := httptest.NewRecorder()
	mux.ServeHTTP(recFail, httptest.NewRequest(http.MethodGet, "/process?cap="+cap2, nil))
	assert.Equal(t, http.StatusServiceUnavailable, recFail.Code)
	assert.Equal(t, "private, no-store", recFail.Header().Get("Cache-Control"))

	// 3b. Even if capability contains a pre-filled wid > 0, it MUST NOT bypass /resolve (fail-closed if worker down).
	claimsWithWid := claims
	claimsWithWid.RecipientID = 101
	claimsWithWid.WatermarkID = 777777
	rawClaimsWid, _ := json.Marshal(claimsWithWid)
	pWid := base64.RawURLEncoding.EncodeToString(rawClaimsWid)
	capWid := pWid + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(pWid)))
	recWidFail := httptest.NewRecorder()
	mux.ServeHTTP(recWidFail, httptest.NewRequest(http.MethodGet, "/process?cap="+capWid, nil))
	assert.Equal(t, http.StatusServiceUnavailable, recWidFail.Code)
	assert.Equal(t, "private, no-store", recWidFail.Header().Get("Cache-Control"))

	// 3c. Strict ETag mode rejects synthetic "v1:..." version markers with 410 Gone.
	workerStub.resolveErr = nil
	svc.cfg.RequireStrictETag = true
	recStrict := httptest.NewRecorder()
	mux.ServeHTTP(recStrict, httptest.NewRequest(http.MethodGet, "/process?cap="+capToken, nil))
	assert.Equal(t, http.StatusGone, recStrict.Code)
	assert.Equal(t, "private, no-store", recStrict.Header().Get("Cache-Control"))
	svc.cfg.RequireStrictETag = false

	// 4. Health & readiness probes.
	recH := httptest.NewRecorder()
	mux.ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, recH.Code)

	recR := httptest.NewRecorder()
	mux.ServeHTTP(recR, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, recR.Code)

	svc.shuttingDown.Store(true)
	recShutdown := httptest.NewRecorder()
	mux.ServeHTTP(recShutdown, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recShutdown.Code)
}
