package cache_service

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// SavePreAuthSession stocke une PreAuthSession en RAM (L1) via l'Object Cache.
func SavePreAuthSession(ctx context.Context, session auth_models.PreAuthSession) error {
	if err := redis.PreAuth.SetObjectString(ctx, session.Token, session); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de sauvegarde de la session de pré-authentification",
			err,
		)
	}
	return nil
}

// GetPreAuthSession charge et désérialise une PreAuthSession depuis l'Object Cache L1.
func GetPreAuthSession(ctx context.Context, token string) (auth_models.PreAuthSession, error) {
	var session auth_models.PreAuthSession

	if err := redis.PreAuth.GetObjectString(ctx, token, &session); err != nil {
		return auth_models.PreAuthSession{}, numan_error.NewUnauthorized(numan_error.CodeTwoFactorExpired, "La session de vérification a expiré ou est introuvable.", err)
	}

	if session.Attempts >= variables.TwoFactorMaxAttempts {
		if errDel := DeletePreAuthSession(ctx, token); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Action(numan_log.ActionEvict).Msg("preauth_session_evict_after_max_attempts_failed")
		}
		return auth_models.PreAuthSession{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Trop de tentatives échouées. Veuillez recommencer.", nil)
	}

	return session, nil
}

// IncrementPreAuthAttempts incrémente le compteur d'essais et supprime la session si la limite est atteinte.
func IncrementPreAuthAttempts(ctx context.Context, session auth_models.PreAuthSession) error {
	session.Attempts++
	if session.Attempts >= variables.TwoFactorMaxAttempts {
		if errDel := DeletePreAuthSession(ctx, session.Token); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Action(numan_log.ActionEvict).Msg("preauth_session_revoked_evict_failed")
		}
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Trop de tentatives échouées. Session révoquée.", nil)
	}

	if err := redis.PreAuth.SetObjectString(ctx, session.Token, session); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de mise à jour de la session de pré-authentification",
			err,
		)
	}
	return nil
}

// DeletePreAuthSession supprime immédiatement la session temporaire 2FA de l'Object Cache L1.
func DeletePreAuthSession(ctx context.Context, token string) error {
	if err := redis.PreAuth.DeleteObjectString(ctx, token); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de suppression de la session de pré-authentification",
			err,
		)
	}
	return nil
}

// ConsumeTOTPCode empêche le rejeu d'un même code TOTP dans sa fenêtre de validité de 90s.
func ConsumeTOTPCode(ctx context.Context, userID int64, code string) (bool, error) {
	replayID := buildTOTPReplayID(userID, code)
	ok, err := redis.PreAuth.SetNX(ctx, replayID, 1, variables.WebAuthnTimeoutMs)
	if err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de la vérification anti-rejeu du code TOTP",
			err,
		)
	}
	return ok, nil
}

func buildTOTPReplayID(userID int64, code string) string {
	var stack [64]byte
	buf := append(stack[:0], "totp_replay:"...)
	buf = strconv.AppendInt(buf, userID, 10)
	buf = append(buf, ':')
	buf = append(buf, code...)
	return string(buf)
}

// ConsumeTOTPCodeAndDeletePreAuth pose le verrou anti-rejeu TOTP et supprime la PreAuthSession en 1 RTT atomique.
func ConsumeTOTPCodeAndDeletePreAuth(ctx context.Context, userID int64, code string, preAuthToken string) (bool, error) {
	replayID := buildTOTPReplayID(userID, code)
	isFresh, delErr, err := redis.ConsumeTOTPAndDeletePreAuth(ctx, replayID, variables.WebAuthnTimeoutMs, preAuthToken)
	if err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de la vérification anti-rejeu du code TOTP",
			err,
		)
	}
	if delErr != nil {
		numan_log.Warn(ctx).Err(delErr).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("two_factor_totp_preauth_delete_failed")
	}
	return isFresh, nil
}

// TwoFactorLoginPrefetch regroupe les objets L1 préchargés en 1 RTT lors de la finalisation login 2FA.
type TwoFactorLoginPrefetch struct {
	IsFresh         bool
	User            auth_models.UserPayload
	HasUser         bool
	Session         auth_models.SessionsPayload
	HasSession      bool
	HasUserLite     bool
	HasTimeline     bool
	TimelineChecked bool
	Settings        user_settings_models.UserSettingsPayload
	HasSettings     bool
	SettingsChecked bool
}

