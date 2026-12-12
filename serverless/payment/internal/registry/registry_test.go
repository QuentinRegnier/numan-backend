package registry

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/gateway"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

type stubGateway struct {
	*gateway.MockGateway
	customName string
}

func (s *stubGateway) Name() string { return s.customName }

func newStub(t *testing.T, name string) *stubGateway {
	t.Helper()
	h, err := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	m, err := gateway.NewMockGateway("mock-webhook-secret-active-0001", "", h)
	if err != nil {
		t.Fatalf("NewMockGateway: %v", err)
	}
	return &stubGateway{MockGateway: m, customName: name}
}

func TestGatewayRegistrySwitchKeepsLegacyProviders(t *testing.T) {
	gc := newStub(t, contract.ProviderGoCardless)
	mo := newStub(t, contract.ProviderMollie)
	nn := newStub(t, contract.ProviderNovalnet)

	reg, err := NewGatewayRegistry(contract.ProviderGoCardless, map[string]gateway.PaymentGateway{
		contract.ProviderGoCardless: gc,
		contract.ProviderMollie:     mo,
		contract.ProviderNovalnet:   nn,
	})
	if err != nil {
		t.Fatalf("NewGatewayRegistry: %v", err)
	}

	if reg.ActiveName() != contract.ProviderGoCardless {
		t.Fatalf("expected active gocardless, got %q", reg.ActiveName())
	}

	if err := reg.SwitchActive(contract.ProviderMollie); err != nil {
		t.Fatalf("SwitchActive(mollie): %v", err)
	}
	if reg.ActiveName() != contract.ProviderMollie {
		t.Fatalf("expected active mollie, got %q", reg.ActiveName())
	}
	// Legacy provider gocardless MUST remain registered!
	if gw, err := reg.Get(contract.ProviderGoCardless); err != nil || gw.Name() != contract.ProviderGoCardless {
		t.Fatalf("expected legacy gocardless to stay registered, got %v err=%v", gw, err)
	}

	if err := reg.SwitchActive("unknown"); !errors.Is(err, ErrProviderNotRegistered) {
		t.Fatalf("expected ErrProviderNotRegistered, got %v", err)
	}

	nn.SetHealthy(false)
	active, health := reg.HealthCheckAll(context.Background(), 2*time.Second)
	if active != contract.ProviderMollie {
		t.Fatalf("expected active mollie, got %q", active)
	}
	if health[contract.ProviderGoCardless] != "ok" || health[contract.ProviderMollie] != "ok" || health[contract.ProviderNovalnet] != "unhealthy" {
		t.Fatalf("unexpected health map: %+v", health)
	}
}

func TestGatewayRegistryConcurrentReadAndSwitchRace(t *testing.T) {
	gc := newStub(t, contract.ProviderGoCardless)
	mo := newStub(t, contract.ProviderMollie)
	nn := newStub(t, contract.ProviderNovalnet)

	reg, err := NewGatewayRegistry(contract.ProviderGoCardless, map[string]gateway.PaymentGateway{
		contract.ProviderGoCardless: gc,
		contract.ProviderMollie:     mo,
		contract.ProviderNovalnet:   nn,
	})
	if err != nil {
		t.Fatalf("NewGatewayRegistry: %v", err)
	}

	providers := []string{contract.ProviderGoCardless, contract.ProviderMollie, contract.ProviderNovalnet}
	var wg sync.WaitGroup

	// 16 concurrent readers
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				gw, err := reg.Active()
				if err != nil || gw == nil {
					t.Errorf("Active() failed: %v", err)
					return
				}
				if _, err := reg.Get(providers[j%len(providers)]); err != nil {
					t.Errorf("Get() failed: %v", err)
					return
				}
				if len(reg.ListEnabled()) != 3 {
					t.Errorf("expected 3 enabled providers")
					return
				}
			}
		}()
	}

	// 4 concurrent writers switching active provider and swapping snapshots
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				target := providers[(id+j)%len(providers)]
				if j%10 == 0 {
					if err := reg.SwapSnapshot(target, map[string]gateway.PaymentGateway{
						contract.ProviderGoCardless: gc,
						contract.ProviderMollie:     mo,
						contract.ProviderNovalnet:   nn,
					}); err != nil {
						t.Errorf("SwapSnapshot failed: %v", err)
					}
				} else {
					if err := reg.SwitchActive(target); err != nil {
						t.Errorf("SwitchActive failed: %v", err)
					}
				}
			}
		}(i)
	}

	wg.Wait()
}
