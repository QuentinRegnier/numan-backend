package billing_handlers

import (
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

// PriceCatalogFacade decouples thin administrative HTTP handlers from the billing price catalog service.
type PriceCatalogFacade interface {
	AdminCreatePrice(ctx context.Context, actorUserID int64, req billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error)
	AdminGetPrice(ctx context.Context, actorUserID int64, req billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error)
	AdminUpdatePrice(ctx context.Context, actorUserID int64, req billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error)
	AdminDeactivatePrice(ctx context.Context, actorUserID int64, req billing_models.AdminDeactivatePriceRequest) (billing_models.PriceRecord, error)
	AdminListPrices(ctx context.Context, actorUserID int64, req billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error)
}

var (
	priceCatalogFacadeMu sync.RWMutex
	priceCatalogFacade   PriceCatalogFacade
)

// SetPriceCatalogFacade registers the active PriceCatalogFacade used by admin price handlers.
func SetPriceCatalogFacade(f PriceCatalogFacade) {
	priceCatalogFacadeMu.Lock()
	priceCatalogFacade = f
	priceCatalogFacadeMu.Unlock()
}

func getPriceCatalogFacade() (PriceCatalogFacade, error) {
	priceCatalogFacadeMu.RLock()
	f := priceCatalogFacade
	priceCatalogFacadeMu.RUnlock()
	if f != nil {
		return f, nil
	}
	// Fallback: if BillingFacade also implements PriceCatalogFacade, reuse it seamlessly.
	billingFacadeMu.RLock()
	bf := billingFacade
	billingFacadeMu.RUnlock()
	if pcf, ok := bf.(PriceCatalogFacade); ok && pcf != nil {
		return pcf, nil
	}
	return nil, numan_error.NewAppError(
		http.StatusServiceUnavailable,
		numan_error.CodeServiceUnavailable,
		"Billing price catalog service is not initialized.",
		nil,
	)
}

// extractAuthenticatedAdminID resolves the caller identity strictly from the authenticated Gin
// security context (NEVER from request body). Returns 401 Unauthorized when absent or invalid.
func extractAuthenticatedAdminID(c *gin.Context) (int64, error) {
	id, err := pkg.GetUserIDFromContext(c)
	if err != nil || id <= 0 {
		return 0, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentication required.", err)
	}
	return id, nil
}

// AdminCreatePriceHandler godoc
// @Summary      Create a multi-currency price catalog entry (Admin)
// @Description  Creates a durable price record in PostgreSQL billing.prices with a stable UUID, supporting manual EUR/GBP/CHF or automatic EUR->GBP/CHF conversion via Frankfurter v2, and records a transactional audit event.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true "Bearer <jwt>"
// @Param        X-Signature   header string                                 true "Request HMAC signature"
// @Param        X-Timestamp   header string                                 true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminCreatePriceRequest true "Price catalog definition"
// @Success      201 {object} billing_models.PriceRecord
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      422 {object} numan_error.PublicErrorResponse "Unprocessable Price Configuration"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/billing/prices/create [post]
func AdminCreatePriceHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getPriceCatalogFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.AdminCreatePriceRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for price creation.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	created, errSvc := svc.AdminCreatePrice(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusCreated, created)
}

// AdminGetPriceHandler godoc
// @Summary      Read a price catalog entry by UUID (Admin)
// @Description  Fetches an authoritative price record by UUID (via Redis cache -> PostgreSQL) and optionally previews its resolved commercial price in the requested currency.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                              true "Bearer <jwt>"
// @Param        X-Signature   header string                              true "Request HMAC signature"
// @Param        X-Timestamp   header string                              true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminGetPriceRequest true "Price UUID and optional currency preview"
// @Success      200 {object} billing_models.AdminPriceResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Price Not Found"
// @Failure      422 {object} numan_error.PublicErrorResponse "Currency Not Configured"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/billing/prices/get [post]
func AdminGetPriceHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getPriceCatalogFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.AdminGetPriceRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for price lookup.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	resp, errSvc := svc.AdminGetPrice(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// AdminUpdatePriceHandler godoc
// @Summary      Update a price catalog entry (Admin)
// @Description  Updates a price catalog entry with optimistic version concurrency, records an immutable audit event, and invalidates/broadcasts via Redis. Does not alter existing customer subscriptions.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true "Bearer <jwt>"
// @Param        X-Signature   header string                                 true "Request HMAC signature"
// @Param        X-Timestamp   header string                                 true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminUpdatePriceRequest true "Price update payload with expected_version"
// @Success      200 {object} billing_models.PriceRecord
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Price Not Found"
// @Failure      409 {object} numan_error.PublicErrorResponse "Version Conflict"
// @Failure      422 {object} numan_error.PublicErrorResponse "Unprocessable Price Configuration"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/billing/prices/update [put]
func AdminUpdatePriceHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getPriceCatalogFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.AdminUpdatePriceRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for price update.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	updated, errSvc := svc.AdminUpdatePrice(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, updated)
}

// AdminDeactivatePriceHandler godoc
// @Summary      Deactivate a price catalog entry (Admin)
// @Description  Marks a price inactive so it cannot be used for new purchases while preserving existing customer subscriptions and snapshots, records an audit event, and invalidates Redis caches.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                     true "Bearer <jwt>"
// @Param        X-Signature   header string                                     true "Request HMAC signature"
// @Param        X-Timestamp   header string                                     true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminDeactivatePriceRequest true "Price UUID and deactivation reason"
// @Success      200 {object} billing_models.PriceRecord
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Price Not Found"
// @Failure      409 {object} numan_error.PublicErrorResponse "Already Inactive or Version Conflict"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/billing/prices/deactivate [post]
func AdminDeactivatePriceHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getPriceCatalogFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.AdminDeactivatePriceRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for price deactivation.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	deact, errSvc := svc.AdminDeactivatePrice(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, deact)
}

// AdminListPricesHandler godoc
// @Summary      List price catalog entries (Admin)
// @Description  Lists commercial prices from PostgreSQL billing.prices with optional active/type filtering and pagination via POST JSON body.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                true  "Bearer <jwt>"
// @Param        X-Signature   header string                                true  "Request HMAC signature"
// @Param        X-Timestamp   header string                                true  "Request Unix timestamp"
// @Param        input         body   billing_models.AdminListPricesRequest false "Filtering and pagination parameters"
// @Success      200 {object} billing_models.AdminListPricesResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/billing/prices/list [post]
func AdminListPricesHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getPriceCatalogFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.AdminListPricesRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for price listing.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	resp, errSvc := svc.AdminListPrices(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}
