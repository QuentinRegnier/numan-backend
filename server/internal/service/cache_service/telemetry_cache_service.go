package cache_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : GESTION CACHE DE LA TÉLÉMÉTRIE SÉMANTIQUE
// ############################################################################

// GetTelemetryProfile récupère le profil télémétrique unifié (Vector, Tags, Confidence, Timestamp).
// Implémente le fallback L1 (Redis) -> L2 (Mongo) -> L3 (Postgres).
func GetTelemetryProfile(ctx context.Context, userID int64) (lite_models.TelemetryProfileLite, error) {
	return GetTelemetryProfileWithTrustScore(ctx, userID, -1)
}

// GetTelemetryProfileWithTrustScore évite un second appel à GetUserLite en cas de miss L1
// lorsque l'appelant serveur a déjà résolu le Trust Score faisant autorité (valeur < 0 = non fourni).
func GetTelemetryProfileWithTrustScore(ctx context.Context, userID int64, serverTrustScore float64) (lite_models.TelemetryProfileLite, error) {
	var profile lite_models.TelemetryProfileLite

	// ── L1 : REDIS ──────────────────────────────────
	errRedis := redis.TelemetryProfiles.GetObjectInt64(ctx, userID, &profile)
	if errRedis == nil {
		return profile, nil
	}

	// Résolution du TrustScore actuel de l'utilisateur pour hydrater ConfidenceScore
	resolvedTrustScore := serverTrustScore
	if resolvedTrustScore < 0 {
		resolvedTrustScore = variables.TrustScoreInitial
		if uLite, errLite := GetUserLite(ctx, userID); errLite == nil && uLite.TrustScore > 0 {
			resolvedTrustScore = uLite.TrustScore
		}
	}

	// ─── L2 : MONGODB ───
	var mongoSettings user_settings_models.UserSettingsPayload
	mongoDocs, errMongo := mongo.UserSettings.Get(map[string]any{"user_id": userID}, nil)
	if errMongo != nil {
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("telemetry_profile_l2_read_failed")
	} else if len(mongoDocs) > 0 {
		if errStruct := pkg.ToStruct(mongoDocs[0], &mongoSettings); errStruct == nil {
			langWeights := mongoSettings.TelemetryLangWeights
			if len(langWeights) == 0 {
				langWeights = user_settings_models.DefaultLangWeights(mongoSettings.DisplayAndContent.Language)
			}
			profile = lite_models.TelemetryProfileLite{
				Vector:          mongoSettings.TelemetryVector,
				TopTags:         mongoSettings.TelemetryTags,
				ConfidenceScore: resolvedTrustScore,
				TimestampMs:     mongoSettings.TelemetryTimestamp,
				LangWeights:     langWeights,
			}
			go func(p lite_models.TelemetryProfileLite, uID int64) {
				bgCtx := numan_log.DetachContext(ctx)
				if err := SetTelemetryProfile(bgCtx, uID, p); err != nil {
					numan_log.Warn(bgCtx).Err(err).Dep(numan_log.DepRedis).TargetUserID(uID).Action(numan_log.ActionHydrate).Msg("telemetry_profile_l1_rehydration_from_l2_failed")
				}
			}(profile, userID)
			return profile, nil
		} else {
			numan_log.Warn(ctx).Err(errStruct).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("telemetry_profile_l2_decode_failed")
		}
	}

	// ── L3 : POSTGRESQL ─────────────────────────────
	postgresSettings, errPg := postgres.FuncLoadUserSettings(ctx, userID)
	if errPg != nil {
		numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("telemetry_profile_l3_read_failed")
	} else if postgresSettings.ID != 0 {
		langWeights := postgresSettings.TelemetryLangWeights
		if len(langWeights) == 0 {
			langWeights = user_settings_models.DefaultLangWeights(postgresSettings.DisplayAndContent.Language)
		}
		profile = lite_models.TelemetryProfileLite{
			Vector:          postgresSettings.TelemetryVector,
			TopTags:         postgresSettings.TelemetryTags,
			ConfidenceScore: resolvedTrustScore,
			TimestampMs:     postgresSettings.TelemetryTimestamp,
			LangWeights:     langWeights,
		}
		go func(p lite_models.TelemetryProfileLite, uID int64) {
			bgCtx := numan_log.DetachContext(ctx)
			if err := SetTelemetryProfile(bgCtx, uID, p); err != nil {
				numan_log.Warn(bgCtx).Err(err).Dep(numan_log.DepRedis).TargetUserID(uID).Action(numan_log.ActionHydrate).Msg("telemetry_profile_l1_rehydration_from_l3_failed")
			}
		}(profile, userID)
		return profile, nil
	}

	// ── COMPLETE MISS ───────────────────────────────
	return lite_models.TelemetryProfileLite{}, numan_error.NewNotFound(
		numan_error.CodeTelemetrySyncRequired,
		"No trusted telemetry data available. Please synchronize the profile.",
		nil,
	)
}

// BuildTelemetryProfileFromSettings construit un TelemetryProfileLite à partir d'un UserSettingsPayload
// déjà chargé (évite une seconde lecture L2 Mongo / L3 Postgres sur la même table user_settings).
func BuildTelemetryProfileFromSettings(settings user_settings_models.UserSettingsPayload, resolvedTrustScore float64) lite_models.TelemetryProfileLite {
	langWeights := settings.TelemetryLangWeights
	if len(langWeights) == 0 {
		langWeights = user_settings_models.DefaultLangWeights(settings.DisplayAndContent.Language)
	}
	return lite_models.TelemetryProfileLite{
		Vector:          settings.TelemetryVector,
		TopTags:         settings.TelemetryTags,
		ConfidenceScore: resolvedTrustScore,
		TimestampMs:     settings.TelemetryTimestamp,
		LangWeights:     langWeights,
	}
}

// SetTelemetryProfile sauvegarde le profil de télémétrie complet (Edge-to-Cloud) avec son TTL automatique L1.
func SetTelemetryProfile(ctx context.Context, userID int64, profile lite_models.TelemetryProfileLite) error {
	errRedis := redis.TelemetryProfiles.SetObjectInt64(ctx, userID, profile)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le profil de télémétrie",
			errRedis,
		)
	}
	return nil
}
