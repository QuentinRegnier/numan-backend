package websocket

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
)

// broadcastMessage est l'enveloppe interne pour transférer l'écoute Redis vers la boucle locale
type broadcastMessage struct {
	ChannelType string // "user" ou "community"
	TargetID    int64
	Payload     []byte
}

type communitySubscription struct {
	Client      *client
	CommunityID int64
}

type kickRequest struct {
	UserID int64
	DoneCh chan int
}

type hub struct {
	// Mode "Fan-out" (Multi-Device)
	Clients map[int64]map[*client]bool

	// Mode "Twitch" (Duplication RAM)
	Communities map[int64]map[*client]bool

	Register           chan *client
	Unregister         chan *client
	SubscribeCommunity chan communitySubscription
	KickUser           chan kickRequest

	// SEULE voie autorisée pour ordonner l'envoi d'un message (Anti Race-Condition)
	BroadcastRoute chan broadcastMessage

	PubSub *repoRedis.Subscription

	stopCh       chan struct{}
	doneCh       chan struct{}
	shutdownOnce sync.Once
	activeUsers  atomic.Int64
	activeConns  atomic.Int64
}

var (
	globalHub   *hub
	globalHubMu sync.RWMutex
)

func InitHub() {
	ps := repoRedis.NewPubSubSubscription(context.Background())

	h := &hub{
		Clients:            make(map[int64]map[*client]bool),
		Communities:        make(map[int64]map[*client]bool),
		Register:           make(chan *client),
		Unregister:         make(chan *client),
		SubscribeCommunity: make(chan communitySubscription),
		KickUser:           make(chan kickRequest, 256),
		BroadcastRoute:     make(chan broadcastMessage, 2048), // Buffer haute capacité
		PubSub:             ps,
		stopCh:             make(chan struct{}),
		doneCh:             make(chan struct{}),
	}

	globalHubMu.Lock()
	globalHub = h
	globalHubMu.Unlock()

	if h.PubSub != nil {
		if errSub := h.subscribeChannel(context.Background(), cache_service.ChannelControlKickUser); errSub != nil {
			numan_log.Warn(context.Background()).Err(errSub).Dep(numan_log.DepRedis).Str("channel", cache_service.ChannelControlKickUser).Msg("ws_hub_control_kick_subscribe_failed")
		}
	}
	cache_service.RegisterLocalWebSocketKickHook(ForceDisconnectUser)

	go h.run()
	go h.listenRedis()
}

// ForceDisconnectUser ferme immédiatement toutes les connexions WebSocket locales d'un utilisateur
// (NL-10 : neutralisation effective des sockets déjà ouverts avant le blocage).
func ForceDisconnectUser(userID int64) int {
	if userID <= 0 {
		return 0
	}
	globalHubMu.RLock()
	h := globalHub
	globalHubMu.RUnlock()
	if h == nil {
		return 0
	}
	done := make(chan int, 1)
	select {
	case h.KickUser <- kickRequest{UserID: userID, DoneCh: done}:
	case <-h.stopCh:
		return 0
	}
	select {
	case closedCount := <-done:
		return closedCount
	case <-h.stopCh:
		return 0
	case <-time.After(2 * time.Second):
		return 0
	}
}

func (h *hub) subscribeChannel(ctx context.Context, channel string) error {
	if h.PubSub == nil {
		return nil
	}
	return h.PubSub.Subscribe(ctx, channel)
}

func (h *hub) unsubscribeChannel(ctx context.Context, channel string) error {
	if h.PubSub == nil {
		return nil
	}
	return h.PubSub.Unsubscribe(ctx, channel)
}

// Shutdown ferme proprement le Hub WebSocket, déconnecte les clients actifs et libère Redis PubSub.
func Shutdown() {
	globalHubMu.RLock()
	h := globalHub
	globalHubMu.RUnlock()
	if h == nil {
		return
	}
	h.shutdown()
}

func (h *hub) shutdown() {
	h.shutdownOnce.Do(func() {
		if h.PubSub != nil {
			if err := h.PubSub.Close(); err != nil {
				numan_log.Warn(context.Background()).Err(err).Dep(numan_log.DepRedis).Msg("ws_hub_pubsub_close_failed")
			}
		}
		close(h.stopCh)
		select {
		case <-h.doneCh:
		case <-time.After(3 * time.Second):
		}
	})
}

// HubStats retourne le nombre d'utilisateurs uniques et de connexions WebSocket actives (thread-safe).
func HubStats() (activeUsers int64, activeConnections int64) {
	globalHubMu.RLock()
	h := globalHub
	globalHubMu.RUnlock()
	if h == nil {
		return 0, 0
	}
	return h.activeUsers.Load(), h.activeConns.Load()
}

// listenRedis capte les événements du réseau global et les pousse dans le sas d'attente
func (h *hub) listenRedis() {
	if h.PubSub == nil {
		return
	}
	ch := h.PubSub.Channel()
	for {
		select {
		case <-h.stopCh:
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			// Canal de contrôle cluster : déconnexion forcée immédiate d'un utilisateur bloqué (NL-10)
			if msg.Channel == cache_service.ChannelControlKickUser {
				if uid, errUID := strconv.ParseInt(strings.TrimSpace(msg.Payload), 10, 64); errUID == nil && uid > 0 {
					select {
					case h.KickUser <- kickRequest{UserID: uid}:
					case <-h.stopCh:
						return
					}
				}
				continue
			}
			parts := strings.Split(msg.Channel, ":")
			if len(parts) != 3 {
				continue
			}

			channelType := parts[1] // "user" ou "community"
			var targetID int64
			_, err := fmt.Sscanf(parts[2], "%d", &targetID)
			if err != nil {
				numan_log.Warn(context.Background()).Err(err).Dep(numan_log.DepWebSocket).Str("channel", msg.Channel).Msg("ws_hub_channel_target_parse_failed")
				continue
			}

			select {
			case h.BroadcastRoute <- broadcastMessage{
				ChannelType: channelType,
				TargetID:    targetID,
				Payload:     []byte(msg.Payload),
			}:
			case <-h.stopCh:
				return
			}
		}
	}
}

