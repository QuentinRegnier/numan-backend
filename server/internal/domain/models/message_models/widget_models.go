package message_models

import (
	"fmt"
	json "github.com/goccy/go-json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// WidgetPayload représente les données structurées d'un message widget stockées dans attachments.widget.
type WidgetPayload struct {
	Type           string                  `json:"type" bson:"type"`
	Title          string                  `json:"title" bson:"title"`
	Description    string                  `json:"description" bson:"description"`
	Action         WidgetAction            `json:"action" bson:"action"`
	Visuals        WidgetVisuals           `json:"visuals" bson:"visuals"`
	CoverMediaView *media_models.MediaView `json:"cover_media_view,omitempty" bson:"cover_media_view,omitempty"`
}

// Validate vérifie la validité métier d'un WidgetPayload.
func (p *WidgetPayload) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload du widget est nul.", nil)
	}
	widgetType := strings.TrimSpace(p.Type)
	if !slices.Contains(variables.AllowedWidgetTypes, widgetType) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de widget non supporté.", nil)
	}
	if utf8.RuneCountInString(strings.TrimSpace(p.Title)) > 120 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le titre du widget ne peut pas dépasser 120 caractères.", nil)
	}
	if utf8.RuneCountInString(p.Description) > 500 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La description du widget ne peut pas dépasser 500 caractères.", nil)
	}
	if err := p.Action.Validate(); err != nil {
		// Error already wrapped by WidgetAction.Validate; propagate it without wrapping again.
		return err
	}
	if err := p.Visuals.Validate(); err != nil {
		// Error already wrapped by WidgetVisuals.Validate; propagate it without wrapping again.
		return err
	}
	return nil
}

// WidgetAction représente l'action interactive associée au widget.
type WidgetAction struct {
	Label      string `json:"label" bson:"label"`
	URL        string `json:"url" bson:"url"`
	IsExternal bool   `json:"is_external" bson:"is_external"`
}

// Validate vérifie les contraintes de l'action d'un widget.
func (p *WidgetAction) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'action du widget est nulle.", nil)
	}
	if utf8.RuneCountInString(strings.TrimSpace(p.Label)) > 80 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le libellé de l'action du widget ne peut pas dépasser 80 caractères.", nil)
	}
	if utf8.RuneCountInString(strings.TrimSpace(p.URL)) > 2048 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'URL de l'action du widget ne peut pas dépasser 2048 caractères.", nil)
	}
	return nil
}

// WidgetVisuals contient les attributs visuels et médias du widget.
type WidgetVisuals struct {
	Style        string `json:"style" bson:"style"`
	Icon         string `json:"icon" bson:"icon"`
	CoverMediaID int64  `json:"cover_media_id,omitempty" bson:"cover_media_id,omitempty"`
}

// Validate vérifie les attributs visuels d'un widget.
func (p *WidgetVisuals) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les visuels du widget sont nuls.", nil)
	}
	if p.CoverMediaID < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de couverture du widget ne peut pas être négatif.", nil)
	}
	return nil
}

// normalizeInterfaceMap convertit récursivement les map[any]any (ex: issues de MsgPack/BSON) en map[string]any
// pour garantir une désérialisation JSON sans échec de typage de clé.
func normalizeInterfaceMap(val any) any {
	switch v := val.(type) {
	case map[any]any:
		res := make(map[string]any, len(v))
		for k, valItem := range v {
			res[fmt.Sprint(k)] = normalizeInterfaceMap(valItem)
		}
		return res
	case map[string]any:
		res := make(map[string]any, len(v))
		for k, valItem := range v {
			res[k] = normalizeInterfaceMap(valItem)
		}
		return res
	case []any:
		res := make([]any, len(v))
		for i, valItem := range v {
			res[i] = normalizeInterfaceMap(valItem)
		}
		return res
	default:
		return val
	}
}

// ParseWidgetPayload extrait et valide la structure WidgetPayload depuis une donnée brute (map, struct, etc.).
func ParseWidgetPayload(raw any) (WidgetPayload, error) {
	if raw == nil {
		return WidgetPayload{}, numan_error.New("le payload du widget est manquant")
	}

	switch v := raw.(type) {
	case WidgetPayload:
		return v, nil
	case *WidgetPayload:
		if v == nil {
			return WidgetPayload{}, numan_error.New("le payload du widget est manquant")
		}
		return *v, nil
	case []byte:
		var wp WidgetPayload
		if err := json.Unmarshal(v, &wp); err != nil {
			return WidgetPayload{}, err
		}
		return wp, nil
	case string:
		var wp WidgetPayload
		if err := json.Unmarshal([]byte(v), &wp); err != nil {
			return WidgetPayload{}, err
		}
		return wp, nil
	default:
		normalized := normalizeInterfaceMap(raw)
		data, err := json.Marshal(normalized)
		if err != nil {
			return WidgetPayload{}, err
		}
		var wp WidgetPayload
		if err := json.Unmarshal(data, &wp); err != nil {
			return WidgetPayload{}, err
		}
		return wp, nil
	}
}

// WidgetPayloadToMap convertit un WidgetPayload en map[string]any propre pour le stockage dans attachments.
func WidgetPayloadToMap(wp WidgetPayload) map[string]any {
	visualsMap := map[string]any{
		"style": wp.Visuals.Style,
		"icon":  wp.Visuals.Icon,
	}
	if wp.Visuals.CoverMediaID > 0 {
		visualsMap["cover_media_id"] = wp.Visuals.CoverMediaID
	}

	result := map[string]any{
		"type":        wp.Type,
		"title":       wp.Title,
		"description": wp.Description,
		"action": map[string]any{
			"label":       wp.Action.Label,
			"url":         wp.Action.URL,
			"is_external": wp.Action.IsExternal,
		},
		"visuals": visualsMap,
	}

	if wp.CoverMediaView != nil {
		result["cover_media_view"] = *wp.CoverMediaView
	}

	return result
}
