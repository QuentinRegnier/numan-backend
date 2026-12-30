package redis

import (
	"context"
	"strconv"

	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// casMaxHashFieldScript met à jour un champ numérique d'un HASH Redis UNIQUEMENT si la nouvelle révision
// est strictement supérieure à la valeur actuelle (anti-résurrection & anti-écrasement par un write tardif).
// Retourne la valeur finale stockée.
var casMaxHashFieldScript = goredis.NewScript(`
local cur = tonumber(redis.call("HGET", KEYS[1], ARGV[1])) or 0
local nxt = tonumber(ARGV[2]) or 0
if nxt > cur then
    redis.call("HSET", KEYS[1], ARGV[1], nxt)
    return nxt
end
return cur
`)

// incrWithFloorHashFieldScript incrémente atomiquement un champ de révision en garantissant un plancher
// minimal (ex: révision durable PostgreSQL) afin qu'une éviction Redis ne reparte JAMAIS de 0 (NL-11).
// Retourne {prev_rev, new_rev}.
var incrWithFloorHashFieldScript = goredis.NewScript(`
local cur = tonumber(redis.call("HGET", KEYS[1], ARGV[1])) or 0
local floor = tonumber(ARGV[2]) or 1
if cur < floor then
    cur = floor
end
local nxt = cur + 1
redis.call("HSET", KEYS[1], ARGV[1], nxt)
return {cur, nxt}
`)

// CASSetDomainRevisionL1 applique en L1 Tier 1 Core une révision de domaine de manière strictement monotone.
func CASSetDomainRevisionL1(ctx context.Context, scopeKey, field string, rev int64) (int64, error) {
	if DomainRevisions == nil || !DomainRevisions.IsReady() {
		return rev, nil
	}
	client := redisgo.CoreClient()
	if client == nil {
		return rev, nil
	}
	key := DomainRevisions.Key(scopeKey)
	res, err := casMaxHashFieldScript.Run(ctx, client, []string{key}, field, strconv.FormatInt(rev, 10)).Int64()
	if err == nil {
		return res, nil
	}
	if err != goredis.Nil {
		return rev, err
	}
	// Fallback Go standard (couvre FakeRedisServer en tests unitaires qui renvoie redis.Nil sur EVAL)
	curStr, errGet := client.HGet(ctx, key, field).Result()
	var cur int64
	if errGet == nil {
		cur, _ = strconv.ParseInt(curStr, 10, 64)
	}
	if rev > cur {
		if errSet := client.HSet(ctx, key, field, strconv.FormatInt(rev, 10)).Err(); errSet != nil {
			return cur, errSet
		}
		return rev, nil
	}
	return cur, nil
}

// IncrDomainRevisionWithFloorL1 incrémente de manière atomique et monotone une révision L1 avec plancher durable.
func IncrDomainRevisionWithFloorL1(ctx context.Context, scopeKey, field string, floor int64) (int64, int64, error) {
	if floor < 1 {
		floor = 1
	}
	if DomainRevisions == nil || !DomainRevisions.IsReady() {
		return floor, floor + 1, nil
	}
	client := redisgo.CoreClient()
	if client == nil {
		return floor, floor + 1, nil
	}
	key := DomainRevisions.Key(scopeKey)
	res, err := incrWithFloorHashFieldScript.Run(ctx, client, []string{key}, field, strconv.FormatInt(floor, 10)).Int64Slice()
	if err == nil && len(res) == 2 {
		return res[0], res[1], nil
	}
	if err != nil && err != goredis.Nil {
		return floor, floor + 1, err
	}
	// Fallback Go standard (couvre FakeRedisServer en tests unitaires)
	curStr, errGet := client.HGet(ctx, key, field).Result()
	var cur int64
	if errGet == nil {
		cur, _ = strconv.ParseInt(curStr, 10, 64)
	}
	if cur < floor {
		cur = floor
	}
	nxt := cur + 1
	if errSet := client.HSet(ctx, key, field, strconv.FormatInt(nxt, 10)).Err(); errSet != nil {
		return cur, nxt, errSet
	}
	return cur, nxt, nil
}
