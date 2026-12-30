package pkg

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	// snowflakeMaxRollbackWaitMs borne l'attente en cas de recul d'horloge (NTP step-back).
	// Au-delà de ce seuil, le générateur renvoie une erreur explicite au lieu de boucler à 100% CPU.
	snowflakeMaxRollbackWaitMs = 50
	snowflakeTickSleep         = 100 * time.Microsecond
	snowflakeRollbackSleep     = 500 * time.Microsecond
)

// ErrSnowflakeNotInitialized est retourné lorsque le générateur n'a pas été initialisé.
var ErrSnowflakeNotInitialized = errors.New("snowflake generator not initialized")

// ErrSnowflakeClockRollback est retourné si un recul d'horloge dépasse la tolérance sûre.
var ErrSnowflakeClockRollback = errors.New("snowflake clock moved backwards beyond safe tolerance")

var (
	generatorMu sync.RWMutex
	generator   *node
)

// ResolveNodeIDFromEnv résout l'identifiant unique de noeud Snowflake (0..1023) pour Kubernetes / Docker :
//  1. Utilise NODE_ID s'il est explicitement défini.
//  2. Sinon, extrait l'ordinal StatefulSet depuis POD_NAME (ex: "api-3" -> 3) + éventuel SNOWFLAKE_NODE_ID_OFFSET.
//  3. En environnement Kubernetes (KUBERNETES_SERVICE_HOST != "") ou production (APP_ENV=production),
//     refuse catégoriquement de retomber silencieusement sur NODE_ID=0 (anti-collision multi-instances).
func ResolveNodeIDFromEnv() (int64, error) {
	if raw := strings.TrimSpace(os.Getenv("NODE_ID")); raw != "" {
		id, err := ParseInt64Strict(raw)
		if err != nil {
			return 0, fmt.Errorf("invalid NODE_ID %q: %w", raw, err)
		}
		if id < 0 || id > variables.NodeMax {
			return 0, fmt.Errorf("NODE_ID %d out of range [0..%d]", id, variables.NodeMax)
		}
		return id, nil
	}

	// Fallback Kubernetes StatefulSet : extrait le suffixe numérique de POD_NAME (ex: api-2 -> 2)
	if podName := strings.TrimSpace(os.Getenv("POD_NAME")); podName != "" {
		if idx := strings.LastIndexByte(podName, '-'); idx >= 0 && idx+1 < len(podName) {
			if ordinal, err := strconv.ParseInt(podName[idx+1:], 10, 64); err == nil && ordinal >= 0 {
				var offset int64
				if rawOff := strings.TrimSpace(os.Getenv("SNOWFLAKE_NODE_ID_OFFSET")); rawOff != "" {
					if parsedOff, errOff := ParseInt64Strict(rawOff); errOff == nil && parsedOff >= 0 {
						offset = parsedOff
					}
				}
				id := offset + ordinal
				if id < 0 || id > variables.NodeMax {
					return 0, fmt.Errorf("derived POD_NAME nodeID %d (pod=%s, offset=%d) out of range [0..%d]", id, podName, offset, variables.NodeMax)
				}
				return id, nil
			}
		}
	}

	inK8s := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != ""
	isProd := strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production")
	if inK8s || isProd {
		return 0, errors.New("NODE_ID (or StatefulSet POD_NAME ordinal) is mandatory in Kubernetes/production; defaulting to 0 is forbidden")
	}

	return 0, nil
}

// InitSnowflake initialise le générateur Snowflake singleton avec une horloge monotone ancrée au démarrage.
func InitSnowflake(nodeID int64) error {
	n, err := newNode(nodeID)
	if err != nil {
		return err
	}
	generatorMu.Lock()
	generator = n
	generatorMu.Unlock()
	return nil
}

// GenerateID génère un identifiant Snowflake int64 strictement croissant et unique.
func GenerateID() int64 {
	generatorMu.RLock()
	g := generator
	generatorMu.RUnlock()
	if g == nil {
		return time.Now().UnixNano()
	}
	id, err := g.generateSafe()
	if err != nil {
		// Repli sûr monotone (jamais d'attente infinie ni de panic) : avance d'une ms logique
		return g.generateMonotonicFallback()
	}
	return id
}

// GenerateIDSafe génère un identifiant Snowflake et retourne une erreur explicite en cas
// de non-initialisation ou d'anomalie sévère d'horloge (> snowflakeMaxRollbackWaitMs).
func GenerateIDSafe() (int64, error) {
	generatorMu.RLock()
	g := generator
	generatorMu.RUnlock()
	if g == nil {
		return 0, ErrSnowflakeNotInitialized
	}
	return g.generateSafe()
}

