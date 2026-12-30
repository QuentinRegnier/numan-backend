package websocket

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"math"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/websocket/ws_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/realtime_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// route intercepte le message brut, l'oriente et gère la réponse avec un bouclier Zero-Trust.
func (c *client) route(message []byte) {
	ctx := c.clientCtx()
	var req wsRequest
	if err := json.Unmarshal(message, &req); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_route_payload_unmarshal_failed")
		return
	}

	// =========================================================================
	// BOUCLIER DE SÉCURITÉ ZERO-TRUST (NL-10 Fail-Closed Blocage, Révocation & HMAC)
	// =========================================================================

	// 0. Vérification fail-closed blocage utilisateur & révocation de session (Redis Core)
	if errBlock := cache_service.CheckUserBlockedFailClosed(ctx, c.UserID); errBlock != nil {
		c.sendError(req.RequestID, "Compte bloqué ou service de sécurité indisponible")
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
		return
	}
	if errRev := cache_service.CheckSessionBlacklistedFailClosed(ctx, c.UserID, c.DeviceID); errRev != nil {
		c.sendError(req.RequestID, "Session révoquée")
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
		return
	}

	// 1. Anti-Rejeu (Timestamp)
	tsInt, err := pkg.ParseInt64Strict(req.Timestamp)
	if err != nil {
		c.sendError(req.RequestID, "Timestamp invalide")
		return
	}
	now := domain.TimeToSeconds(domain.NowTime())
	if math.Abs(float64(now-tsInt)) > float64(variables.ToleranceTimeSeconds) {
		c.sendError(req.RequestID, "Trame expirée (Anti-Rejeu)")
		return
	}

	// 2. Récupération instantanée de la session Ratchet en RAM (Speed Cache O(1))
	// Cela permet de supporter la rotation de clé HTTP sans couper le WebSocket !
	session, err := cache_service.LoadSessionFromCache(ctx, c.UserID, c.DeviceID, "")
	if err != nil || session.ID == 0 || (session.ExpiresAt > 0 && domain.NowMillis() > session.ExpiresAt) {
		if err != nil {
			numan_log.Debug(ctx).Err(err).Dep(numan_log.DepRedis).Msg("ws_session_cache_l1_miss")
		}
		c.sendError(req.RequestID, "Session invalide ou expirée")
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
		return
	}
	ctx = numan_log.WithSessionID(ctx, strconv.FormatInt(session.ID, 10))

	// 3. Validation de la signature HMAC (Action|Timestamp|Payload)
	stringToSign := fmt.Sprintf("%s|%s|%s", req.Action, req.Timestamp, string(req.Payload))

	isValid := security.CheckHMAC(stringToSign, session.CurrentSecret, req.Signature)

	// Tolérance de rotation de clé (Exactement comme en HTTP)
	if !isValid && session.LastSecret != "" && session.ToleranceTime > 0 && domain.NowTime().Before(domain.MillisToTime(session.ToleranceTime)) {
		isValid = security.CheckHMAC(stringToSign, session.LastSecret, req.Signature)
	}

	if !isValid {
		c.sendError(req.RequestID, "Signature HMAC invalide")
		return
	}

	// Présence en ligne rafraîchie uniquement après authentification & validation complètes
	if errOnline := cache_service.MarkUserOnline(ctx, c.UserID); errOnline != nil {
		numan_log.Warn(ctx).Err(errOnline).Dep(numan_log.DepRedis).Msg("ws_message_mark_user_online_failed")
	}
	// =========================================================================

	var resData any
	var routeErr error

	// =========================================================================
	// Le Grand Switch (Remplace ton HTTP routes.go)
	switch req.Action {

	// --- NOUVEAU : GESTION DE LA PRÉSENCE (HEARTBEAT) ---
	case "ping":
		// 1. Prolonge le TTL de 90 secondes en O(1) dans le L1
		routeErr = cache_service.MarkUserOnline(ctx, c.UserID)
		// 2. On renvoie simplement un petit objet vide (ou juste le status "success" via resData)
		resData = map[string]string{"status": "pong"}
	// --- CAS A : SYNC PRÉSENCE EN LOT (INBOX "DOOM") ---
	case "presence.sync":
		resData, routeErr = ws_handlers.HandleSyncPresence(ctx, req.Payload)

	// --- CAS B : PRÉSENCE INSTANTANÉE EN CONVERSATION ACTIVE ---
	case "conversation.focus":
		routeErr = ws_handlers.HandleFocusConversation(ctx, c.UserID, req.Payload)
	// --- TYPING (Volatil) ---
	case "typing.started":
		routeErr = ws_handlers.HandleTyping(ctx, c.UserID, req.Payload, true)
	case "typing.stopped":
		routeErr = ws_handlers.HandleTyping(ctx, c.UserID, req.Payload, false)

	// --- CONVERSATIONS ---
	case "conversation.read":
		resData, routeErr = ws_handlers.HandleReadReceipt(ctx, c.UserID, req.Payload)

	// --- MESSAGES ---
	case "message.create":
		resData, routeErr = ws_handlers.HandleCreateMessage(ctx, c.UserID, req.Payload)
	case "message.update":
		resData, routeErr = ws_handlers.HandleUpdateMessage(ctx, c.UserID, req.Payload)
	case "message.delete":
		resData, routeErr = ws_handlers.HandleDeleteMessage(ctx, c.UserID, req.Payload)
	case "message.react":
		routeErr = ws_handlers.HandleReactMessage(ctx, c.UserID, req.Payload)
	case "message.unreact":
		routeErr = ws_handlers.HandleUnreactMessage(ctx, c.UserID, req.Payload)

	default:
		c.sendError(req.RequestID, "Action non reconnue")
		return
	}

	// Gestion de la réponse à renvoyer au client (sans jamais fuiter d'erreur interne)
	if routeErr != nil {
		c.respondWithRouteError(ctx, req.RequestID, req.Action, routeErr)
	} else {
		c.sendSuccess(req.RequestID, resData)
	}
}

