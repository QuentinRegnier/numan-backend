package user_settings_models

import "github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"

type UpdatePrivacyInput struct {
	ProfileVisibility      int  `json:"profile_visibility" binding:"oneof=0 1 2"`
	PostVisibilityDefault  int  `json:"post_visibility_default" binding:"oneof=0 1 2"`   // 0: Public, 1: Abonnés, 2: Amis (Mode 3 Privé rejeté)
	ConversationPermission int  `json:"conversation_permission" binding:"oneof=0 1 2 3"` // 3 = Personne
	AddGroupPermission     int  `json:"add_group_permission" binding:"oneof=0 1 2"`      // 0=All, 1=Amis, 2=Personne
	AllowTagging           int  `json:"allow_tagging" binding:"oneof=0 1 2 3"`
	AllowMentions          int  `json:"allow_mentions" binding:"oneof=0 1 2 3"`
	ShowOnlineStatus       bool `json:"show_online_status"`
	SendReadReceipts       bool `json:"send_read_receipts"` // NOUVEAU
	SearchByEmailPhone     bool `json:"search_by_email_phone"`
	ShowLocation           bool `json:"show_location"`
	HideConnections        int  `json:"hide_connections" binding:"oneof=0 1 2 3"` // NOUVEAU
}

// Validate vérifie l'ensemble des règles de confidentialité.
func (p *UpdatePrivacyInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload est nul.", nil)
	}
	settings := PrivacySettings{
		ProfileVisibility:      p.ProfileVisibility,
		PostVisibilityDefault:  p.PostVisibilityDefault,
		ConversationPermission: p.ConversationPermission,
		AddGroupPermission:     p.AddGroupPermission,
		AllowTagging:           p.AllowTagging,
		AllowMentions:          p.AllowMentions,
		ShowOnlineStatus:       p.ShowOnlineStatus,
		SendReadReceipts:       p.SendReadReceipts,
		SearchByEmailPhone:     p.SearchByEmailPhone,
		ShowLocation:           p.ShowLocation,
		HideConnections:        p.HideConnections,
	}
	return settings.Validate()
}

type UpdatePrivacyOutput struct {
	UserSettingsUpdateAt int64 `json:"user_settings_update_at"`
}
