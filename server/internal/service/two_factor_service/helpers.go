package two_factor_service

import (
	"context"
	"crypto/hmac"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	postgresgo "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/email_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// loadUserByIDCascade charge un utilisateur par son ID (L2 -> L3) avec auto-guérison.
func loadUserByIDCascade(ctx context.Context, userID int64) (auth_models.UserPayload, error) {
	userPayload, errMongo := mongo.MongoLoadUser(ctx, userID, "", "", "")
	if errMongo == nil && userPayload.ID != 0 {
		return userPayload, nil
	}
	if errMongo != nil {
		if appErr, ok := numan_error.AsAppError(errMongo); !ok || appErr.Code != numan_error.CodeNotFound {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Entity("user", userID).Msg("two_factor_user_l2_load_failed")
		}
	}

	userPayload, errPg := postgresgo.FuncLoadUser(ctx, userID, "", "", "")
	if errPg != nil {
		// Error already wrapped by FuncLoadUser; propagate it without wrapping again.
		return auth_models.UserPayload{}, errPg
	}
	if userPayload.ID == 0 {
		return auth_models.UserPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
	}

	if errQueue := redis.EnqueueDB(ctx, userPayload.ID, 0, redis.EntityUser, redis.ActionUpdate, userPayload, redis.TargetMongo); errQueue != nil {
		numan_log.Warn(ctx).Err(errQueue).Dep(numan_log.DepRedis).Entity("user", userPayload.ID).Action(numan_log.ActionHydrate).Msg("two_factor_user_l2_heal_enqueue_failed")
	}
	return userPayload, nil
}

// finalizeLoginSession crée ou met à jour la session appareil après validation 2FA au Login.
func finalizeLoginSession(
	ctx context.Context,
	userPayload auth_models.UserPayload,
	input auth_models.LoginInput,
	ipAddresses []string,
) (two_factor_models.VerifyTwoFactorOutput, error) {
	currentTime := domain.NowTime()
	isNewSession := false
	deviceFirebaseID := input.FirebaseInstallationID

	sessionPayload, errL1 := cache_service.LoadSessionFromCache(ctx, userPayload.ID, deviceFirebaseID, "")
	if errL1 != nil {
		if appErr, ok := numan_error.AsAppError(errL1); !ok || appErr.Code != numan_error.CodeNotFound {
			numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_session_l1_load_failed")
		}
	}

	if sessionPayload.ID == 0 {
		var errL2 error
		sessionPayload, errL2 = mongo.MongoLoadSession(ctx, userPayload.ID, deviceFirebaseID, "", "")
		if errL2 != nil {
			if appErr, ok := numan_error.AsAppError(errL2); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_session_l2_load_failed")
			}
		}
		if sessionPayload.ID == 0 {
			var errPg error
			sessionPayload, errPg = postgresgo.FuncLoadSession(ctx, -1, userPayload.ID, deviceFirebaseID, "")
			if errPg != nil {
				// Error already wrapped by FuncLoadSession; propagate it without wrapping again.
				return two_factor_models.VerifyTwoFactorOutput{}, errPg
			}
			if sessionPayload.ID != 0 {
				go func(s auth_models.SessionsPayload) {
					bgCtx := context.Background()
					if errQueue := redis.EnqueueDB(bgCtx, s.ID, s.UserID, redis.EntitySession, redis.ActionUpdate, s, redis.TargetMongo); errQueue != nil {
						numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).SessionID(s.ID).Action(numan_log.ActionHydrate).Msg("two_factor_session_l2_heal_enqueue_failed")
					}
				}(sessionPayload)
			}
		}
		if sessionPayload.ID != 0 {
			if errSet := cache_service.SetSessionInCache(ctx, sessionPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Action(numan_log.ActionHydrate).Msg("two_factor_session_l1_heal_failed")
			}
		}
	}

	if sessionPayload.ID != 0 {
		sessionPayload.DeviceInfo = input.DeviceInfo
		if len(ipAddresses) > 0 && !pkg.Exists(sessionPayload.IPHistory, ipAddresses[0]) {
			sessionPayload.IPHistory = append(sessionPayload.IPHistory, ipAddresses[0])
		}
	} else {
		isNewSession = true
		sessionPayload.ID = pkg.GenerateID()
		sessionPayload.UserID = userPayload.ID
		sessionPayload.CreatedAt = domain.TimeToMillis(currentTime)
		sessionPayload.FirebaseInstallationID = deviceFirebaseID
		sessionPayload.DeviceInfo = input.DeviceInfo
		if len(ipAddresses) > 0 {
			sessionPayload.IPHistory = []string{ipAddresses[0]}
		} else {
			return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'adresse IP est requise.", nil)
		}
	}

	var errToken error
	sessionPayload.ExpiresAt = domain.TimeToMillis(currentTime.Add(time.Duration(variables.MasterTokenExpirationSeconds) * time.Second))
	sessionPayload.MasterToken, errToken = pkg.GenerateToken(userPayload.ID, deviceFirebaseID, variables.MasterTokenExpirationSeconds)
	if errToken != nil {
		if appErr, ok := numan_error.AsAppError(errToken); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, appErr
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewInternal(errToken)
	}

	sessionPayload.CurrentSecret = security.DeriveNextSecret(sessionPayload.FirebaseInstallationID, sessionPayload.MasterToken, sessionPayload.MasterToken, sessionPayload.FirebaseInstallationID)
	sessionPayload.LastSecret = sessionPayload.FirebaseInstallationID
	sessionPayload.LastJWT = ""
	sessionPayload.ToleranceTime = domain.TimeToMillis(time.Time{})

	newJWT, errJwt := pkg.GenerateToken(userPayload.ID, sessionPayload.FirebaseInstallationID, variables.JWTExpirationSeconds)
	if errJwt != nil {
		if appErr, ok := numan_error.AsAppError(errJwt); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, appErr
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewInternal(errJwt)
	}

	if err := sessionPayload.Validate(); err != nil {
		// Error already wrapped by SessionsPayload.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}

	if errSet := cache_service.SetSessionInCache(ctx, sessionPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("two_factor_session_cache_set_failed")
	}

	timelineKey := fmt.Sprintf("profile:posts:zset:%d", userPayload.ID)
	if timelineExists, errTimeline := redis.Exists(ctx, timelineKey); errTimeline != nil || !timelineExists {
		if errMark := cache_service.MarkUserTimelineEmpty(ctx, userPayload.ID); errMark != nil {
			numan_log.Warn(ctx).Err(errMark).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_timeline_init_failed")
		}
	}

	var liteUser lite_models.UserLiteRequest
	if errSpeed := redis.UsersLite.GetObject(ctx, userPayload.ID, &liteUser); errSpeed != nil {
		settingsPayload, errSet := object_cache_service.GetUserSettingsCascade(ctx, userPayload.ID)
		if errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_settings_speed_cache_read_failed")
		} else if errAdd := cache_service.AddUserToSpeedCache(ctx, userPayload, settingsPayload); errAdd != nil {
			numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_user_speed_cache_add_failed")
		}
	}

	dbAction := redis.ActionUpdate
	if isNewSession {
		dbAction = redis.ActionCreate
	}
	if errQueue := redis.EnqueueDB(ctx, sessionPayload.ID, userPayload.ID, redis.EntitySession, dbAction, sessionPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("two_factor_login_session_enqueue_failed")
	}

	return two_factor_models.VerifyTwoFactorOutput{
		Flow:        "login",
		UserID:      userPayload.ID,
		MasterToken: sessionPayload.MasterToken,
		JWT:         newJWT,
		ExpiresAt:   sessionPayload.ExpiresAt,
		Message:     "Connexion validée avec succès.",
	}, nil
}

