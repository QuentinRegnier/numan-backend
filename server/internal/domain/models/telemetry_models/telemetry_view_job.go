package telemetry_models

import "github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"

// TelemetryViewJobPayload représente un lot d'événements télémétriques déporté
// vers la file persistante Redis WorkerQueueTelemetryViews afin d'exécuter
// l'incrémentation L1 view_count, la mise à jour des LangWeights, la réévaluation
// MOST Cache (EvaluatePostsAfterViewBatch) et l'enfilage Write-Behind en asynchrone.
type TelemetryViewJobPayload struct {
	CallerID    int64            `json:"caller_id"`
	PrimaryLang int              `json:"primary_lang"`
	Events      []TelemetryEvent `json:"events"`
	QueuedAtMs  int64            `json:"queued_at_ms"`
}

// Validate vérifie les invariants d'une tâche asynchrone d'évaluation télémétrique.
func (j *TelemetryViewJobPayload) Validate() error {
	if j == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La tâche télémétrique est nulle.", nil)
	}
	if j.CallerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur de la tâche télémétrique est invalide.", nil)
	}
	if len(j.Events) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La tâche télémétrique doit contenir au moins un événement.", nil)
	}
	for i := range j.Events {
		if err := j.Events[i].Validate(); err != nil {
			return err
		}
	}
	return nil
}
