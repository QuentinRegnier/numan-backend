package realtime_models

import (
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	json "github.com/goccy/go-json"
)

// Constantes du protocole WebSocket universel Numan (NL-11).
const (
	WSSchemaVersionV1 = 1

	// Modes de transmission universels
	WSModeNotify = "notify" // Indique qu'une ressource/domaine a changé -> le client synchronise via HTTP
	WSModeData   = "data"   // Transmet directement la charge utile (ex: nouveau message privé)
	WSModeAck    = "ack"    // Confirme le résultat d'une commande WebSocket client

	// Statuts pour le mode ack
	WSStatusOK    = "ok"
	WSStatusError = "error"

	// Domaines métier canoniques
	WSDomainMessages      = "messages"
	WSDomainConversations = "conversations"
	WSDomainMembers       = "members"
	WSDomainNotifications = "notifications"
	WSDomainProfile       = "profile"
	WSDomainSettings      = "settings"
	WSDomainPermissions   = "permissions"
	WSDomainInteractions  = "interactions"
	WSDomainPresence      = "presence"
	WSDomainModeration    = "moderation"
	WSDomainBilling       = "billing"
	WSDomainSystem        = "system"

	// Événement universel d'invalidation / changement de révision multi-appareils & admin
	EventRevisionUpdated = "revision.updated"
)

// WSEnvelope est l'enveloppe JSON universelle et unique pour TOUS les messages WebSocket sortants (NL-11).
// Représentation par valeur stricte (zéro pointeur manuel évitable, zéro unsafe).
type WSEnvelope struct {
	SchemaVersion int             `json:"schema_version"`
	EventID       int64           `json:"event_id"`
	EventType     string          `json:"event_type"`
	EmittedAtMs   int64           `json:"emitted_at_ms"`
	Domain        string          `json:"domain"`
	ResourceID    int64           `json:"resource_id,omitempty"`
	Revision      int64           `json:"revision,omitempty"`
	PrevRevision  int64           `json:"prev_revision,omitempty"`
	Mode          string          `json:"mode"`
	RequestID     string          `json:"request_id,omitempty"`
	Status        string          `json:"status,omitempty"`
	ErrorCode     string          `json:"error_code,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
}

// InferDomainAndMode déduit le domaine métier et le mode de transmission par défaut
// à partir d'un nom d'événement existant afin de migrer 100% des émetteurs vers WSEnvelope.
func InferDomainAndMode(eventType string) (string, string) {
	ev := strings.ToLower(strings.TrimSpace(eventType))
	switch {
	case strings.HasPrefix(ev, "message.") || strings.Contains(ev, "message_"):
		return WSDomainMessages, WSModeData
	case strings.HasPrefix(ev, "typing.") || strings.HasPrefix(ev, "presence."):
		return WSDomainPresence, WSModeData
	case strings.HasPrefix(ev, "conversation.") || strings.Contains(ev, "conversation_"):
		return WSDomainConversations, WSModeData
	case strings.HasPrefix(ev, "member.") || strings.Contains(ev, "member_") || strings.Contains(ev, "community_request"):
		return WSDomainMembers, WSModeData
	case strings.HasPrefix(ev, "notification.") || strings.Contains(ev, "notification_"):
		return WSDomainNotifications, WSModeData
	case strings.HasPrefix(ev, "settings.") || strings.Contains(ev, "settings_"):
		return WSDomainSettings, WSModeData
	case strings.HasPrefix(ev, "profile.") || strings.Contains(ev, "profile_"):
		return WSDomainProfile, WSModeNotify
	case strings.HasPrefix(ev, "permission.") || strings.HasPrefix(ev, "role."):
		return WSDomainPermissions, WSModeNotify
	case strings.HasPrefix(ev, "interaction.") || strings.HasPrefix(ev, "post.") || strings.HasPrefix(ev, "like."):
		return WSDomainInteractions, WSModeNotify
	case strings.HasPrefix(ev, "billing.") || strings.HasPrefix(ev, "entitlement."):
		return WSDomainBilling, WSModeData
	case strings.HasPrefix(ev, "session.") || strings.HasPrefix(ev, "moderation.") || strings.HasPrefix(ev, "admin."):
		return WSDomainModeration, WSModeData
	case ev == EventRevisionUpdated:
		return WSDomainSystem, WSModeNotify
	default:
		return WSDomainSystem, WSModeData
	}
}

// NewDataEnvelope construit une enveloppe universelle en mode `data` (ou le mode déduit) avec payload sérialisé.
func NewDataEnvelope(eventType string, payload any) (WSEnvelope, error) {
	dom, mode := InferDomainAndMode(eventType)
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return WSEnvelope{}, err
		}
		raw = b
	}
	return WSEnvelope{
		SchemaVersion: WSSchemaVersionV1,
		EventID:       pkg.SafeGenerateID(),
		EventType:     eventType,
		EmittedAtMs:   domain.NowMillis(),
		Domain:        dom,
		Mode:          mode,
		Payload:       raw,
	}, nil
}

// NewNotifyEnvelope construit une enveloppe universelle en mode `notify` signalant qu'une révision
// a évolué (le client détecte tout écart de révision et synchronise via HTTP).
func NewNotifyEnvelope(eventType, dom string, resourceID, revision, prevRevision int64, hintPayload any) (WSEnvelope, error) {
	if dom == "" {
		dom, _ = InferDomainAndMode(eventType)
	}
	var raw json.RawMessage
	if hintPayload != nil {
		b, err := json.Marshal(hintPayload)
		if err != nil {
			return WSEnvelope{}, err
		}
		raw = b
	}
	return WSEnvelope{
		SchemaVersion: WSSchemaVersionV1,
		EventID:       pkg.SafeGenerateID(),
		EventType:     eventType,
		EmittedAtMs:   domain.NowMillis(),
		Domain:        dom,
		ResourceID:    resourceID,
		Revision:      revision,
		PrevRevision:  prevRevision,
		Mode:          WSModeNotify,
		Payload:       raw,
	}, nil
}

// NewAckSuccessEnvelope construit une enveloppe universelle en mode `ack` confirmant une commande client.
func NewAckSuccessEnvelope(requestID string, data any) (WSEnvelope, error) {
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return WSEnvelope{}, err
		}
		raw = b
	}
	return WSEnvelope{
		SchemaVersion: WSSchemaVersionV1,
		EventID:       pkg.SafeGenerateID(),
		EventType:     "command.ack",
		EmittedAtMs:   domain.NowMillis(),
		Domain:        WSDomainSystem,
		Mode:          WSModeAck,
		RequestID:     requestID,
		Status:        WSStatusOK,
		Payload:       raw,
	}, nil
}

// NewAckErrorEnvelope construit une enveloppe universelle en mode `ack` signalant un échec sûr (sans fuite interne).
func NewAckErrorEnvelope(requestID, errorCode, publicMessage string) WSEnvelope {
	return WSEnvelope{
		SchemaVersion: WSSchemaVersionV1,
		EventID:       pkg.SafeGenerateID(),
		EventType:     "command.ack",
		EmittedAtMs:   domain.NowMillis(),
		Domain:        WSDomainSystem,
		Mode:          WSModeAck,
		RequestID:     requestID,
		Status:        WSStatusError,
		ErrorCode:     errorCode,
		ErrorMessage:  publicMessage,
	}
}
