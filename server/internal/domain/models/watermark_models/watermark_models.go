package watermark_models

import (
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

const (
	SchemaVersionV1 = 1

	// MaxWatermarkID61Bit is the inclusive upper bound for BCH5-compatible 61-bit watermark IDs (2^61 - 1).
	MaxWatermarkID61Bit = int64((1 << 61) - 1)

	ContextTypeAvatar       = int16(0)
	ContextTypePost         = int16(1)
	ContextTypeConversation = int16(2)

	DeliveryStatusResolved = int16(1)
	DeliveryStatusRendered = int16(2)
	DeliveryStatusFailed   = int16(3)

	MaxLeaseBlockSize   = int64(1_000_000)
	DefaultLeaseTTLSecs = int64(3600)
	MaxLeaseTTLSecs     = int64(86400)
)

// AllocateLeaseInput models POST /internal/watermark/v1/id-leases.
type AllocateLeaseInput struct {
	SchemaVersion int    `json:"schema_version"`
	RequestID     string `json:"request_id"`
	DatacenterID  string `json:"datacenter_id"`
	BlockSize     int64  `json:"block_size"`
	TTLSeconds    int64  `json:"ttl_seconds,omitempty"`
}

func (in *AllocateLeaseInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La requête d'allocation de bail watermark est nulle.", nil)
	}
	if in.SchemaVersion != SchemaVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Version de schéma watermark non supportée.", nil)
	}
	if len(strings.TrimSpace(in.RequestID)) < 8 || len(in.RequestID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "request_id invalide.", nil)
	}
	if strings.TrimSpace(in.DatacenterID) == "" || len(in.DatacenterID) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "datacenter_id obligatoire.", nil)
	}
	if in.BlockSize <= 0 || in.BlockSize > MaxLeaseBlockSize {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "block_size hors bornes autorisées (1..1000000).", nil)
	}
	if in.TTLSeconds < 0 || in.TTLSeconds > MaxLeaseTTLSecs {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ttl_seconds hors bornes autorisées.", nil)
	}
	return nil
}

// LeaseOutput models the response of POST /internal/watermark/v1/id-leases.
type LeaseOutput struct {
	LeaseID      string `json:"lease_id"`
	DatacenterID string `json:"datacenter_id"`
	StartID      int64  `json:"start_id"`
	EndID        int64  `json:"end_id"`
	IssuedAt     string `json:"issued_at"`
	ExpiresAt    string `json:"expires_at"`
}

// ResolveDeliveryInput models POST /internal/watermark/v1/resolve.
type ResolveDeliveryInput struct {
	SchemaVersion        int    `json:"schema_version"`
	RequestID            string `json:"request_id"`
	DatacenterID         string `json:"datacenter_id"`
	CandidateWatermarkID int64  `json:"candidate_watermark_id"`
	MediaID              int64  `json:"media_id"`
	MediaVersionOrETag   string `json:"media_version_or_etag"`
	AuthorID             int64  `json:"author_id"`
	RecipientID          int64  `json:"recipient_id"`
	ContextType          int16  `json:"context_type"`
	ContextID            int64  `json:"context_id"`
	IdempotencyKey       string `json:"idempotency_key"`
	IssuedAtMs           int64  `json:"issued_at_ms"`
}

func (in *ResolveDeliveryInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La requête de résolution watermark est nulle.", nil)
	}
	if in.SchemaVersion != SchemaVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Version de schéma watermark non supportée.", nil)
	}
	if len(strings.TrimSpace(in.RequestID)) < 8 || len(in.RequestID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "request_id invalide.", nil)
	}
	if strings.TrimSpace(in.DatacenterID) == "" || len(in.DatacenterID) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "datacenter_id obligatoire.", nil)
	}
	if in.CandidateWatermarkID <= 0 || in.CandidateWatermarkID > MaxWatermarkID61Bit {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "candidate_watermark_id hors plage 61 bits.", nil)
	}
	if in.MediaID <= 0 || in.AuthorID <= 0 || in.RecipientID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "media_id, author_id et recipient_id doivent être positifs.", nil)
	}
	if strings.TrimSpace(in.MediaVersionOrETag) == "" || len(in.MediaVersionOrETag) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "media_version_or_etag obligatoire (<= 128 caractères).", nil)
	}
	if in.ContextType != ContextTypeAvatar && in.ContextType != ContextTypePost && in.ContextType != ContextTypeConversation {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "context_type invalide.", nil)
	}
	if in.ContextID < 0 || (in.ContextType != ContextTypeAvatar && in.ContextID == 0) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "context_id invalide pour le context_type.", nil)
	}
	if len(strings.TrimSpace(in.IdempotencyKey)) < 4 || len(in.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "idempotency_key invalide.", nil)
	}
	if in.IssuedAtMs < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "issued_at_ms négatif.", nil)
	}
	return nil
}

