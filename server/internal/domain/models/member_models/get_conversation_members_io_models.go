package member_models

import "github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"

const (
	// GetConversationMembersDefaultLimit : taille UX initiale pour un tiroir de membres (NL-11).
	GetConversationMembersDefaultLimit = 30
	GetConversationMembersMaxLimit     = 100
)

// GetConversationMembersInput valide la demande du client avec pagination
type GetConversationMembersInput struct {
	ConversationID int64 `json:"conversation_id" binding:"required"`
	Limit          int64 `json:"limit" binding:"omitempty,min=1,max=100"`
	Offset         int64 `json:"offset" binding:"omitempty,min=0"`
}

// Validate vérifie les paramètres de pagination pour la liste des membres.
func (p *GetConversationMembersInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload des membres de conversation est nul.", nil)
	}
	if p.ConversationID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de conversation doit être strictement positif.", nil)
	}
	if p.Limit < 0 || p.Limit > GetConversationMembersMaxLimit {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite doit être comprise entre 1 et 100.", nil)
	}
	if p.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'offset ne peut pas être négatif.", nil)
	}
	return nil
}

// GetConversationMembersOutput structure la réponse paginée avec le DTO spécialisé sans fuite privée (NL-11).
type GetConversationMembersOutput struct {
	ConversationID int64                          `json:"conversation_id"`
	ConvMembersRev int64                          `json:"conv_members_rev,omitempty"`
	Members        []ConversationMemberSummaryDTO `json:"members"`
}
