package redis

import (
	"context"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/vmihailenco/msgpack/v5"
)

const defaultBatchChunkSize = 500

// mgetKeysClusterSafe exécute un MGET natif chunké sur Standalone/Sentinel ou un Pipeline de GET en mode Cluster.
//
// Sémantique batch :
//   - Entrée vide : retourne nil, nil sans appel réseau.
//   - Clés dupliquées : préserve la correspondance positionnelle 1:1 avec `keys`.
//   - Clés absentes : renvoie nil à l'index correspondant.
//   - Erreur partielle : retourne immédiatement la première erreur non-Nil rencontrée.
//   - Annulation de contexte : vérifiée avant chaque lot de taille bornée (defaultBatchChunkSize).
func mgetKeysClusterSafe(ctx context.Context, client goredis.UniversalClient, keys []string) ([]interface{}, error) {
	if client == nil {
		return nil, ErrNotInitialized
	}
	if len(keys) == 0 {
		return nil, nil
	}

	isCluster := redisgo.IsClusterClient(client)
	if !isCluster && len(keys) <= defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return client.MGet(ctx, keys...).Result()
	}

	values := make([]interface{}, len(keys))

	for start := 0; start < len(keys); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]

		if !isCluster || len(chunk) == 1 {
			chunkVals, err := client.MGet(ctx, chunk...).Result()
			if err != nil {
				return nil, err
			}
			copy(values[start:end], chunkVals)
			continue
		}

		pipe := client.Pipeline()
		cmds := make([]*goredis.StringCmd, len(chunk))
		for i, k := range chunk {
			cmds[i] = pipe.Get(ctx, k)
		}
		if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
			return nil, err
		}
		for i, cmd := range cmds {
			val, err := cmd.Result()
			if err != nil {
				if numan_error.Is(err, goredis.Nil) {
					values[start+i] = nil
					continue
				}
				return nil, err
			}
			values[start+i] = val
		}
	}

	return values, nil
}

