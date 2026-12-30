package security_handlers

import (
	json "github.com/goccy/go-json"
	"net/http"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/security_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

// RefreshMaster godoc
// @Summary      Actualiser le MasterToken et rotation de sécurité
// @Description  Remplace la clé d'accès maître (MasterToken), réinitialise le ratchet cryptographique associé à la session et délivre un nouveau JWT.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Route publique non bloquée par le middleware JWT classique.
// @Description  - Authentification spécifique reposant sur un MasterToken existant (`input.MasterToken`) et une signature HMAC de la requête.
// @Description
// @Description  **Request Contract:**
// @Description  - Required fields: `MasterToken`, `UserID`, `Username` passés dans le corps (JSON `security_models.RefreshMasterInput`).
// @Description  - Headers: `X-Signature` (HMAC calculé sur body), `X-Timestamp` obligatoires. `Authorization` (Optionnel).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Extraction de sécurité** : Validation basique du payload (GIN `Unmarshal` + `ValidateStruct`) et des headers `X-Signature`/`X-Timestamp`. Rejet immédiat 400 si absents.
// @Description  2. **Recherche de Session en Cascade** : Tentative de récupération de la session active avec auto-guérison :
// @Description     - Cache RAM L1 (Prioritaire).
// @Description     - Base MongoDB L2 (Si absent en L1, avec re-hydratation synchrone L1).
// @Description     - Base Postgres L3 (Si absent L2, avec Write-Behind vers L2 et ré-hydratation L1).
// @Description  3. **Vérification HMAC** : Le corps de la requête concaténé au timestamp doit avoir une signature identique au HMAC envoyé, signé à l'aide de l'**ancien** `MasterToken`. Rejet 403 Forbidden si altéré.
// @Description  4. **Génération des jetons** : Production d'un nouveau `MasterToken` (longue durée) et `JWT` (courte durée) via `pkg.GenerateToken`.
// @Description  5. **Réinitialisation Cryptographique** : Le secret rotatif (Ratchet) est remis à 0 (`security.ResetRatchet`), invalidant les secrets de session éphémères antérieurs.
// @Description  6. **Mise à jour Session** : Les nouvelles valeurs, y compris la tolérance de temps, sont écrites en mémoire (L1) et envoyées en persistance asynchrone (Write-Behind L2+L3).
// @Description  7. **Signature de la réponse** : La réponse JSON (qui contient les nouveaux jetons en clair) est elle-même signée avec **l'ancien** MasterToken, permettant au client de valider son authenticité.
// @Description
// @Description  **Success Behavior:**
// @Description  - HTTP status: 200 OK
// @Description  - Response body: `security_models.RefreshMasterResponse` contenant les nouveaux `MasterToken` et `Token` (JWT).
// @Description  - Headers: `X-Signature`, `X-Timestamp`.
// @Description  - Persistence guarantees: Mise à jour synchrone Cache L1, file d'attente Redis pour DB.
// @Description  - Side effects: Invalidations effectives des ratchets et JWT précédents (au-delà de la tolérance).
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[READ_BODY_ERROR] / [EMPTY_BODY] / [INVALID_PAYLOAD] / [VALIDATION_FAILED]:**
// @Description    - Trigger: Le body est illisible, vide, JSON malformé ou rate la validation structurale.
// @Description    - Execution stage: `io.ReadAll` ou Validation `pkg.ValidateStruct`.
// @Description    - Response: `numan_error.PublicErrorResponse` avec cause détaillée.
// @Description    - Error code: Contexte de l'erreur converti vers `numan_error.CodeInvalidPayload`.
// @Description
// @Description  - **[MISSING_HEADERS]:**
// @Description    - Trigger: Les en-têtes `X-Signature` ou `X-Timestamp` n'ont pas été fournis.
// @Description    - Execution stage: Extraction des headers (Étape 1).
// @Description    - Response: `numan_error.PublicErrorResponse` ("Headers de sécurité manquants.").
// @Description    - Error code: String "MISSING_HEADERS" ou son équivalent constant public.
// @Description
// @Description  🟠 **403 Forbidden:**
// @Description
// @Description  - **[SESSION_NOT_FOUND] Session invalide/expirée:**
// @Description    - Trigger: Le MasterToken fourni n'existe dans aucune couche (L1, L2, L3).
// @Description    - Execution stage: Cascade de recherche de session.
// @Description    - Response: `numan_error.PublicErrorResponse` ("Session introuvable.").
// @Description    - Error code: `numan_error.CodeForbidden`.
// @Description
// @Description  - **[INVALID_HMAC] Falsification interceptée:**
// @Description    - Trigger: La signature reconstruite avec l'ancien MasterToken ne correspond pas à `X-Signature`.
// @Description    - Execution stage: Vérification cryptographique (`security.CheckHMAC`).
// @Description    - Response: `numan_error.PublicErrorResponse` ("Signature HMAC invalide...").
// @Description    - Error code: `numan_error.CodeForbidden`.
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[INTERNAL_ERROR] Échec fatal cryptographique:**
// @Description    - Trigger: La génération du token ou la réinitialisation du Ratchet échoue.
// @Description    - Execution stage: `pkg.GenerateToken` ou `security.ResetRatchet`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternal`.
// @Tags         security
// @Accept       json
// @Produce      json
// @Param        Authorization header string false "Bearer <Current_JWT> (Optional)"
// @Param        X-Signature   header string true  "HMAC calculated with OLD MasterToken"
// @Param        X-Timestamp   header string true  "Unix Timestamp"
// @Param        input         body   security_models.RefreshMasterInput true "Reset data (MasterToken, UserID, Username)"
// @Success      200  {object} security_models.RefreshMasterResponse "Newly generated credentials"
// @Failure      400  {object} numan_error.PublicErrorResponse "Invalid payload or Missing Headers"
// @Failure      403  {object} numan_error.PublicErrorResponse "MasterToken not found or Invalid HMAC"
// @Failure      500  {object} numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /refresh/master [post]
func RefreshMaster(c *gin.Context) {

	// ── ÉTAPE 1 : LECTURE ET VALIDATION DE LA REQUÊTE ──────────────────────

	bodyBytes, err := readRequestBody(c.Request)
	if err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur de lecture du body.", err))
		return
	}

	var input security_models.RefreshMasterInput
	if len(bodyBytes) > 0 {
		if err := json.Unmarshal(bodyBytes, &input); err != nil {
			numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
			return
		}
	} else {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le corps de la requête est requis.", nil))
		return
	}

	if err := input.Validate(); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	// ── ÉTAPE 2 : EXTRACTION DES EN-TÊTES DE SÉCURITÉ ──────────────────────

	authHeader := c.GetHeader("Authorization")
	if len(authHeader) > 7 && authHeader[:7] == "Bearer " {
		authHeader = authHeader[7:]
	} else {
		authHeader = ""
	}

	clientHMAC := c.GetHeader("X-Signature")
	clientTs := c.GetHeader("X-Timestamp")

	if clientHMAC == "" || clientTs == "" {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Headers de sécurité manquants.", nil))
		return
	}

	// NL-10 : Anti-rejeu X-Timestamp + vérification fail-closed du blocage utilisateur avant toute lecture session
	tsInt, errTs := pkg.ParseInt64Strict(clientTs)
	if errTs != nil {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeInvalidTimestamp, "Timestamp invalide.", errTs))
		return
	}
	nowSec := domain.TimeToSeconds(domain.NowTime())
	if tsInt < nowSec-int64(variables.ToleranceTimeSeconds) || tsInt > nowSec+int64(variables.ToleranceTimeSeconds) {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeRequestExpired, "Requête expirée.", nil))
		return
	}
	if errBlock := cache_service.CheckUserBlockedFailClosed(c.Request.Context(), input.UserID); errBlock != nil {
		numan_error.RespondWithError(c, errBlock)
		return
	}

	// ── ÉTAPE 3 : RECHERCHE DE SESSION EN CASCADE (L1 -> L2 -> L3) ─────────

	var sessionRaw auth_models.SessionsPayload
	var sessionFound bool
	var fromL2, fromL3 bool

	// Si l'en-tête Authorization optionnel contient un JWT lisible, on extrait `dev`
	// afin de tenter la recherche L1 (SessionIndexes) avant de retomber sur L2/L3.
	var deviceIDHint string
	if authHeader != "" {
		var hintClaims refreshJWTClaims
		if _, _, err := jwtUnverifiedParser.ParseUnverified(authHeader, &hintClaims); err == nil && hintClaims.Dev != "" {
			deviceIDHint = hintClaims.Dev
		}
	}

	// Tentative L1 (Object Cache RAM)
	if deviceIDHint != "" {
		if s, err := cache_service.LoadSessionFromCache(c, input.UserID, deviceIDHint, input.MasterToken); err == nil && s.ID != 0 {
			sessionRaw = s
			sessionFound = true
		}
	}

	// Tentative L2 (MongoDB - Warm Storage)
	if !sessionFound {
		if s, err := mongo.MongoLoadSession(c, input.UserID, "", input.MasterToken, ""); err == nil && s.ID != 0 {
			sessionRaw = s
			sessionFound = true
			fromL2 = true
		}
	}

	// Tentative L3 (PostgreSQL - Cold Storage)
	if !sessionFound {
		s, err := postgres.FuncLoadSession(c, -1, input.UserID, "", input.MasterToken)
		if err == nil && s.ID != 0 {
			sessionRaw = s
			sessionFound = true
			fromL3 = true
		}
	}

	if !sessionFound || sessionRaw.ID == 0 {
		numan_error.RespondWithError(c, numan_error.NewForbidden(numan_error.CodeForbidden, "Session introuvable.", nil))
		return
	}
	if sessionRaw.ExpiresAt > 0 && domain.NowMillis() > sessionRaw.ExpiresAt {
		numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeInvalidSession, "Session expirée.", nil))
		return
	}
	if errRev := cache_service.CheckSessionBlacklistedFailClosed(c.Request.Context(), input.UserID, sessionRaw.FirebaseInstallationID); errRev != nil {
		numan_error.RespondWithError(c, errRev)
		return
	}

	// ── ÉTAPE 4 : VÉRIFICATION CRYPTOGRAPHIQUE (HMAC) ──────────────────────

	contentToSign := security.GetBodyToSignBytes(c.Request, bodyBytes)
	if !security.CheckHMACParts(c.Request.Method, c.Request.URL.Path, clientTs, contentToSign, input.MasterToken, clientHMAC) {
		// En cas d'échec HMAC après un hit L2/L3, on réchauffe quand même le cache (anti-DoS DB).
		if fromL3 {
			if err := redis.EnqueueDB(c, sessionRaw.ID, 0, redis.EntitySession, redis.ActionCreate, sessionRaw, redis.TargetMongo); err != nil {
				numan_log.Warn(c.Request.Context()).Err(err).Dep(numan_log.DepRedis).SessionID(sessionRaw.ID).Msg("refresh_master_session_l2_promote_enqueue_failed")
			}
		}
		if fromL2 || fromL3 {
			if err := cache_service.SetSessionInCache(c, sessionRaw); err != nil {
				numan_error.RespondWithError(c, err)
				return
			}
		}
		numan_error.RespondWithError(c, numan_error.NewForbidden(numan_error.CodeForbidden, "Signature HMAC invalide (Master Check).", nil))
		return
	}

	// ── ÉTAPE 5 : GÉNÉRATION DES NOUVEAUX JETONS & ROTATION ────────────────

	newMasterToken, err := pkg.GenerateToken(input.UserID, sessionRaw.FirebaseInstallationID, variables.MasterTokenExpirationSeconds)
	if err != nil {
		if appErr, ok := numan_error.AsAppError(err); ok {
			numan_error.RespondWithError(c, appErr)
		} else {
			numan_error.RespondWithError(c, numan_error.NewInternal(numan_error.Errorf("échec de la génération du MasterToken pour l'utilisateur %d: %w", input.UserID, err)))
		}
		return
	}

	newJWT, err := pkg.GenerateToken(input.UserID, sessionRaw.FirebaseInstallationID, variables.JWTExpirationSeconds)
	if err != nil {
		if appErr, ok := numan_error.AsAppError(err); ok {
			numan_error.RespondWithError(c, appErr)
		} else {
			numan_error.RespondWithError(c, numan_error.NewInternal(numan_error.Errorf("échec de la génération du JWT pour l'utilisateur %d: %w", input.UserID, err)))
		}
		return
	}

	if sessionRaw.CurrentSecret, err = security.ResetRatchet(newMasterToken, sessionRaw.FirebaseInstallationID); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	// ── ÉTAPE 6 : MISE À JOUR ET PERSISTANCE DE LA SESSION ─────────────────

	now := domain.NowTime()
	sessionRaw.MasterToken = newMasterToken
	sessionRaw.LastSecret = sessionRaw.FirebaseInstallationID
	sessionRaw.LastJWT = authHeader
	sessionRaw.ToleranceTime = domain.TimeToMillis(now.Add(time.Duration(variables.ToleranceTimeSeconds) * time.Second))
	sessionRaw.ExpiresAt = domain.TimeToMillis(now.Add(time.Duration(variables.MasterTokenExpirationSeconds) * time.Second))

	// Persistance L1 (1 seule écriture avec l'état final)
	if errAdd := cache_service.SetSessionInCache(c, sessionRaw); errAdd != nil {
		if fromL3 {
			if errPromo := redis.EnqueueDB(c, sessionRaw.ID, 0, redis.EntitySession, redis.ActionCreate, sessionRaw, redis.TargetMongo); errPromo != nil {
				numan_log.Warn(c.Request.Context()).Err(errPromo).Dep(numan_log.DepRedis).SessionID(sessionRaw.ID).Msg("refresh_master_session_l2_promote_enqueue_failed")
			}
			numan_error.RespondWithError(c, errAdd)
			return
		}
		if fromL2 {
			numan_error.RespondWithError(c, errAdd)
			return
		}
		numan_log.Warn(c.Request.Context()).Err(errAdd).Dep(numan_log.DepRedis).SessionID(sessionRaw.ID).Msg("refresh_master_session_l1_update_failed")
	}

	// Persistance Asynchrone (Write-Behind) regroupée en 1 seul pipeline Redis (session + LCEN)
	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(c.Request.Context(), sessionRaw.UserID, sessionRaw.ID, compliance_models.LCENActionLogin, compliance_models.LCENEntitySession, sessionRaw.ID)
	var batch []redis.EnqueueItem
	if lcenOK {
		batch = []redis.EnqueueItem{
			{
				ID:           sessionRaw.ID,
				PartitionKey: 0,
				Entity:       redis.EntitySession,
				Action:       redis.ActionUpdate,
				Data:         sessionRaw,
				Target:       redis.TargetAll,
			},
			lcenItem,
		}
	} else {
		batch = []redis.EnqueueItem{
			{
				ID:           sessionRaw.ID,
				PartitionKey: 0,
				Entity:       redis.EntitySession,
				Action:       redis.ActionUpdate,
				Data:         sessionRaw,
				Target:       redis.TargetAll,
			},
		}
	}
	if err := redis.EnqueueDBBatch(c, batch); err != nil {
		numan_log.Error(c.Request.Context()).Err(err).Dep(numan_log.DepRedis).SessionID(sessionRaw.ID).Msg("refresh_master_session_enqueue_failed")
	} else if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	// ── ÉTAPE 7 : CONSTRUCTION ET SIGNATURE DE LA RÉPONSE ──────────────────

	respData := security_models.RefreshMasterResponse{
		MasterToken: newMasterToken,
		Token:       newJWT,
		Message:     "Master Reset Successful",
	}

	respBytes, err := json.Marshal(respData)
	if err != nil {
		numan_error.RespondWithError(c, numan_error.NewInternal(numan_error.Errorf("échec de la sérialisation JSON de la réponse pour l'utilisateur %d: %w", input.UserID, err)))
		return
	}

	respTs := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
	// La réponse est signée avec l'ancien MasterToken pour validation côté client
	respSig := security.SignPartsHex(c.Request.Method, c.Request.URL.Path, respTs, respBytes, input.MasterToken)

	c.Header("X-Timestamp", respTs)
	c.Header("X-Signature", respSig)

	c.Data(http.StatusOK, "application/json", respBytes)
}
