package media_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/gin-gonic/gin"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
)

// SignMediaHandler godoc
// @Summary      Générer une URL sécurisée (Capacité Watermark opaque)
// @Description  Génère une URL de capacité opaque (`GET /process?cap=<opaque>`) signée cryptographiquement (Ed25519 par défaut, clé privée côté API uniquement) pour autoriser un client mobile/web à récupérer un média filigrané. Évalue un accès Zero-Trust anti-IDOR en fonction du contexte fourni.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée (Token JWT requis).
// @Description  - Required permissions or roles: Pour un Post, vérifie l'accès au post et l'appartenance du média au post. Pour une Conversation, vérifie la participation (`Role >= 0`) et l'appartenance du média à la conversation (avatar ou message visible dans la limite `frozen_message_id`). Pour un Avatar (`post_id=0, conversation_id=0`), vérifie que le média est bien le `profile_picture_id` actif de son propriétaire.
// @Description
// @Description  **Request Contract:**
// @Description  - Required fields: `media_id` (int64).
// @Description  - Optional fields: `post_id` (int64), ou `conversation_id` (int64) avec `message_id` (int64 optionnel).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation** : Vérifie qu'il n'y a pas d'ambiguïté (`post_id` et `conversation_id` mutuellement exclusifs ; `message_id` requiert `conversation_id`).
// @Description  2. **Hydratation du média** : Le média ciblé est cherché en base L1/L2/L3. S'il est en quarantaine/rejeté, rejet 403 ; s'il n'existe pas, rejet 404.
// @Description  3. **Matrice de Sécurité Anti-IDOR** :
// @Description     - Si `post_id` fourni : `security_service.LeftPost` + vérification d'appartenance du `media_id` au post.
// @Description     - Si `conversation_id` fourni : `security_service.LeftMember` + vérification d'appartenance du `media_id` à la conversation (avatar ou message visible).
// @Description     - Si rien de fourni : vérifie que `media_id` correspond au `profile_picture_id` actif du propriétaire.
// @Description  4. **Émission de Capacité** : Émet un jeton de capacité court-vécu (`exp`, `jti`, `aud="numan-watermark"`, `m="GET"`, `oe`, `kid`) signé par Ed25519 (ou HMAC dédié).
// @Description  5. **Réponse** : L'URL `/process?cap=<opaque>` est renvoyée.
// @Description
// @Description  **Success Behavior:**
// @Description  - HTTP status: 200 OK
// @Description  - Response body: `media_models.SignMediaOutput` (avec `MediaID` et la `URL` signée).
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request — Payload invalide ou ambigu**
// @Description  - **Trigger:** Le payload est invalide ou bien le client spécifie à la fois `post_id` et `conversation_id` (Contextes mutuellement exclusifs).
// @Description  - **Execution stage:** Binding GIN ou Bouclier anti-ambiguïté (Étape 3 du handler).
// @Description  - **Response:** Structure JSON `numan_error.PublicErrorResponse`.
// @Description  - **Error code:** `numan_error.CodeInvalidPayload` (si binding) ou `AMBIGUOUS_CONTEXT` (Littéral exact) renvoyé dans le champ JSON `code`.
// @Description
// @Description  🟠 **401 Unauthorized — Authentification échouée**
// @Description  - **Trigger:** Le token JWT est absent, invalide ou expiré.
// @Description  - **Execution stage:** Middleware d'authentification ou extraction de profil.
// @Description  - **Response:** Structure JSON `numan_error.PublicErrorResponse`.
// @Description  - **Error code:** `numan_error.CodeUnauthorized` (renvoyé dans le champ JSON `code`).
// @Description
// @Description  🔴 **403 Forbidden — Accès non autorisé au média ou usurpation**
// @Description  - **Trigger:** L'utilisateur n'a pas accès au post (`security_service.LeftPost`), n'est pas membre du groupe, ou tente d'usurper l'accès en demandant un média qui n'est pas rattaché au `post_id` fourni.
// @Description  - **Execution stage:** Validation au sein de la Matrice de Sécurité Contextuelle dans le service `GetSignedURLForClient`.
// @Description  - **Response:** Structure JSON `numan_error.PublicErrorResponse`.
// @Description  - **Error code:** `numan_error.CodeForbidden` (renvoyé dans le champ JSON `code`).
// @Description
// @Description  ⚫ **404 Not Found — Média ou Contexte introuvable**
// @Description  - **Trigger:** Le Média n'existe pas ou sa visibilité est fausse, ou le post/conversation contextuel est inexistant ou introuvable.
// @Description  - **Execution stage:** Chargement cascade du média (L1/L2/L3) ou validation d'accès sécurisé (`security_service`).
// @Description  - **Response:** Structure JSON `numan_error.PublicErrorResponse`.
// @Description  - **Error code:** `numan_error.CodeNotFound` (renvoyé dans le champ JSON `code`).
// @Description
// @Description  ⚫ **500 Internal Server Error — Erreur inattendue**
// @Description  - **Trigger:** Panne base de données survenue au cours de la vérification de l'existence du Média.
// @Description  - **Execution stage:** Chargement Postgres ou MongoDB interne.
// @Description  - **Response:** Structure JSON `numan_error.PublicErrorResponse`.
// @Description  - **Error code:** `numan_error.CodeInternalError` (renvoyé dans le champ JSON `code`).
// @Tags         media
// @Accept       json
// @Produce      json
// @Param        Authorization header string true "Bearer <votre_jwt>"
// @Param        X-Signature   header string true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string true "Timestamp Unix de la requête"
// @Param        input         body   media_models.SignMediaInput true "Payload pour obtention d'une URL signée pour un média privé"
// @Success      200  {object}  media_models.SignMediaOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload ou Ambiguous Context"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /media/sign [post]
func SignMediaHandler(c *gin.Context) {
	// 1. Extraction du ReaderID (l'utilisateur qui demande à voir l'image)
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	// 2. Parsing du payload JSON
	var input media_models.SignMediaInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètre media_id manquant.", err))
		return
	}

	// 3. Appel du service de signature (qui effectue le contrôle Zero-Trust L1->L2->L3)
	output, err := media_service.GetSignedURLForClient(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	// 4. Renvoi du "ticket" valide à l'application mobile
	jsoncodec.WriteJSON(c, http.StatusOK, output)
}