// deduplicateStrings préserve l'ordre de première apparition et ignore les clés vides.
func deduplicateStrings(keys []string) []string {
	if len(keys) <= 1 {
		if len(keys) == 1 && keys[0] == "" {
			return nil
		}
		return keys
	}
	seen := make(map[string]struct{}, len(keys))
	unique := make([]string, 0, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	return unique
}

// delKeysClusterSafe exécute DEL natif chunké sur Standalone/Sentinel ou un Pipeline de DEL unitaires en mode Cluster.
// Déduplique les clés, respecte l'annulation du contexte et remonte toute erreur de commande.
func delKeysClusterSafe(ctx context.Context, client goredis.UniversalClient, keys []string) error {
	if client == nil {
		return nil
	}
	uniqueKeys := deduplicateStrings(keys)
	if len(uniqueKeys) == 0 {
		return nil
	}

	isCluster := redisgo.IsClusterClient(client)
	for start := 0; start < len(uniqueKeys); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(uniqueKeys) {
			end = len(uniqueKeys)
		}
		chunk := uniqueKeys[start:end]

		if !isCluster || len(chunk) == 1 {
			if err := client.Del(ctx, chunk...).Err(); err != nil {
				return err
			}
			continue
		}

		pipe := client.Pipeline()
		cmds := make([]*goredis.IntCmd, len(chunk))
		for i, k := range chunk {
			cmds[i] = pipe.Del(ctx, k)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for _, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// unlinkKeysClusterSafe exécute UNLINK non-bloquant (chunké) sur Standalone/Sentinel ou un Pipeline de UNLINK unitaires en mode Cluster.
func unlinkKeysClusterSafe(ctx context.Context, client goredis.UniversalClient, keys []string) error {
	if client == nil {
		return nil
	}
	uniqueKeys := deduplicateStrings(keys)
	if len(uniqueKeys) == 0 {
		return nil
	}

	isCluster := redisgo.IsClusterClient(client)
	for start := 0; start < len(uniqueKeys); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(uniqueKeys) {
			end = len(uniqueKeys)
		}
		chunk := uniqueKeys[start:end]

		if !isCluster || len(chunk) == 1 {
			if err := client.Unlink(ctx, chunk...).Err(); err != nil {
				return err
			}
			continue
		}

		pipe := client.Pipeline()
		cmds := make([]*goredis.IntCmd, len(chunk))
		for i, k := range chunk {
			cmds[i] = pipe.Unlink(ctx, k)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for _, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// MGet lit un lot de clés de la collection dans l'ordre exact des `ids` fournis (Cluster-safe).
func (c *Collection) MGet(ctx context.Context, ids ...any) ([]interface{}, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = c.Key(id)
	}
	return mgetKeysClusterSafe(ctx, c.client, keys)
}

// GetMany récupère un lot d'objets MsgPack (Cluster-safe, chunké).
// Les IDs dupliqués sont dédupliqués sans erreur ; l'ordre de MissingIDs suit la première apparition dans `ids`.
func (c *Collection) GetMany(ctx context.Context, ids []int64) (*GetManyResult, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return &GetManyResult{
			Found:      make(map[int64][]byte),
			MissingIDs: make([]int64, 0),
		}, nil
	}

	var uniqueIDs []int64
	if len(ids) == 1 {
		uniqueIDs = ids
	} else if len(ids) <= 4 {
		// Fast-path sans allocation de map pour les petits lots (ex: avatars de conversation).
		var stackUnique [4]int64
		n := 0
		for _, id := range ids {
			dup := false
			for j := 0; j < n; j++ {
				if stackUnique[j] == id {
					dup = true
					break
				}
			}
			if !dup {
				stackUnique[n] = id
				n++
			}
		}
		uniqueIDs = stackUnique[:n]
	} else {
		uniqueIDs = make([]int64, 0, len(ids))
		seen := make(map[int64]struct{}, len(ids))
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			uniqueIDs = append(uniqueIDs, id)
		}
	}

	keys := make([]string, len(uniqueIDs))
	for i, id := range uniqueIDs {
		keys[i] = c.KeyInt64(id)
	}

	values, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, err
	}

	result := &GetManyResult{
		Found:      make(map[int64][]byte, len(uniqueIDs)),
		MissingIDs: make([]int64, 0),
	}

	for i, val := range values {
		originalID := uniqueIDs[i]
		if val == nil {
			result.MissingIDs = append(result.MissingIDs, originalID)
			continue
		}
		switch v := val.(type) {
		case string:
			// Vue lecture seule sans copie sur la string immuable (les appelants ne font que désérialiser).
			result.Found[originalID] = unsafe.Slice(unsafe.StringData(v), len(v))
		case []byte:
			result.Found[originalID] = v
		default:
			result.MissingIDs = append(result.MissingIDs, originalID)
		}
	}
	return result, nil
}

// GetManyCompositeInt64 récupère un lot d'objets MsgPack sous les clés "prefix:a:b" en un seul MGET (Cluster-safe).
func (c *Collection) GetManyCompositeInt64(ctx context.Context, a int64, bs []int64) (*GetManyResult, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	result := &GetManyResult{
		Found:      make(map[int64][]byte, len(bs)),
		MissingIDs: make([]int64, 0),
	}
	if len(bs) == 0 {
		return result, nil
	}

	uniqueIDs := make([]int64, 0, len(bs))
	seen := make(map[int64]struct{}, len(bs))
	for _, b := range bs {
		if _, dup := seen[b]; dup {
			continue
		}
		seen[b] = struct{}{}
		uniqueIDs = append(uniqueIDs, b)
	}

	keys := make([]string, len(uniqueIDs))
	for i, b := range uniqueIDs {
		keys[i] = c.KeyCompositeInt64(a, b)
	}

	values, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, err
	}

	for i, val := range values {
		originalID := uniqueIDs[i]
		if val == nil {
			result.MissingIDs = append(result.MissingIDs, originalID)
			continue
		}
		switch v := val.(type) {
		case string:
			result.Found[originalID] = unsafe.Slice(unsafe.StringData(v), len(v))
		case []byte:
			result.Found[originalID] = v
		default:
			result.MissingIDs = append(result.MissingIDs, originalID)
		}
	}
	return result, nil
}

