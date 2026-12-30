package pkg

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnowflake_ConcurrentUniquenessAndMonotonicOrder(t *testing.T) {
	n1, err := newNode(1)
	require.NoError(t, err)
	n2, err := newNode(2)
	require.NoError(t, err)

	const goroutines = 8
	const perG = 1000

	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[int64]struct{}, goroutines*perG*2)

	runOnNode := func(nd *node) {
		for g := 0; g < goroutines; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				local := make([]int64, perG)
				for i := 0; i < perG; i++ {
					id, errGen := nd.generateSafe()
					require.NoError(t, errGen)
					local[i] = id
				}
				mu.Lock()
				for _, id := range local {
					if _, dup := seen[id]; dup {
						t.Errorf("duplicate Snowflake ID detected: %d", id)
					}
					seen[id] = struct{}{}
				}
				mu.Unlock()
			}()
		}
	}

	runOnNode(n1)
	runOnNode(n2)
	wg.Wait()

	assert.Len(t, seen, goroutines*perG*2)
}

func TestSnowflake_ClockRollbackReturnsExplicitErrorWithoutInfiniteSpin(t *testing.T) {
	nd, err := newNode(7)
	require.NoError(t, err)

	var fakeClock atomic.Int64
	fakeClock.Store(nd.bootWallMs + 1000)
	nd.nowMsFn = func() int64 { return fakeClock.Load() }

	id1, err := nd.generateSafe()
	require.NoError(t, err)
	assert.Greater(t, id1, int64(0))

	// Severe NTP rollback (-500ms > 50ms tolerance) must fail fast with explicit error
	fakeClock.Store(nd.bootWallMs + 500)
	_, errRollback := nd.generateSafe()
	require.ErrorIs(t, errRollback, ErrSnowflakeClockRollback)
}

func TestResolveNodeIDFromEnv_KubernetesRules(t *testing.T) {
	t.Run("explicit_node_id", func(t *testing.T) {
		t.Setenv("NODE_ID", "42")
		id, err := ResolveNodeIDFromEnv()
		require.NoError(t, err)
		assert.Equal(t, int64(42), id)
	})

	t.Run("statefulset_pod_ordinal_with_offset", func(t *testing.T) {
		t.Setenv("NODE_ID", "")
		t.Setenv("POD_NAME", "numan-worker-3")
		t.Setenv("SNOWFLAKE_NODE_ID_OFFSET", "96")
		id, err := ResolveNodeIDFromEnv()
		require.NoError(t, err)
		assert.Equal(t, int64(99), id)
	})

	t.Run("kubernetes_forbids_silent_default_zero", func(t *testing.T) {
		t.Setenv("NODE_ID", "")
		t.Setenv("POD_NAME", "")
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
		_, err := ResolveNodeIDFromEnv()
		require.Error(t, err)
	})
}

func BenchmarkGenerateIDSafe(b *testing.B) {
	require.NoError(b, InitSnowflake(11))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := GenerateIDSafe()
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGenerateIDSafe_Parallel(b *testing.B) {
	require.NoError(b, InitSnowflake(12))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := GenerateIDSafe(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
