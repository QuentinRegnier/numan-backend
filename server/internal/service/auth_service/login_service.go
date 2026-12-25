package auth_service

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	postgresgo "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CONNEXION UTILISATEUR (LOGIN)
// ############################################################################

// Login retourne la réponse de connexion (tokens directs ou challenge 2FA).
// Les métadonnées complètes (profil, avatar) seront appelées plus tard via /sync.
func Login(ctx context.Context, input auth_models.LoginInput, ipAddresses []string) (auth_models.LoginResponse, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by LoginInput.Validate; propagate it without wrapping again.
		return auth_models.LoginResponse{}, err
	}
	numan_log.Debug(ctx).Msg("login_attempt_received")

	var userPayload auth_models.UserPayload
	var sessionPayload auth_models.SessionsPayload

	// ── ÉTAPE 1 : CHARGEMENT DE L'UTILISATEUR (CASCADE L2 -> L3) ────────────

	// Tentative L2 (MongoDB - Warm Storage)
	userPayload, errMongo := mongo.MongoLoadUser(ctx, -1, "", input.Email, "")
	if errMongo != nil || userPayload.ID == 0 {
		if errMongo != nil {
			if appErr, ok := numan_error.AsAppError(errMongo); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Msg("login_user_l2_read_failed")
			}
		}

		// FALLBACK L3 (PostgreSQL - Cold Storage)
		var errPg error
		userPayload, errPg = postgresgo.FuncLoadUser(ctx, -1, "", input.Email, "")
		if errPg != nil {
			// Error already wrapped by FuncLoadUser; propagate it without wrapping again.
			return auth_models.LoginResponse{}, errPg
		}

		if userPayload.ID == 0 {
			// SÉCURITÉ : On ne dit jamais si l'email existe ou pas (Prévention de l'énumération de comptes)
			return auth_models.LoginResponse{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "L'email ou le mot de passe est incorrect.", nil)
		}

		// AUTO-GUÉRISON L3 -> L2 (Asynchrone via Queue)
		if errQueue := redis.EnqueueDB(ctx, userPayload.ID, 0, redis.EntityUser, redis.ActionCreate, &userPayload, redis.TargetMongo); errQueue != nil {
			numan_log.Warn(ctx).Err(errQueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Action(numan_log.ActionHydrate).Msg("login_user_l2_heal_enqueue_failed")
		}
	}

	// Réchauffement synchrone du cache L1 Tier 1 Core (UsersAuth) pour les appels 2FA/auth suivants
	if errAuth := cache_service.SetUserAuthInCache(ctx, userPayload); errAuth != nil {
		numan_log.Warn(ctx).Err(errAuth).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Action(numan_log.ActionHydrate).Msg("login_user_auth_l1_hydrate_failed")
	}

	// ── ÉTAPE 2 : CONTRÔLE DE SÉCURITÉ ET STATUT DU COMPTE ──────────────────

	// Vérification du mot de passe
	if strings.TrimSpace(userPayload.PasswordHash) != strings.TrimSpace(input.PasswordHash) {
		return auth_models.LoginResponse{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "L'email ou le mot de passe est incorrect.", nil)
	}

	// Vérification des suspensions et du Hard Ban (Trust Score == 0.00)
	if userPayload.Desactivated || userPayload.Banned || (userPayload.TrustScore <= variables.TrustScoreHardBan && userPayload.LastInfractionAt > 0) {
		if userPayload.Desactivated {
			return auth_models.LoginResponse{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Ce compte est actuellement désactivé.", nil)
		}
		return auth_models.LoginResponse{}, numan_error.NewForbidden(numan_error.CodeUserBanned, "Accès refusé : Ce compte a été banni définitivement.", nil)
	}

	// Interception Double Authentification (2FA)
	if userPayload.TwoFactorEnabled && userPayload.TwoFactorMethod > 0 {
		payload, err := initiateLoginTwoFactorChallenge(ctx, userPayload, input, ipAddresses)
		if err != nil {
			// Error already wrapped by initiateLoginTwoFactorChallenge; propagate it without wrapping again.
			return auth_models.LoginResponse{}, err
		}
		return payload, nil
	}

	// ── ÉTAPE 3 : GESTION DE LA SESSION DE L'APPAREIL (CASCADE L1->L2->L3) ──

	currentTime := domain.NowTime()
	isNewSession := false
	deviceFirebaseID := input.FirebaseInstallationID

	// TENTATIVE L1 (RAM)
	sessionPayload, errL1 := cache_service.LoadSessionFromCache(ctx, userPayload.ID, deviceFirebaseID, "")
	if errL1 != nil {
		if appErr, ok := numan_error.AsAppError(errL1); !ok || appErr.Code != numan_error.CodeNotFound {
			numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("login_session_l1_read_failed")
		}
	}

	if sessionPayload.ID == 0 {
		// FALLBACK L2 (Mongo)
		var errL2 error
		sessionPayload, errL2 = mongo.MongoLoadSession(ctx, userPayload.ID, deviceFirebaseID, "", "")
		if errL2 != nil {
			if appErr, ok := numan_error.AsAppError(errL2); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("login_session_l2_read_failed")
			}
		}

		if sessionPayload.ID == 0 {
			// FALLBACK L3 (Postgres)
			var errL3 error
			sessionPayload, errL3 = postgresgo.FuncLoadSession(ctx, -1, userPayload.ID, deviceFirebaseID, "")
			if errL3 != nil {
				// Error already wrapped by FuncLoadSession; propagate it without wrapping again.
				return auth_models.LoginResponse{}, errL3
			}

			if sessionPayload.ID != 0 {
				// AUTO-GUÉRISON L3 -> L2
				go func(s auth_models.SessionsPayload) {
					bgCtx := numan_log.DetachContext(ctx)
					if errQueue := redis.EnqueueDB(bgCtx, s.ID, s.UserID, redis.EntitySession, redis.ActionUpdate, s, redis.TargetMongo); errQueue != nil {
						numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).SessionID(s.ID).Action(numan_log.ActionHydrate).Msg("login_session_l2_heal_enqueue_failed")
					}
				}(sessionPayload)
			}
		}

		if sessionPayload.ID != 0 {
			// AUTO-GUÉRISON L3/L2 -> L1
			if errSet := cache_service.SetSessionInCache(ctx, sessionPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Action(numan_log.ActionHydrate).Msg("login_session_l1_heal_failed")
			}
		}
	}

	// HYDRATATION DE LA SESSION (Mise à jour ou Création)
	if sessionPayload.ID != 0 {
		// La session existait déjà, on met à jour les infos matérielles
		sessionPayload.DeviceInfo = input.DeviceInfo
		if len(ipAddresses) > 0 && !pkg.Exists(sessionPayload.IPHistory, ipAddresses[0]) {
			sessionPayload.IPHistory = append(sessionPayload.IPHistory, ipAddresses[0])
		}
	} else {
		// L'appareil est inconnu, on forge une nouvelle session
		isNewSession = true
		sessionPayload.ID = pkg.GenerateID()
		sessionPayload.UserID = userPayload.ID
		sessionPayload.CreatedAt = domain.TimeToMillis(currentTime)
		sessionPayload.FirebaseInstallationID = deviceFirebaseID
		sessionPayload.DeviceInfo = input.DeviceInfo

		if len(ipAddresses) > 0 {
			sessionPayload.IPHistory = []string{ipAddresses[0]}
		} else {
			return auth_models.LoginResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'adresse IP est requise pour authentifier une nouvelle connexion.", nil)
		}
	}

	// GESTION DES TOKENS SÉCURISÉS (Master & JWT)
	var errToken error
	sessionPayload.ExpiresAt = domain.TimeToMillis(currentTime.Add(time.Duration(variables.MasterTokenExpirationSeconds) * time.Second))

	sessionPayload.MasterToken, errToken = pkg.GenerateToken(userPayload.ID, deviceFirebaseID, variables.MasterTokenExpirationSeconds)
	if errToken != nil {
		if appErr, ok := numan_error.AsAppError(errToken); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return auth_models.LoginResponse{}, appErr
		}
		return auth_models.LoginResponse{}, numan_error.NewInternal(errToken)
	}

	sessionPayload.CurrentSecret = security.DeriveNextSecret(sessionPayload.FirebaseInstallationID, sessionPayload.MasterToken, sessionPayload.MasterToken, sessionPayload.FirebaseInstallationID)
	sessionPayload.LastSecret = sessionPayload.FirebaseInstallationID
	sessionPayload.LastJWT = ""
	sessionPayload.ToleranceTime = domain.TimeToMillis(time.Time{})

	newJWT, errJwt := pkg.GenerateToken(userPayload.ID, sessionPayload.FirebaseInstallationID, variables.JWTExpirationSeconds)
	if errJwt != nil {
		if appErr, ok := numan_error.AsAppError(errJwt); ok {
			// Error already wrapped by GenerateToken; propagate it without wrapping again.
			return auth_models.LoginResponse{}, appErr
		}
		return auth_models.LoginResponse{}, numan_error.NewInternal(errJwt)
	}

	if err := sessionPayload.Validate(); err != nil {
		// Error already wrapped by SessionsPayload.Validate; propagate it without wrapping again.
		return auth_models.LoginResponse{}, err
	}

	// ── ÉTAPE 4 : SYNCHRONISATION L1 & SPEED CACHE (Cold Start User) ────────

	if errSet := cache_service.SetSessionInCache(ctx, sessionPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("login_session_cache_set_failed")
	}

	// Vérification de la Timeline Utilisateur
	timelineKey := "profile:posts:zset:" + strconv.FormatInt(userPayload.ID, 10)
	timelineExists, errTimeline := redis.Exists(ctx, timelineKey)
	if errTimeline != nil || !timelineExists {
		if errMark := cache_service.MarkUserTimelineEmpty(ctx, userPayload.ID); errMark != nil {
			numan_log.Warn(ctx).Err(errMark).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("login_timeline_init_failed")
		}
	}

	// Vérification du Profil Lite (Pour affichage rapide UI)
	var liteUser lite_models.UserLiteRequest
	if errSpeed := redis.UsersLite.GetObject(ctx, userPayload.ID, &liteUser); errSpeed != nil {
		settingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, userPayload.ID)
		if errSettings != nil {
			numan_log.Warn(ctx).Err(errSettings).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("login_settings_speed_cache_read_failed")
		} else if errAdd := cache_service.AddUserToSpeedCache(ctx, userPayload, settingsPayload); errAdd != nil {
			numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("login_user_speed_cache_add_failed")
		}
	}

	// ── ÉTAPE 5 : MISE EN FILE D'ATTENTE (Write-Behind en 1 seul pipeline) ──

	dbAction := redis.ActionUpdate
	if isNewSession {
		dbAction = redis.ActionCreate
	}

	batch := make([]redis.EnqueueItem, 0, 2)
	batch = append(batch, redis.EnqueueItem{
		ID:           sessionPayload.ID,
		PartitionKey: userPayload.ID,
		Entity:       redis.EntitySession,
		Action:       dbAction,
		Data:         sessionPayload,
		Target:       redis.TargetAll,
	})
	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(ctx, userPayload.ID, sessionPayload.ID, compliance_models.LCENActionLogin, compliance_models.LCENEntitySession, sessionPayload.ID)
	if lcenOK {
		batch = append(batch, lcenItem)
	}

	if errQueue := redis.EnqueueDBBatch(ctx, batch); errQueue != nil {
		// Loggué en Error car la persistance est brisée, mais on ne bloque pas le retour du token au client
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).SessionID(sessionPayload.ID).Msg("login_session_enqueue_failed")
	} else if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	return auth_models.LoginResponse{
		RequiresTwoFactor: false,
		UserID:            userPayload.ID,
		MasterToken:       sessionPayload.MasterToken,
		JWT:               newJWT,
		ExpiresAt:         sessionPayload.ExpiresAt,
		Message:           "Login successful",
	}, nil
}
