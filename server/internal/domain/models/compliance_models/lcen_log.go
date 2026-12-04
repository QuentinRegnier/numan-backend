package compliance_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// LCEN Activity Log action_type constants (Décret 2021-1362 art. 4).
const (
	LCENActionLogin              int16 = 1
	LCENActionLogout             int16 = 2
	LCENActionCreate             int16 = 3
	LCENActionUpdate             int16 = 4
	LCENActionDelete             int16 = 5
	LCENActionAccountClose       int16 = 6
	LCENActionModerationTakedown int16 = 7
)

// LCEN Activity Log entity_type constants.
const (
	LCENEntityUser         int16 = 1
	LCENEntitySession      int16 = 2
	LCENEntityPost         int16 = 3
	LCENEntityComment      int16 = 4
	LCENEntityMedia        int16 = 5
	LCENEntityMessage      int16 = 6
	LCENEntityConversation int16 = 7
	LCENEntityPOI          int16 = 8
	LCENEntityPOIReview    int16 = 9
	LCENEntityArticle      int16 = 10
	LCENEntityReport       int16 = 11
	LCENEntityLegalHold    int16 = 12
)

// LCENActivityLogPayload represents one technical activity log persisted asynchronously
// into PostgreSQL compliance.lcen_activity_logs (NEVER written to Redis L1, Mongo L2, or MinIO/S3).
type LCENActivityLogPayload struct {
	ID            int64  `json:"id"`
	UserID        int64  `json:"user_id"`
	SessionID     int64  `json:"session_id,omitempty"`
	IPAddr        string `json:"ip_addr"`
	SourcePort    int    `json:"source_port"`
	ActionType    int16  `json:"action_type"`
	EntityType    int16  `json:"entity_type"`
	EntityID      int64  `json:"entity_id"`
	UserAgentHash string `json:"user_agent_hash,omitempty"`
	OccurredAt    int64  `json:"occurred_at"`
}

// Validate enforces payload invariants before queueing or persisting an LCEN technical log.
func (p *LCENActivityLogPayload) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload LCEN log manquant", nil)
	}
	if p.ID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ID LCEN log invalide", nil)
	}
	if p.ActionType < LCENActionLogin || p.ActionType > LCENActionModerationTakedown {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type d'action LCEN invalide", nil)
	}
	if p.EntityType < LCENEntityUser || p.EntityType > LCENEntityLegalHold {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type d'entité LCEN invalide", nil)
	}
	if p.SourcePort < 0 || p.SourcePort > 65535 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Port source LCEN invalide", nil)
	}
	if p.OccurredAt <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Horodatage LCEN invalide", nil)
	}
	p.IPAddr = NormalizeClientIP(p.IPAddr)
	return nil
}
