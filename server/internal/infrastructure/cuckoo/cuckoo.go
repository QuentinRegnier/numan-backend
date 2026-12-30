package cuckoo

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	json "github.com/goccy/go-json"
	cuckoo "github.com/seiflotfy/cuckoofilter"
)

// GlobalCuckoo est l'instance unique du filtre (Singleton)
var GlobalCuckoo *cuckoo.Filter

// globalCuckooMu protège GlobalCuckoo contre les data races entre lectures (LookupGlobal)
// et écritures concurrentes (InsertGlobal, DeleteGlobal, InitCuckooFilter, startCuckooSync).
var globalCuckooMu sync.RWMutex

// Constantes pour le flux de synchro
const (
	ActionAdd      = "ADD"
	ActionDel      = "DEL"
	CuckooCapacity = 1000000
)

func appendGlobalKey(stack []byte, field, value string) []byte {
	n := len(field) + 1 + len(value)
	var buf []byte
	if n <= cap(stack) {
		buf = stack[:0]
	} else {
		buf = make([]byte, 0, n)
	}
	buf = append(buf, field...)
	buf = append(buf, ':')
	buf = append(buf, value...)
	return buf
}

// LookupGlobal interroge GlobalCuckoo de façon thread-safe sans allocation heap.
// Retourne (mightExist, isActive).
func LookupGlobal(field, value string) (bool, bool) {
	globalCuckooMu.RLock()
	f := GlobalCuckoo
	if f == nil {
		globalCuckooMu.RUnlock()
		return false, false
	}
	var stack [128]byte
	key := appendGlobalKey(stack[:0], field, value)
	found := f.Lookup(key)
	globalCuckooMu.RUnlock()
	return found, true
}

// InsertGlobal insère une clé "field:value" dans GlobalCuckoo de façon thread-safe.
func InsertGlobal(field, value string) {
	globalCuckooMu.Lock()
	if GlobalCuckoo != nil {
		var stack [128]byte
		GlobalCuckoo.Insert(appendGlobalKey(stack[:0], field, value))
	}
	globalCuckooMu.Unlock()
}

// InsertGlobalUserIdentifiers insère username, email et phone en une seule acquisition de verrou.
func InsertGlobalUserIdentifiers(username, email, phone string) {
	globalCuckooMu.Lock()
	f := GlobalCuckoo
	if f != nil {
		var stack [128]byte
		if username != "" {
			f.Insert(appendGlobalKey(stack[:0], "username", username))
		}
		if email != "" {
			f.Insert(appendGlobalKey(stack[:0], "email", email))
		}
		if phone != "" {
			f.Insert(appendGlobalKey(stack[:0], "phone", phone))
		}
	}
	globalCuckooMu.Unlock()
}

// DeleteGlobal retire une clé "field:value" de GlobalCuckoo de façon thread-safe.
func DeleteGlobal(field, value string) {
	globalCuckooMu.Lock()
	if GlobalCuckoo != nil {
		var stack [128]byte
		GlobalCuckoo.Delete(appendGlobalKey(stack[:0], field, value))
	}
	globalCuckooMu.Unlock()
}

// FillRatio retourne le taux de remplissage actuel du Cuckoo Filter RAM (0..1).
func FillRatio() (float64, bool) {
	globalCuckooMu.RLock()
	f := GlobalCuckoo
	if f == nil {
		globalCuckooMu.RUnlock()
		return 0, false
	}
	cnt := f.Count()
	globalCuckooMu.RUnlock()
	ratio := float64(cnt) / float64(CuckooCapacity)
	if ratio > 1 {
		ratio = 1
	}
	return ratio, true
}

// cuckooMessage définit le format des messages envoyés dans le Flux Redis
type cuckooMessage struct {
	Action string // "ADD" ou "DEL"
	Key    string // ex: "username:toto"
}

// InitCuckooFilter initialise la mémoire du filtre et lance l'écoute Redis.
// Le warm-up avec les données est désormais orchestré par la couche Service.
func InitCuckooFilter() {
	numan_log.Info(context.Background()).Dep(numan_log.DepCuckoo).Msg("cuckoo_filter_initializing")

	// 1. Création du filtre (Capacité 1M, peut être ajusté)
	globalCuckooMu.Lock()
	GlobalCuckoo = cuckoo.NewFilter(1000000)
	globalCuckooMu.Unlock()

	// 2. Lancement de la synchro inter-serveurs (Flux Redis)
	go startCuckooSync()
}

// startCuckooSync écoute le flux Redis pour mettre à jour le filtre local
func startCuckooSync() {
	// Utilisation pure DDD : la Collection encapsule tout (canal, nom, client)
	msgChan, cancel := redisgo.CuckooSync.SubscribeFlux(context.Background())
	defer cancel()

	numan_log.Info(context.Background()).Dep(numan_log.DepCuckoo).Msg("cuckoo_sync_listener_started")

	for payload := range msgChan {
		var msg cuckooMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			numan_log.Error(context.Background()).Err(err).Dep(numan_log.DepCuckoo).Msg("cuckoo_sync_message_decode_failed")
			continue
		}

		globalCuckooMu.Lock()
		if GlobalCuckoo != nil {
			if msg.Action == ActionAdd {
				GlobalCuckoo.Insert([]byte(msg.Key))
			} else if msg.Action == ActionDel {
				GlobalCuckoo.Delete([]byte(msg.Key))
			}
		}
		globalCuckooMu.Unlock()
	}
}

// BroadcastCuckooUpdate envoie un signal aux autres serveurs via Redis
func BroadcastCuckooUpdate(action, field, value string) {
	msg := cuckooMessage{
		Action: action,
		Key:    field + ":" + value,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		numan_log.Error(context.Background()).Err(err).Dep(numan_log.DepCuckoo).Msg("cuckoo_sync_message_encode_failed")
		return
	}

	if err := redisgo.CuckooSync.PushFlux(context.Background(), data); err != nil {
		numan_log.Error(context.Background()).Err(err).Dep(numan_log.DepRedis).Msg("cuckoo_sync_broadcast_failed")
	}
}

// BroadcastCuckooUpdatesBatch envoie plusieurs signaux de synchro en 1 seul pipeline Redis (1 RTT).
func BroadcastCuckooUpdatesBatch(action string, entries [][2]string) {
	if len(entries) == 0 {
		return
	}
	payloads := make([][]byte, 0, len(entries))
	for _, entry := range entries {
		if entry[0] == "" || entry[1] == "" {
			continue
		}
		data, err := json.Marshal(cuckooMessage{
			Action: action,
			Key:    entry[0] + ":" + entry[1],
		})
		if err != nil {
			numan_log.Error(context.Background()).Err(err).Dep(numan_log.DepCuckoo).Msg("cuckoo_sync_message_encode_failed")
			continue
		}
		payloads = append(payloads, data)
	}
	if len(payloads) == 0 {
		return
	}
	if err := redisgo.CuckooSync.PushFluxBatch(context.Background(), payloads); err != nil {
		numan_log.Error(context.Background()).Err(err).Dep(numan_log.DepRedis).Msg("cuckoo_sync_broadcast_failed")
	}
}
