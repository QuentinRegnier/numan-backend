package admin_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cluster_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetClusterTopologyHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))
	b.Setenv("DATACENTER_ID", "fr-par")

	stop := cluster_service.StartNodeHeartbeat(context.Background(), cluster_service.NodeHeartbeatConfig{
		Datacenter:        "fr-par",
		Role:              "api_node",
		NodeID:            1,
		Hostname:          "api-1",
		HeartbeatInterval: time.Second,
		NodeTTL:           10 * time.Second,
	}, nil)
	b.Cleanup(stop)

	r := gin.New()
	r.GET("/admin/cluster/topology", admin_handlers.GetClusterTopologyHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodGet, "/admin/cluster/topology", nil)
	}
}
