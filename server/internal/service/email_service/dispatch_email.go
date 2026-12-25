package email_service

import (
	"context"
	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/email_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// DispatchEmail applique la matrice de confidentialité utilisateur en O(1) RAM,
// puis empile le message dans la file Redis pour traitement asynchrone par le worker.
func DispatchEmail(ctx context.Context, userID int64, targetEmail string, templateName string, subject string, data map[string]any) error {
	// 1. PRÉPARATION ET VALIDATION DU PAYLOAD
	payload := email_models.EmailPayload{
		RecipientEmail: targetEmail,
		TemplateName:   templateName,
		Subject:        subject,
		Data:           data,
	}
	if errVal := payload.Validate(); errVal != nil {
		// Error already wrapped by EmailPayload.Validate; propagate it without wrapping again.
		return errVal
	}

	// 2. FILTRAGE PRIVACY L1 (Cascade L1 -> L2 -> L3)
	if userID > 0 {
		userSettings, errSettings := object_cache_service.GetUserSettingsCascade(ctx, userID)
		if errSettings != nil {
			numan_log.Warn(ctx).
				Err(errSettings).
				TargetUserID(userID).
				Msg("email_dispatch_settings_check_failed")
			return nil
		}

		// Si l'utilisateur a désactivé globalement les emails sortants
		if !userSettings.Notifications.MasterEmailEnabled {
			return nil
		}
	}

	payloadBytes, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		numan_log.Error(ctx).
			Err(errMarshal).
			Str("template", templateName).
			Msg("email_payload_marshal_failed")
		return numan_error.NewInternal(errMarshal)
	}

	// 3. ENQUEUE DANS REDIS (WRITE-BEHIND)
	if errQueue := redis.WorkerQueue.LPush(ctx, variables.EmailWorkerQueueName, payloadBytes); errQueue != nil {
		numan_log.Error(ctx).
			Err(errQueue).
			Dep(numan_log.DepRedis).
			Str("template", templateName).
			Msg("email_queue_enqueue_failed")
		return numan_error.NewInternal(errQueue)
	}

	return nil
}

// DispatchSecurityEmail expédie un email critique de sécurité (OTP 2FA) sans filtrage par les préférences marketing/sociales.
func DispatchSecurityEmail(ctx context.Context, targetEmail string, templateName string, subject string, data map[string]any) error {
	payload := email_models.EmailPayload{
		RecipientEmail: targetEmail,
		TemplateName:   templateName,
		Subject:        subject,
		Data:           data,
	}
	if errVal := payload.Validate(); errVal != nil {
		// Error already wrapped by EmailPayload.Validate; propagate it without wrapping again.
		return errVal
	}
	payloadBytes, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		numan_log.Error(ctx).Err(errMarshal).Str("template", templateName).Msg("security_email_payload_marshal_failed")
		return numan_error.NewInternal(errMarshal)
	}
	if errQueue := redis.LPushOnCore(ctx, variables.EmailWorkerQueueName, payloadBytes); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Str("template", templateName).Msg("security_email_queue_enqueue_failed")
		return numan_error.NewInternal(errQueue)
	}
	return nil
}
