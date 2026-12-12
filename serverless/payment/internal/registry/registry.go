// Package registry provides a lock-free read, concurrency-safe GatewayRegistry
// backed by atomic.Pointer so the active payment provider can be hot-swapped
// without disrupting legacy providers still servicing in-flight webhooks,
// cancellations, refunds, or reconciliation queries.
package registry

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/gateway"
)

var (
	// ErrProviderNotRegistered indicates the requested provider is not enabled in the registry.
	ErrProviderNotRegistered = errors.New("payment provider not registered")
	// ErrEmptyRegistry indicates an attempt to initialize or swap to an empty provider map.
	ErrEmptyRegistry = errors.New("gateway registry requires at least one provider")
)

type registrySnapshot struct {
	activeName string
	gateways   map[string]gateway.PaymentGateway
}

// GatewayRegistry manages all enabled PaymentGateway instances with atomic snapshot swaps.
type GatewayRegistry struct {
	mu       sync.Mutex // serializes writers (SwitchActive / SwapSnapshot) while readers remain lock-free
	snapshot atomic.Pointer[registrySnapshot]
}

// NewGatewayRegistry constructs an immutable initial snapshot and validates activeName is present.
func NewGatewayRegistry(activeName string, gateways map[string]gateway.PaymentGateway) (*GatewayRegistry, error) {
	snap, err := buildSnapshot(activeName, gateways)
	if err != nil {
		return nil, err
	}
	r := &GatewayRegistry{}
	r.snapshot.Store(snap)
	return r, nil
}

// Active returns the currently active PaymentGateway used for new checkouts.
func (r *GatewayRegistry) Active() (gateway.PaymentGateway, error) {
	snap := r.snapshot.Load()
	if snap == nil {
		return nil, ErrEmptyRegistry
	}
	gw, ok := snap.gateways[snap.activeName]
	if !ok || gw == nil {
		return nil, ErrProviderNotRegistered
	}
	return gw, nil
}

// ActiveName returns the canonical name of the active provider.
func (r *GatewayRegistry) ActiveName() string {
	snap := r.snapshot.Load()
	if snap == nil {
		return ""
	}
	return snap.activeName
}

// Get retrieves any registered gateway (active OR legacy) by canonical name.
func (r *GatewayRegistry) Get(provider string) (gateway.PaymentGateway, error) {
	snap := r.snapshot.Load()
	if snap == nil {
		return nil, ErrEmptyRegistry
	}
	name := strings.ToLower(strings.TrimSpace(provider))
	gw, ok := snap.gateways[name]
	if !ok || gw == nil {
		return nil, fmt.Errorf("%w: %s", ErrProviderNotRegistered, name)
	}
	return gw, nil
}

// SwitchActive atomically changes the active provider while keeping all legacy
// providers registered so webhooks, refunds, and cancellations on old subscriptions
// continue working seamlessly.
func (r *GatewayRegistry) SwitchActive(provider string) error {
	target := strings.ToLower(strings.TrimSpace(provider))
	r.mu.Lock()
	defer r.mu.Unlock()

	cur := r.snapshot.Load()
	if cur == nil {
		return ErrEmptyRegistry
	}
	if _, ok := cur.gateways[target]; !ok {
		return fmt.Errorf("%w: %s", ErrProviderNotRegistered, target)
	}
	copied := make(map[string]gateway.PaymentGateway, len(cur.gateways))
	for k, v := range cur.gateways {
		copied[k] = v
	}
	r.snapshot.Store(&registrySnapshot{
		activeName: target,
		gateways:   copied,
	})
	return nil
}

// SwapSnapshot atomically replaces the full registry snapshot (for credential or
// secret rotation without restarting the process).
func (r *GatewayRegistry) SwapSnapshot(activeName string, gateways map[string]gateway.PaymentGateway) error {
	next, err := buildSnapshot(activeName, gateways)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapshot.Store(next)
	return nil
}

// ListEnabled returns a sorted list of all registered provider names.
func (r *GatewayRegistry) ListEnabled() []string {
	snap := r.snapshot.Load()
	if snap == nil {
		return nil
	}
	names := make([]string, 0, len(snap.gateways))
	for k := range snap.gateways {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// HealthCheckAll concurrently probes all registered providers with a bounded timeout.
// Each map value is either "ok" or "unhealthy".
func (r *GatewayRegistry) HealthCheckAll(ctx context.Context, perProviderTimeout time.Duration) (activeName string, statuses map[string]string) {
	snap := r.snapshot.Load()
	if snap == nil {
		return "", map[string]string{}
	}
	activeName = snap.activeName
	statuses = make(map[string]string, len(snap.gateways))

	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	for name, gw := range snap.gateways {
		wg.Add(1)
		go func(pName string, pGW gateway.PaymentGateway) {
			defer wg.Done()
			status := "ok"
			defer func() {
				if rec := recover(); rec != nil {
					status = "unhealthy"
				}
				mu.Lock()
				statuses[pName] = status
				mu.Unlock()
			}()
			pCtx := ctx
			var cancel context.CancelFunc
			if perProviderTimeout > 0 {
				pCtx, cancel = context.WithTimeout(ctx, perProviderTimeout)
				defer cancel()
			}
			if err := pGW.HealthCheck(pCtx); err != nil {
				status = "unhealthy"
			}
		}(name, gw)
	}
	wg.Wait()
	return activeName, statuses
}

func buildSnapshot(activeName string, gateways map[string]gateway.PaymentGateway) (*registrySnapshot, error) {
	if len(gateways) == 0 {
		return nil, ErrEmptyRegistry
	}
	active := strings.ToLower(strings.TrimSpace(activeName))
	copied := make(map[string]gateway.PaymentGateway, len(gateways))
	for rawName, gw := range gateways {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if name == "" || gw == nil {
			return nil, fmt.Errorf("invalid gateway entry %q", rawName)
		}
		copied[name] = gw
	}
	if _, ok := copied[active]; !ok {
		return nil, fmt.Errorf("%w: active provider %q missing from gateways map", ErrProviderNotRegistered, active)
	}
	return &registrySnapshot{
		activeName: active,
		gateways:   copied,
	}, nil
}