// finalizeSignupAfterTwoFactor crée effectivement l'utilisateur, sa session et ses settings après validation de sa preuve 2FA.
func finalizeSignupAfterTwoFactor(
	ctx context.Context,
	preAuth auth_models.PreAuthSession,
	verifiedMethod int,
	passkeyToSave *two_factor_models.PasskeyPayload,
) (two_factor_models.VerifyTwoFactorOutput, error) {
	input := preAuth.SignUpData
	newUserID := preAuth.UserID
	currentTime := domain.NowTime()
	newSessionID := pkg.GenerateID()

	parsedBirthdate, errParse := time.Parse("02012006", input.Birthdate)
	if errParse != nil {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format de date de naissance invalide.", errParse)
	}

	if input.ProfilePictureID > 0 {
		if errMedia := media_service.ActivateMediaBatch(ctx, []int64{input.ProfilePictureID}, newUserID); errMedia != nil {
			// Error already wrapped by ActivateMediaBatch; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, errMedia
		}
	}

	ipAddr := ""
	if len(preAuth.IPAddresses) > 0 {
		ipAddr = preAuth.IPAddresses[0]
	}

	userPayload := auth_models.UserPayload{
		ID:               newUserID,
		Username:         input.Username,
		Email:            input.Email,
		EmailVerified:    verifiedMethod == variables.TwoFactorMethodEmail,
		Phone:            input.Phone,
		PhoneVerified:    false,
		PasswordHash:     input.PasswordHash,
		FirstName:        pkg.CleanStr(input.FirstName),
		LastName:         pkg.CleanStr(input.LastName),
		Birthdate:        domain.TimeToMillis(parsedBirthdate),
		Sex:              input.Gender,
		Bio:              pkg.CleanStr(input.Bio),
		ProfilePictureID: input.ProfilePictureID,
		Grade:            0,
		Location:         pkg.CleanStr(input.Location),
		School:           pkg.CleanStr(input.School),
		Work:             pkg.CleanStr(input.Work),
		Badges:           auth_models.UserBadges{},
		Desactivated:     false,
		Banned:           false,
		TwoFactorEnabled: true,
		TwoFactorMethod:  methodToBit(verifiedMethod),
		TOTPSecret:       preAuth.TempTOTPSecret,
		CreatedAt:        domain.TimeToMillis(currentTime),
		UpdatedAt:        domain.TimeToMillis(currentTime),
	}

	sessionPayload := auth_models.SessionsPayload{
		ID:                     newSessionID,
		UserID:                 newUserID,
		FirebaseInstallationID: input.FirebaseInstallationID,
		DeviceInfo:             input.DeviceInfo,
		IPHistory:              []string{ipAddr},
		CreatedAt:              domain.TimeToMillis(currentTime),
		ExpiresAt:              domain.TimeToMillis(currentTime.Add(time.Duration(variables.MasterTokenExpirationSeconds) * time.Second)),
		ToleranceTime:          domain.TimeToMillis(currentTime.Add(time.Duration(variables.ToleranceTimeSeconds) * time.Second)),
	}

	var errToken error
	sessionPayload.MasterToken, errToken = pkg.GenerateToken(userPayload.ID, sessionPayload.FirebaseInstallationID, variables.MasterTokenExpirationSeconds)
	if errToken != nil {
		if appErr, ok := numan_error.AsAppError(errToken); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, appErr
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewInternal(errToken)
	}

	sessionPayload.CurrentSecret = security.DeriveNextSecret(sessionPayload.FirebaseInstallationID, sessionPayload.MasterToken, sessionPayload.MasterToken, sessionPayload.FirebaseInstallationID)
	sessionPayload.LastSecret = sessionPayload.FirebaseInstallationID

	newJWT, errJwt := pkg.GenerateToken(userPayload.ID, sessionPayload.FirebaseInstallationID, variables.JWTExpirationSeconds)
	if errJwt != nil {
		if appErr, ok := numan_error.AsAppError(errJwt); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, appErr
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewInternal(errJwt)
	}

	if input.Privacy.PostVisibilityDefault < variables.PostVisibilityAll || input.Privacy.PostVisibilityDefault > variables.PostVisibilityFriend {
		input.Privacy.PostVisibilityDefault = variables.PostVisibilityAll
	}
	settingsID := pkg.GenerateID()
	userSettingsPayload := user_settings_models.UserSettingsPayload{
		ID:                   settingsID,
		UserID:               newUserID,
		Privacy:              input.Privacy,
		Notifications:        input.Notifications,
		DisplayAndContent:    input.DisplayAndContent,
		TelemetryVector:      nil,
		TelemetryTags:        nil,
		TelemetryTimestamp:   0,
		TelemetryLangWeights: user_settings_models.DefaultLangWeights(input.DisplayAndContent.Language),
		CreatedAt:            domain.TimeToMillis(currentTime),
		UpdatedAt:            domain.TimeToMillis(currentTime),
	}

	if err := userPayload.Validate(); err != nil {
		// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	if err := sessionPayload.Validate(); err != nil {
		// Error already wrapped by SessionsPayload.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	if err := userSettingsPayload.Validate(); err != nil {
		// Error already wrapped by UserSettingsPayload.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	if passkeyToSave != nil {
		if err := passkeyToSave.Validate(); err != nil {
			// Error already wrapped by PasskeyPayload.Validate; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, err
		}
	}

	if errCache := cache_service.MarkUserTimelineEmpty(ctx, userPayload.ID); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_signup_timeline_init_failed")
	}
	if errCache := cache_service.SetSessionInCache(ctx, sessionPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("two_factor_signup_session_cache_set_failed")
	}
	if errCache := cache_service.AddUserToSpeedCache(ctx, userPayload, userSettingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_signup_user_speed_cache_add_failed")
	}
	if errCache := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_signup_user_settings_cache_set_failed")
	}

	if errQueue := redis.EnqueueDB(ctx, newUserID, 0, redis.EntityUser, redis.ActionCreate, userPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Action(numan_log.ActionCreate).Msg("two_factor_signup_user_enqueue_failed")
	}
	if errQueue := redis.EnqueueDB(ctx, newSessionID, newUserID, redis.EntitySession, redis.ActionCreate, sessionPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).SessionID(newSessionID).Action(numan_log.ActionCreate).Msg("two_factor_signup_session_enqueue_failed")
	}
	if errQueue := redis.EnqueueDB(ctx, settingsID, newUserID, redis.EntityUserSettings, redis.ActionCreate, userSettingsPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Entity("user_settings", settingsID).Action(numan_log.ActionCreate).Msg("two_factor_signup_user_settings_enqueue_failed")
	}

	if passkeyToSave != nil {
		if errCache := object_cache_service.SetPasskeyInObjectCache(ctx, *passkeyToSave); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Entity("passkey", passkeyToSave.ID).Msg("two_factor_signup_passkey_cache_set_failed")
		}
		if errQueue := redis.EnqueueDB(ctx, passkeyToSave.ID, newUserID, redis.EntityPasskey, redis.ActionCreate, *passkeyToSave, redis.TargetAll); errQueue != nil {
			numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Entity("passkey", passkeyToSave.ID).Action(numan_log.ActionCreate).Msg("two_factor_signup_passkey_enqueue_failed")
		}
	}

	if cuckoo.GlobalCuckoo != nil {
		cuckoo.GlobalCuckoo.Insert([]byte("username:" + userPayload.Username))
		cuckoo.GlobalCuckoo.Insert([]byte("email:" + userPayload.Email))
		cuckoo.GlobalCuckoo.Insert([]byte("phone:" + userPayload.Phone))
	}
	go func() {
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, "username", userPayload.Username)
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, "email", userPayload.Email)
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, "phone", userPayload.Phone)
	}()

	var avatarView media_models.MediaView
	if userPayload.ProfilePictureID > 0 {
		if view, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, newUserID, 0, newUserID); errMedia == nil {
			avatarView = view
		} else {
			numan_log.Warn(ctx).Err(errMedia).Int64(numan_log.LogKeyUserID, newUserID).MediaID(userPayload.ProfilePictureID).Msg("two_factor_signup_avatar_view_failed")
		}
	}

	go func(targetID int64, email, username string) {
		bgCtx := context.Background()
		if errEmail := email_service.DispatchEmail(
			bgCtx,
			targetID,
			email,
			"welcome",
			"Bienvenue sur Numan !",
			map[string]any{
				"Username": username,
			},
		); errEmail != nil {
			numan_log.Warn(bgCtx).Err(errEmail).Dep(numan_log.DepSMTP).Int64(numan_log.LogKeyUserID, targetID).Str("template", "welcome").Msg("two_factor_signup_welcome_email_dispatch_failed")
		}
	}(userPayload.ID, userPayload.Email, userPayload.Username)

	return two_factor_models.VerifyTwoFactorOutput{
		Flow:        "signup",
		UserID:      newUserID,
		MasterToken: sessionPayload.MasterToken,
		JWT:         newJWT,
		ExpiresAt:   sessionPayload.ExpiresAt,
		Avatar:      avatarView,
		Message:     "Inscription et double authentification validées avec succès.",
	}, nil
}

