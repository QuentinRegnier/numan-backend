package billing_handlers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockPriceCatalogFacade struct {
	lastActorID  int64
	createFn     func(ctx context.Context, actorID int64, req billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error)
	getFn        func(ctx context.Context, actorID int64, req billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error)
	updateFn     func(ctx context.Context, actorID int64, req billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error)
	deactivateFn func(ctx context.Context, actorID int64, req billing_models.AdminDeactivatePriceRequest) (billing_models.PriceRecord, error)
	listFn       func(ctx context.Context, actorID int64, req billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error)
}

func (m *mockPriceCatalogFacade) AdminCreatePrice(ctx context.Context, actorID int64, req billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error) {
	m.lastActorID = actorID
	if m.createFn != nil {
		return m.createFn(ctx, actorID, req)
	}
	return billing_models.PriceRecord{ID: uuid.NewString(), Name: req.Name, PriceType: req.PriceType, Active: true, AmountEURMinor: req.AmountEURMinor, Version: 1, CreatedByUserID: actorID}, nil
}

func (m *mockPriceCatalogFacade) AdminGetPrice(ctx context.Context, actorID int64, req billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error) {
	m.lastActorID = actorID
	if m.getFn != nil {
		return m.getFn(ctx, actorID, req)
	}
	return billing_models.AdminPriceResponse{Price: billing_models.PriceRecord{ID: req.PriceID, Active: true, AmountEURMinor: 999, Version: 1}}, nil
}

func (m *mockPriceCatalogFacade) AdminUpdatePrice(ctx context.Context, actorID int64, req billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error) {
	m.lastActorID = actorID
	if m.updateFn != nil {
		return m.updateFn(ctx, actorID, req)
	}
	return billing_models.PriceRecord{ID: req.PriceID, Name: req.Name, Version: req.ExpectedVersion + 1, UpdatedByUserID: actorID}, nil
}

func (m *mockPriceCatalogFacade) AdminDeactivatePrice(ctx context.Context, actorID int64, req billing_models.AdminDeactivatePriceRequest) (billing_models.PriceRecord, error) {
	m.lastActorID = actorID
	if m.deactivateFn != nil {
		return m.deactivateFn(ctx, actorID, req)
	}
	return billing_models.PriceRecord{ID: req.PriceID, Active: false, Version: 2, UpdatedByUserID: actorID}, nil
}

func (m *mockPriceCatalogFacade) AdminListPrices(ctx context.Context, actorID int64, req billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error) {
	m.lastActorID = actorID
	if m.listFn != nil {
		return m.listFn(ctx, actorID, req)
	}
	return billing_models.AdminListPricesResponse{Prices: []billing_models.PriceRecord{}, Count: 0}, nil
}