// SetManyCompositeInt64 enregistre un lot d'objets MsgPack sous les clés "prefix:a:b" en un seul pipeline (Cluster-safe).
func (c *Collection) SetManyCompositeInt64(ctx context.Context, a int64, items map[int64]any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	type encodedItem struct {
		key  string
		data []byte
	}
	encoded := make([]encodedItem, 0, len(items))
	for b, data := range items {
		msgpackBytes, err := msgpack.Marshal(data)
		if err != nil {
			return err
		}
		encoded = append(encoded, encodedItem{
			key:  c.KeyCompositeInt64(a, b),
			data: msgpackBytes,
		})
	}

	for start := 0; start < len(encoded); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(encoded) {
			end = len(encoded)
		}
		chunk := encoded[start:end]

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StatusCmd, len(chunk))
		for i, item := range chunk {
			cmds[i] = pipe.Set(ctx, item.key, item.data, c.DefaultTTL)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for _, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetMany enregistre un lot d'objets en MsgPack dans Redis par lots bornés via Pipeline (Cluster-safe).
// Sérialise tout avant d'écrire afin d'éviter une écriture partielle sur erreur de marshaling.
func (c *Collection) SetMany(ctx context.Context, items map[int64]any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	type encodedItem struct {
		key  string
		data []byte
	}
	encoded := make([]encodedItem, 0, len(items))
	for id, data := range items {
		msgpackBytes, err := msgpack.Marshal(data)
		if err != nil {
			return err
		}
		encoded = append(encoded, encodedItem{
			key:  c.KeyInt64(id),
			data: msgpackBytes,
		})
	}

	for start := 0; start < len(encoded); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(encoded) {
			end = len(encoded)
		}
		chunk := encoded[start:end]

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StatusCmd, len(chunk))
		for i, item := range chunk {
			cmds[i] = pipe.Set(ctx, item.key, item.data, c.DefaultTTL)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for _, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// EncodedInt64Item représente une paire (ID int64, payload MsgPack déjà sérialisé) pour SetManyRaw.
type EncodedInt64Item struct {
	ID   int64
	Data []byte
}

var setManyRawScript = goredis.NewScript(`
local prefix = ARGV[1]
local ttlMs = tonumber(ARGV[2])
if ttlMs > 0 then
	for i = 3, #ARGV, 2 do
		redis.call('SET', prefix .. ':' .. ARGV[i], ARGV[i+1], 'PX', ttlMs)
	end
else
	for i = 3, #ARGV, 2 do
		redis.call('SET', prefix .. ':' .. ARGV[i], ARGV[i+1])
	end
end
return 1
`)

// SetManyRaw enregistre un lot de payloads déjà sérialisés en MsgPack avec le TTL par défaut de la collection.
// Utilise EVALSHA en 1 commande sur Standalone/Sentinel et un pipeline Cluster-safe sinon.
func (c *Collection) SetManyRaw(ctx context.Context, items []EncodedInt64Item) error {
	return c.SetManyRawWithTTL(ctx, items, c.DefaultTTL)
}

// SetManyRawWithTTL enregistre un lot de payloads bruts avec un TTL explicite.
// Utilise EVALSHA en 1 commande sur Standalone/Sentinel et un pipeline Cluster-safe sinon.
func (c *Collection) SetManyRawWithTTL(ctx context.Context, items []EncodedInt64Item, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	isCluster := redisgo.IsClusterClient(c.client)
	ttlMs := ttl.Milliseconds()

	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		if !isCluster && len(chunk) > 1 {
			args := make([]any, 2+len(chunk)*2)
			args[0] = c.Prefix
			args[1] = ttlMs
			for i, item := range chunk {
				args[2+i*2] = item.ID
				args[3+i*2] = unsafe.String(unsafe.SliceData(item.Data), len(item.Data))
			}
			errLua := setManyRawScript.Run(ctx, c.client, nil, args...).Err()
			if errLua == nil {
				continue
			}
			if !numan_error.Is(errLua, goredis.Nil) {
				return errLua
			}
		}

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StatusCmd, len(chunk))
		for i, item := range chunk {
			cmds[i] = pipe.Set(ctx, c.KeyInt64(item.ID), item.Data, ttl)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for _, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteMany supprime un lot d'identifiants int64 de la collection (Cluster-safe, chunké).
func (c *Collection) DeleteMany(ctx context.Context, ids []int64) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = c.KeyInt64(id)
	}
	return delKeysClusterSafe(ctx, c.client, keys)
}

// UnlinkMany supprime de manière non-bloquante (UNLINK) un lot d'identifiants int64 de la collection (Cluster-safe).
func (c *Collection) UnlinkMany(ctx context.Context, ids []int64) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = c.Key(id)
	}
	return unlinkKeysClusterSafe(ctx, c.client, keys)
}

// DeleteKeys supprime un lot d'identifiants génériques de la collection (Cluster-safe).
func (c *Collection) DeleteKeys(ctx context.Context, ids ...any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = c.Key(id)
	}
	return delKeysClusterSafe(ctx, c.client, keys)
}

// UnlinkKeys supprime via UNLINK un lot d'identifiants génériques de la collection (Cluster-safe).
func (c *Collection) UnlinkKeys(ctx context.Context, ids ...any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = c.Key(id)
	}
	return unlinkKeysClusterSafe(ctx, c.client, keys)
}

