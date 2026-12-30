package variables

import "time"

// ============================================================================
// CONSTANTES & PARAMÈTRES NL-7 — SYNCHRONISATION DES INTERACTIONS
// ============================================================================

const (
	// Codes d'opération du journal d'interactions (NL-7)
	InteractionOpLikeAdd    int16 = 1
	InteractionOpLikeRemove int16 = 2
	InteractionOpSaveAdd    int16 = 3
	InteractionOpSaveRemove int16 = 4

	// Noms canoniques JSON des opérations d'interactions
	InteractionOpNameLikeAdd    = "LIKE_ADD"
	InteractionOpNameLikeRemove = "LIKE_REMOVE"
	InteractionOpNameSaveAdd    = "SAVE_ADD"
	InteractionOpNameSaveRemove = "SAVE_REMOVE"

	// Événement WebSocket temps réel sur enveloppe universelle WSEnvelope
	WSEventInteractionUpdated = "INTERACTION_UPDATED"

	// Collection MongoDB pour le journal intermédiaire d'interactions
	MongoCollInteractionEvents = "content.interaction_events"

	// Statuts des tâches de snapshot asynchrone (Solution C)
	SnapshotStatusPending = "pending"
	SnapshotStatusReady   = "ready"
	SnapshotStatusFailed  = "failed"
	SnapshotStatusExpired = "expired"

	// Modes de génération de snapshot
	SnapshotModeDirect = "direct"
	SnapshotModeAsync  = "async"
)

// Paramètres runtime configurables NL-7 (bornes FIFO, rétention, pagination, snapshots)
var (
	// Capacité maximale de la FIFO Redis Core par utilisateur (fenêtre chaude de rattrapage rapide)
	MaxInteractionJournalEvents int64 = 200

	// TTL très long du journal Redis Core (nettoyage des comptes inactifs)
	InteractionJournalTTL = 90 * 24 * time.Hour

	// Rétention intermédiaire MongoDB L2
	InteractionMongoRetentionSeconds int32 = 90 * 24 * 60 * 60

	// Durée maximale d'inactivité d'un appareil avant invalidation de son curseur (snapshot obligatoire)
	InteractionDeviceInactivityTTL = 90 * 24 * time.Hour

	// Taille de page par défaut et maximale pour la synchronisation incrémentale
	InteractionDeltaDefaultPageSize = 500
	InteractionDeltaMaxPageSize     = 1000

	// Seuil de bascule entre Snapshot direct (Solution A) et Snapshot asynchrone (Solution C)
	InteractionSnapshotAsyncThreshold = 5000

	// Taille de page pour le téléchargement d'un snapshot
	InteractionSnapshotPageSize = 1000

	// Durée de vie (lease) d'un artefact de snapshot et protection contre la purge
	InteractionSnapshotLeaseTTL = 30 * time.Minute
)

// InteractionOpName retourne le libellé canonique d'un code d'opération NL-7.
func InteractionOpName(op int16) string {
	switch op {
	case InteractionOpLikeAdd:
		return InteractionOpNameLikeAdd
	case InteractionOpLikeRemove:
		return InteractionOpNameLikeRemove
	case InteractionOpSaveAdd:
		return InteractionOpNameSaveAdd
	case InteractionOpSaveRemove:
		return InteractionOpNameSaveRemove
	default:
		return ""
	}
}

// ParseInteractionOp convertit un libellé canonique en code d'opération NL-7.
func ParseInteractionOp(name string) (int16, bool) {
	switch name {
	case InteractionOpNameLikeAdd:
		return InteractionOpLikeAdd, true
	case InteractionOpNameLikeRemove:
		return InteractionOpLikeRemove, true
	case InteractionOpNameSaveAdd:
		return InteractionOpSaveAdd, true
	case InteractionOpNameSaveRemove:
		return InteractionOpSaveRemove, true
	default:
		return 0, false
	}
}
