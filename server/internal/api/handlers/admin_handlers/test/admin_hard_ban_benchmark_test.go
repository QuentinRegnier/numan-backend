package admin_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkAdminHardBanHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))
	require.NoError(b, pkg.InitSnowflake(1))

	r := gin.New()
	r.POST("/admin/moderation/hard-ban", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.AdminHardBanHandler(c)
	})

	payload, err := json.Marshal(admin_models.AdminHardBanInput{
		TargetUserID:    7010,
		Reason:          "Violation extrême des CGU",
		CGUFeedbackNote: "Compte banni définitivement",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/hard-ban", payload)
	}
}
