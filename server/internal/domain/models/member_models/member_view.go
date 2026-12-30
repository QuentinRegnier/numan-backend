package member_models

import "github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"

// MemberView est le DTO complet envoyé uniquement à l'utilisateur concerné (ex: son propre état membre).
type MemberView struct {
	MemberPayload
	Username          string                 `json:"username"`
	Avatar            media_models.MediaView `json:"avatar"`
	AvatarCommunityID int64                  `json:"avatar_community_id,omitempty"`
	IsOnline          bool                   `json:"is_online"`
}

// ConversationMemberSummaryDTO est le DTO spécialisé pour l'affichage d'un roster de membres (NL-11).
// Garantit ZÉRO fuite de données privées des autres membres (jamais d'unread_count, pinned, is_muted,
// last_read_message_id, frozen_message_id, trust_score ou blame_count).
type ConversationMemberSummaryDTO struct {
	MemberID          int64                  `json:"member_id"`
	ConversationID    int64                  `json:"conversation_id"`
	UserID            int64                  `json:"user_id"`
	Username          string                 `json:"username"`
	Role              int                    `json:"role"`
	JoinedAt          int64                  `json:"joined_at"`
	Avatar            media_models.MediaView `json:"avatar"`
	AvatarCommunityID int64                  `json:"avatar_community_id,omitempty"`
	IsOnline          bool                   `json:"is_online"`
}

// ConversationMemberPresenceDTO est le DTO spécialisé ultra-léger dédié à la présence temps réel (NL-11).
type ConversationMemberPresenceDTO struct {
	UserID     int64  `json:"user_id"`
	Username   string `json:"username"`
	IsOnline   bool   `json:"is_online"`
	LastSeenMs int64  `json:"last_seen_ms,omitempty"`
}

// ConversationMemberModerationDTO est le DTO spécialisé pour les listes de modération/bannis (NL-11).
// Garantit ZÉRO fuite de trust_score, moderator_trust_score, blame_count, quarantine_posts_approved ou is_online.
type ConversationMemberModerationDTO struct {
	UserID    int64                  `json:"user_id"`
	Username  string                 `json:"username"`
	FirstName string                 `json:"first_name,omitempty"`
	LastName  string                 `json:"last_name,omitempty"`
	Avatar    media_models.MediaView `json:"avatar"`
	BanDate   int64                  `json:"ban_date"`
}
