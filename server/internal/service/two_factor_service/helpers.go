package two_factor_service

import (
	"context"
	"fmt"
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
			numan_log.Warn(ctx).Err(errMongo).Int64("user_id", userID).Msg("Échec L2 lors du chargement de l'utilisateur en 2FA")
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
		numan_log.Warn(ctx).Err(errQueue).Int64("user_id", userPayload.ID).Msg("Échec de l'auto-guérison L3->L2 de l'utilisateur en 2FA")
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
			numan_log.Warn(ctx).Err(errL1).Int64("user_id", userPayload.ID).Msg("Échec de la récupération de la session depuis le cache L1 lors de la finalisation 2FA")
		}
	}

	if sessionPayload.ID == 0 {
		var errL2 error
		sessionPayload, errL2 = mongo.MongoLoadSession(ctx, userPayload.ID, deviceFirebaseID, "", "")
		if errL2 != nil {
			if appErr, ok := numan_error.AsAppError(errL2); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errL2).Int64("user_id", userPayload.ID).Msg("Échec de la récupération de la session depuis Mongo L2 lors de la finalisation 2FA")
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
						numan_log.Warn(bgCtx).Err(errQueue).Int64("session_id", s.ID).Msg("Échec de l'auto-guérison L3->L2 de la session lors de la finalisation 2FA")
					}
				}(sessionPayload)
			}
		}
		if sessionPayload.ID != 0 {
			if errSet := cache_service.SetSessionInCache(ctx, sessionPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Int64("session_id", sessionPayload.ID).Msg("Échec de l'auto-guérison L1 de la session lors de la finalisation 2FA")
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
		numan_log.Warn(ctx).Err(errSet).Int64("session_id", sessionPayload.ID).Msg("Échec mise en cache L1 de la session lors de la finalisation 2FA")
	}

	timelineKey := fmt.Sprintf("profile:posts:zset:%d", userPayload.ID)
	if timelineExists, errTimeline := redis.Exists(ctx, timelineKey); errTimeline != nil || !timelineExists {
		if errMark := cache_service.MarkUserTimelineEmpty(ctx, userPayload.ID); errMark != nil {
			numan_log.Warn(ctx).Err(errMark).Int64("user_id", userPayload.ID).Msg("Échec initialisation Timeline ZSET lors de la finalisation 2FA")
		}
	}

	var liteUser lite_models.UserLiteRequest
	if errSpeed := redis.UsersLite.GetObject(ctx, userPayload.ID, &liteUser); errSpeed != nil {
		settingsPayload, errSet := object_cache_service.GetUserSettingsCascade(ctx, userPayload.ID)
		if errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Int64("user_id", userPayload.ID).Msg("Échec récupération Settings pour Speed Cache lors de la finalisation 2FA")
		} else if errAdd := cache_service.AddUserToSpeedCache(ctx, userPayload, settingsPayload); errAdd != nil {
			numan_log.Warn(ctx).Err(errAdd).Int64("user_id", userPayload.ID).Msg("Échec ajout User au Speed Cache lors de la finalisation 2FA")
		}
	}

	dbAction := redis.ActionUpdate
	if isNewSession {
		dbAction = redis.ActionCreate
	}
	if errQueue := redis.EnqueueDB(ctx, sessionPayload.ID, userPayload.ID, redis.EntitySession, dbAction, sessionPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("session_id", sessionPayload.ID).Msg("Rupture du Write-Behind pour la session lors de la finalisation 2FA")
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
		ID:                 settingsID,
		UserID:             newUserID,
		Privacy:            input.Privacy,
		Notifications:      input.Notifications,
		DisplayAndContent:  input.DisplayAndContent,
		TelemetryVector:    nil,
		TelemetryTags:      nil,
		TelemetryTimestamp: 0,
		CreatedAt:          domain.TimeToMillis(currentTime),
		UpdatedAt:          domain.TimeToMillis(currentTime),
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
		numan_log.Warn(ctx).Err(errCache).Int64("user_id", userPayload.ID).Msg("Échec initialisation Timeline ZSET après inscription 2FA")
	}
	if errCache := cache_service.SetSessionInCache(ctx, sessionPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("session_id", sessionPayload.ID).Msg("Échec mise en cache L1 de la session après inscription 2FA")
	}
	if errCache := cache_service.AddUserToSpeedCache(ctx, userPayload, userSettingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("user_id", userPayload.ID).Msg("Échec mise en Speed Cache L1 de l'utilisateur après inscription 2FA")
	}
	if errCache := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("user_id", userPayload.ID).Msg("Échec mise en cache L1 des UserSettings après inscription 2FA")
	}

	if errQueue := redis.EnqueueDB(ctx, newUserID, 0, redis.EntityUser, redis.ActionCreate, userPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("user_id", newUserID).Msg("CRITICAL: Impossible d'enqueue le User après inscription 2FA")
	}
	if errQueue := redis.EnqueueDB(ctx, newSessionID, newUserID, redis.EntitySession, redis.ActionCreate, sessionPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("session_id", newSessionID).Msg("CRITICAL: Impossible d'enqueue la Session après inscription 2FA")
	}
	if errQueue := redis.EnqueueDB(ctx, settingsID, newUserID, redis.EntityUserSettings, redis.ActionCreate, userSettingsPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("settings_id", settingsID).Msg("CRITICAL: Impossible d'enqueue les UserSettings après inscription 2FA")
	}

	if passkeyToSave != nil {
		if errCache := object_cache_service.SetPasskeyInObjectCache(ctx, *passkeyToSave); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Int64("user_id", newUserID).Int64("passkey_id", passkeyToSave.ID).Msg("Échec mise en cache L1 de la Passkey après inscription 2FA")
		}
		if errQueue := redis.EnqueueDB(ctx, passkeyToSave.ID, newUserID, redis.EntityPasskey, redis.ActionCreate, *passkeyToSave, redis.TargetAll); errQueue != nil {
			numan_log.Error(ctx).Err(errQueue).Int64("user_id", newUserID).Int64("passkey_id", passkeyToSave.ID).Msg("CRITICAL: Impossible d'enqueue la Passkey après inscription 2FA")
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
			numan_log.Warn(ctx).Err(errMedia).Int64("user_id", newUserID).Int64("media_id", userPayload.ProfilePictureID).Msg("Impossible de générer la vue média pour l'avatar après inscription 2FA")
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
			numan_log.Error(bgCtx).Err(errEmail).Int64("user_id", targetID).Str("template", "welcome").Msg("Write-Behind : Échec de la mise en file d'attente de l'email de bienvenue après inscription 2FA")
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
