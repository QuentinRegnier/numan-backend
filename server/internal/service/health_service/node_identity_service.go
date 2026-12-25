package health_service

import (
	json "github.com/goccy/go-json"
	"sync/atomic"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/health_models"
)

type nodeIdentitySnapshot struct {
	identity     health_models.NodeIdentity
	livenessJSON []byte
}

var (
	shuttingDown atomic.Bool
	identitySnap atomic.Pointer[nodeIdentitySnapshot]
)

func init() {
	SetNodeIdentity("", "", 0)
}

// SetNodeIdentity enregistre l'identité opérationnelle du nœud exposée sur /healthz et /readyz.
func SetNodeIdentity(datacenter, role string, nodeID int64) {
	id := health_models.NodeIdentity{
		Datacenter: datacenter,
		Role:       role,
		NodeID:     nodeID,
	}
	out := health_models.LivenessOutput{
		Status: "alive",
	}
	if id.Role != "" {
		out.Role = id.Role
		out.Datacenter = id.Datacenter
		out.NodeID = id.NodeID
	}
	raw, _ := json.Marshal(out)
	identitySnap.Store(&nodeIdentitySnapshot{
		identity:     id,
		livenessJSON: raw,
	})
}

// CurrentNodeIdentity retourne l'identité opérationnelle courante du nœud.
func CurrentNodeIdentity() health_models.NodeIdentity {
	if snap := identitySnap.Load(); snap != nil {
		return snap.identity
	}
	return health_models.NodeIdentity{}
}

// SetShuttingDown bascule l'état de drainage du pod (fait répondre 503 sur /readyz).
func SetShuttingDown(v bool) {
	shuttingDown.Store(v)
}

// IsShuttingDown indique si le pod est en cours d'arrêt gracieux.
func IsShuttingDown() bool {
	return shuttingDown.Load()
}
