package sync_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// InteractionEvent représente un événement ordonné du journal d'interactions NL-7.
// Utilise une structure par valeur pure (zéro pointeur manuel, zéro unsafe).
// PostID est encodé en chaîne décimale côté JSON (`json:",string"`) pour préserver
// exactement les 64 bits Snowflake dans JavaScript / IndexedDB (Flutter Web).
type InteractionEvent struct {
	UserID           int64  `json:"user_id,omitempty" bson:"user_id"`
	Rev              int64  `json:"rev" bson:"rev"`
	Op               string `json:"op" bson:"op_name"`
	OpCode           int16  `json:"op_code,omitempty" bson:"op"`
	PostID           int64  `json:"post_id,string" bson:"post_id"`
	OccurredAtMs     int64  `json:"occurred_at_ms" bson:"occurred_at_ms"`
	ClientMutationID string `json:"client_mutation_id,omitempty" bson:"client_mutation_id,omitempty"`
}

// InteractionMutationResponse est retourné après toute mutation like / save réussie (NL-7).
type InteractionMutationResponse struct {
	Success         bool   `json:"success"`
	InteractionsRev int64  `json:"interactions_rev"`
	Operation       string `json:"operation"`
	PostID          int64  `json:"post_id,string"`
	Replayed        bool   `json:"replayed,omitempty"`
}

// InteractionDeltaInput représente une demande de synchronisation incrémentale NL-7.
type InteractionDeltaInput struct {
	AfterRev  int64  `json:"after_rev" binding:"min=0"`
	TargetRev int64  `json:"target_rev" binding:"min=0"`
	Limit     int    `json:"limit" binding:"omitempty,min=1,max=1000"`
	DeviceID  string `json:"device_id,omitempty"`
}

func (in *InteractionDeltaInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de synchronisation d'interactions nul.", nil)
	}
	if in.AfterRev < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "after_rev ne peut pas être négatif.", nil)
	}
	if in.TargetRev < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "target_rev ne peut pas être négatif.", nil)
	}
	if in.TargetRev > 0 && in.TargetRev < in.AfterRev {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "target_rev doit être supérieur ou égal à after_rev.", nil)
	}
	if in.Limit < 0 || in.Limit > variables.InteractionDeltaMaxPageSize {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite de page est invalide.", nil)
	}
	return nil
}

// InteractionDeltaOutput retourne une plage contiguë d'événements vérifiée ou indique un snapshot obligatoire.
type InteractionDeltaOutput struct {
	Success          bool               `json:"success"`
	FromRev          int64              `json:"from_rev"`
	ToRev            int64              `json:"to_rev"`
	TargetRev        int64              `json:"target_rev"`
	HasMore          bool               `json:"has_more"`
	SnapshotRequired bool               `json:"snapshot_required,omitempty"`
	SourcesUsed      []string           `json:"sources_used,omitempty"`
	Events           []InteractionEvent `json:"events"`
}

// InteractionAckInput confirme la dernière révision durablement appliquée par un appareil.
type InteractionAckInput struct {
	DeviceID   string `json:"device_id" binding:"required"`
	AppliedRev int64  `json:"applied_rev" binding:"min=0"`
}

func (in *InteractionAckInput) Validate() error {
	if in == nil || in.DeviceID == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "device_id est requis.", nil)
	}
	if in.AppliedRev < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "applied_rev ne peut pas être négatif.", nil)
	}
	return nil
}

// InteractionAckOutput retourne l'état confirmé du curseur pour cet appareil uniquement.
type InteractionAckOutput struct {
	Success      bool   `json:"success"`
	DeviceID     string `json:"device_id"`
	LastAckedRev int64  `json:"last_acked_rev"`
	Invalidated  bool   `json:"invalidated"`
}

// InteractionSnapshotRequestInput déclenche la création d'un snapshot (direct A ou async C).
type InteractionSnapshotRequestInput struct {
	DeviceID string `json:"device_id,omitempty"`
}

// InteractionSnapshotMeta décrit l'état et la révision d'un snapshot.
type InteractionSnapshotMeta struct {
	SnapshotID  int64  `json:"snapshot_id,string"`
	BaseRev     int64  `json:"base_rev"`
	Mode        string `json:"mode"`
	Status      string `json:"status"`
	TotalLikes  int    `json:"total_likes"`
	TotalSaved  int    `json:"total_saved"`
	CreatedAtMs int64  `json:"created_at_ms"`
	ExpiresAtMs int64  `json:"expires_at_ms"`
}

// InteractionSnapshotStatusInput demande le statut d'une tâche de snapshot asynchrone.
type InteractionSnapshotStatusInput struct {
	SnapshotID int64 `json:"snapshot_id,string" binding:"required"`
}

// InteractionSnapshotDownloadInput demande une page d'un snapshot prêt.
type InteractionSnapshotDownloadInput struct {
	SnapshotID int64  `json:"snapshot_id,string" binding:"required"`
	Kind       string `json:"kind"` // "likes" ou "saved"
	Offset     int    `json:"offset"`
	Limit      int    `json:"limit"`
}

// InteractionSavedSnapshotItem représente un favori dans un snapshot (identifiant Snowflake 64 bits exact).
type InteractionSavedSnapshotItem struct {
	PostID    int64 `json:"post_id,string"`
	SavedAtMs int64 `json:"saved_at_ms"`
}

// InteractionSnapshotPageOutput retourne une page d'un snapshot cohérent à base_rev.
type InteractionSnapshotPageOutput struct {
	SnapshotID int64                          `json:"snapshot_id,string"`
	BaseRev    int64                          `json:"base_rev"`
	Kind       string                         `json:"kind"`
	Offset     int                            `json:"offset"`
	HasMore    bool                           `json:"has_more"`
	LikedIDs   []string                       `json:"liked_ids,omitempty"`
	SavedItems []InteractionSavedSnapshotItem `json:"saved_items,omitempty"`
}

// InteractionDeviceInput identifie un appareil pour l'enregistrement ou l'invalidation de son curseur.
type InteractionDeviceInput struct {
	DeviceID string `json:"device_id" binding:"required"`
}

func (in *InteractionDeviceInput) Validate() error {
	if in == nil || in.DeviceID == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "device_id est requis.", nil)
	}
	return nil
}
