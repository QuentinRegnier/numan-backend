package two_factor_service

import (
	"context"
	"crypto/hmac"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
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

// loadUserByIDCascade charge un utilisateur par son ID via la cascade L1 (Tier 1 Core UsersAuth) -> L2 -> L3.
func loadUserByIDCascade(ctx context.Context, userID int64) (auth_models.UserPayload, error) {
	return cache_service.GetUserAuthCascade(ctx, userID)
}

func normalizeTwoFactorUserSettings(s *user_settings_models.UserSettingsPayload) {
	if s.Privacy.PostVisibilityDefault < variables.PostVisibilityAll || s.Privacy.PostVisibilityDefault > variables.PostVisibilityFriend {
		s.Privacy.PostVisibilityDefault = variables.PostVisibilityFriend
	}
}

// finalizeLoginSession crée ou met à jour la session appareil après validation 2FA au Login.
func finalizeLoginSession(
	ctx context.Context,
	userPayload auth_models.UserPayload,
	input auth_models.LoginInput,
	ipAddresses []string,
) (two_factor_models.VerifyTwoFactorOutput, error) {
	prefetch := cache_service.PrefetchLoginL1(ctx, userPayload.ID, input.FirebaseInstallationID)
	prefetch.User = userPayload
	prefetch.HasUser = true
	return finalizeLoginFromPrefetch(ctx, userPayload.ID, input, ipAddresses, prefetch)
}

// finalizeLoginFromPrefetch finalise la connexion 2FA à partir du préchargement L1 en 1 RTT,
// parallélise les éventuels fallbacks L2/L3 indépendants (User, Session, UserSettings) et
// regroupe toutes les écritures L1 + Write-Behind dans un unique pipeline final.
func finalizeLoginFromPrefetch(
	ctx context.Context,
	userID int64,
	input auth_models.LoginInput,
	ipAddresses []string,
	prefetch cache_service.TwoFactorLoginPrefetch,
) (two_factor_models.VerifyTwoFactorOutput, error) {
	if userID <= 0 {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	// NL-10 : Re-vérification fail-closed avant finalisation d'une session 2FA en cours (Email/TOTP/Passkey)
	if errBlock := cache_service.CheckUserBlockedFailClosed(ctx, userID); errBlock != nil {
		return two_factor_models.VerifyTwoFactorOutput{}, errBlock
	}
	if prefetch.HasUser && (prefetch.User.Banned || prefetch.User.Desactivated) {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "Ce compte est bloqué ou désactivé.", nil)
	}

	currentTime := domain.NowTime()
	deviceFirebaseID := input.FirebaseInstallationID

	userPayload := prefetch.User
	sessionPayload := prefetch.Session
	settingsPayload := prefetch.Settings
	hasTimeline := prefetch.HasTimeline

	var (
		userErr          error
		sessionErr       error
		healUserAuth     bool
		userFromPG       bool
		haveSettings     bool
		healUserSettings bool
		settingsFromPG   bool
	)

	if !prefetch.HasUserLite && prefetch.HasSettings {
		normalizeTwoFactorUserSettings(&settingsPayload)
		haveSettings = true
	}

	needUser := !prefetch.HasUser
	needSession := !prefetch.HasSession
	needSettings := !prefetch.HasUserLite && !prefetch.HasSettings
	needTimelineCheck := !prefetch.TimelineChecked

	fetchUser := func() {
		u, errMongo := mongo.MongoLoadUser(ctx, userID, "", "", "")
		if errMongo == nil && u.ID != 0 {
			userPayload = u
			healUserAuth = true
			return
		}
		if errMongo != nil {
			if appErr, ok := numan_error.AsAppError(errMongo); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Entity("user", userID).Msg("user_auth_l2_load_failed")
			}
		}
		u, errPg := postgresgo.FuncLoadUser(ctx, userID, "", "", "")
		if errPg != nil {
			userErr = errPg
			return
		}
		if u.ID == 0 {
			userErr = numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
			return
		}
		userPayload = u
		healUserAuth = true
		userFromPG = true
	}

	fetchSession := func() {
		s, errL2 := mongo.MongoLoadSession(ctx, userID, deviceFirebaseID, "", "")
		if errL2 != nil {
			if appErr, ok := numan_error.AsAppError(errL2); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).Int64(numan_log.LogKeyUserID, userID).Msg("two_factor_session_l2_load_failed")
			}
		}
		if s.ID != 0 {
			sessionPayload = s
			return
		}
		s, errPg := postgresgo.FuncLoadSession(ctx, -1, userID, deviceFirebaseID, "")
		if errPg != nil {
			sessionErr = errPg
			return
		}
		sessionPayload = s
	}

	fetchSettings := func() {
		if !prefetch.SettingsChecked {
			s, errSet := object_cache_service.GetUserSettingsCascade(ctx, userID)
			if errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Int64(numan_log.LogKeyUserID, userID).Msg("two_factor_settings_speed_cache_read_failed")
				return
			}
			if s.ID != 0 {
				settingsPayload = s
				haveSettings = true
			}
			return
		}

		// L1 UserSettings déjà vérifié lors du prefetch 1 RTT (miss confirmé) : cascade directe L2 -> L3.
		if s, found, errMongo := mongo.MongoGetUserSettings(ctx, userID); errMongo != nil {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("user_settings_l2_read_failed")
		} else if found && s.ID != 0 {
			normalizeTwoFactorUserSettings(&s)
			settingsPayload = s
			haveSettings = true
			healUserSettings = true
			return
		}

		s, errPg := postgresgo.FuncLoadUserSettings(ctx, userID)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Int64(numan_log.LogKeyUserID, userID).Msg("two_factor_settings_speed_cache_read_failed")
			return
		}
		if s.ID != 0 {
			normalizeTwoFactorUserSettings(&s)
			settingsPayload = s
			haveSettings = true
			healUserSettings = true
			settingsFromPG = true
			return
		}
		numan_log.Warn(ctx).Err(numan_error.NewNotFound(numan_error.CodeNotFound, "Paramètres utilisateur introuvables.", nil)).Int64(numan_log.LogKeyUserID, userID).Msg("two_factor_settings_speed_cache_read_failed")
	}

	checkTimeline := func() {
		exists, errTl := redis.UserTimeline.ExistsInt64(ctx, userID)
		hasTimeline = errTl == nil && exists
	}

	var tasksBuf [4]func()
	tasks := tasksBuf[:0]
	if needUser {
		tasks = append(tasks, fetchUser)
	}
	if needSession {
		tasks = append(tasks, fetchSession)
	}
	if needSettings {
		tasks = append(tasks, fetchSettings)
	}
	if needTimelineCheck {
		tasks = append(tasks, checkTimeline)
	}

	if len(tasks) == 1 {
		tasks[0]()
	} else if len(tasks) > 1 {
		var wg sync.WaitGroup
		wg.Add(len(tasks) - 1)
		for i := 1; i < len(tasks); i++ {
			fn := tasks[i]
			go func() {
				defer wg.Done()
				fn()
			}()
		}
		tasks[0]()
		wg.Wait()
	}

	if userErr != nil {
		// Error already wrapped by FuncLoadUser / GetUserAuthCascade; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, userErr
	}
	if sessionErr != nil {
		// Error already wrapped by FuncLoadSession; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, sessionErr
	}

	isNewSession := false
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

	dbAction := redis.ActionUpdate
	if isNewSession {
		dbAction = redis.ActionCreate
	}

	var enqueueBuf [3]redis.EnqueueItem
	enqueueItems := append(enqueueBuf[:0], redis.EnqueueItem{
		ID:           sessionPayload.ID,
		PartitionKey: userPayload.ID,
		Entity:       redis.EntitySession,
		Action:       dbAction,
		Data:         sessionPayload,
		Target:       redis.TargetAll,
	})
	if userFromPG {
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           userPayload.ID,
			PartitionKey: 0,
			Entity:       redis.EntityUser,
			Action:       redis.ActionUpdate,
			Data:         userPayload,
			Target:       redis.TargetMongo,
		})
	}
	if settingsFromPG {
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           settingsPayload.ID,
			PartitionKey: settingsPayload.UserID,
			Entity:       redis.EntityUserSettings,
			Action:       redis.ActionUpdate,
			Data:         settingsPayload,
			Target:       redis.TargetMongo,
		})
	}

	cache_service.CommitLoginCacheAndQueue(ctx, cache_service.LoginCommitParams{
		User:              userPayload,
		Session:           sessionPayload,
		Settings:          settingsPayload,
		HealUserAuth:      healUserAuth,
		WriteSpeedCache:   !prefetch.HasUserLite && haveSettings,
		HealUserSettings:  healUserSettings,
		MarkTimelineEmpty: !hasTimeline,
		EnqueueItems:      enqueueItems,
	})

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

	if errCache := cache_service.SetUserAuthInCache(ctx, userPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_signup_user_auth_cache_set_failed")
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

	enqueueItems := make([]redis.EnqueueItem, 3, 4)
	enqueueItems[0] = redis.EnqueueItem{ID: newUserID, PartitionKey: 0, Entity: redis.EntityUser, Action: redis.ActionCreate, Data: userPayload, Target: redis.TargetAll}
	enqueueItems[1] = redis.EnqueueItem{ID: newSessionID, PartitionKey: newUserID, Entity: redis.EntitySession, Action: redis.ActionCreate, Data: sessionPayload, Target: redis.TargetAll}
	enqueueItems[2] = redis.EnqueueItem{ID: settingsID, PartitionKey: newUserID, Entity: redis.EntityUserSettings, Action: redis.ActionCreate, Data: userSettingsPayload, Target: redis.TargetAll}

	if passkeyToSave != nil {
		if errCache := object_cache_service.SetPasskeyInObjectCache(ctx, *passkeyToSave); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Entity("passkey", passkeyToSave.ID).Msg("two_factor_signup_passkey_cache_set_failed")
		}
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           passkeyToSave.ID,
			PartitionKey: newUserID,
			Entity:       redis.EntityPasskey,
			Action:       redis.ActionCreate,
			Data:         *passkeyToSave,
			Target:       redis.TargetAll,
		})
	}
	if errQueue := redis.EnqueueDBBatch(ctx, enqueueItems); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Action(numan_log.ActionCreate).Msg("two_factor_signup_batch_enqueue_failed")
	}

	// NL-6 : Fermeture du contournement 2FA — toute inscription finalisée via 2FA enregistre
	// obligatoirement son évaluation anti-ban-evasion à l'état `pending` avant le paywall.
	nowMs := domain.TimeToMillis(currentTime)
	riskEvalCtx := postgresgo.SignupRiskEvalContext{
		IP:             ipAddr,
		Platform:       input.Platform,
		HardwareIDHash: input.HardwareIDHash,
		DeviceInfo:     input.DeviceInfo,
	}
	if pgInfra.WriteDB() != nil {
		if errRiskPg := postgresgo.FuncUpsertSignupRiskPending(ctx, newUserID, riskEvalCtx, variables.SignupRiskDefaultMaxAttempts, nowMs); errRiskPg != nil {
			numan_log.Error(ctx).Err(errRiskPg).Dep(numan_log.DepPostgres).Int64(numan_log.LogKeyUserID, newUserID).Msg("two_factor_signup_risk_pending_persist_failed")
			return two_factor_models.VerifyTwoFactorOutput{}, errRiskPg
		}
	}
	if errRiskL1 := cache_service.SetSignupRiskStatusL1(ctx, newUserID, variables.SignupRiskStatusPending); errRiskL1 != nil {
		numan_log.Warn(ctx).Err(errRiskL1).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Msg("two_factor_signup_risk_status_l1_init_failed")
	}
	if errStream := cache_service.EnqueueSignupRiskStream(ctx, newUserID); errStream != nil {
		numan_log.Warn(ctx).Err(errStream).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Msg("two_factor_signup_risk_stream_xadd_failed")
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