func decodeLoginPrefetchRaw(raw redis.TwoFactorLoginPrefetchResult) TwoFactorLoginPrefetch {
	out := TwoFactorLoginPrefetch{
		IsFresh:         raw.IsFresh,
		HasUserLite:     raw.HasUserLite,
		HasTimeline:     raw.HasTimeline,
		TimelineChecked: raw.TimelineChecked,
		SettingsChecked: raw.SettingsChecked,
	}
	if raw.HasUserAuth {
		var u auth_models.UserPayload
		if err := redis.UnmarshalMsgPackString(raw.UserAuthRaw, &u); err == nil && u.ID != 0 {
			out.User = u
			out.HasUser = true
		}
	}
	if raw.HasSession {
		var s auth_models.SessionsPayload
		if err := redis.UnmarshalMsgPackString(raw.SessionRaw, &s); err == nil && s.ID != 0 {
			out.Session = s
			out.HasSession = true
		}
	}
	if raw.HasUserSettings {
		var st user_settings_models.UserSettingsPayload
		if err := redis.UnmarshalMsgPackString(raw.UserSettingsRaw, &st); err == nil && st.ID != 0 {
			out.Settings = st
			out.HasSettings = true
		}
	}
	return out
}

// ConsumeTOTPCodeAndLoginPrefetch valide l'anti-rejeu TOTP, supprime la PreAuthSession et précharge
// en 1 RTT atomique l'état L1 nécessaire à la finalisation login (UsersAuth, Session, UsersLite, Timeline, UserSettings).
func ConsumeTOTPCodeAndLoginPrefetch(
	ctx context.Context,
	userID int64,
	code string,
	preAuthToken string,
	firebaseInstallationID string,
) (TwoFactorLoginPrefetch, error) {
	replayID := buildTOTPReplayID(userID, code)
	raw, err := redis.ConsumeTOTPAndPrefetchLogin(ctx, replayID, variables.WebAuthnTimeoutMs, preAuthToken, userID, firebaseInstallationID)
	if err != nil {
		return TwoFactorLoginPrefetch{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de la vérification anti-rejeu du code TOTP",
			err,
		)
	}
	if raw.DelErr != nil {
		numan_log.Warn(ctx).Err(raw.DelErr).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("two_factor_totp_preauth_delete_failed")
	}
	if !raw.IsFresh {
		return TwoFactorLoginPrefetch{IsFresh: false}, nil
	}
	return decodeLoginPrefetchRaw(raw), nil
}

// PrefetchLoginL1 précharge en 1 RTT l'état L1 nécessaire à la finalisation login lorsque le UserPayload est déjà chargé.
func PrefetchLoginL1(ctx context.Context, userID int64, firebaseInstallationID string) TwoFactorLoginPrefetch {
	timeoutCtx, cancel := getShortCtx(ctx)
	defer cancel()
	return decodeLoginPrefetchRaw(redis.PrefetchLoginState(timeoutCtx, userID, firebaseInstallationID))
}

// LoginCommitParams rassemble les écritures L1 et Write-Behind de fin de connexion 2FA à exécuter en 1 pipeline.
type LoginCommitParams struct {
	User              auth_models.UserPayload
	Session           auth_models.SessionsPayload
	Settings          user_settings_models.UserSettingsPayload
	HealUserAuth      bool
	WriteSpeedCache   bool
	HealUserSettings  bool
	MarkTimelineEmpty bool
	EnqueueItems      []redis.EnqueueItem
}

