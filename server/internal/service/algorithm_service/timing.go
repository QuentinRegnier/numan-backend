package algorithm_service

import (
	"context"
	"sync"
	"time"
)

// FeedTimingBreakdown enregistre la durée exacte de chaque étape du pipeline Feed.
// N'est alloué et renseigné que lorsqu'un appelant (benchmark / profiler) l'attache au contexte
// via WithFeedTiming : coût quasi-nul en production.
type FeedTimingBreakdown struct {
	mu sync.Mutex

	// Étapes de feed_service.GetFeed
	FeedProfileLookup time.Duration
	DistributorTotal  time.Duration
	PostHydration     time.Duration

	// Étapes internes du Distributeur / Magasinier / Panier
	ClerkCollect time.Duration
	BufferSave   time.Duration

	// Étapes internes de la Caissière (cumulées sur A/B/C en mode Force)
	CashierCalls     int
	CashierTotal     time.Duration
	CashierZScores   time.Duration
	CashierVectors   time.Duration
	CashierLSH       time.Duration
	CashierScoring   time.Duration
	CashierSimMatrix time.Duration
	CashierMMR       time.Duration
	CashierDopamine  time.Duration
	CashierFriends   time.Duration
	CashierSave      time.Duration
}

type feedTimingCtxKey struct{}

// WithFeedTiming attache un collecteur de marqueurs de latence au contexte.
func WithFeedTiming(ctx context.Context, tm *FeedTimingBreakdown) context.Context {
	if tm == nil {
		return ctx
	}
	return context.WithValue(ctx, feedTimingCtxKey{}, tm)
}

// WithoutFeedTiming détache le collecteur de latence du contexte (utilisé par les goroutines
// de pré-chauffage asynchrone afin de ne pas polluer les métriques de la requête synchrone).
func WithoutFeedTiming(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithValue(ctx, feedTimingCtxKey{}, (*FeedTimingBreakdown)(nil))
}

// FeedTimingFromContext retourne le collecteur de latence attaché au contexte, ou nil en production.
func FeedTimingFromContext(ctx context.Context) *FeedTimingBreakdown {
	if ctx == nil {
		return nil
	}
	tm, _ := ctx.Value(feedTimingCtxKey{}).(*FeedTimingBreakdown)
	return tm
}

func (tm *FeedTimingBreakdown) Record(fn func(*FeedTimingBreakdown)) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	fn(tm)
	tm.mu.Unlock()
}