// SetMemberCheck représente une vérification d'appartenance (clé de SET + membre) pour SIsMemberBatch.
type SetMemberCheck struct {
	Key    any
	Member any
}

// SIsMemberBatch vérifie en un seul pipeline synchrone l'appartenance de plusieurs couples (clé, membre).
// Préserve l'ordre 1:1 avec checks et reste Cluster-safe (pipeline non-transactionnel).
func (c *Collection) SIsMemberBatch(ctx context.Context, checks []SetMemberCheck) ([]bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(checks) == 0 {
		return nil, nil
	}

	pipe := c.client.Pipeline()
	cmds := make([]*goredis.BoolCmd, len(checks))
	for i, chk := range checks {
		cmds[i] = pipe.SIsMember(ctx, c.Key(chk.Key), chk.Member)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}

	results := make([]bool, len(checks))
	for i, cmd := range cmds {
		val, err := cmd.Result()
		if err != nil {
			return nil, err
		}
		results[i] = val
	}
	return results, nil
}

// CollectionKeyTarget associe une collection et un identifiant pour une suppression groupée en pipeline.
type CollectionKeyTarget struct {
	Collection *Collection
	ID         any
}

// SetObjectAndPrimitive écrit en un seul pipeline synchrone un objet MsgPack et une primitive associée
// (ex: objet Session + index inversé Firebase) lorsqu'ils partagent le même client Redis.
func SetObjectAndPrimitive(ctx context.Context, objCol *Collection, objID any, objData any, primCol *Collection, primID any, primVal any) error {
	if err := objCol.checkReady(); err != nil {
		return err
	}
	msgpackBytes, err := msgpack.Marshal(objData)
	if err != nil {
		return err
	}

	if primCol == nil || primID == nil || primID == "" {
		return objCol.client.Set(ctx, objCol.Key(objID), msgpackBytes, objCol.DefaultTTL).Err()
	}
	if err := primCol.checkReady(); err != nil {
		return err
	}

	if objCol.client == primCol.client {
		pipe := objCol.client.Pipeline()
		pipe.Set(ctx, objCol.Key(objID), msgpackBytes, objCol.DefaultTTL)
		pipe.Set(ctx, primCol.Key(primID), primVal, primCol.DefaultTTL)
		_, err = pipe.Exec(ctx)
		return err
	}

	if err := objCol.client.Set(ctx, objCol.Key(objID), msgpackBytes, objCol.DefaultTTL).Err(); err != nil {
		return err
	}
	return primCol.client.Set(ctx, primCol.Key(primID), primVal, primCol.DefaultTTL).Err()
}

// SetPrimitiveAndDeleteKeys exécute en un seul pipeline synchrone un SET primitif optionnel (ex: Tombstone)
// suivi de la suppression d'un lot de clés sur des collections partageant le même client Redis.
func SetPrimitiveAndDeleteKeys(ctx context.Context, primCol *Collection, primID any, primVal any, targets ...CollectionKeyTarget) error {
	var sharedClient goredis.UniversalClient
	canPipeline := true

	if primCol != nil && primID != nil && primID != "" {
		if err := primCol.checkReady(); err != nil {
			return err
		}
		sharedClient = primCol.client
	}

	for _, t := range targets {
		if t.Collection == nil || t.ID == nil || t.ID == "" {
			continue
		}
		if err := t.Collection.checkReady(); err != nil {
			return err
		}
		if sharedClient == nil {
			sharedClient = t.Collection.client
		} else if sharedClient != t.Collection.client {
			canPipeline = false
		}
	}

	if sharedClient == nil {
		return nil
	}

	if canPipeline {
		pipe := sharedClient.Pipeline()
		if primCol != nil && primID != nil && primID != "" {
			pipe.Set(ctx, primCol.Key(primID), primVal, primCol.DefaultTTL)
		}
		for _, t := range targets {
			if t.Collection == nil || t.ID == nil || t.ID == "" {
				continue
			}
			pipe.Del(ctx, t.Collection.Key(t.ID))
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	if primCol != nil && primID != nil && primID != "" {
		if err := primCol.SetPrimitive(ctx, primID, primVal); err != nil {
			return err
		}
	}
	for _, t := range targets {
		if t.Collection == nil || t.ID == nil || t.ID == "" {
			continue
		}
		if err := t.Collection.DeletePrimitive(ctx, t.ID); err != nil {
			return err
		}
	}
	return nil
}
