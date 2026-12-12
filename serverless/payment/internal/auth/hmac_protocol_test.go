package auth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHMACProtocolSignAndVerify(t *testing.T) {
	fixedNow := time.Unix(1770000000, 0).UTC()
	keys := map[string]string{
		"k1": "super-secret-direction1-key-0001",
		"k2": "super-secret-direction1-key-0002",
	}

	signer, err := NewSigner("k2", keys["k2"])
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.SetClock(func() time.Time { return fixedNow })

	verifier, err := NewVerifier(keys, 60*time.Second, 1000)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	verifier.SetClock(func() time.Time { return fixedNow })

	body := []byte(`{"version":"v1","provider":"mock"}`)
	req, err := http.NewRequest(http.MethodPost, "http://numan-payment:8080/internal/payment/v1/checkouts", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if err := signer.SignRequest(req, body); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}

	kid, authErr := verifier.VerifyRequest(req, body)
	if authErr != nil {
		t.Fatalf("VerifyRequest failed: %v", authErr)
	}
	if kid != "k2" {
		t.Fatalf("expected kid k2, got %q", kid)
	}

	// Replaying the exact same signed request MUST fail with nonce_replayed.
	_, authErr = verifier.VerifyRequest(req, body)
	if authErr == nil || authErr.Reason != "nonce_replayed" || authErr.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("expected nonce_replayed 401, got %+v", authErr)
	}
}

func TestHMACProtocolZeroClockSkewSubsecond(t *testing.T) {
	subsecNow := time.Unix(1770000000, 750_000_000).UTC()
	keys := map[string]string{"k1": "super-secret-direction1-key-0001"}
	signer, err := NewSigner("k1", keys["k1"])
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.SetClock(func() time.Time { return subsecNow })

	verifier, err := NewVerifier(keys, 0, 100)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	verifier.SetClock(func() time.Time { return subsecNow })

	body := []byte(`{"ping":true}`)
	req, _ := http.NewRequest(http.MethodPost, "http://numan-payment:8080/internal/payment/v1/checkouts", bytes.NewReader(body))
	if err := signer.SignRequest(req, body); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}
	if _, authErr := verifier.VerifyRequest(req, body); authErr != nil {
		t.Fatalf("clockSkew=0 must accept request signed in same second: %+v", authErr)
	}
}

