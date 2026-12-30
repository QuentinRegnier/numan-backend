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

// BillingCommerceFacade decouples paywall catalog, payment history, credit-note download,
// and generic product/order handlers from the billing service implementation.
type BillingCommerceFacade interface {
	ListPublicPrices(ctx context.Context, req billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error)
	ListUserPayments(ctx context.Context, userID int64, req billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error)
	DownloadUserCreditNotePDF(ctx context.Context, userID, creditNoteID int64) ([]byte, string, error)
	AdminUpsertProduct(ctx context.Context, actorUserID int64, req billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error)
	ListProducts(ctx context.Context, req billing_models.ListProductsRequest, publicView bool) (billing_models.ListProductsResponse, error)
	ListUserOrders(ctx context.Context, userID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error)
	ListAdminOrders(ctx context.Context, actorUserID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error)
}

var (
	commerceFacadeMu sync.RWMutex
	commerceFacade   BillingCommerceFacade
)

// SetBillingCommerceFacade registers the active BillingCommerceFacade implementation.
func SetBillingCommerceFacade(f BillingCommerceFacade) {
	commerceFacadeMu.Lock()
	commerceFacade = f
	commerceFacadeMu.Unlock()
}

func getCommerceFacade() (BillingCommerceFacade, error) {
	commerceFacadeMu.RLock()
	f := commerceFacade
	commerceFacadeMu.RUnlock()
	if f != nil {
		return f, nil
	}
	billingFacadeMu.RLock()
	bf := billingFacade
	billingFacadeMu.RUnlock()
	if cf, ok := bf.(BillingCommerceFacade); ok && cf != nil {
		return cf, nil
	}
	return nil, numan_error.NewAppError(
		http.StatusServiceUnavailable,
		numan_error.CodeServiceUnavailable,
		"Billing commerce service is not initialized.",
		nil,
	)
}

// ListPublicPricesHandler godoc
// @Summary      List customer-facing billing plans and prices
// @Description  Returns active plans/passes in the requested currency (EUR/GBP/CHF), dynamically filtered by hot-swappable policy flags (BILLING_ALLOW_ONE_OFF_PASSES, BILLING_ALLOW_AUTO_RENEW_TOGGLE).
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true  "Bearer <jwt>"
// @Param        X-Signature   header string                                 true  "Request HMAC signature"
// @Param        X-Timestamp   header string                                 true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListPublicPricesRequest false "Optional currency filter"
// @Success      200 {object} billing_models.ListPublicPricesResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /billing/prices/list [post]
func ListPublicPricesHandler(c *gin.Context) {
	if _, err := pkg.GetUserIDFromContext(c); err != nil {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentication required.", err))
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.ListPublicPricesRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for public price list.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	res, errSvc := svc.ListPublicPrices(c.Request.Context(), req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, res)
}

// ListPaymentsHandler godoc
// @Summary      List user payment history with downloadable invoice & credit-note handles
// @Description  Returns the authenticated user's paginated payment ledger (settled, pending, failed, refunded, chargeback) enriched with direct invoice and credit-note download handles.
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                             true  "Bearer <jwt>"
// @Param        X-Signature   header string                             true  "Request HMAC signature"
// @Param        X-Timestamp   header string                             true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListPaymentsRequest false "Pagination parameters"
// @Success      200 {object} billing_models.ListPaymentsResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500 {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /billing/payments/list [post]
func ListPaymentsHandler(c *gin.Context) {
	userID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentication required.", err))
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.ListPaymentsRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for payment list.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	res, errSvc := svc.ListUserPayments(c.Request.Context(), userID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, res)
}

// DownloadCreditNoteHandler godoc
// @Summary      Download an immutable credit note PDF
// @Description  Verifies ownership and SHA-256 integrity, then streams the archived PDF credit note (AVO-YYYY-XXXXXX) from the dedicated MinIO Billing Vault.
// @Tags         Billing
// @Accept       json
// @Produce      application/pdf
// @Param        Authorization header string                                   true "Bearer <jwt>"
// @Param        X-Signature   header string                                   true "Request HMAC signature"
// @Param        X-Timestamp   header string                                   true "Request Unix timestamp"
// @Param        input         body   billing_models.DownloadCreditNoteRequest true "Credit note identifier"
// @Success      200 {file}   file "PDF credit note binary"
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Not Found"
// @Failure      503 {object} numan_error.PublicErrorResponse "Vault Unavailable"
// @Router       /billing/credit-notes/download [post]
func DownloadCreditNoteHandler(c *gin.Context) {
	userID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentication required.", err))
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.DownloadCreditNoteRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for credit note download.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	pdfBytes, filename, errSvc := svc.DownloadUserCreditNotePDF(c.Request.Context(), userID, req.CreditNoteID)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, "application/pdf", pdfBytes)
}

