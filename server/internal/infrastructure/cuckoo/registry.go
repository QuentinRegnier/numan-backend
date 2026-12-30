package cuckoo

import (
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	cuckoo "github.com/seiflotfy/cuckoofilter"
)

// Registre des filtres Cuckoo dédiés par (Entité, Champ)
var (
	filtersMu sync.RWMutex
	filters   = make(map[string]*cuckoo.Filter)
)

// buildKey crée la clé du registre (ex: "Users:username")
func buildKey(entity redis.EntityType, field string) string {
	return string(entity) + ":" + field
}

// RegisterFilter ajoute un nouveau filtre pour une combinaison Entité/Champ
func RegisterFilter(entity redis.EntityType, field string, capacity uint) {
	filtersMu.Lock()
	filters[buildKey(entity, field)] = cuckoo.NewFilter(capacity)
	filtersMu.Unlock()
}

// UnregisterFilter retire un filtre du registre (utile pour les tests et benchmarks isolés).
func UnregisterFilter(entity redis.EntityType, field string) {
	filtersMu.Lock()
	delete(filters, buildKey(entity, field))
	filtersMu.Unlock()
}

// MightExist exécute la vérification O(1) en RAM via le registre dédié ou GlobalCuckoo.
// Retourne (existe, a_un_filtre).
// Si a_un_filtre est false, l'appelant poursuit la cascade L1/L2/L3.
// Si existe est false (et a_un_filtre true), la valeur est garantie absente du filtre.
func MightExist(entity redis.EntityType, field string, value string) (bool, bool) {
	filtersMu.RLock()
	filter, exists := filters[buildKey(entity, field)]
	if exists {
		found := filter.Lookup([]byte(value))
		filtersMu.RUnlock()
		return found, true
	}
	filtersMu.RUnlock()

	if entity == redis.EntityUser && (field == "username" || field == "email" || field == "phone") {
		return LookupGlobal(field, value)
	}

	return false, false
}
