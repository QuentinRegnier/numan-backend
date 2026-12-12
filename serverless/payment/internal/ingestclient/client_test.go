package ingestclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
)

func TestIngestClientSignsAndVerifiesCommitAck(t *testing.T) {
	ingestSecret := "ingest-secret-direction2-00001"
	verifier, err := auth.NewVerifier(map[string]string{"ing-k1": ingestSecret}, 60*time.Second, 100)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != IngestPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if _, authErr := verifier.VerifyRequest(r, raw); authErr != nil {
			w.WriteHeader(authErr.HTTPStatus)
			return
		}
		var evt contract.CanonicalWebhookEvent
		if err := json.Unmarshal(raw, &evt); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(contract.WebhookIngestAck{
			Version:   contract.ContractVersionV1,
			EventID:   evt.EventID,
			Provider:  evt.Provider,
			Status:    contract.AckStatusProcessed,
			AppliedAt: time.Now().UTC().UnixMilli(),
		})
	}))
	defer srv.Close()

	signer, err := auth.NewSigner("ing-k1", ingestSecret)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	client, err := NewClient(srv.URL, signer, 5*time.Second, "")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	evt := contract.CanonicalWebhookEvent{
		Version:       contract.ContractVersionV1,
		EventID:       "ev_ingest_1",
		Provider:      contract.ProviderMollie,
		ExternalRefID: "tr_12345",
		EventType:     contract.EventPaymentSettled,
		AmountMinor:   1999,
		Currency:      contract.CurrencyEUR,
		OccurredAtMs:  1770000000000,
	}
	ack, err := client.ForwardEvent(context.Background(), evt)
	if err != nil {
		t.Fatalf("ForwardEvent failed: %v", err)
	}
	if ack.Status != contract.AckStatusProcessed || ack.EventID != evt.EventID {
		t.Fatalf("unexpected ack: %+v", ack)
	}
}

func TestIngestClientClassifiesTransientVsPermanentErrors(t *testing.T) {
	signer, _ := auth.NewSigner("ing-k1", "ingest-secret-direction2-00001")
	evt := contract.CanonicalWebhookEvent{
		Version:       contract.ContractVersionV1,
		EventID:       "ev_err_1",
		Provider:      contract.ProviderMock,
		ExternalRefID: "mock_pay_1",
		EventType:     contract.EventPaymentSettled,
		OccurredAtMs:  1770000000000,
	}

	t.Run("503 returns ErrTransientIngest", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		client, _ := NewClient(srv.URL, signer, 5*time.Second, "")
		_, err := client.ForwardEvent(context.Background(), evt)
		if !errors.Is(err, ErrTransientIngest) {
			t.Fatalf("expected ErrTransientIngest, got %v", err)
		}
	})

	t.Run("400 returns ErrPermanentIngest", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer srv.Close()
		client, _ := NewClient(srv.URL, signer, 5*time.Second, "")
		_, err := client.ForwardEvent(context.Background(), evt)
		if !errors.Is(err, ErrPermanentIngest) {
			t.Fatalf("expected ErrPermanentIngest, got %v", err)
		}
	})
}