// ListPublicProductsHandler godoc
// @Summary      List active commercial products (subscriptions, passes, digital goods, bundles)
// @Description  Returns active catalog products from billing.products, honoring hot-swappable policy flags.
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                             true  "Bearer <jwt>"
// @Param        X-Signature   header string                             true  "Request HMAC signature"
// @Param        X-Timestamp   header string                             true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListProductsRequest false "Filter and pagination"
// @Success      200 {object} billing_models.ListProductsResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Router       /billing/products/list [post]
func ListPublicProductsHandler(c *gin.Context) {
	if _, err := pkg.GetUserIDFromContext(c); err != nil {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentication required.", err))
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.ListProductsRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for product list.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	res, errSvc := svc.ListProducts(c.Request.Context(), req, true)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, res)
}

// ListUserOrdersHandler godoc
// @Summary      List authenticated user's orders and line items
// @Description  Returns paginated generic commerce orders (billing.orders + billing.order_items) owned by the authenticated user.
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                           true  "Bearer <jwt>"
// @Param        X-Signature   header string                           true  "Request HMAC signature"
// @Param        X-Timestamp   header string                           true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListOrdersRequest false "Pagination parameters"
// @Success      200 {object} billing_models.ListOrdersResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Router       /billing/orders/list [post]
func ListUserOrdersHandler(c *gin.Context) {
	userID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentication required.", err))
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.ListOrdersRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for order list.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	res, errSvc := svc.ListUserOrders(c.Request.Context(), userID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, res)
}

// AdminUpsertProductHandler godoc
// @Summary      Create or update a billing product (Admin)
// @Description  Upserts a product entry (subscription, pass, digital_good, or bundle) in billing.products by SKU.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                   true "Bearer <jwt>"
// @Param        X-Signature   header string                                   true "Request HMAC signature"
// @Param        X-Timestamp   header string                                   true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminUpsertProductRequest true "Product definition"
// @Success      200 {object} billing_models.ProductRecord
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Router       /admin/billing/products/set [post]
func AdminUpsertProductHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.AdminUpsertProductRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for product upsert.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	rec, errSvc := svc.AdminUpsertProduct(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, rec)
}

// AdminListProductsHandler godoc
// @Summary      List all billing products (Admin)
// @Description  Lists active and inactive products from billing.products with optional kind filter.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                             true  "Bearer <jwt>"
// @Param        X-Signature   header string                             true  "Request HMAC signature"
// @Param        X-Timestamp   header string                             true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListProductsRequest false "Filter and pagination"
// @Success      200 {object} billing_models.ListProductsResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Router       /admin/billing/products/list [post]
func AdminListProductsHandler(c *gin.Context) {
	if _, err := extractAuthenticatedAdminID(c); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.ListProductsRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for admin product list.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	res, errSvc := svc.ListProducts(c.Request.Context(), req, false)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, res)
}

// AdminListOrdersHandler godoc
// @Summary      List all billing orders (Admin)
// @Description  Lists paginated commerce orders and line items across all users for administrative audit.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                           true  "Bearer <jwt>"
// @Param        X-Signature   header string                           true  "Request HMAC signature"
// @Param        X-Timestamp   header string                           true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListOrdersRequest false "Pagination parameters"
// @Success      200 {object} billing_models.ListOrdersResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Router       /admin/billing/orders/list [post]
func AdminListOrdersHandler(c *gin.Context) {
	adminID, err := extractAuthenticatedAdminID(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	svc, err := getCommerceFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var req billing_models.ListOrdersRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for admin order list.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}
	res, errSvc := svc.ListAdminOrders(c.Request.Context(), adminID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, res)
}
