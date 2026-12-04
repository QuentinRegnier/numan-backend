package admin_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPHAROSAndLegalHoldHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedis(t)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "UPDATE moderation.legal_holds") {
			return test.NewMockRows([]string{"vault_media_paths"}, [][]driver.Value{{`{}`}}), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(9001))
		c.Next()
	})
	r.POST("/admin/moderation/pharos-package", admin_handlers.GeneratePHAROSPackageHandler)
	r.POST("/admin/gdpr/legal-hold", admin_handlers.CreateLegalHoldHandler)
	r.POST("/admin/gdpr/legal-hold/release", admin_handlers.ReleaseLegalHoldHandler)

	// 1. PHAROS valid
	b1, _ := json.Marshal(moderation_models.PHAROSPackageInput{
		TargetType:    compliance_models.LegalHoldTargetPost,
		TargetID:      5001,
		LegalBasisRef: "PHAROS-2026-5001",
	})
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/admin/moderation/pharos-package", bytes.NewReader(b1))
	req1.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w1, req1)
	assert.Equal(t, http.StatusOK, w1.Code)

	// 2. Legal hold create valid
	b2, _ := json.Marshal(moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetPost,
		TargetID:   5001,
		Reason:     "Réquisition Parquet",
		CaseRef:    "REQ-2026-5001",
	})
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold", bytes.NewReader(b2))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w2, req2)
	assert.Equal(t, http.StatusOK, w2.Code)

	// 3. Legal hold release valid
	b3, _ := json.Marshal(moderation_models.ReleaseLegalHoldInput{
		HoldID:        999,
		LegalBasisRef: "MAINLEVEE-2026-5001",
	})
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold/release", bytes.NewReader(b3))
	req3.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w3, req3)
	assert.Equal(t, http.StatusOK, w3.Code)

	// 4. Missing LegalBasisRef -> 400
	bBad, _ := json.Marshal(moderation_models.ReleaseLegalHoldInput{HoldID: 999})
	wBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold/release", bytes.NewReader(bBad))
	reqBad.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wBad, reqBad)
	require.Equal(t, http.StatusBadRequest, wBad.Code)
}
