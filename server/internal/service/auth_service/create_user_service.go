package auth_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/email_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CRÉATION D'UTILISATEUR (SIGN-UP)
// ############################################################################

// CreateUser orchestre l'inscription : règles métier, génération des modèles BDD,
// écriture asynchrone (Write-Behind) et upload de l'avatar.
func CreateUser(ctx context.Context, input auth_models.SignUpInput, ipAddress string) (auth_models.SignUpResponse, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by SignUpInput.Validate; propagate it without wrapping again.
		return auth_models.SignUpResponse{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLES ANTI-RÉINSCRIPTION (HARD BAN) & ATTESTATION ────

	emailHash := security.HashCanonicalEmail(input.Email)
	phoneHash := security.HashPhoneE164(input.Phone)
	deviceHash := security.HashDeviceToken(input.FirebaseInstallationID)

	if cache_service.IsEmailHashBannedCascade(ctx, emailHash) {
		numan_log.Warn(ctx).Str("signal", "email_hash").Msg("signup_blocked_hard_ban_evasion")
		return auth_models.SignUpResponse{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée avec ces informations.", nil)
	}
	if cache_service.IsPhoneHashBannedCascade(ctx, phoneHash) {
		numan_log.Warn(ctx).Str("signal", "phone_hash").Msg("signup_blocked_hard_ban_evasion")
		return auth_models.SignUpResponse{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée avec ces informations.", nil)
	}
	if cache_service.IsDeviceHashBannedCascade(ctx, variables.BannedDeviceTypeFirebase, deviceHash) {
		numan_log.Warn(ctx).Str("signal", "firebase_installation_id").Msg("signup_blocked_hard_ban_evasion")
		return auth_models.SignUpResponse{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée depuis cet appareil.", nil)
	}

	attRes, errAtt := attestation_service.VerifySignupAttestation(ctx, attestation_service.AttestationRequest{
		Platform:               input.Platform,
		AppAttestToken:         input.DeviceAttestationToken,
		AppAttestKeyID:         input.DeviceAttestationKeyID,
		DeviceCheckToken:       input.DeviceCheckToken,
		PlayIntegrityToken:     input.DeviceAttestationToken,
		WebTurnstileToken:      input.DeviceAttestationToken,
		RemoteIP:               ipAddress,
		HardwareIDHash:         input.HardwareIDHash,
		FirebaseInstallationID: input.FirebaseInstallationID,
	})
	if errAtt != nil {
		// Error already wrapped by attestation_service.VerifySignupAttestation; propagate it without wrapping again.
		return auth_models.SignUpResponse{}, errAtt
	}

	// ── ÉTAPE 1b : RÈGLES MÉTIER ET VÉRIFICATIONS D'UNICITÉ ────────────────

	if service.IsUnique(ctx, redis.EntityUser, "username", input.Username) == 0 {
		return auth_models.SignUpResponse{}, numan_error.NewConflict(numan_error.CodeConflict, "Ce nom d'utilisateur est déjà pris.", nil)
	}
	if service.IsUnique(ctx, redis.EntityUser, "email", input.Email) == 0 {
		return auth_models.SignUpResponse{}, numan_error.NewConflict(numan_error.CodeConflict, "Cet email est déjà utilisé.", nil)
	}
	if service.IsUnique(ctx, redis.EntityUser, "phone", input.Phone) == 0 {
		return auth_models.SignUpResponse{}, numan_error.NewConflict(numan_error.CodeConflict, "Ce numéro de téléphone est déjà utilisé.", nil)
	}

	parsedBirthdate, errParse := time.Parse("02012006", input.Birthdate)
	if errParse != nil {
		return auth_models.SignUpResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le format de la date de naissance est invalide.", errParse)
	}

	userAgeInYears := time.Since(parsedBirthdate).Hours() / 24 / 365
	if userAgeInYears < 13 {
		return auth_models.SignUpResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Vous devez avoir au moins 13 ans pour vous inscrire.", nil)
	}
	if userAgeInYears > 120 {
		return auth_models.SignUpResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La date de naissance fournie est incohérente.", nil)
	}

	if input.Gender < 0 || input.Gender > 2 {
		return auth_models.SignUpResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le genre sélectionné n'est pas reconnu.", nil)
	}

	// Interception Double Authentification (2FA) si demandée dès l'inscription
	if input.TwoFactorMethod > 0 {
		// Error already wrapped by initiateSignupTwoFactorChallenge; propagate it without wrapping again.
		return initiateSignupTwoFactorChallenge(ctx, input, ipAddress)
	}

	// ── ÉTAPE 2 : GÉNÉRATION DES MODÈLES DE DONNÉES (La source de vérité) ──

	currentTime := domain.NowTime()
	newUserID := pkg.GenerateID()
	newSessionID := pkg.GenerateID()

	numan_log.Info(ctx).Int64(numan_log.LogKeyUserID, newUserID).Msg("user_signup_started")

	// ACTIVATION DU MÉDIA (Processus Out-of-Band)
	if input.ProfilePictureID > 0 {
		if errMedia := media_service.ActivateMediaBatch(ctx, []int64{input.ProfilePictureID}, newUserID); errMedia != nil {
			// Error already wrapped by ActivateMediaBatch; propagate it without wrapping again.
			return auth_models.SignUpResponse{}, errMedia
		}
	}

	// Évaluation silencieuse du risque réseau/comportemental (sans blocage IP sec ni indice à l'attaquant)
	riskAssessment := anti_ban_service.EvaluateSignupRisk(ctx, newUserID, ipAddress, input, attRes)
	initialTrustScore := variables.TrustScoreInitial
	if riskAssessment.ShouldSilentQuarantine {
		initialTrustScore = variables.TrustScoreSilentQuarantine
	}

	// A. Hydratation du Payload Utilisateur Principal
	userPayload := auth_models.UserPayload{
		ID:                      newUserID,
		Username:                input.Username,
		Email:                   input.Email,
		EmailVerified:           false,
		Phone:                   input.Phone,
		PhoneVerified:           false,
		PasswordHash:            input.PasswordHash,
		FirstName:               pkg.CleanStr(input.FirstName),
		LastName:                pkg.CleanStr(input.LastName),
		Birthdate:               domain.TimeToMillis(parsedBirthdate),
		Sex:                     input.Gender,
		Bio:                     pkg.CleanStr(input.Bio),
		ProfilePictureID:        input.ProfilePictureID,
		Grade:                   0,
		Location:                pkg.CleanStr(input.Location),
		School:                  pkg.CleanStr(input.School),
		Work:                    pkg.CleanStr(input.Work),
		Badges:                  auth_models.UserBadges{},
		Desactivated:            false,
		Banned:                  false,
		TrustScore:              initialTrustScore,
		ModeratorTrustScore:     variables.ModTrustInitial,
		BlameCount:              0,
		QuarantinePostsApproved: 0,
		TwoFactorEnabled:        false,
		TwoFactorMethod:         0,
		TOTPSecret:              "",
		CreatedAt:               domain.TimeToMillis(currentTime),
		UpdatedAt:               domain.TimeToMillis(currentTime),
	}

	// B. Hydratation du Payload de la Session Appareil
	sessionPayload := auth_models.SessionsPayload{
		ID:                     newSessionID,
		UserID:                 newUserID,
		FirebaseInstallationID: input.FirebaseInstallationID,
		DeviceInfo:             input.DeviceInfo,
		IPHistory:              []string{ipAddress},
		CreatedAt:              domain.TimeToMillis(currentTime),
		ExpiresAt:              domain.TimeToMillis(currentTime.Add(time.Duration(variables.MasterTokenExpirationSeconds) * time.Second)),
		ToleranceTime:          domain.TimeToMillis(currentTime.Add(time.Duration(variables.ToleranceTimeSeconds) * time.Second)),
	}

	// Génération des Tokens Sécurisés
	var errToken error
	sessionPayload.MasterToken, errToken = pkg.GenerateToken(userPayload.ID, sessionPayload.FirebaseInstallationID, variables.MasterTokenExpirationSeconds)
	if errToken != nil {
		if appErr, ok := numan_error.AsAppError(errToken); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return auth_models.SignUpResponse{}, appErr
		}
		return auth_models.SignUpResponse{}, numan_error.NewInternal(errToken)
	}

	sessionPayload.CurrentSecret = security.DeriveNextSecret(sessionPayload.FirebaseInstallationID, sessionPayload.MasterToken, sessionPayload.MasterToken, sessionPayload.FirebaseInstallationID)
	sessionPayload.LastSecret = sessionPayload.FirebaseInstallationID

	newJWT, errJwt := pkg.GenerateToken(userPayload.ID, sessionPayload.FirebaseInstallationID, variables.JWTExpirationSeconds)
	if errJwt != nil {
		if appErr, ok := numan_error.AsAppError(errJwt); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return auth_models.SignUpResponse{}, appErr
		}
		return auth_models.SignUpResponse{}, numan_error.NewInternal(errJwt)
	}

	// C. Hydratation des Paramètres Utilisateurs (Settings)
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
		TelemetryVector:      nil, // Profil vierge à l'inscription
		TelemetryTags:        nil,
		TelemetryTimestamp:   0,
		TelemetryLangWeights: user_settings_models.DefaultLangWeights(input.DisplayAndContent.Language),
		CreatedAt:            domain.TimeToMillis(currentTime),
		UpdatedAt:            domain.TimeToMillis(currentTime),
	}

	if err := userPayload.Validate(); err != nil {
		// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
		return auth_models.SignUpResponse{}, err
	}
	if err := sessionPayload.Validate(); err != nil {
		// Error already wrapped by SessionsPayload.Validate; propagate it without wrapping again.
		return auth_models.SignUpResponse{}, err
	}
	if err := userSettingsPayload.Validate(); err != nil {
		// Error already wrapped by UserSettingsPayload.Validate; propagate it without wrapping again.
		return auth_models.SignUpResponse{}, err
	}

	// ── ÉTAPE 3 : MISE EN CACHE IMMÉDIATE (L1 RAM - Évite les latences) ────

	if errCache := cache_service.MarkUserTimelineEmpty(ctx, userPayload.ID); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_timeline_init_failed")
	}

	if errCache := cache_service.SetSessionInCache(ctx, sessionPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("signup_session_cache_set_failed")
	}

	if errCache := cache_service.AddUserToSpeedCache(ctx, userPayload, userSettingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_user_speed_cache_add_failed")
	}

	if errCache := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_user_settings_cache_set_failed")
	}

	// ── ÉTAPE 4 : PERSISTANCE ASYNCHRONE (Write-Behind vers L2/L3) ─────────

	if errQueue := redis.EnqueueDB(ctx, newUserID, 0, redis.EntityUser, redis.ActionCreate, userPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Action(numan_log.ActionCreate).Msg("signup_user_enqueue_failed")
	}

	if errQueue := redis.EnqueueDB(ctx, newSessionID, newUserID, redis.EntitySession, redis.ActionCreate, sessionPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).SessionID(newSessionID).Action(numan_log.ActionCreate).Msg("signup_session_enqueue_failed")
	}

	if errQueue := redis.EnqueueDB(ctx, settingsID, newUserID, redis.EntityUserSettings, redis.ActionCreate, userSettingsPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Entity("user_settings", settingsID).Action(numan_log.ActionCreate).Msg("signup_user_settings_enqueue_failed")
	}
	compliance_service.RecordLCENEvent(ctx, newUserID, newSessionID, compliance_models.LCENActionCreate, compliance_models.LCENEntityUser, newUserID)

	if riskAssessment.ShouldSilentQuarantine {
		anti_ban_service.RaiseModerationEvasionAlert(ctx, newUserID, riskAssessment.RiskScore, riskAssessment.Signals, "silent_quarantine_on_signup")
	}

	if input.ProfilePictureID > 0 {
		go func(targetUserID, avatarMediaID int64) {
			bgCtx := numan_log.DetachContext(ctx)
			if _, errMatch := anti_ban_service.CheckMediaAgainstBannedUsers(bgCtx, targetUserID, avatarMediaID); errMatch != nil {
				numan_log.Warn(bgCtx).Err(errMatch).Int64(numan_log.LogKeyUserID, targetUserID).MediaID(avatarMediaID).Msg("signup_avatar_phash_check_failed")
			}
		}(newUserID, input.ProfilePictureID)
	}

	// ── ÉTAPE 5 : CUCKOO FILTERS (Prévention O(1) de l'unicité en RAM) ─────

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

	// ── ÉTAPE 6 : RÉPONSE DÉFINITIVE PRÊTE À ÊTRE SÉRIALISÉE ───────────────

	var avatarView media_models.MediaView
	if userPayload.ProfilePictureID > 0 {
		if view, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, newUserID, 0, newUserID); errMedia == nil {
			avatarView = view
		} else {
			numan_log.Warn(ctx).Err(errMedia).Int64(numan_log.LogKeyUserID, newUserID).MediaID(userPayload.ProfilePictureID).Msg("signup_avatar_view_generate_failed")
		}
	}

	// EXPÉDITION ASYNCHRONE DE L'EMAIL DE BIENVENUE
	// Exécuté dans une goroutine dédiée avec context.Background() pour ne pas impacter le temps de réponse HTTP (< 5ms)
	go func(targetID int64, email, username string) {
		bgCtx := numan_log.DetachContext(ctx)
		errEmail := email_service.DispatchEmail(
			bgCtx,
			targetID,
			email,
			"welcome",
			"Bienvenue sur Numan !",
			map[string]any{
				"Username": username,
			},
		)
		if errEmail != nil {
			numan_log.Warn(bgCtx).Err(errEmail).Dep(numan_log.DepSMTP).Int64(numan_log.LogKeyUserID, targetID).Str("template", "welcome").Msg("signup_welcome_email_dispatch_failed")
		}
	}(userPayload.ID, userPayload.Email, userPayload.Username)

	return auth_models.SignUpResponse{
		RequiresTwoFactor: false,
		UserID:            newUserID,
		MasterToken:       sessionPayload.MasterToken,
		JWT:               newJWT,
		ExpiresAt:         sessionPayload.ExpiresAt,
		Message:           "Inscription validée avec succès.",
		Avatar:            avatarView,
		TrustScore:        userPayload.TrustScore,
	}, nil
}
