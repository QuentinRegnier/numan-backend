package redis

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/vmihailenco/msgpack/v5"
)

const maxPooledMsgPackBufCap = 64 * 1024

var msgpackBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

var stringsReaderPool = sync.Pool{
	New: func() any {
		return strings.NewReader("")
	},
}

var bytesReaderPool = sync.Pool{
	New: func() any {
		return bytes.NewReader(nil)
	},
}

func marshalMsgPackToBuf(data any) (*bytes.Buffer, error) {
	buf := msgpackBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	err := enc.Encode(data)
	msgpack.PutEncoder(enc)
	if err != nil {
		releaseMsgPackBuf(buf)
		return nil, err
	}
	return buf, nil
}

func releaseMsgPackBuf(buf *bytes.Buffer) {
	if buf != nil && buf.Cap() <= maxPooledMsgPackBufCap {
		msgpackBufPool.Put(buf)
	}
}

func marshalMsgPackPooled(data any) ([]byte, func(), error) {
	buf, err := marshalMsgPackToBuf(data)
	if err != nil {
		return nil, nil, err
	}
	release := func() {
		releaseMsgPackBuf(buf)
	}
	return buf.Bytes(), release, nil
}

// UnmarshalMsgPackString désérialise une chaîne MsgPack sans copie intermédiaire []byte(str) ni allocation de strings.Reader.
func UnmarshalMsgPackString(raw string, dest any) error {
	r := stringsReaderPool.Get().(*strings.Reader)
	r.Reset(raw)
	dec := msgpack.GetDecoder()
	dec.Reset(r)
	err := dec.Decode(dest)
	msgpack.PutDecoder(dec)
	r.Reset("")
	stringsReaderPool.Put(r)
	return err
}

// UnmarshalMsgPackBytes désérialise un []byte MsgPack en réutilisant un bytes.Reader et un msgpack.Decoder poolés.
func UnmarshalMsgPackBytes(raw []byte, dest any) error {
	r := bytesReaderPool.Get().(*bytes.Reader)
	r.Reset(raw)
	dec := msgpack.GetDecoder()
	dec.Reset(r)
	err := dec.Decode(dest)
	msgpack.PutDecoder(dec)
	r.Reset(nil)
	bytesReaderPool.Put(r)
	return err
}

// ============================================================================
// PRIMITIVES OBJET (MsgPack)
// ============================================================================

// SetObject stocke une struct Go en MsgPack dans Redis avec le TTL par défaut.
func (c *Collection) SetObject(ctx context.Context, id any, data any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(data)
	if err != nil {
		return err
	}
	err = c.client.Set(ctx, c.Key(id), buf.Bytes(), c.DefaultTTL).Err()
	releaseMsgPackBuf(buf)
	return err
}

// SetObjectCompositeInt64 stocke une struct Go en MsgPack sous la clé "prefix:a:b" sans fmt.Sprintf.
func (c *Collection) SetObjectCompositeInt64(ctx context.Context, a, b int64, data any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(data)
	if err != nil {
		return err
	}
	err = c.client.Set(ctx, c.KeyCompositeInt64(a, b), buf.Bytes(), c.DefaultTTL).Err()
	releaseMsgPackBuf(buf)
	return err
}

// SetObjectString stocke une struct Go en MsgPack sous la clé "prefix:id" sans boxing string -> any.
func (c *Collection) SetObjectString(ctx context.Context, id string, data any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(data)
	if err != nil {
		return err
	}
	err = c.client.Set(ctx, c.Prefix+":"+id, buf.Bytes(), c.DefaultTTL).Err()
	releaseMsgPackBuf(buf)
	return err
}

// SetObjectInt64 stocke une struct Go en MsgPack sous la clé "prefix:id" sans boxing int64 -> any.
func (c *Collection) SetObjectInt64(ctx context.Context, id int64, data any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(data)
	if err != nil {
		return err
	}
	err = c.client.Set(ctx, c.KeyInt64(id), buf.Bytes(), c.DefaultTTL).Err()
	releaseMsgPackBuf(buf)
	return err
}

