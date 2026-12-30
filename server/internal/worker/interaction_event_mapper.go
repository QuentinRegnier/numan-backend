package worker

import (
	"fmt"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	json "github.com/goccy/go-json"
)

// interactionEventMapper persiste les événements NL-7 dans auth.interaction_change_log (idempotent).
type interactionEventMapper struct{}

func (m *interactionEventMapper) TableName() string {
	return "auth.interaction_change_log"
}

func (m *interactionEventMapper) Columns() []string {
	return []string{"user_id", "rev", "op", "post_id", "occurred_at_ms", "client_mutation_id"}
}

func (m *interactionEventMapper) ToRow(data any) ([]any, error) {
	var ev sync_models.InteractionEvent
	switch v := data.(type) {
	case sync_models.InteractionEvent:
		ev = v
	case *sync_models.InteractionEvent:
		if v == nil {
			return nil, numan_error.New("nil InteractionEvent payload")
		}
		ev = *v
	default:
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &ev); err != nil {
			return nil, err
		}
	}
	var mutArg any
	if ev.ClientMutationID != "" {
		mutArg = ev.ClientMutationID
	}
	return []any{ev.UserID, ev.Rev, ev.OpCode, ev.PostID, ev.OccurredAtMs, mutArg}, nil
}

func (m *interactionEventMapper) BuildUpdateQuery(tempTable string) string {
	return fmt.Sprintf(`
		INSERT INTO auth.interaction_change_log (user_id, rev, op, post_id, occurred_at_ms, client_mutation_id)
		SELECT user_id, rev, op, post_id, occurred_at_ms, client_mutation_id
		FROM %s
		ON CONFLICT (user_id, rev) DO NOTHING
	`, tempTable)
}
