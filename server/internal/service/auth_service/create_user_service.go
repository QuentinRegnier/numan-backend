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
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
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

	bannedSignal, isBanned, errBan := cache_service.CheckSignupBansAuthoritative(ctx, emailHash, phoneHash, variables.BannedDeviceTypeFirebase, deviceHash)
	if errBan != nil {
		// NL-6 fail-closed : impossible de garantir la validité des blacklists -> refuser l'inscription (503).
		return auth_models.SignUpResponse{}, errBan
	}
	if isBanned {
		numan_log.Warn(ctx).Str("signal", bannedSignal).Msg("signup_blocked_hard_ban_evasion")
		if bannedSignal == "firebase_installation_id" {
			return auth_models.SignUpResponse{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée depuis cet appareil.", nil)
		}
		return auth_models.SignUpResponse{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée avec ces informations.", nil)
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

	parsedBirthdate, okBirthdate := auth_models.ParseBirthdateDDMMYYYY(input.Birthdate)
	if !okBirthdate {
		return auth_models.SignUpResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le format de la date de naissance est invalide.", nil)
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

	// NL-6 : EvaluateSignupRisk est déplacé en asynchrone durable (PostgreSQL auth.signup_risk_evaluations + Redis Stream)
	// pendant la fenêtre naturelle du paywall. L'accès au paiement (POST /billing/checkout + webhook) est
	// strictement bloqué tant que l'évaluation n'est pas explicitement passée à `approved`.
	initialTrustScore := variables.TrustScoreInitial
	clientMeta := compliance_models.ClientMetaFromContext(ctx)
	effectiveIP := clientMeta.IP
	if effectiveIP == "" {
		effectiveIP = compliance_models.NormalizeClientIP(ipAddress)
	}
	riskEvalCtx := postgres.SignupRiskEvalContext{
		IP:             effectiveIP,
		UserAgentHash:  clientMeta.UserAgentHash,
		Platform:       input.Platform,
		HardwareIDHash: input.HardwareIDHash,
		AttVerified:    attRes.Verified,
		DeviceInfo:     input.DeviceInfo,
	}
	if pgInfra.WriteDB() != nil {
		if errRiskPg := postgres.FuncUpsertSignupRiskPending(ctx, newUserID, riskEvalCtx, variables.SignupRiskDefaultMaxAttempts, domain.TimeToMillis(currentTime)); errRiskPg != nil {
			numan_log.Error(ctx).Err(errRiskPg).Dep(numan_log.DepPostgres).Int64(numan_log.LogKeyUserID, newUserID).Msg("signup_risk_pending_persist_failed")
			return auth_models.SignUpResponse{}, errRiskPg
		}
	}
	if errRiskL1 := cache_service.SetSignupRiskStatusL1(ctx, newUserID, variables.SignupRiskStatusPending); errRiskL1 != nil {
		numan_log.Warn(ctx).Err(errRiskL1).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Msg("signup_risk_status_l1_init_failed")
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

	// ── ÉTAPE 3 & 4 : MISE EN CACHE L1 + PERSISTANCE ASYNCHRONE EN 1 RTT ──

	var enqueueBuf [4]redis.EnqueueItem
	enqueueBuf[0] = redis.EnqueueItem{ID: newUserID, PartitionKey: 0, Entity: redis.EntityUser, Action: redis.ActionCreate, Data: userPayload, Target: redis.TargetAll}
	enqueueBuf[1] = redis.EnqueueItem{ID: newSessionID, PartitionKey: newUserID, Entity: redis.EntitySession, Action: redis.ActionCreate, Data: sessionPayload, Target: redis.TargetAll}
	enqueueBuf[2] = redis.EnqueueItem{ID: settingsID, PartitionKey: newUserID, Entity: redis.EntityUserSettings, Action: redis.ActionCreate, Data: userSettingsPayload, Target: redis.TargetAll}
	enqueueBatch := enqueueBuf[:3]
	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(ctx, newUserID, newSessionID, compliance_models.LCENActionCreate, compliance_models.LCENEntityUser, newUserID)
	if lcenOK {
		enqueueBuf[3] = lcenItem
		enqueueBatch = enqueueBuf[:4]
	}

	commitRes := cache_service.CommitSignupStateAndEnqueue(ctx, userPayload, sessionPayload, userSettingsPayload, enqueueBatch)
	if commitRes.ErrUserAuth != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrUserAuth).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_user_auth_cache_set_failed")
	}
	if commitRes.ErrTimeline != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrTimeline).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_timeline_init_failed")
	} else if commitRes.ErrTimelineTTL != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrTimelineTTL).Dep(numan_log.DepRedis).TargetUserID(userPayload.ID).Msg("user_timeline_ttl_refresh_failed")
	}
	if commitRes.ErrSession != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrSession).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("signup_session_cache_set_failed")
	}
	if commitRes.ErrLex != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrLex).Dep(numan_log.DepRedis).TargetUserID(userPayload.ID).Msg("user_lex_index_update_failed")
	}
	if commitRes.ErrUserLite != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrUserLite).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_user_speed_cache_add_failed")
	}
	if commitRes.ErrUserLang != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrUserLang).Dep(numan_log.DepRedis).TargetUserID(userPayload.ID).Msg("user_lang_index_update_failed")
	}
	if commitRes.ErrUserSettings != nil {
		numan_log.Warn(ctx).Err(commitRes.ErrUserSettings).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("signup_user_settings_cache_set_failed")
	}
	if commitRes.ErrEnqueue != nil {
		numan_log.Error(ctx).Err(commitRes.ErrEnqueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Action(numan_log.ActionCreate).Msg("signup_batch_enqueue_failed")
	} else if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	// NL-6 : réveil immédiat du worker EvaluateSignupRisk via Redis Stream (PostgreSQL reste la source durable de vérité)
	if errStream := cache_service.EnqueueSignupRiskStream(ctx, newUserID); errStream != nil {
		numan_log.Warn(ctx).Err(errStream).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, newUserID).Msg("signup_risk_stream_xadd_failed_pg_sweeper_will_recover")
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

	cuckoo.InsertGlobalUserIdentifiers(userPayload.Username, userPayload.Email, userPayload.Phone)

	go func(username, email, phone string) {
		cuckoo.BroadcastCuckooUpdatesBatch(cuckoo.ActionAdd, [][2]string{
			{"username", username},
			{"email", email},
			{"phone", phone},
		})
	}(userPayload.Username, userPayload.Email, userPayload.Phone)

	// ── ÉTAPE 6 : RÉPONSE DÉFINITIVE PRÊTE À ÊTRE SÉRIALISÉE ───────────────

	var avatarView media_models.MediaView
	if userPayload.ProfilePictureID > 0 {
		if view, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, newUserID, 0, newUserID); errMedia == nil {
			avatarView = view
		} else {
			numan_log.Warn(ctx).Err(errMedia).Int64(numan_log.LogKeyUserID, newUserID).MediaID(userPayload.ProfilePictureID).Msg("signup_avatar_view_generate_failed")
		}
	}

	// EXPÉDITION ASYNCHRONE DE L'EMAIL DE BIENVENUE (uniquement si MasterEmailEnabled est actif)
	// Exécuté dans une goroutine dédiée avec context détaché pour ne pas impacter le temps de réponse HTTP.
	if userSettingsPayload.Notifications.MasterEmailEnabled {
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
	}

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
