package websocket

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = 30 * time.Second
	maxMessageSize = 1024
)

type client struct {
	Hub      *hub
	Conn     *websocket.Conn
	UserID   int64
	DeviceID string // NOUVEAU : Essentiel pour cibler la bonne session Ratchet en RAM
	Send     chan []byte
}

func (c *client) clientCtx() context.Context {
	return numan_log.WithUserID(context.Background(), c.UserID)
}

// readPump écoute les événements entrants du client (PONG et événements temps réel)
func (c *client) readPump() {
	ctx := c.clientCtx()
	defer func() {
		c.Hub.Unregister <- c
		err := c.Conn.Close()
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_read_pump_conn_close_failed")
		}
	}()

	c.Conn.SetReadLimit(maxMessageSize)
	err := c.Conn.SetReadDeadline(domain.NowTime().Add(pongWait))
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_read_pump_deadline_set_failed")
		return
	}

	c.Conn.SetPongHandler(func(string) error {
		if errBlock := cache_service.CheckUserBlockedFailClosed(ctx, c.UserID); errBlock != nil {
			_ = c.Conn.Close()
			return errBlock
		}
		if errDeadline := c.Conn.SetReadDeadline(domain.NowTime().Add(pongWait)); errDeadline != nil {
			numan_log.Warn(ctx).Err(errDeadline).Dep(numan_log.DepWebSocket).Msg("ws_read_pump_pong_deadline_failed")
			return errDeadline
		}
		if errOnline := cache_service.MarkUserOnline(ctx, c.UserID); errOnline != nil {
			numan_log.Warn(ctx).Err(errOnline).Dep(numan_log.DepRedis).Msg("ws_pong_mark_user_online_failed")
		}
		return nil
	})

	for {
		_, message, err := c.Conn.ReadMessage()
		if err != nil {
			break // Déconnexion naturelle ou Timeout
		}

		// NL-10 : MarkUserOnline n'est exécuté qu'après validation blocage + session + HMAC dans c.route().
		c.route(message)
	}
}

// handleTyping vérifie la sécurité et broadcast l'événement de frappe en O(1)
func (c *client) handleTyping(eventType string, convID int64) {
	ctx := c.clientCtx()

	mem, err := security_service.LeftMember(ctx, convID, c.UserID)
	if err != nil || mem.Role < 0 {
		return
	}

	broadcastPayload := map[string]any{
		"conversation_id": convID,
		"user_id":         c.UserID,
	}

	err = realtime_service.BroadcastToConversation(ctx, convID, eventType, broadcastPayload)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).ConversationID(convID).Msg("ws_typing_broadcast_failed")
		return
	}
}

// writePump est la seule goroutine qui écrit physiquement sur la connexion TCP
func (c *client) writePump() {
	ctx := c.clientCtx()
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		err := c.Conn.Close()
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_write_pump_conn_close_failed")
		}
	}()

	for {
		select {
		case message, ok := <-c.Send:
			err := c.Conn.SetWriteDeadline(domain.NowTime().Add(writeWait))
			if err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_write_pump_deadline_set_failed")
				return
			}
			if !ok {
				err := c.Conn.WriteMessage(websocket.CloseMessage, []byte{})
				if err != nil {
					numan_log.Debug(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_write_pump_close_frame_failed")
				}
				return
			}

			// NL-11 : Chaque WSEnvelope DOIT être émise dans sa propre trame WebSocket distincte.
			// Ne jamais concaténer plusieurs objets JSON dans une même trame (`}{` casserait le décodeur unique client).
			if err := c.Conn.WriteMessage(websocket.TextMessage, message); err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_write_pump_write_failed")
				return
			}

			n := len(c.Send)
			for i := 0; i < n; i++ {
				nextMsg, stillOpen := <-c.Send
				if !stillOpen {
					_ = c.Conn.WriteMessage(websocket.CloseMessage, []byte{})
					return
				}
				if err := c.Conn.WriteMessage(websocket.TextMessage, nextMsg); err != nil {
					numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_write_pump_batch_write_failed")
					return
				}
			}

		case <-ticker.C:
			err := c.Conn.SetWriteDeadline(domain.NowTime().Add(writeWait))
			if err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepWebSocket).Msg("ws_write_pump_ping_deadline_failed")
				return
			}
			if err := c.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