// CommitLoginCacheAndQueue valide en un seul pipeline Redis toutes les écritures L1 + Write-Behind
// de fin de connexion 2FA en préservant exactement les logs structurés par opération.
func CommitLoginCacheAndQueue(ctx context.Context, params LoginCommitParams) {
	timeoutCtx, cancel := getShortCtx(ctx)
	defer cancel()

	var indexCompositeKey string
	if params.Session.UserID != 0 && params.Session.FirebaseInstallationID != "" {
		indexCompositeKey = strconv.FormatInt(params.Session.UserID, 10) + ":" + params.Session.FirebaseInstallationID
	}

	req := redis.LoginCommitRequest{
		Session:             params.Session,
		SessionID:           params.Session.ID,
		UserID:              params.User.ID,
		SessionIndexKey:     indexCompositeKey,
		EnqueueItems:        params.EnqueueItems,
		HealUserAuth:        params.HealUserAuth,
		UserAuthData:        params.User,
		HealUserSettings:    params.HealUserSettings,
		UserSettingsData:    params.Settings,
		MarkTimelineEmpty:   params.MarkTimelineEmpty,
		TimelineEmptyMarker: variables.UserTimelineEmptyMarker,
	}

	if params.WriteSpeedCache {
		userBadges := params.User.Badges
		if userBadges == nil {
			userBadges = lite_models.UserBadges{}
		}
		trustScore := params.User.TrustScore
		if trustScore == 0 && !params.User.Banned {
			trustScore = variables.TrustScoreInitial
		}
		req.WriteSpeedCache = true
		req.SpeedLexMember = strings.ToLower(params.User.Username) + ":" + strconv.FormatInt(params.User.ID, 10)
		req.SpeedUserLiteData = lite_models.UserLiteRequest{
			ID:                      params.User.ID,
			Username:                params.User.Username,
			FirstName:               params.User.FirstName,
			LastName:                params.User.LastName,
			ProfilePictureID:        params.User.ProfilePictureID,
			Bio:                     params.User.Bio,
			Grade:                   params.User.Grade,
			TrustScore:              trustScore,
			ModeratorTrustScore:     params.User.ModeratorTrustScore,
			BlameCount:              params.User.BlameCount,
			QuarantinePostsApproved: params.User.QuarantinePostsApproved,
			Badges:                  userBadges,
			ConversationPermission:  params.Settings.Privacy.ConversationPermission,
			AddGroupPermission:      params.Settings.Privacy.AddGroupPermission,
			HideConnections:         params.Settings.Privacy.HideConnections,
			ShowOnlineStatus:        params.Settings.Privacy.ShowOnlineStatus,
			AllowTagging:            params.Settings.Privacy.AllowTagging,
			AllowMentions:           params.Settings.Privacy.AllowMentions,
		}
		req.WriteLangIndex = !params.User.Banned && !params.User.Desactivated && params.Settings.DisplayAndContent.Language >= 0
		req.SpeedLang = params.Settings.DisplayAndContent.Language
	}

	res := redis.CommitLoginState(timeoutCtx, req)

	if res.UserAuthErr != nil {
		numan_log.Warn(ctx).Err(res.UserAuthErr).Dep(numan_log.DepRedis).Entity("user", params.User.ID).Action(numan_log.ActionHydrate).Msg("user_auth_l1_hydrate_failed")
	}
	if res.SessionErr != nil {
		numan_log.Warn(ctx).Err(res.SessionErr).Dep(numan_log.DepRedis).SessionID(params.Session.ID).Msg("two_factor_session_cache_set_failed")
	}
	if res.TimelineErr != nil {
		numan_log.Warn(ctx).Err(res.TimelineErr).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, params.User.ID).Msg("two_factor_timeline_init_failed")
	}
	if res.UserSettingsErr != nil {
		numan_log.Warn(ctx).Err(res.UserSettingsErr).Dep(numan_log.DepRedis).TargetUserID(params.User.ID).Action(numan_log.ActionHydrate).Msg("user_settings_l1_rehydration_failed")
	}
	if res.SpeedLexErr != nil {
		numan_log.Warn(ctx).Err(res.SpeedLexErr).Dep(numan_log.DepRedis).TargetUserID(params.User.ID).Msg("user_lex_index_update_failed")
	}
	if res.SpeedLiteErr != nil {
		numan_log.Warn(ctx).Err(res.SpeedLiteErr).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, params.User.ID).Msg("two_factor_user_speed_cache_add_failed")
	}
	if res.SpeedLangErr != nil {
		numan_log.Warn(ctx).Err(res.SpeedLangErr).Dep(numan_log.DepRedis).TargetUserID(params.User.ID).Msg("user_lang_index_update_failed")
	}
	if res.EnqueueErr != nil {
		numan_log.Error(ctx).Err(res.EnqueueErr).Dep(numan_log.DepRedis).SessionID(params.Session.ID).Msg("two_factor_login_session_enqueue_failed")
	}
}