// GetObject récupère un objet et le désérialise depuis MsgPack dans 'dest'.
func (c *Collection) GetObject(ctx context.Context, id any, dest any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	raw, err := c.client.Get(ctx, c.Key(id)).Result()
	if err != nil {
		return err // ErrNotFound si absent
	}
	return UnmarshalMsgPackString(raw, dest)
}

// GetObjectString récupère un objet sous la clé "prefix:id" sans boxing string -> any.
func (c *Collection) GetObjectString(ctx context.Context, id string, dest any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	raw, err := c.client.Get(ctx, c.Prefix+":"+id).Result()
	if err != nil {
		return err // ErrNotFound si absent
	}
	return UnmarshalMsgPackString(raw, dest)
}

// GetRawStringInt64 récupère la valeur brute d'une clé "prefix:id" sans décodage MsgPack ni boxing int64 -> any.
func (c *Collection) GetRawStringInt64(ctx context.Context, id int64) (string, error) {
	if err := c.checkReady(); err != nil {
		return "", err
	}
	return c.client.Get(ctx, c.KeyInt64(id)).Result()
}

// GetObjectInt64 récupère un objet sous la clé "prefix:id" sans boxing int64 -> any.
func (c *Collection) GetObjectInt64(ctx context.Context, id int64, dest any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	raw, err := c.client.Get(ctx, c.KeyInt64(id)).Result()
	if err != nil {
		return err // ErrNotFound si absent
	}
	return UnmarshalMsgPackString(raw, dest)
}

// GetObjectCompositeInt64 récupère un objet sous la clé "prefix:a:b" sans fmt.Sprintf.
func (c *Collection) GetObjectCompositeInt64(ctx context.Context, a, b int64, dest any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	raw, err := c.client.Get(ctx, c.KeyCompositeInt64(a, b)).Result()
	if err != nil {
		return err
	}
	return UnmarshalMsgPackString(raw, dest)
}

// ============================================================================
// PRIMITIVES BRUTES (Strings, Bytes & Entiers)
// ============================================================================

// SetPrimitive stocke une valeur brute sans MsgPack avec le TTL par défaut.
func (c *Collection) SetPrimitive(ctx context.Context, id any, val any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.Set(ctx, c.Key(id), val, c.DefaultTTL).Err()
}

// SetNotificationReadCursorAndActivity met à jour en un seul RTT (Pipeline Tier 1 Core)
// le curseur de lecture et le timestamp d'activité des notifications de l'utilisateur.
func SetNotificationReadCursorAndActivity(ctx context.Context, userID, readUpToID, activityMs int64) (cursorErr error, activityErr error) {
	if err := NotificationCursors.checkReady(); err != nil {
		return err, nil
	}
	if err := NotificationActivity.checkReady(); err != nil {
		return NotificationCursors.client.Set(ctx, NotificationCursors.KeyInt64(userID), readUpToID, NotificationCursors.DefaultTTL).Err(), err
	}
	cursorKey := NotificationCursors.KeyInt64(userID)
	activityKey := NotificationActivity.KeyInt64(userID)
	if NotificationCursors.client == NotificationActivity.client {
		pipe := NotificationCursors.client.Pipeline()
		cCmd := pipe.Set(ctx, cursorKey, readUpToID, NotificationCursors.DefaultTTL)
		aCmd := pipe.Set(ctx, activityKey, activityMs, NotificationActivity.DefaultTTL)
		_, _ = pipe.Exec(ctx)
		return cCmd.Err(), aCmd.Err()
	}
	cursorErr = NotificationCursors.client.Set(ctx, cursorKey, readUpToID, NotificationCursors.DefaultTTL).Err()
	if cursorErr != nil {
		return cursorErr, nil
	}
	activityErr = NotificationActivity.client.Set(ctx, activityKey, activityMs, NotificationActivity.DefaultTTL).Err()
	return nil, activityErr
}