func TestAdminPriceHandlers_AuthStatusCodesAndContextIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { SetPriceCatalogFacade(nil) })

	validUUID := uuid.NewString()

	t.Run("unauthenticated_returns_401_never_403", func(t *testing.T) {
		SetPriceCatalogFacade(&mockPriceCatalogFacade{})
		r := gin.New()
		r.POST("/admin/billing/prices/create", AdminCreatePriceHandler)
		req := httptest.NewRequest(http.MethodPost, "/admin/billing/prices/create", bytes.NewBufferString(`{"name":"Test","price_type":"one_time","amount_eur_minor":500}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("validation_errors_return_400_or_422_never_403", func(t *testing.T) {
		SetPriceCatalogFacade(&mockPriceCatalogFacade{})
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("userID", int64(9001)); c.Next() })
		r.POST("/admin/billing/prices/create", AdminCreatePriceHandler)

		// Invalid JSON -> 400
		reqBadJSON := httptest.NewRequest(http.MethodPost, "/admin/billing/prices/create", bytes.NewBufferString(`{broken`))
		w1 := httptest.NewRecorder()
		r.ServeHTTP(w1, reqBadJSON)
		assert.Equal(t, http.StatusBadRequest, w1.Code)

		// One-time with billing_interval -> 422
		reqBadInterval := httptest.NewRequest(http.MethodPost, "/admin/billing/prices/create", bytes.NewBufferString(`{"name":"Bad","price_type":"one_time","billing_interval":"month","billing_interval_count":1,"amount_eur_minor":500}`))
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, reqBadInterval)
		assert.Equal(t, http.StatusUnprocessableEntity, w2.Code)
	})

	t.Run("admin_identity_comes_from_context_not_body_and_handles_201_403_404_409_500", func(t *testing.T) {
		mock := &mockPriceCatalogFacade{}
		SetPriceCatalogFacade(mock)

		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("userID", int64(7777)); c.Next() })
		r.POST("/admin/billing/prices/create", AdminCreatePriceHandler)
		r.POST("/admin/billing/prices/get", AdminGetPriceHandler)
		r.PUT("/admin/billing/prices/update", AdminUpdatePriceHandler)
		r.POST("/admin/billing/prices/deactivate", AdminDeactivatePriceHandler)
		r.POST("/admin/billing/prices/list", AdminListPricesHandler)

		// Create -> 201 Created, actor resolved strictly from context (7777) even if BOTH body AND query params try to spoof admin identity!
		reqCreate := httptest.NewRequest(http.MethodPost, "/admin/billing/prices/create?actor_user_id=1&admin_id=2&created_by_user_id=3", bytes.NewBufferString(`{"actor_user_id":1,"admin_id":2,"created_by_user_id":3,"name":"Gold","price_type":"subscription","billing_interval":"month","billing_interval_count":1,"amount_eur_minor":999,"auto_convert":true}`))
		wCreate := httptest.NewRecorder()
		r.ServeHTTP(wCreate, reqCreate)
		require.Equal(t, http.StatusCreated, wCreate.Code)
		assert.Equal(t, int64(7777), mock.lastActorID)

		// 403 Forbidden from service permission guard
		mock.createFn = func(context.Context, int64, billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error) {
			return billing_models.PriceRecord{}, numan_error.NewForbidden(numan_error.CodeForbidden, "missing permission", nil)
		}
		wForb := httptest.NewRecorder()
		r.ServeHTTP(wForb, httptest.NewRequest(http.MethodPost, "/admin/billing/prices/create", bytes.NewBufferString(`{"name":"Gold","price_type":"one_time","amount_eur_minor":500}`)))
		assert.Equal(t, http.StatusForbidden, wForb.Code)

		// 404 Not Found on get
		mock.getFn = func(context.Context, int64, billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error) {
			return billing_models.AdminPriceResponse{}, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		}
		wNF := httptest.NewRecorder()
		r.ServeHTTP(wNF, httptest.NewRequest(http.MethodPost, "/admin/billing/prices/get", bytes.NewBufferString(`{"price_id":"`+validUUID+`"}`)))
		assert.Equal(t, http.StatusNotFound, wNF.Code)

		// 409 Conflict on update version drift
		mock.updateFn = func(context.Context, int64, billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error) {
			return billing_models.PriceRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "version drift", nil)
		}
		wConf := httptest.NewRecorder()
		r.ServeHTTP(wConf, httptest.NewRequest(http.MethodPut, "/admin/billing/prices/update", bytes.NewBufferString(`{"price_id":"`+validUUID+`","expected_version":1,"name":"Gold","price_type":"one_time","amount_eur_minor":500}`)))
		assert.Equal(t, http.StatusConflict, wConf.Code)

		// 500 Internal Server Error on list failure
		mock.listFn = func(context.Context, int64, billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error) {
			return billing_models.AdminListPricesResponse{}, numan_error.NewInternal(numan_error.New("db error"))
		}
		w500 := httptest.NewRecorder()
		r.ServeHTTP(w500, httptest.NewRequest(http.MethodPost, "/admin/billing/prices/list", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusInternalServerError, w500.Code)

		// 200 OK on deactivate
		wDeact := httptest.NewRecorder()
		r.ServeHTTP(wDeact, httptest.NewRequest(http.MethodPost, "/admin/billing/prices/deactivate", bytes.NewBufferString(`{"price_id":"`+validUUID+`","reason":"retired"}`)))
		assert.Equal(t, http.StatusOK, wDeact.Code)
	})
}