// SafeGenerateID retourne un identifiant Snowflake s'il est initialisé, ou un ID positif monotone
// basé sur le temps en environnement de test unitaire où InitSnowflake n'a pas été appelé.
func SafeGenerateID() int64 {
	return GenerateID()
}

// ExtractSnowflakeTime décode le timestamp UTC de création embarqué dans un identifiant Snowflake.
// Retourne (zero, false) si l'ID est <= 0 ou ne correspond pas à une date postérieure à variables.Epoch.
func ExtractSnowflakeTime(id int64) (time.Time, bool) {
	if id <= 0 {
		return time.Time{}, false
	}
	deltaMs := id >> variables.TimeShift
	if deltaMs <= 0 {
		return time.Time{}, false
	}
	tsMs := deltaMs + variables.Epoch
	return time.UnixMilli(tsMs).UTC(), true
}

// node est la structure qui génère les IDs Snowflake avec horloge monotone ancrée au boot.
type node struct {
	mu         sync.Mutex
	bootWallMs int64
	bootMono   time.Time
	nowMsFn    func() int64 // injectable en test pour simuler un recul d'horloge NTP
	timestamp  int64
	nodeID     int64
	step       int64
}

// newNode crée une nouvelle instance de générateur Snowflake.
// nodeID : Un identifiant unique pour ce serveur (entre 0 et 1023).
func newNode(nodeID int64) (*node, error) {
	if nodeID < 0 || nodeID > variables.NodeMax {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeInternalError,
			"Impossible d'initialiser le générateur d'identifiants.",
			numan_error.Errorf("nodeID %d invalide (doit être compris entre 0 et %d)", nodeID, variables.NodeMax),
		)
	}

	now := time.Now()
	return &node{
		bootWallMs: now.UnixMilli(),
		bootMono:   now, // time.Time conserve la lecture monotone intégrée Go (immunisée contre NTP step-back)
		timestamp:  0,
		nodeID:     nodeID,
		step:       0,
	}, nil
}

func (n *node) currentMillis() int64 {
	if n.nowMsFn != nil {
		return n.nowMsFn()
	}
	return n.bootWallMs + time.Since(n.bootMono).Milliseconds()
}

// generateSafe crée et retourne un nouvel ID unique (int64) avec protection bornée contre
// les retours arrière d'horloge et saturation de séquence sans spin-loop 100% CPU.
func (n *node) generateSafe() (int64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	now := n.currentMillis()

	if now < n.timestamp {
		diff := n.timestamp - now
		if diff > snowflakeMaxRollbackWaitMs {
			return 0, fmt.Errorf("%w: rollback=%dms max=%dms", ErrSnowflakeClockRollback, diff, snowflakeMaxRollbackWaitMs)
		}
		deadline := time.Now().Add(time.Duration(snowflakeMaxRollbackWaitMs+10) * time.Millisecond)
		for now < n.timestamp {
			if time.Now().After(deadline) {
				return 0, fmt.Errorf("%w: rollback did not recover within %dms", ErrSnowflakeClockRollback, snowflakeMaxRollbackWaitMs)
			}
			time.Sleep(snowflakeRollbackSleep)
			now = n.currentMillis()
		}
	}

	if n.timestamp == now {
		n.step = (n.step + 1) & variables.StepMax
		if n.step == 0 {
			// Saturation (> 4096 IDs/ms) : attente douce bornée jusqu'à la milliseconde suivante
			deadline := time.Now().Add(50 * time.Millisecond)
			for now <= n.timestamp {
				if time.Now().After(deadline) {
					return 0, fmt.Errorf("%w: clock stalled during sequence rollover", ErrSnowflakeClockRollback)
				}
				time.Sleep(snowflakeTickSleep)
				now = n.currentMillis()
			}
		}
	} else {
		n.step = 0
	}

	n.timestamp = now
	return ((now - variables.Epoch) << variables.TimeShift) | (n.nodeID << variables.NodeShift) | n.step, nil
}

// generateMonotonicFallback avance l'horloge logique de +1ms en cas d'anomalie extrême
// afin de ne jamais produire de doublon ni bloquer indéfiniment.
func (n *node) generateMonotonicFallback() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.step = (n.step + 1) & variables.StepMax
	if n.step == 0 {
		n.timestamp++
	}
	return ((n.timestamp - variables.Epoch) << variables.TimeShift) | (n.nodeID << variables.NodeShift) | n.step
}