// ResolveDeliveryOutput models the authoritative response of POST /internal/watermark/v1/resolve.
type ResolveDeliveryOutput struct {
	WatermarkID        int64  `json:"watermark_id"`
	MediaID            int64  `json:"media_id"`
	MediaVersionOrETag string `json:"media_version_or_etag"`
	AuthorID           int64  `json:"author_id"`
	RecipientID        int64  `json:"recipient_id"`
	ContextType        int16  `json:"context_type"`
	ContextID          int64  `json:"context_id"`
	Status             int16  `json:"status"`
	DatacenterID       string `json:"datacenter_id"`
	CreatedNew         bool   `json:"created_new"`
}

// RenderEventInput models POST /internal/watermark/v1/render-events.
type RenderEventInput struct {
	SchemaVersion int    `json:"schema_version"`
	RequestID     string `json:"request_id"`
	DatacenterID  string `json:"datacenter_id"`
	WatermarkID   int64  `json:"watermark_id"`
	MediaID       int64  `json:"media_id"`
	RecipientID   int64  `json:"recipient_id"`
	RenderedAtMs  int64  `json:"rendered_at_ms"`
	DurationMs    int32  `json:"duration_ms"`
	Status        int16  `json:"status"`
	ErrorCode     string `json:"error_code,omitempty"`
}

func (in *RenderEventInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'événement de rendu watermark est nul.", nil)
	}
	if in.SchemaVersion != SchemaVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Version de schéma watermark non supportée.", nil)
	}
	if len(strings.TrimSpace(in.RequestID)) < 8 || len(in.RequestID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "request_id invalide.", nil)
	}
	if strings.TrimSpace(in.DatacenterID) == "" || len(in.DatacenterID) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "datacenter_id obligatoire.", nil)
	}
	if in.WatermarkID <= 0 || in.WatermarkID > MaxWatermarkID61Bit {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "watermark_id hors plage 61 bits.", nil)
	}
	if in.Status != DeliveryStatusRendered && in.Status != DeliveryStatusFailed {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "status de rendu invalide (2=rendered, 3=failed).", nil)
	}
	if in.DurationMs < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "duration_ms négatif.", nil)
	}
	if len(in.ErrorCode) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "error_code trop long.", nil)
	}
	return nil
}

// RenderEventOutput models the response of POST /internal/watermark/v1/render-events.
type RenderEventOutput struct {
	Accepted  bool  `json:"accepted"`
	Duplicate bool  `json:"duplicate,omitempty"`
	Queued    bool  `json:"queued"`
}

// WatermarkDeliveryRenderEventPayload is the explicit versioned payload placed in Redis QueueDB
// under redis.EntityWatermarkDelivery for asynchronous batch updates in Postgres.
type WatermarkDeliveryRenderEventPayload struct {
	SchemaVersion int    `json:"schema_version"`
	WatermarkID   int64  `json:"watermark_id"`
	MediaID       int64  `json:"media_id"`
	RecipientID   int64  `json:"recipient_id"`
	DatacenterID  string `json:"datacenter_id"`
	RenderedAtMs  int64  `json:"rendered_at_ms"`
	DurationMs    int32  `json:"duration_ms"`
	Status        int16  `json:"status"`
	ErrorCode     string `json:"error_code,omitempty"`
}

func (p *WatermarkDeliveryRenderEventPayload) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload render event watermark nul.", nil)
	}
	if p.SchemaVersion != SchemaVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Version de schéma payload watermark non supportée.", nil)
	}
	if p.WatermarkID <= 0 || p.WatermarkID > MaxWatermarkID61Bit {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "watermark_id hors plage 61 bits.", nil)
	}
	if p.Status != DeliveryStatusRendered && p.Status != DeliveryStatusFailed {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "status invalide.", nil)
	}
	return nil
}

// WatermarkDeliveryRecord represents a full authoritative row from content.watermark_deliveries.
type WatermarkDeliveryRecord struct {
	WatermarkID        int64  `json:"watermark_id"`
	MediaID            int64  `json:"media_id"`
	MediaVersionOrETag string `json:"media_version_or_etag"`
	AuthorID           int64  `json:"author_id"`
	RecipientID        int64  `json:"recipient_id"`
	ContextType        int16  `json:"context_type"`
	ContextID          int64  `json:"context_id"`
	IdempotencyKey     string `json:"idempotency_key"`
	IssuedAtMs         int64  `json:"issued_at_ms"`
	RenderedAtMs       int64  `json:"rendered_at_ms"`
	Status             int16  `json:"status"`
	DatacenterID       string `json:"datacenter_id"`
	RenderCount        int64  `json:"render_count"`
	UpdatedAtMs        int64  `json:"updated_at_ms"`
}