func (h *hub) updateStats() {
	users := int64(len(h.Clients))
	var conns int64
	for _, set := range h.Clients {
		conns += int64(len(set))
	}
	h.activeUsers.Store(users)
	h.activeConns.Store(conns)
}

// run est l'unique boucle autorisée à muter les maps et écrire dans client.Send
func (h *hub) run() {
	defer close(h.doneCh)
	for {
		select {
		case <-h.stopCh:
			for userID, connections := range h.Clients {
				for c := range connections {
					close(c.Send)
					delete(connections, c)
				}
				delete(h.Clients, userID)
			}
			for commID := range h.Communities {
				delete(h.Communities, commID)
			}
			h.updateStats()
			return

		case c := <-h.Register:
			if _, ok := h.Clients[c.UserID]; !ok {
				h.Clients[c.UserID] = make(map[*client]bool)
				if h.PubSub != nil {
					// Abonnement dynamique au cluster (SSUBSCRIBE en Cluster, SUBSCRIBE en Standalone)
					channel := fmt.Sprintf("channel:user:%d", c.UserID)
					if err := h.subscribeChannel(context.Background(), channel); err != nil {
						numan_log.Warn(context.Background()).Err(err).Dep(numan_log.DepRedis).Str("channel", channel).Msg("ws_hub_user_channel_subscribe_failed")
					}
				}
			}
			h.Clients[c.UserID][c] = true
			h.updateStats()

		case c := <-h.Unregister:
			h.removeClientLocked(c)
			h.updateStats()

		case req := <-h.KickUser:
			closed := 0
			if connections, ok := h.Clients[req.UserID]; ok {
				toClose := make([]*client, 0, len(connections))
				for c := range connections {
					toClose = append(toClose, c)
				}
				for _, c := range toClose {
					h.removeClientLocked(c)
					if c.Conn != nil {
						_ = c.Conn.Close()
					}
					closed++
				}
			}
			h.updateStats()
			if req.DoneCh != nil {
				req.DoneCh <- closed
			}

		case sub := <-h.SubscribeCommunity:
			if _, ok := h.Communities[sub.CommunityID]; !ok {
				h.Communities[sub.CommunityID] = make(map[*client]bool)
				if h.PubSub != nil {
					channel := fmt.Sprintf("channel:community:%d", sub.CommunityID)
					if err := h.subscribeChannel(context.Background(), channel); err != nil {
						numan_log.Warn(context.Background()).Err(err).Dep(numan_log.DepRedis).Str("channel", channel).Msg("ws_hub_community_channel_subscribe_failed")
					}
				}
			}
			h.Communities[sub.CommunityID][sub.Client] = true

		case msg := <-h.BroadcastRoute:
			if msg.ChannelType == "user" {
				if connections, ok := h.Clients[msg.TargetID]; ok {
					for client := range connections {
						select {
						case client.Send <- msg.Payload:
						default:
							// Le client a un buffer plein (plantage réseau), on le coupe
							close(client.Send)
							delete(connections, client)
						}
					}
					if len(connections) == 0 {
						delete(h.Clients, msg.TargetID)
					}
					h.updateStats()
				}
			} else if msg.ChannelType == "community" {
				if connections, ok := h.Communities[msg.TargetID]; ok {
					for client := range connections {
						select {
						case client.Send <- msg.Payload:
						default:
							h.removeClientLocked(client)
						}
					}
				}
			}
		}
	}
}

// removeClientLocked détache proprement un client de Clients ET de toutes les Communities (évite tout panic sur canal fermé).
func (h *hub) removeClientLocked(c *client) {
	for commID, members := range h.Communities {
		if _, present := members[c]; present {
			delete(members, c)
			if len(members) == 0 {
				delete(h.Communities, commID)
				if h.PubSub != nil {
					channel := fmt.Sprintf("channel:community:%d", commID)
					if err := h.unsubscribeChannel(context.Background(), channel); err != nil {
						numan_log.Warn(context.Background()).Err(err).Dep(numan_log.DepRedis).Str("channel", channel).Msg("ws_hub_community_channel_unsubscribe_failed")
					}
				}
			}
		}
	}
	if connections, ok := h.Clients[c.UserID]; ok {
		if _, present := connections[c]; present {
			delete(connections, c)
			close(c.Send)
			if len(connections) == 0 {
				delete(h.Clients, c.UserID)
				if h.PubSub != nil {
					channel := fmt.Sprintf("channel:user:%d", c.UserID)
					if err := h.unsubscribeChannel(context.Background(), channel); err != nil {
						numan_log.Warn(context.Background()).Err(err).Dep(numan_log.DepRedis).Str("channel", channel).Msg("ws_hub_user_channel_unsubscribe_failed")
					}
				}
			}
		}
	}
}
