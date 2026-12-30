package worker

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"go.mongodb.org/mongo-driver/bson"
)

// extractEventVersionKeys extrait (revision, updated_at, event.Timestamp) depuis un AsyncEvent
// afin d'ordonner de manière déterministe les mutations concurrentes dans un lot Write-Behind (NL-11).
func extractEventVersionKeys(e redis.AsyncEvent) (rev int64, updatedAt int64, ts int64) {
	ts = e.Timestamp
	if m, ok := e.Payload.(map[string]any); ok {
		rev = anyToInt64(m["revision"])
		updatedAt = anyToInt64(m["updated_at"])
	}
	return rev, updatedAt, ts
}

func anyToInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	default:
		return 0
	}
}

// isEventNewerOrEqual retourne true si `candidate` est au moins aussi récent que `current`
// (comparaison lexicographique stricte sur revision -> updated_at -> Timestamp).
func isEventNewerOrEqual(candidate, current redis.AsyncEvent) bool {
	cRev, cUpd, cTs := extractEventVersionKeys(candidate)
	oRev, oUpd, oTs := extractEventVersionKeys(current)

	if cRev > 0 || oRev > 0 {
		if cRev != oRev {
			return cRev > oRev
		}
	}
	if cUpd > 0 || oUpd > 0 {
		if cUpd != oUpd {
			return cUpd > oUpd
		}
	}
	return cTs >= oTs
}

// deduplicateEventsKeepNewest déduplique les événements par ID en conservant systématiquement
// la version la plus récente (interdit qu'un événement tardif n'écrase une révision supérieure).
func deduplicateEventsKeepNewest(events []redis.AsyncEvent) []redis.AsyncEvent {
	if len(events) <= 1 {
		return events
	}
	bestByID := make(map[int64]redis.AsyncEvent, len(events))
	order := make([]int64, 0, len(events))
	for _, e := range events {
		cur, exists := bestByID[e.ID]
		if !exists {
			bestByID[e.ID] = e
			order = append(order, e.ID)
			continue
		}
		if isEventNewerOrEqual(e, cur) {
			bestByID[e.ID] = e
		}
	}
	out := make([]redis.AsyncEvent, 0, len(order))
	for _, id := range order {
		out = append(out, bestByID[id])
	}
	return out
}

// buildMonotonicMongoUpdateFilter enrichit un filtre UpdateOne MongoDB L2 avec une garde
// conditionnelle empêchant qu'une ancienne révision ou un ancien updated_at asynchrone
// n'écrase un document L2 plus récent (NL-11).
func buildMonotonicMongoUpdateFilter(baseFilter bson.M, doc bson.M) bson.M {
	rev := anyToInt64(doc["revision"])
	upd := anyToInt64(doc["updated_at"])

	if rev <= 0 && upd <= 0 {
		return baseFilter
	}

	andClauses := make([]bson.M, 0, 3)
	andClauses = append(andClauses, baseFilter)

	if rev > 0 {
		andClauses = append(andClauses, bson.M{
			"$or": []bson.M{
				{"revision": bson.M{"$lte": rev}},
				{"revision": bson.M{"$exists": false}},
			},
		})
	}
	if upd > 0 {
		andClauses = append(andClauses, bson.M{
			"$or": []bson.M{
				{"updated_at": bson.M{"$lte": upd}},
				{"updated_at": bson.M{"$exists": false}},
			},
		})
	}
	return bson.M{"$and": andClauses}
}