func TestHMACProtocolRejections(t *testing.T) {
	fixedNow := time.Unix(1770000000, 0).UTC()
	keys := map[string]string{"k1": "super-secret-direction1-key-0001"}
	signer, _ := NewSigner("k1", keys["k1"])
	signer.SetClock(func() time.Time { return fixedNow })

	makeSignedReq := func(method, url string, body []byte) *http.Request {
		req, _ := http.NewRequest(method, url, bytes.NewReader(body))
		if err := signer.SignRequest(req, body); err != nil {
			t.Fatalf("SignRequest: %v", err)
		}
		return req
	}

	t.Run("unknown key rejected with 401", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{}`))
		req.Header.Set(HeaderKeyID, "unknown-kid")
		_, err := v.VerifyRequest(req, []byte(`{}`))
		if err == nil || err.Reason != "unknown_key_id" || err.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("expected unknown_key_id 401, got %+v", err)
		}
	})

	t.Run("wrong protocol version rejected", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{}`))
		req.Header.Set(HeaderProtocolVersion, "v2")
		_, err := v.VerifyRequest(req, []byte(`{}`))
		if err == nil || err.Reason != "invalid_protocol_version" {
			t.Fatalf("expected invalid_protocol_version, got %+v", err)
		}
	})

	t.Run("wrong content type on POST rejected with 415", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{}`))
		req.Header.Set("Content-Type", "text/plain")
		_, err := v.VerifyRequest(req, []byte(`{}`))
		if err == nil || err.HTTPStatus != http.StatusUnsupportedMediaType {
			t.Fatalf("expected 415, got %+v", err)
		}
	})

	t.Run("clock skew exceeded rejected", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow.Add(61 * time.Second) })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{}`))
		_, err := v.VerifyRequest(req, []byte(`{}`))
		if err == nil || err.Reason != "timestamp_skew_exceeded" {
			t.Fatalf("expected timestamp_skew_exceeded, got %+v", err)
		}
	})

	t.Run("tampered body rejected", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{"a":1}`))
		_, err := v.VerifyRequest(req, []byte(`{"a":2}`))
		if err == nil || err.Reason != "body_hash_mismatch" {
			t.Fatalf("expected body_hash_mismatch, got %+v", err)
		}
	})

	t.Run("tampered path rejected", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{}`))
		req.URL.Path = "/internal/payment/v1/refunds"
		_, err := v.VerifyRequest(req, []byte(`{}`))
		if err == nil || err.Reason != "signature_mismatch" {
			t.Fatalf("expected signature_mismatch, got %+v", err)
		}
	})

	t.Run("invalid nonce rejected", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodPost, "http://svc/internal/payment/v1/checkouts", []byte(`{}`))
		req.Header.Set(HeaderNonce, "SHORT")
		_, err := v.VerifyRequest(req, []byte(`{}`))
		if err == nil || err.Reason != "invalid_nonce" {
			t.Fatalf("expected invalid_nonce, got %+v", err)
		}
	})

	t.Run("GET request without Content-Type succeeds", func(t *testing.T) {
		v, _ := NewVerifier(keys, 60*time.Second, 100)
		v.SetClock(func() time.Time { return fixedNow })
		req := makeSignedReq(http.MethodGet, "http://svc/internal/payment/v1/providers/health", nil)
		kid, err := v.VerifyRequest(req, nil)
		if err != nil || kid != "k1" {
			t.Fatalf("expected GET health verification success, got kid=%q err=%+v", kid, err)
		}
	})
}

func TestNonceStoreCapacityAndTTLEviction(t *testing.T) {
	now := time.Unix(1770000000, 0).UTC()
	ns := NewNonceStore(2, 10*time.Second)

	if err := ns.CheckAndRecord("k1:"+strings.Repeat("a", 32), now); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if err := ns.CheckAndRecord("k1:"+strings.Repeat("b", 32), now); err != nil {
		t.Fatalf("second insert: %v", err)
	}
	// Third distinct active nonce must fail closed when at capacity.
	if err := ns.CheckAndRecord("k1:"+strings.Repeat("c", 32), now.Add(1*time.Second)); err != ErrNonceStoreFull {
		t.Fatalf("expected ErrNonceStoreFull, got %v", err)
	}
	// After TTL elapses, expired entries are evicted and new inserts succeed.
	if err := ns.CheckAndRecord("k1:"+strings.Repeat("c", 32), now.Add(11*time.Second)); err != nil {
		t.Fatalf("expected insert after TTL expiry to succeed, got %v", err)
	}
	if ns.Len() != 1 {
		t.Fatalf("expected 1 active entry after eviction, got %d", ns.Len())
	}
}