// SetRawWithTTL stocke une valeur brute (JSON/string/bytes) avec un TTL explicite.
func (c *Collection) SetRawWithTTL(ctx context.Context, id any, val any, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.Set(ctx, c.Key(id), val, ttl).Err()
}

// SetRawInt64WithTTL stocke une valeur brute sous la clé "prefix:id" avec un TTL explicite sans boxing int64 -> any.
func (c *Collection) SetRawInt64WithTTL(ctx context.Context, id int64, val any, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.Set(ctx, c.KeyInt64(id), val, ttl).Err()
}

// GetBytes récupère la valeur brute d'une clé de la collection.
func (c *Collection) GetBytes(ctx context.Context, id any) ([]byte, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.Get(ctx, c.Key(id)).Bytes()
}

// GetInt64 récupère une valeur primitive brute sous forme d'entier.
func (c *Collection) GetInt64(ctx context.Context, id any) (int64, error) {
	if err := c.checkReady(); err != nil {
		return 0, err
	}
	return c.client.Get(ctx, c.Key(id)).Int64()
}

// Incr incrémente une valeur numérique et retourne le nouveau compteur.
func (c *Collection) Incr(ctx context.Context, id any) (int64, error) {
	if err := c.checkReady(); err != nil {
		return 0, err
	}
	return c.client.Incr(ctx, c.Key(id)).Result()
}

// SetNX pose une valeur atomiquement uniquement si la clé n'existe pas encore (Idempotence / Anti-Replay).
func (c *Collection) SetNX(ctx context.Context, id any, val any, ttl time.Duration) (bool, error) {
	if err := c.checkReady(); err != nil {
		return false, err
	}
	if ttl <= 0 {
		ttl = c.DefaultTTL
	}
	return c.client.SetNX(ctx, c.Key(id), val, ttl).Result()
}

// SetNXInt64 pose une valeur atomiquement sur une clé int64 sans boxing de l'identifiant.
func (c *Collection) SetNXInt64(ctx context.Context, id int64, val any, ttl time.Duration) (bool, error) {
	if err := c.checkReady(); err != nil {
		return false, err
	}
	if ttl <= 0 {
		ttl = c.DefaultTTL
	}
	return c.client.SetNX(ctx, c.KeyInt64(id), val, ttl).Result()
}

// ============================================================================
// HELPERS STRING / OBJET BRUTS — CORE (BEST-EFFORT) & OBJECT POOL (FAIL-FAST)
// ============================================================================

// GetBytesBatchOnCore lit en pipeline (lots bornés, Cluster-safe) plusieurs clés complètes sur Tier 1 Redis Core.
// Ignore les clés absentes (ErrNotFound) et remonte les erreurs réelles (best-effort : nil, nil si non initialisé).
func GetBytesBatchOnCore(ctx context.Context, fullKeys []string) ([][]byte, error) {
	core := redisgo.CoreClient()
	if core == nil || len(fullKeys) == 0 {
		return nil, nil
	}

	out := make([][]byte, 0, len(fullKeys))
	for start := 0; start < len(fullKeys); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(fullKeys) {
			end = len(fullKeys)
		}
		chunk := fullKeys[start:end]

		pipe := core.Pipeline()
		cmds := make([]*goredis.StringCmd, len(chunk))
		for i, k := range chunk {
			cmds[i] = pipe.Get(ctx, k)
		}
		if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
			return nil, err
		}
		for _, cmd := range cmds {
			raw, err := cmd.Bytes()
			if err != nil {
				if numan_error.Is(err, goredis.Nil) {
					continue
				}
				return nil, err
			}
			if len(raw) == 0 {
				continue
			}
			out = append(out, raw)
		}
	}
	return out, nil
}

// SetOnObjects écrit une clé brute avec TTL explicite (0 = persistant) sur Tier 2 Redis Object Pool (fail-fast: ErrNotInitialized).
func SetOnObjects(ctx context.Context, fullKey string, value any, ttl time.Duration) error {
	obj := redisgo.ObjectClient()
	if obj == nil {
		return ErrNotInitialized
	}
	return obj.Set(ctx, fullKey, value, ttl).Err()
}
