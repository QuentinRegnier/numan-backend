package worker_ingest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubVisionProcessor struct {
	lastInput vision_models.VisionIngestResultInput
	ack       vision_models.VisionIngestResultAck
	err       error
}

func (s *stubVisionProcessor) ProcessVisionIngestResult(_ context.Context, in vision_models.VisionIngestResultInput) (vision_models.VisionIngestResultAck, error) {
	s.lastInput = in
	if s.err != nil {
		return vision_models.VisionIngestResultAck{}, s.err
	}
	return s.ack, nil
}

func signVisionIngestReq(t *testing.T, method, path, kid string, secret []byte, ts int64, nonce string, body []byte) *http.Request {
	t.Helper()
	sum := sha256.Sum256(body)
	bodyHex := hex.EncodeToString(sum[:])
	tsStr := strconv.FormatInt(ts, 10)
	canonical := BuildVisionCanonicalSignatureInput(method, path, kid, tsStr, nonce, bodyHex)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	sigHex := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderProtocolVersion, visionProtocolVersionV1)
	req.Header.Set(HeaderKeyID, kid)
	req.Header.Set(HeaderTimestamp, tsStr)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderBodySHA256, bodyHex)
	req.Header.Set(HeaderSignature, sigHex)
	return req
}

func TestVisionIngestEndpoint(t *testing.T) {
	_ = test.SetupTestRedis(t)

	secret := []byte("vision-ingest-secret-key-32bytes!")
	keys := map[string][]byte{"vk1": secret}
	sha := strings.Repeat("ab", 32)
	fixedNow := time.Unix(1700000000, 0).UTC()

	t.Run("valid_orb_ingest_and_replay_rejected_409", func(t *testing.T) {
		proc := &stubVisionProcessor{
			ack: vision_models.VisionIngestResultAck{
				BlobID:      501,
				Status:      "ok",
				IndexStatus: variables.VisualIndexStatusIndexed,
			},
		}
		srv := NewVisionIngestServer(proc, keys)
		srv.nowFn = func() time.Time { return fixedNow }
		mux := srv.Handler()

		payload := vision_models.VisionIngestResultInput{
			BlobID:            501,
			SHA256:            sha,
			ORBKeypointsCount: 780,
			ORBFeaturePath:    "orb/v1/ab/ab/" + sha + ".orb",
			AlgoVersion:       "orb-v1",
			Status:            "ok",
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)

		nonce := "0123456789abcdef0123456789abcdef"
		req := signVisionIngestReq(t, http.MethodPost, PathVisionIngestResult, "vk1", secret, fixedNow.Unix(), nonce, raw)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(501), proc.lastInput.BlobID)
		assert.Equal(t, 780, proc.lastInput.ORBKeypointsCount)

		// Replay with identical nonce must return 409 Conflict
		reqReplay := signVisionIngestReq(t, http.MethodPost, PathVisionIngestResult, "vk1", secret, fixedNow.Unix(), nonce, raw)
		recReplay := httptest.NewRecorder()
		mux.ServeHTTP(recReplay, reqReplay)
		assert.Equal(t, http.StatusConflict, recReplay.Code)
	})

	t.Run("invalid_signature_and_stale_timestamp_rejected_401", func(t *testing.T) {
		proc := &stubVisionProcessor{}
		srv := NewVisionIngestServer(proc, keys)
		srv.nowFn = func() time.Time { return fixedNow }
		mux := srv.Handler()

		raw := []byte(`{"blob_id":1,"sha256":"` + sha + `","orb_feature_path":"orb/v1/a.orb","status":"ok"}`)
		reqBadSig := signVisionIngestReq(t, http.MethodPost, PathVisionIngestResult, "vk1", []byte("wrong-secret-key-at-least-16b"), fixedNow.Unix(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", raw)
		rec1 := httptest.NewRecorder()
		mux.ServeHTTP(rec1, reqBadSig)
		assert.Equal(t, http.StatusUnauthorized, rec1.Code)

		reqStale := signVisionIngestReq(t, http.MethodPost, PathVisionIngestResult, "vk1", secret, fixedNow.Unix()-120, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", raw)
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, reqStale)
		assert.Equal(t, http.StatusUnauthorized, rec2.Code)
	})

	t.Run("load_keys_from_env_strict", func(t *testing.T) {
		t.Setenv("VISION_WORKER_INGEST_KEYS", "vk1:supersecretkey123456,short:abc,badentry,vk2:anothersecretkey9876")
		loaded := LoadVisionIngestKeysFromEnv()
		assert.Len(t, loaded, 2)
		assert.Equal(t, []byte("supersecretkey123456"), loaded["vk1"])
		assert.Equal(t, []byte("anothersecretkey9876"), loaded["vk2"])
	})
}