// MethodToBit convertit l'identifiant de méthode (1, 2, 3) en bitmask (1, 2, 4).
func methodToBit(method int) int {
	switch method {
	case variables.TwoFactorMethodEmail:
		return variables.TwoFactorBitEmail
	case variables.TwoFactorMethodTOTP:
		return variables.TwoFactorBitTOTP
	case variables.TwoFactorMethodPasskey:
		return variables.TwoFactorBitPasskey
	default:
		return 0
	}
}

// VerifyUserTwoFactorCode effectue une vérification cryptographique d'un code 2FA
// (TOTP RFC 6238 avec anti-rejeu ou OTP email stocké en L1) pour un utilisateur déjà authentifié.
func VerifyUserTwoFactorCode(ctx context.Context, userPayload auth_models.UserPayload, rawCode string) error {
	code := strings.TrimSpace(rawCode)
	if !userPayload.TwoFactorEnabled || code == "" {
		return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Ré-authentification 2FA requise.", nil)
	}

	// 1. Vérification TOTP RFC 6238 + protection anti-rejeu 90s
	if userPayload.TwoFactorMethod&variables.TwoFactorBitTOTP != 0 && userPayload.TOTPSecret != "" {
		if security.VerifyTOTP(userPayload.TOTPSecret, code, domain.NowTime()) {
			isFresh, errReplay := cache_service.ConsumeTOTPCode(ctx, userPayload.ID, code)
			if errReplay != nil {
				return errReplay
			}
			if !isFresh {
				return numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Ce code TOTP a déjà été utilisé. Attendez le prochain cycle de 30 secondes.", nil)
			}
			return nil
		}
	}

	// 2. Vérification OTP Email stocké dans Redis L1 (PreAuth keyed by userID)
	if userPayload.TwoFactorMethod&variables.TwoFactorBitEmail != 0 {
		preAuthKey := strconv.FormatInt(userPayload.ID, 10)
		session, errPreAuth := cache_service.GetPreAuthSession(ctx, preAuthKey)
		if errPreAuth == nil && session.UserID == userPayload.ID && session.CodeHash != "" {
			expectedHash := security.HashEmailOTP(code)
			if hmac.Equal([]byte(session.CodeHash), []byte(expectedHash)) {
				if errDel := cache_service.DeletePreAuthSession(ctx, session.Token); errDel != nil {
					numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_email_reauth_preauth_delete_failed")
				}
				return nil
			}
			if errInc := cache_service.IncrementPreAuthAttempts(ctx, session); errInc != nil {
				numan_log.Warn(ctx).Err(errInc).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_email_reauth_attempts_increment_failed")
			}
		}
	}

	return numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Code 2FA invalide ou expiré.", nil)
}