func TestVerifierConcurrentReplayProtectionAndMultiReplicaModel(t *testing.T) {
	fixedNow := time.Unix(1770000000, 0).UTC()
	keys := map[string]string{
		"k1": "0123456789abcdef0123456789abcdef",
		"k2": "fedcba9876543210fedcba9876543210",
	}

	signer, err := NewSigner("k1", keys["k1"])
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.SetClock(func() time.Time { return fixedNow })
	signer.SetNonceGenerator(func() (string, error) { return strings.Repeat("a1", 16), nil })

	body := []byte(`{"idempotency_key":"idem-concurrent-1"}`)
	makeClone := func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "http://payment:8080/internal/payment/v1/refunds", strings.NewReader(string(body)))
		if err := signer.SignRequest(req, body); err != nil {
			t.Fatalf("SignRequest: %v", err)
		}
		return req
	}

	// 1. Concurrent replay on the SAME replica: synchronization barrier guarantees exactly 1 succeeds.
	replicaA, err := NewVerifier(keys, 60*time.Second, 1000)
	if err != nil {
		t.Fatalf("NewVerifier replicaA: %v", err)
	}
	replicaA.SetClock(func() time.Time { return fixedNow })

	const goroutines = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		accepted  atomic.Int32
		replayed  atomic.Int32
		otherErrs atomic.Int32
	)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := makeClone()
			<-start
			_, authErr := replicaA.VerifyRequest(req, body)
			if authErr == nil {
				accepted.Add(1)
				return
			}
			if authErr.Reason == "nonce_replayed" {
				replayed.Add(1)
				return
			}
			otherErrs.Add(1)
		}()
	}
	close(start)
	wg.Wait()

	if accepted.Load() != 1 || replayed.Load() != goroutines-1 || otherErrs.Load() != 0 {
		t.Fatalf("same-replica concurrent replay mismatch: accepted=%d replayed=%d other=%d",
			accepted.Load(), replayed.Load(), otherErrs.Load())
	}

	// 2. Multi-replica isolation model (M1): an independent stateless replicaB has its own local NonceStore,
	// confirming why Direction-1 mutating commands MUST also carry durable downstream IdempotencyKey protection,
	// while expired timestamps outside ±60s are rejected on ALL replicas regardless of local nonce state.
	replicaB, err := NewVerifier(keys, 60*time.Second, 1000)
	if err != nil {
		t.Fatalf("NewVerifier replicaB: %v", err)
	}
	replicaB.SetClock(func() time.Time { return fixedNow })
	if kid, authErr := replicaB.VerifyRequest(makeClone(), body); authErr != nil || kid != "k1" {
		t.Fatalf("expected independent replicaB to accept first-seen nonce within skew window, got kid=%q err=%+v", kid, authErr)
	}
	// Second replay on replicaB is rejected.
	if _, authErr := replicaB.VerifyRequest(makeClone(), body); authErr == nil || authErr.Reason != "nonce_replayed" {
		t.Fatalf("expected replicaB to reject second delivery as nonce_replayed, got %+v", authErr)
	}
	// Once clock moves past skew window (+61s), a brand-new replicaC rejects the intercepted request immediately.
	replicaC, _ := NewVerifier(keys, 60*time.Second, 1000)
	replicaC.SetClock(func() time.Time { return fixedNow.Add(61 * time.Second) })
	if _, authErr := replicaC.VerifyRequest(makeClone(), body); authErr == nil || authErr.Reason != "timestamp_skew_exceeded" {
		t.Fatalf("expected expired intercepted request to fail on fresh replicaC with timestamp_skew_exceeded, got %+v", authErr)
	}

	// 3. Key rotation lifecycle: k1+k2 overlap succeeds, then retiring k1 rejects k1 while k2 remains valid.
	signerK2, _ := NewSigner("k2", keys["k2"])
	signerK2.SetClock(func() time.Time { return fixedNow })
	signerK2.SetNonceGenerator(func() (string, error) { return strings.Repeat("b2", 16), nil })
	reqK2 := httptest.NewRequest(http.MethodPost, "http://payment:8080/internal/payment/v1/refunds", strings.NewReader(string(body)))
	if err := signerK2.SignRequest(reqK2, body); err != nil {
		t.Fatalf("SignRequest k2: %v", err)
	}

	rotatedVerifier, _ := NewVerifier(map[string]string{"k2": keys["k2"]}, 60*time.Second, 1000)
	rotatedVerifier.SetClock(func() time.Time { return fixedNow })
	if _, authErr := rotatedVerifier.VerifyRequest(makeClone(), body); authErr == nil || authErr.Reason != "unknown_key_id" {
		t.Fatalf("expected retired k1 to fail with unknown_key_id, got %+v", authErr)
	}
	if kid, authErr := rotatedVerifier.VerifyRequest(reqK2, body); authErr != nil || kid != "k2" {
		t.Fatalf("expected rotated k2 to succeed, got kid=%q err=%+v", kid, authErr)
	}
}