// respondWithRouteError journalise l'erreur interne de manière structurée et renvoie
// uniquement un message public sûr au client WebSocket (jamais AppError.Err ni d'erreur brute).
func (c *client) respondWithRouteError(ctx context.Context, reqID, action string, err error) {
	if appErr, ok := numan_error.AsAppError(err); ok {
		switch {
		case appErr.HTTPStatus >= http.StatusInternalServerError:
			numan_log.Error(ctx).Err(appErr).Dep(numan_log.DepWebSocket).Action(action).Msg("ws_route_error")
		case appErr.HTTPStatus == http.StatusUnauthorized ||
			appErr.HTTPStatus == http.StatusForbidden ||
			appErr.HTTPStatus == http.StatusTooManyRequests:
			numan_log.Warn(ctx).Err(appErr).Dep(numan_log.DepWebSocket).Action(action).Msg("ws_route_security_error")
		default:
			numan_log.Debug(ctx).Err(appErr).Dep(numan_log.DepWebSocket).Action(action).Msg("ws_route_client_error")
		}
		publicMsg := appErr.Message
		if publicMsg == "" {
			publicMsg = numan_error.NewInternal(nil).Message
		}
		c.sendErrorWithCode(reqID, appErr.Code, publicMsg)
		return
	}

	numan_log.Error(ctx).Err(err).Dep(numan_log.DepWebSocket).Action(action).Msg("ws_route_unhandled_error")
	c.sendErrorWithCode(reqID, numan_error.CodeInternalError, numan_error.NewInternal(nil).Message)
}

// Helpers pour standardiser les retours sur l'enveloppe universelle WSEnvelope (NL-11, mode `ack`).
func (c *client) sendSuccess(reqID string, data any) {
	env, err := realtime_models.NewAckSuccessEnvelope(reqID, data)
	if err != nil {
		numan_log.Error(c.clientCtx()).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_response_marshal_failed")
		return
	}
	b, err := json.Marshal(env)
	if err != nil {
		numan_log.Error(c.clientCtx()).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_response_marshal_failed")
		return
	}
	c.Send <- b
}

func (c *client) sendError(reqID string, errStr string) {
	c.sendErrorWithCode(reqID, numan_error.CodeInvalidPayload, errStr)
}

func (c *client) sendErrorWithCode(reqID, errCode, errStr string) {
	env := realtime_models.NewAckErrorEnvelope(reqID, errCode, errStr)
	b, err := json.Marshal(env)
	if err != nil {
		numan_log.Error(c.clientCtx()).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_error_response_marshal_failed")
		return
	}
	c.Send <- b
}
