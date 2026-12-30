package redis

import (
	"bytes"
	"context"
	"encoding/binary"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	json "github.com/goccy/go-json"
	goredis "github.com/redis/go-redis/v9"
)

// ============================================================================
// 1. ZERO-VECTOR MSGPACK SCANNER & IN-PLACE VIEW_COUNT PATCHER
// ============================================================================

// TelemetryPostMeta extrait uniquement les champs nécessaires à l'évaluation
// télémétrique (ghost scroll + vues cognitives + réévaluation MOST Cache) sans
// décoder le vecteur 224 float32 ni allouer Content/Identifiers/MediaIDs.
type TelemetryPostMeta struct {
	ID               int64
	UserID           int64
	Visibility       int
	PriorityLevel    int
	LikeCount        int
	CommentCount     int
	ViewCount        int
	ReportCount      int
	MediaCount       int
	Lang             int
	CreatedAt        int64
	Hashtags         []string
	IndirectHashtags []string

	Raw          []byte // vue lecture seule sur les octets MsgPack immuables
	ViewValStart int    // offset début de la valeur view_count dans Raw (-1 si absent)
	ViewValEnd   int    // offset fin exclusif de la valeur view_count dans Raw
}

// ScanTelemetryPostMeta parcourt une map MsgPack encodée de PostPayload en une passe
// sans réflexion, sans décoder `vector` (224 floats) et en mémorisant la position exacte
// de `view_count` pour permettre un patch en place lossless.
func ScanTelemetryPostMeta(raw []byte) (TelemetryPostMeta, bool) {
	meta := TelemetryPostMeta{
		Raw:          raw,
		ViewValStart: -1,
	}
	n := len(raw)
	if n == 0 {
		return meta, false
	}

	b := raw[0]
	var mapLen, pos int
	switch {
	case b >= 0x80 && b <= 0x8f:
		mapLen = int(b & 0x0f)
		pos = 1
	case b == 0xde:
		if n < 3 {
			return meta, false
		}
		mapLen = int(binary.BigEndian.Uint16(raw[1:3]))
		pos = 3
	case b == 0xdf:
		if n < 5 {
			return meta, false
		}
		mapLen = int(binary.BigEndian.Uint32(raw[1:5]))
		pos = 5
	default:
		return meta, false
	}

	for i := 0; i < mapLen; i++ {
		if pos >= n {
			return meta, false
		}
		keyStart, keyEnd, nextPos, ok := readMsgPackStrSpan(raw, pos)
		if !ok {
			return meta, false
		}
		pos = nextPos
		if pos >= n {
			return meta, false
		}
		keyBytes := raw[keyStart:keyEnd]

		switch string(keyBytes) {
		case "id":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.ID = v
			pos = np
		case "user_id":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.UserID = v
			pos = np
		case "visibility":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.Visibility = int(v)
			pos = np
		case "priority_level":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.PriorityLevel = int(v)
			pos = np
		case "like_count":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.LikeCount = int(v)
			pos = np
		case "comment_count":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.CommentCount = int(v)
			pos = np
		case "view_count":
			valStart := pos
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.ViewCount = int(v)
			meta.ViewValStart = valStart
			meta.ViewValEnd = np
			pos = np
		case "report_count":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.ReportCount = int(v)
			pos = np
		case "lang":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.Lang = int(v)
			pos = np
		case "created_at":
			v, np, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return meta, false
			}
			meta.CreatedAt = v
			pos = np
		case "media_ids":
			if raw[pos] == 0xc0 {
				pos++
			} else {
				arrLen, np, ok := readMsgPackArrayLen(raw, pos)
				if !ok {
					return meta, false
				}
				meta.MediaCount = arrLen
				pos = np
				for j := 0; j < arrLen; j++ {
					pos, ok = skipMsgPackValue(raw, pos)
					if !ok {
						return meta, false
					}
				}
			}
		case "hashtags":
			tags, np, ok := readMsgPackStringSlice(raw, pos)
			if !ok {
				return meta, false
			}
			meta.Hashtags = tags
			pos = np
		case "indirect_hashtags":
			tags, np, ok := readMsgPackStringSlice(raw, pos)
			if !ok {
				return meta, false
			}
			meta.IndirectHashtags = tags
			pos = np
		default:
			var okSkip bool
			pos, okSkip = skipMsgPackValue(raw, pos)
			if !okSkip {
				return meta, false
			}
		}
	}

	return meta, true
}

// AppendPatchedPostViewMsgPack recopie raw dans dst en remplaçant uniquement les octets
// de la valeur `view_count` par l'encodage MsgPack canonique de newViewCount.
// Préserve octet pour octet tous les autres champs (dont `vector`, `content`, etc.).
func AppendPatchedPostViewMsgPack(dst []byte, meta *TelemetryPostMeta, newViewCount int) ([]byte, bool) {
	if meta == nil || meta.ViewValStart < 0 || meta.ViewValEnd <= meta.ViewValStart || meta.ViewValEnd > len(meta.Raw) {
		return dst, false
	}
	dst = append(dst, meta.Raw[:meta.ViewValStart]...)
	dst = appendMsgPackInt(dst, int64(newViewCount))
	dst = append(dst, meta.Raw[meta.ViewValEnd:]...)
	return dst, true
}

func readMsgPackStrSpan(raw []byte, pos int) (start, end, nextPos int, ok bool) {
	n := len(raw)
	if pos >= n {
		return 0, 0, 0, false
	}
	b := raw[pos]
	var slen int
	switch {
	case b >= 0xa0 && b <= 0xbf:
		slen = int(b & 0x1f)
		start = pos + 1
	case b == 0xd9:
		if pos+2 > n {
			return 0, 0, 0, false
		}
		slen = int(raw[pos+1])
		start = pos + 2
	case b == 0xda:
		if pos+3 > n {
			return 0, 0, 0, false
		}
		slen = int(binary.BigEndian.Uint16(raw[pos+1 : pos+3]))
		start = pos + 3
	case b == 0xdb:
		if pos+5 > n {
			return 0, 0, 0, false
		}
		slen = int(binary.BigEndian.Uint32(raw[pos+1 : pos+5]))
		start = pos + 5
	default:
		return 0, 0, 0, false
	}
	end = start + slen
	if end < start || end > n {
		return 0, 0, 0, false
	}
	return start, end, end, true
}

func readMsgPackInt64(raw []byte, pos int) (int64, int, bool) {
	n := len(raw)
	if pos >= n {
		return 0, 0, false
	}
	b := raw[pos]
	switch {
	case b <= 0x7f:
		return int64(b), pos + 1, true
	case b >= 0xe0:
		return int64(int8(b)), pos + 1, true
	case b == 0xcc:
		if pos+2 > n {
			return 0, 0, false
		}
		return int64(raw[pos+1]), pos + 2, true
	case b == 0xcd:
		if pos+3 > n {
			return 0, 0, false
		}
		return int64(binary.BigEndian.Uint16(raw[pos+1 : pos+3])), pos + 3, true
	case b == 0xce:
		if pos+5 > n {
			return 0, 0, false
		}
		return int64(binary.BigEndian.Uint32(raw[pos+1 : pos+5])), pos + 5, true
	case b == 0xcf:
		if pos+9 > n {
			return 0, 0, false
		}
		return int64(binary.BigEndian.Uint64(raw[pos+1 : pos+9])), pos + 9, true
	case b == 0xd0:
		if pos+2 > n {
			return 0, 0, false
		}
		return int64(int8(raw[pos+1])), pos + 2, true
	case b == 0xd1:
		if pos+3 > n {
			return 0, 0, false
		}
		return int64(int16(binary.BigEndian.Uint16(raw[pos+1 : pos+3]))), pos + 3, true
	case b == 0xd2:
		if pos+5 > n {
			return 0, 0, false
		}
		return int64(int32(binary.BigEndian.Uint32(raw[pos+1 : pos+5]))), pos + 5, true
	case b == 0xd3:
		if pos+9 > n {
			return 0, 0, false
		}
		return int64(binary.BigEndian.Uint64(raw[pos+1 : pos+9])), pos + 9, true
	default:
		return 0, 0, false
	}
}

func readMsgPackArrayLen(raw []byte, pos int) (int, int, bool) {
	n := len(raw)
	if pos >= n {
		return 0, 0, false
	}
	b := raw[pos]
	switch {
	case b >= 0x90 && b <= 0x9f:
		return int(b & 0x0f), pos + 1, true
	case b == 0xdc:
		if pos+3 > n {
			return 0, 0, false
		}
		return int(binary.BigEndian.Uint16(raw[pos+1 : pos+3])), pos + 3, true
	case b == 0xdd:
		if pos+5 > n {
			return 0, 0, false
		}
		return int(binary.BigEndian.Uint32(raw[pos+1 : pos+5])), pos + 5, true
	default:
		return 0, 0, false
	}
}

func readMsgPackStringSlice(raw []byte, pos int) ([]string, int, bool) {
	if pos >= len(raw) {
		return nil, 0, false
	}
	if raw[pos] == 0xc0 {
		return nil, pos + 1, true
	}
	arrLen, np, ok := readMsgPackArrayLen(raw, pos)
	if !ok {
		return nil, 0, false
	}
	pos = np
	if arrLen == 0 {
		return nil, pos, true
	}
	out := make([]string, arrLen)
	for i := 0; i < arrLen; i++ {
		s, e, next, okStr := readMsgPackStrSpan(raw, pos)
		if !okStr {
			return nil, 0, false
		}
		if e > s {
			out[i] = unsafe.String(&raw[s], e-s)
		}
		pos = next
	}
	return out, pos, true
}

func skipMsgPackValue(raw []byte, pos int) (int, bool) {
	n := len(raw)
	if pos >= n {
		return 0, false
	}
	b := raw[pos]
	switch {
	case b <= 0x7f || b >= 0xe0 || b == 0xc0 || b == 0xc2 || b == 0xc3:
		return pos + 1, true
	case b >= 0xa0 && b <= 0xbf:
		end := pos + 1 + int(b&0x1f)
		return end, end <= n
	case b == 0xcc || b == 0xd0:
		return pos + 2, pos+2 <= n
	case b == 0xcd || b == 0xd1:
		return pos + 3, pos+3 <= n
	case b == 0xce || b == 0xd2 || b == 0xca:
		return pos + 5, pos+5 <= n
	case b == 0xcf || b == 0xd3 || b == 0xcb:
		return pos + 9, pos+9 <= n
	case b == 0xd9 || b == 0xc4:
		if pos+2 > n {
			return 0, false
		}
		end := pos + 2 + int(raw[pos+1])
		return end, end <= n
	case b == 0xda || b == 0xc5:
		if pos+3 > n {
			return 0, false
		}
		end := pos + 3 + int(binary.BigEndian.Uint16(raw[pos+1:pos+3]))
		return end, end <= n
	case b == 0xdb || b == 0xc6:
		if pos+5 > n {
			return 0, false
		}
		end := pos + 5 + int(binary.BigEndian.Uint32(raw[pos+1:pos+5]))
		return end, end <= n
	case b == 0xd4:
		return pos + 3, pos+3 <= n
	case b == 0xd5:
		return pos + 4, pos+4 <= n
	case b == 0xd6:
		return pos + 6, pos+6 <= n
	case b == 0xd7:
		return pos + 10, pos+10 <= n
	case b == 0xd8:
		return pos + 18, pos+18 <= n
	case b == 0xc7:
		if pos+3 > n {
			return 0, false
		}
		end := pos + 3 + int(raw[pos+1])
		return end, end <= n
	case b == 0xc8:
		if pos+4 > n {
			return 0, false
		}
		end := pos + 4 + int(binary.BigEndian.Uint16(raw[pos+1:pos+3]))
		return end, end <= n
	case b == 0xc9:
		if pos+6 > n {
			return 0, false
		}
		end := pos + 6 + int(binary.BigEndian.Uint32(raw[pos+1:pos+5]))
		return end, end <= n
	case (b >= 0x90 && b <= 0x9f) || b == 0xdc || b == 0xdd:
		arrLen, p, ok := readMsgPackArrayLen(raw, pos)
		if !ok {
			return 0, false
		}
		// Fast-path []float32 (champ vector de 224 floats) : chaque élément est 0xca + 4 octets.
		i := 0
		if arrLen > 0 && p+arrLen*5 <= n && raw[p] == 0xca {
			for i < arrLen && raw[p] == 0xca {
				p += 5
				i++
			}
		}
		for ; i < arrLen; i++ {
			p, ok = skipMsgPackValue(raw, p)
			if !ok {
				return 0, false
			}
		}
		return p, true
	case (b >= 0x80 && b <= 0x8f) || b == 0xde || b == 0xdf:
		var mapLen, p int
		switch {
		case b >= 0x80 && b <= 0x8f:
			mapLen = int(b & 0x0f)
			p = pos + 1
		case b == 0xde:
			if pos+3 > n {
				return 0, false
			}
			mapLen = int(binary.BigEndian.Uint16(raw[pos+1 : pos+3]))
			p = pos + 3
		default:
			if pos+5 > n {
				return 0, false
			}
			mapLen = int(binary.BigEndian.Uint32(raw[pos+1 : pos+5]))
			p = pos + 5
		}
		var ok bool
		for i := 0; i < mapLen*2; i++ {
			p, ok = skipMsgPackValue(raw, p)
			if !ok {
				return 0, false
			}
		}
		return p, true
	default:
		return 0, false
	}
}

func appendMsgPackInt(dst []byte, v int64) []byte {
	if v >= 0 {
		switch {
		case v <= 0x7f:
			return append(dst, byte(v))
		case v <= 0xff:
			return append(dst, 0xcc, byte(v))
		case v <= 0xffff:
			return append(dst, 0xcd, byte(v>>8), byte(v))
		case v <= 0xffffffff:
			return append(dst, 0xce, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
		default:
			return append(dst, 0xcf,
				byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32),
				byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
		}
	}
	switch {
	case v >= -32:
		return append(dst, byte(int8(v)))
	case v >= -128:
		return append(dst, 0xd0, byte(int8(v)))
	case v >= -32768:
		return append(dst, 0xd1, byte(v>>8), byte(v))
	case v >= -2147483648:
		return append(dst, 0xd2, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	default:
		return append(dst, 0xd3,
			byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32),
			byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
}

// ============================================================================
// 2. RTT #1 : BOOTSTRAP PIPELINE (UsersLite + Profile + FeedSchedule + UserSettings + Posts)
// ============================================================================

// TelemetryBootstrapResult regroupe les lectures L1 initiales et le warm-up FeedSchedule
// exécutés en 1 seul RTT (ou Core || Object en parallèle).
type TelemetryBootstrapResult struct {
	UserLiteRaw     []byte
	UserLiteFound   bool
	UserLiteErr     error
	ProfileRaw      []byte
	ProfileFound    bool
	ProfileErr      error
	FeedScheduleErr error
	SettingsRaw     []byte
	SettingsFound   bool
	SettingsErr     error
	PostsRawByIdx   [][]byte // aligné 1:1 avec uniquePostIDs (nil si absent)
	PostsErr        error
}

// FetchTelemetrySyncBootstrap regroupe en 1 seul RTT (pipeline unique si Core == Object,
// ou 2 pipelines parallèles sinon) les 5 opérations indépendantes de début de ProcessSyncTelemetry.
func FetchTelemetrySyncBootstrap(
	ctx context.Context,
	callerID int64,
	warmupScore float64,
	uniquePostIDs []int64,
) TelemetryBootstrapResult {
	var res TelemetryBootstrapResult

	coreReady := UsersLite.IsReady() && TelemetryProfiles.IsReady() && FeedSchedule.IsReady()
	var coreClient goredis.UniversalClient
	if UsersLite.IsReady() {
		coreClient = UsersLite.client
	} else if TelemetryProfiles.IsReady() {
		coreClient = TelemetryProfiles.client
	} else if FeedSchedule.IsReady() {
		coreClient = FeedSchedule.client
	}

	var objClient goredis.UniversalClient
	if UserSettings.IsReady() {
		objClient = UserSettings.client
	} else if Posts.IsReady() {
		objClient = Posts.client
	}

	if !FeedSchedule.IsReady() {
		res.FeedScheduleErr = ErrNotInitialized
	}
	if !UsersLite.IsReady() {
		res.UserLiteErr = ErrNotInitialized
	}
	if !TelemetryProfiles.IsReady() {
		res.ProfileErr = ErrNotInitialized
	}
	if !UserSettings.IsReady() {
		res.SettingsErr = ErrNotInitialized
	}
	if len(uniquePostIDs) > 0 && !Posts.IsReady() {
		res.PostsErr = ErrNotInitialized
	}

	sameClient := coreClient != nil && objClient != nil && coreClient == objClient
	if sameClient {
		pipe := coreClient.Pipeline()
		var userLiteCmd, profileCmd, settingsCmd *goredis.StringCmd
		var feedSchedCmd *goredis.IntCmd
		var postsMGetCmd *goredis.SliceCmd
		var postsGetCmds []*goredis.StringCmd

		if UsersLite.IsReady() {
			userLiteCmd = pipe.Get(ctx, UsersLite.KeyInt64(callerID))
		}
		if TelemetryProfiles.IsReady() {
			profileCmd = pipe.Get(ctx, TelemetryProfiles.KeyInt64(callerID))
		}
		if FeedSchedule.IsReady() {
			feedSchedCmd = pipe.ZAdd(ctx, FeedSchedule.Prefix+":global", goredis.Z{
				Score:  warmupScore,
				Member: callerID,
			})
		}
		if UserSettings.IsReady() {
			settingsCmd = pipe.Get(ctx, UserSettings.KeyInt64(callerID))
		}
		if len(uniquePostIDs) > 0 && Posts.IsReady() {
			postKeys := buildInt64KeysSlab(Posts.Prefix, uniquePostIDs)
			if !redisgo.IsClusterClient(objClient) && len(postKeys) <= defaultBatchChunkSize {
				postsMGetCmd = pipe.MGet(ctx, postKeys...)
			} else {
				postsGetCmds = make([]*goredis.StringCmd, len(postKeys))
				for i, k := range postKeys {
					postsGetCmds[i] = pipe.Get(ctx, k)
				}
			}
		}

		_, _ = pipe.Exec(ctx)
		extractBootstrapCore(&res, userLiteCmd, profileCmd, feedSchedCmd)
		extractBootstrapObject(&res, settingsCmd, postsMGetCmd, postsGetCmds, len(uniquePostIDs))
		return res
	}

	// Clients distincts (Tier 1 Core HA vs Tier 2 Object Pool) : exécution parallèle en 1 RTT wall-clock.
	var wg sync.WaitGroup
	if objClient != nil && (UserSettings.IsReady() || (len(uniquePostIDs) > 0 && Posts.IsReady())) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pipe := objClient.Pipeline()
			var settingsCmd *goredis.StringCmd
			var postsMGetCmd *goredis.SliceCmd
			var postsGetCmds []*goredis.StringCmd
			if UserSettings.IsReady() {
				settingsCmd = pipe.Get(ctx, UserSettings.KeyInt64(callerID))
			}
			if len(uniquePostIDs) > 0 && Posts.IsReady() {
				postKeys := buildInt64KeysSlab(Posts.Prefix, uniquePostIDs)
				if !redisgo.IsClusterClient(objClient) && len(postKeys) <= defaultBatchChunkSize {
					postsMGetCmd = pipe.MGet(ctx, postKeys...)
				} else {
					postsGetCmds = make([]*goredis.StringCmd, len(postKeys))
					for i, k := range postKeys {
						postsGetCmds[i] = pipe.Get(ctx, k)
					}
				}
			}
			_, _ = pipe.Exec(ctx)
			extractBootstrapObject(&res, settingsCmd, postsMGetCmd, postsGetCmds, len(uniquePostIDs))
		}()
	}

	if coreClient != nil && (coreReady || UsersLite.IsReady() || TelemetryProfiles.IsReady() || FeedSchedule.IsReady()) {
		pipe := coreClient.Pipeline()
		var userLiteCmd, profileCmd *goredis.StringCmd
		var feedSchedCmd *goredis.IntCmd
		if UsersLite.IsReady() {
			userLiteCmd = pipe.Get(ctx, UsersLite.KeyInt64(callerID))
		}
		if TelemetryProfiles.IsReady() {
			profileCmd = pipe.Get(ctx, TelemetryProfiles.KeyInt64(callerID))
		}
		if FeedSchedule.IsReady() {
			feedSchedCmd = pipe.ZAdd(ctx, FeedSchedule.Prefix+":global", goredis.Z{
				Score:  warmupScore,
				Member: callerID,
			})
		}
		_, _ = pipe.Exec(ctx)
		extractBootstrapCore(&res, userLiteCmd, profileCmd, feedSchedCmd)
	}

	wg.Wait()
	return res
}

// TelemetryViewJobBootstrapResult regroupe les lectures L1 nécessaires au worker asynchrone
// de traitement des vues (TelemetryProfile + UserSettings + Posts MGET) en 1 seul RTT.
type TelemetryViewJobBootstrapResult struct {
	ProfileRaw    []byte
	ProfileFound  bool
	ProfileErr    error
	SettingsRaw   []byte
	SettingsFound bool
	SettingsErr   error
	PostsRawByIdx [][]byte
	PostsErr      error
}

// FetchTelemetryViewJobBootstrap charge en 1 RTT (pipeline unique ou Core || Object en parallèle)
// le TelemetryProfile, UserSettings et les Posts bruts du lot de vues pour le worker asynchrone.
func FetchTelemetryViewJobBootstrap(
	ctx context.Context,
	callerID int64,
	uniquePostIDs []int64,
) TelemetryViewJobBootstrapResult {
	var res TelemetryViewJobBootstrapResult

	var coreClient goredis.UniversalClient
	if TelemetryProfiles.IsReady() {
		coreClient = TelemetryProfiles.client
	}
	var objClient goredis.UniversalClient
	if UserSettings.IsReady() {
		objClient = UserSettings.client
	} else if Posts.IsReady() {
		objClient = Posts.client
	}

	if !TelemetryProfiles.IsReady() {
		res.ProfileErr = ErrNotInitialized
	}
	if !UserSettings.IsReady() {
		res.SettingsErr = ErrNotInitialized
	}
	if len(uniquePostIDs) > 0 && !Posts.IsReady() {
		res.PostsErr = ErrNotInitialized
	}

	sameClient := coreClient != nil && objClient != nil && coreClient == objClient
	if sameClient {
		pipe := coreClient.Pipeline()
		var profileCmd, settingsCmd *goredis.StringCmd
		var postsMGetCmd *goredis.SliceCmd
		var postsGetCmds []*goredis.StringCmd

		if TelemetryProfiles.IsReady() {
			profileCmd = pipe.Get(ctx, TelemetryProfiles.KeyInt64(callerID))
		}
		if UserSettings.IsReady() {
			settingsCmd = pipe.Get(ctx, UserSettings.KeyInt64(callerID))
		}
		if len(uniquePostIDs) > 0 && Posts.IsReady() {
			postKeys := buildInt64KeysSlab(Posts.Prefix, uniquePostIDs)
			if !redisgo.IsClusterClient(objClient) && len(postKeys) <= defaultBatchChunkSize {
				postsMGetCmd = pipe.MGet(ctx, postKeys...)
			} else {
				postsGetCmds = make([]*goredis.StringCmd, len(postKeys))
				for i, k := range postKeys {
					postsGetCmds[i] = pipe.Get(ctx, k)
				}
			}
		}

		_, _ = pipe.Exec(ctx)
		var tmp TelemetryBootstrapResult
		extractBootstrapCore(&tmp, nil, profileCmd, nil)
		extractBootstrapObject(&tmp, settingsCmd, postsMGetCmd, postsGetCmds, len(uniquePostIDs))
		res.ProfileRaw, res.ProfileFound, res.ProfileErr = tmp.ProfileRaw, tmp.ProfileFound, tmp.ProfileErr
		res.SettingsRaw, res.SettingsFound, res.SettingsErr = tmp.SettingsRaw, tmp.SettingsFound, tmp.SettingsErr
		res.PostsRawByIdx, res.PostsErr = tmp.PostsRawByIdx, tmp.PostsErr
		return res
	}

	var wg sync.WaitGroup
	var objTmp TelemetryBootstrapResult
	if objClient != nil && (UserSettings.IsReady() || (len(uniquePostIDs) > 0 && Posts.IsReady())) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pipe := objClient.Pipeline()
			var settingsCmd *goredis.StringCmd
			var postsMGetCmd *goredis.SliceCmd
			var postsGetCmds []*goredis.StringCmd
			if UserSettings.IsReady() {
				settingsCmd = pipe.Get(ctx, UserSettings.KeyInt64(callerID))
			}
			if len(uniquePostIDs) > 0 && Posts.IsReady() {
				postKeys := buildInt64KeysSlab(Posts.Prefix, uniquePostIDs)
				if !redisgo.IsClusterClient(objClient) && len(postKeys) <= defaultBatchChunkSize {
					postsMGetCmd = pipe.MGet(ctx, postKeys...)
				} else {
					postsGetCmds = make([]*goredis.StringCmd, len(postKeys))
					for i, k := range postKeys {
						postsGetCmds[i] = pipe.Get(ctx, k)
					}
				}
			}
			_, _ = pipe.Exec(ctx)
			extractBootstrapObject(&objTmp, settingsCmd, postsMGetCmd, postsGetCmds, len(uniquePostIDs))
		}()
	}

	var coreTmp TelemetryBootstrapResult
	if coreClient != nil && TelemetryProfiles.IsReady() {
		pipe := coreClient.Pipeline()
		profileCmd := pipe.Get(ctx, TelemetryProfiles.KeyInt64(callerID))
		_, _ = pipe.Exec(ctx)
		extractBootstrapCore(&coreTmp, nil, profileCmd, nil)
	}

	wg.Wait()
	res.ProfileRaw, res.ProfileFound, res.ProfileErr = coreTmp.ProfileRaw, coreTmp.ProfileFound, coreTmp.ProfileErr
	res.SettingsRaw, res.SettingsFound, res.SettingsErr = objTmp.SettingsRaw, objTmp.SettingsFound, objTmp.SettingsErr
	res.PostsRawByIdx, res.PostsErr = objTmp.PostsRawByIdx, objTmp.PostsErr
	return res
}

func extractBootstrapCore(
	res *TelemetryBootstrapResult,
	userLiteCmd, profileCmd *goredis.StringCmd,
	feedSchedCmd *goredis.IntCmd,
) {
	if userLiteCmd != nil {
		raw, err := userLiteCmd.Result()
		if err == nil {
			res.UserLiteRaw = unsafe.Slice(unsafe.StringData(raw), len(raw))
			res.UserLiteFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.UserLiteErr = err
		}
	}
	if profileCmd != nil {
		raw, err := profileCmd.Result()
		if err == nil {
			res.ProfileRaw = unsafe.Slice(unsafe.StringData(raw), len(raw))
			res.ProfileFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.ProfileErr = err
		}
	}
	if feedSchedCmd != nil {
		if err := feedSchedCmd.Err(); err != nil {
			res.FeedScheduleErr = err
		}
	}
}

func extractBootstrapObject(
	res *TelemetryBootstrapResult,
	settingsCmd *goredis.StringCmd,
	postsMGetCmd *goredis.SliceCmd,
	postsGetCmds []*goredis.StringCmd,
	postCount int,
) {
	if settingsCmd != nil {
		raw, err := settingsCmd.Result()
		if err == nil {
			res.SettingsRaw = unsafe.Slice(unsafe.StringData(raw), len(raw))
			res.SettingsFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.SettingsErr = err
		}
	}
	if postCount == 0 {
		return
	}
	if postsMGetCmd != nil {
		vals, err := postsMGetCmd.Result()
		if err != nil {
			res.PostsErr = err
			return
		}
		out := make([][]byte, postCount)
		limit := len(vals)
		if limit > postCount {
			limit = postCount
		}
		for i := 0; i < limit; i++ {
			switch v := vals[i].(type) {
			case string:
				out[i] = unsafe.Slice(unsafe.StringData(v), len(v))
			case []byte:
				out[i] = v
			}
		}
		res.PostsRawByIdx = out
	} else if len(postsGetCmds) > 0 {
		out := make([][]byte, postCount)
		for i, cmd := range postsGetCmds {
			raw, err := cmd.Result()
			if err == nil {
				out[i] = unsafe.Slice(unsafe.StringData(raw), len(raw))
			} else if !numan_error.Is(err, goredis.Nil) && res.PostsErr == nil {
				res.PostsErr = err
			}
		}
		res.PostsRawByIdx = out
	}
}

// ============================================================================
// 3. RTT #2 : OBJECT WRITES (Posts + UserSettings) + CORE PRELOAD (Authors + Windows + Tags)
// ============================================================================

// TagLookupRequest représente un couple unique (langue normalisée, tag normalisé) à résoudre.
type TagLookupRequest struct {
	Lang     int
	CleanTag string
}

// TagLookupResult porte les résultats Redis bruts de la résolution d'un tag.
type TagLookupResult struct {
	CanonLang   string
	CanonGlobal string
	IsActive    bool
}

// TelemetryPhase2Request regroupe les écritures Object Cache et le préchargement Core
// nécessaires avant le calcul des scores MOST Cache.
type TelemetryPhase2Request struct {
	UpdatedPosts      []EncodedInt64Item
	UpdatedPostIDs    []int64 // aligné 1:1 avec UpdatedPosts (évite de reconstruire la slice d'IDs)
	SaveUserSettings  bool
	UserSettingsID    int64
	UserSettingsBytes []byte

	InvalidateFeed bool
	CallerID       int64
	AuthorIDs      []int64
	WindowItems    []ZWindowTrackAndCountItem
	WindowCutoffMs int64
	TagLookups     []TagLookupRequest
}

// TelemetryPhase2Result contient les résultats individuels de la phase 2.
type TelemetryPhase2Result struct {
	PostsWriteErr     error
	SettingsWriteErr  error
	InvalidateFeedErr error
	AuthorsByID       map[int64]lite_models.UserLiteRequest
	AuthorsLoaded     bool
	WindowCounts      []int64
	TagResults        []TagLookupResult
}

// ExecuteTelemetryPhase2 exécute en 1 seul RTT (ou Object || Core en parallèle) :
// - ObjectClient : SET batch des posts mis à jour + SET UserSettings
// - CoreClient   : DEL FeedsPersonalized + MGET UsersLite(auteurs) + AuthorPostWindows + HashtagCanon/Tags.
func ExecuteTelemetryPhase2(ctx context.Context, req TelemetryPhase2Request) TelemetryPhase2Result {
	var res TelemetryPhase2Result

	hasObj := (len(req.UpdatedPosts) > 0 && Posts.IsReady()) || (req.SaveUserSettings && UserSettings.IsReady())
	hasCore := (req.InvalidateFeed && FeedsPersonalized.IsReady()) ||
		(len(req.AuthorIDs) > 0 && UsersLite.IsReady()) ||
		(len(req.WindowItems) > 0 && AuthorPostWindows.IsReady()) ||
		(len(req.TagLookups) > 0 && (HashtagCanon.IsReady() || Tags.IsReady()))

	if len(req.UpdatedPosts) > 0 && !Posts.IsReady() {
		res.PostsWriteErr = ErrNotInitialized
	}
	if req.SaveUserSettings && !UserSettings.IsReady() {
		res.SettingsWriteErr = ErrNotInitialized
	}

	var objClient, coreClient goredis.UniversalClient
	if Posts.IsReady() {
		objClient = Posts.client
	} else if UserSettings.IsReady() {
		objClient = UserSettings.client
	}
	if UsersLite.IsReady() {
		coreClient = UsersLite.client
	} else if AuthorPostWindows.IsReady() {
		coreClient = AuthorPostWindows.client
	} else if HashtagCanon.IsReady() {
		coreClient = HashtagCanon.client
	} else if Tags.IsReady() {
		coreClient = Tags.client
	} else if FeedsPersonalized.IsReady() {
		coreClient = FeedsPersonalized.client
	}

	if hasObj && hasCore && objClient == coreClient {
		pipe := coreClient.Pipeline()
		objState := enqueuePhase2ObjectOps(ctx, pipe, &req)
		coreState := enqueuePhase2CoreOps(ctx, pipe, coreClient, &req)
		_, _ = pipe.Exec(ctx)
		extractPhase2ObjectResult(ctx, &res, objState, &req)
		extractPhase2CoreResult(ctx, &res, coreState, &req)
		return res
	}

	var wg sync.WaitGroup
	if hasObj && objClient != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pipe := objClient.Pipeline()
			objState := enqueuePhase2ObjectOps(ctx, pipe, &req)
			_, _ = pipe.Exec(ctx)
			extractPhase2ObjectResult(ctx, &res, objState, &req)
		}()
	}
	if hasCore && coreClient != nil {
		pipe := coreClient.Pipeline()
		coreState := enqueuePhase2CoreOps(ctx, pipe, coreClient, &req)
		_, _ = pipe.Exec(ctx)
		extractPhase2CoreResult(ctx, &res, coreState, &req)
	}
	wg.Wait()
	return res
}

// telemetryAuthorWindowsBatchScript exécute l'ensemble des fenêtres glissantes auteurs
// (ZREMRANGEBYSCORE par auteur unique + ZADD + ZCARD + EXPIRE final) en 1 seul appel EVALSHA
// (Standalone/Sentinel uniquement) et renvoie les compteurs ZCARD séparés par des virgules.
// Format du blob ARGV[2] : lignes "uid\tcutoffMs\tcreatedMs\tmember\tttlSec\n".
// Commandes en minuscules pour ne jamais collisionner avec FakeRedisServer.
var telemetryAuthorWindowsBatchScript = goredis.NewScript(`
local prefix = ARGV[1] .. ':'
local blob = ARGV[2]
local seen = {}
local expireKeys = {}
local expireTTLs = {}
local expCount = 0
local out = {}
local n = 0
local pos = 1
local blen = #blob
while pos <= blen do
	local nl = string.find(blob, '\n', pos, true)
	local lineEnd
	if nl then
		lineEnd = nl - 1
	else
		lineEnd = blen
	end
	if lineEnd >= pos then
		local t1 = string.find(blob, '\t', pos, true)
		local t2 = t1 and string.find(blob, '\t', t1 + 1, true)
		local t3 = t2 and string.find(blob, '\t', t2 + 1, true)
		local t4 = t3 and string.find(blob, '\t', t3 + 1, true)
		if t1 and t2 and t3 and t4 and t4 <= lineEnd then
			local uid = string.sub(blob, pos, t1 - 1)
			local cutoff = tonumber(string.sub(blob, t1 + 1, t2 - 1))
			local created = tonumber(string.sub(blob, t2 + 1, t3 - 1))
			local member = string.sub(blob, t3 + 1, t4 - 1)
			local ttlSec = tonumber(string.sub(blob, t4 + 1, lineEnd))
			local key = prefix .. uid
			local prevCutoff = seen[uid]
			if prevCutoff == nil or prevCutoff ~= cutoff then
				redis.call('zremrangebyscore', key, '-inf', cutoff)
				seen[uid] = cutoff
			end
			if created >= cutoff then
				redis.call('zadd', key, created, member)
				if ttlSec > 0 then
					local prevTTL = expireTTLs[key]
					if prevTTL == nil then
						expCount = expCount + 1
						expireKeys[expCount] = key
						expireTTLs[key] = ttlSec
					elseif ttlSec > prevTTL then
						expireTTLs[key] = ttlSec
					end
				end
			end
			local card = redis.call('zcard', key)
			n = n + 1
			out[n] = tostring(card)
		end
	end
	if not nl then break end
	pos = nl + 1
end
for i = 1, expCount do
	local k = expireKeys[i]
	redis.call('expire', k, expireTTLs[k])
end
if n == 0 then return '' end
return table.concat(out, ',')
`)

// telemetryRankingBatchScript exécute l'ensemble des mises à jour MOST Cache
// (1 ZADD multi-membres + ZREMRANGEBYRANK + EXPIRE par clé unique) en 1 seul appel EVALSHA.
// Format du blob ARGV[1] : lignes "fullKey\tmaxSize\tttlSec\tscore1\tmember1\tscore2\tmember2...\n".
var telemetryRankingBatchScript = goredis.NewScript(`
local blob = ARGV[1]
local pos = 1
local blen = #blob
while pos <= blen do
	local nl = string.find(blob, '\n', pos, true)
	local lineEnd
	if nl then
		lineEnd = nl - 1
	else
		lineEnd = blen
	end
	if lineEnd >= pos then
		local t1 = string.find(blob, '\t', pos, true)
		local t2 = t1 and string.find(blob, '\t', t1 + 1, true)
		local t3 = t2 and string.find(blob, '\t', t2 + 1, true)
		if t1 and t2 and t3 and t3 <= lineEnd then
			local fullKey = string.sub(blob, pos, t1 - 1)
			local maxSize = tonumber(string.sub(blob, t1 + 1, t2 - 1))
			local ttlSec = tonumber(string.sub(blob, t2 + 1, t3 - 1))
			local zargs = {}
			local zc = 0
			local cur = t3 + 1
			while cur <= lineEnd do
				local ts = string.find(blob, '\t', cur, true)
				if not ts or ts > lineEnd then break end
				local score = tonumber(string.sub(blob, cur, ts - 1))
				local tm = string.find(blob, '\t', ts + 1, true)
				local mEnd
				if tm and tm <= lineEnd then
					mEnd = tm - 1
				else
					mEnd = lineEnd
				end
				local member = string.sub(blob, ts + 1, mEnd)
				zc = zc + 1
				zargs[zc] = score
				zc = zc + 1
				zargs[zc] = member
				if not tm or tm > lineEnd then break end
				cur = tm + 1
			end
			if zc > 0 then
				redis.call('zadd', fullKey, unpack(zargs))
				if maxSize > 0 then
					redis.call('zremrangebyrank', fullKey, 0, -maxSize - 1)
				end
				if ttlSec > 0 then
					redis.call('expire', fullKey, ttlSec)
				end
			end
		end
	end
	if not nl then break end
	pos = nl + 1
end
return 1
`)

type phase2ObjectPipeState struct {
	postCmds     []*goredis.StatusCmd
	postsLuaCmd  *goredis.Cmd
	postsLuaBuf  *bytes.Buffer
	settingsCmd  *goredis.StatusCmd
	usedPostsLua bool
}

func enqueuePhase2ObjectOps(ctx context.Context, pipe goredis.Pipeliner, req *TelemetryPhase2Request) phase2ObjectPipeState {
	var st phase2ObjectPipeState
	if len(req.UpdatedPosts) > 0 && Posts.IsReady() {
		if len(req.UpdatedPosts) > 1 && !redisgo.IsClusterClient(Posts.client) {
			totalLen := 0
			for _, it := range req.UpdatedPosts {
				totalLen += 24 + len(it.Data)
			}
			buf := mgetPackedBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			buf.Grow(totalLen)
			blob := buf.AvailableBuffer()
			for _, it := range req.UpdatedPosts {
				blob = strconv.AppendInt(blob, it.ID, 10)
				blob = append(blob, ':')
				blob = strconv.AppendInt(blob, int64(len(it.Data)), 10)
				blob = append(blob, ':')
				blob = append(blob, it.Data...)
			}
			blobStr := unsafe.String(unsafe.SliceData(blob), len(blob))
			st.postsLuaBuf = buf
			st.postsLuaCmd = setManyRawInt64PackedScript.Run(ctx, pipe, nil, Posts.Prefix, Posts.DefaultTTL.Milliseconds(), blobStr)
			st.usedPostsLua = true
		} else {
			ids := req.UpdatedPostIDs
			if len(ids) != len(req.UpdatedPosts) {
				ids = make([]int64, len(req.UpdatedPosts))
				for i, it := range req.UpdatedPosts {
					ids[i] = it.ID
				}
			}
			keys := buildInt64KeysSlab(Posts.Prefix, ids)
			st.postCmds = make([]*goredis.StatusCmd, len(req.UpdatedPosts))
			for i, it := range req.UpdatedPosts {
				st.postCmds[i] = pipe.Set(ctx, keys[i], it.Data, Posts.DefaultTTL)
			}
		}
	}
	if req.SaveUserSettings && UserSettings.IsReady() {
		st.settingsCmd = pipe.Set(ctx, UserSettings.KeyInt64(req.UserSettingsID), req.UserSettingsBytes, UserSettings.DefaultTTL)
	}
	return st
}

func extractPhase2ObjectResult(ctx context.Context, res *TelemetryPhase2Result, st phase2ObjectPipeState, req *TelemetryPhase2Request) {
	if st.postsLuaBuf != nil {
		defer releaseMGetPackedBuf(st.postsLuaBuf)
	}
	if st.usedPostsLua && st.postsLuaCmd != nil {
		errLua := st.postsLuaCmd.Err()
		if errLua != nil {
			if isSyncNoScriptErr(errLua) {
				errLua = Posts.SetManyRawWithTTLPacked(ctx, req.UpdatedPosts, Posts.DefaultTTL)
			} else if numan_error.Is(errLua, goredis.Nil) {
				errLua = Posts.setManyRawWithTTLDirect(ctx, req.UpdatedPosts, Posts.DefaultTTL)
			}
			if errLua != nil {
				res.PostsWriteErr = errLua
			}
		}
	} else {
		for _, cmd := range st.postCmds {
			if err := cmd.Err(); err != nil {
				res.PostsWriteErr = err
				break
			}
		}
	}
	if st.settingsCmd != nil {
		if err := st.settingsCmd.Err(); err != nil {
			res.SettingsWriteErr = err
		}
	}
}

type tagLookupPipeState struct {
	canonLangCmds  []*goredis.SliceCmd
	canonLangIdxs  [][]int // indices dans req.TagLookups pour chaque lang HMGET
	canonGlobalCmd *goredis.SliceCmd
	globalTagToIdx []int // map reqIdx -> position dans canonGlobalCmd
	activeCmds     []*goredis.BoolCmd
}

type phase2CorePipeState struct {
	invalidateCmd *goredis.IntCmd
	authorsMGet   *goredis.SliceCmd
	authorsGets   []*goredis.StringCmd
	winCardCmds   []*goredis.IntCmd
	winLuaCmd     *goredis.Cmd
	winLuaBuf     *bytes.Buffer
	usedWinLua    bool
	tagState      tagLookupPipeState
}

func enqueuePhase2CoreOps(ctx context.Context, pipe goredis.Pipeliner, client goredis.UniversalClient, req *TelemetryPhase2Request) phase2CorePipeState {
	var st phase2CorePipeState

	if req.InvalidateFeed && FeedsPersonalized.IsReady() {
		st.invalidateCmd = pipe.Del(ctx, FeedsPersonalized.KeyInt64(req.CallerID))
	}

	if len(req.AuthorIDs) > 0 && UsersLite.IsReady() {
		authorKeys := buildInt64KeysSlab(UsersLite.Prefix, req.AuthorIDs)
		if !redisgo.IsClusterClient(client) && len(authorKeys) <= defaultBatchChunkSize {
			st.authorsMGet = pipe.MGet(ctx, authorKeys...)
		} else {
			st.authorsGets = make([]*goredis.StringCmd, len(authorKeys))
			for i, k := range authorKeys {
				st.authorsGets[i] = pipe.Get(ctx, k)
			}
		}
	}

	// Fenêtres glissantes auteurs : 1 seul EVALSHA sur Standalone/Sentinel (>1 item) ;
	// pipeline Cluster-safe sinon.
	if len(req.WindowItems) > 0 && AuthorPostWindows.IsReady() {
		if len(req.WindowItems) > 1 && !redisgo.IsClusterClient(client) {
			buf := mgetPackedBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			buf.Grow(len(req.WindowItems) * 64)
			b := buf.AvailableBuffer()
			for _, it := range req.WindowItems {
				ttl := it.TTL
				if ttl <= 0 {
					ttl = AuthorPostWindows.DefaultTTL
				}
				ttlSec := int64(ttl / time.Second)
				b = strconv.AppendInt(b, it.ID, 10)
				b = append(b, '\t')
				b = strconv.AppendInt(b, it.CutoffMs, 10)
				b = append(b, '\t')
				b = strconv.AppendInt(b, it.CreatedMs, 10)
				b = append(b, '\t')
				b = append(b, it.Member...)
				b = append(b, '\t')
				b = strconv.AppendInt(b, ttlSec, 10)
				b = append(b, '\n')
			}
			blobStr := unsafe.String(unsafe.SliceData(b), len(b))
			st.winLuaBuf = buf
			st.winLuaCmd = telemetryAuthorWindowsBatchScript.Run(ctx, pipe, nil, AuthorPostWindows.Prefix, blobStr)
			st.usedWinLua = true
		} else {
			st.winCardCmds = enqueueAuthorWindowsDirectToPipe(ctx, pipe, req)
		}
	}

	if len(req.TagLookups) > 0 {
		st.tagState = enqueueTagLookupsToPipe(ctx, pipe, req.TagLookups)
	}

	return st
}

func enqueueTagLookupsToPipe(ctx context.Context, pipe goredis.Pipeliner, lookups []TagLookupRequest) tagLookupPipeState {
	var ts tagLookupPipeState
	if len(lookups) == 0 {
		return ts
	}

	if HashtagCanon.IsReady() {
		// Groupement par langue pour 1 seul HMGET par langue + 1 seul HMGET global ("map").
		langOrder := make([]int, 0, 4)
		langToPos := make(map[int]int, 4)
		langFields := make([][]string, 0, 4)
		langIdxs := make([][]int, 0, 4)

		globalSeen := make(map[string]int, len(lookups))
		globalFields := make([]string, 0, len(lookups))
		ts.globalTagToIdx = make([]int, len(lookups))

		for i, lk := range lookups {
			pos, ok := langToPos[lk.Lang]
			if !ok {
				pos = len(langOrder)
				langToPos[lk.Lang] = pos
				langOrder = append(langOrder, lk.Lang)
				langFields = append(langFields, make([]string, 0, 8))
				langIdxs = append(langIdxs, make([]int, 0, 8))
			}
			langFields[pos] = append(langFields[pos], lk.CleanTag)
			langIdxs[pos] = append(langIdxs[pos], i)

			gIdx, gOk := globalSeen[lk.CleanTag]
			if !gOk {
				gIdx = len(globalFields)
				globalSeen[lk.CleanTag] = gIdx
				globalFields = append(globalFields, lk.CleanTag)
			}
			ts.globalTagToIdx[i] = gIdx
		}

		ts.canonLangCmds = make([]*goredis.SliceCmd, len(langOrder))
		ts.canonLangIdxs = langIdxs
		for p, lang := range langOrder {
			key := HashtagCanon.Prefix + ":" + variables.HashtagCanonSubKey(lang)
			ts.canonLangCmds[p] = pipe.HMGet(ctx, key, langFields[p]...)
		}
		if len(globalFields) > 0 {
			ts.canonGlobalCmd = pipe.HMGet(ctx, HashtagCanon.Prefix+":map", globalFields...)
		}
	}

	if Tags.IsReady() {
		activeKeys := make(map[int]string, 4)
		ts.activeCmds = make([]*goredis.BoolCmd, len(lookups))
		for i, lk := range lookups {
			ak, ok := activeKeys[lk.Lang]
			if !ok {
				ak = Tags.Prefix + ":" + variables.ActiveTagsSubKey(lk.Lang)
				activeKeys[lk.Lang] = ak
			}
			ts.activeCmds[i] = pipe.SIsMember(ctx, ak, lk.CleanTag)
		}
	}

	return ts
}

func extractTagLookupsResult(ts tagLookupPipeState, count int) []TagLookupResult {
	if count == 0 {
		return nil
	}
	results := make([]TagLookupResult, count)

	for p, cmd := range ts.canonLangCmds {
		vals, err := cmd.Result()
		if err != nil {
			continue
		}
		idxs := ts.canonLangIdxs[p]
		limit := len(vals)
		if limit > len(idxs) {
			limit = len(idxs)
		}
		for j := 0; j < limit; j++ {
			if s, ok := vals[j].(string); ok && s != "" {
				results[idxs[j]].CanonLang = s
			}
		}
	}

	if ts.canonGlobalCmd != nil {
		if vals, err := ts.canonGlobalCmd.Result(); err == nil {
			for i, gIdx := range ts.globalTagToIdx {
				if gIdx < len(vals) {
					if s, ok := vals[gIdx].(string); ok && s != "" {
						results[i].CanonGlobal = s
					}
				}
			}
		}
	}

	for i, cmd := range ts.activeCmds {
		if cmd == nil {
			continue
		}
		if ok, err := cmd.Result(); err == nil && ok {
			results[i].IsActive = true
		}
	}

	return results
}

func extractPhase2CoreResult(ctx context.Context, res *TelemetryPhase2Result, st phase2CorePipeState, req *TelemetryPhase2Request) {
	if st.winLuaBuf != nil {
		defer releaseMGetPackedBuf(st.winLuaBuf)
	}
	if st.invalidateCmd != nil {
		if err := st.invalidateCmd.Err(); err != nil {
			res.InvalidateFeedErr = err
		}
	}

	if len(req.AuthorIDs) > 0 {
		if st.authorsMGet != nil {
			if vals, err := st.authorsMGet.Result(); err == nil {
				authors := make(map[int64]lite_models.UserLiteRequest, len(req.AuthorIDs))
				limit := len(vals)
				if limit > len(req.AuthorIDs) {
					limit = len(req.AuthorIDs)
				}
				for i := 0; i < limit; i++ {
					var raw []byte
					switch v := vals[i].(type) {
					case string:
						raw = unsafe.Slice(unsafe.StringData(v), len(v))
					case []byte:
						raw = v
					default:
						continue
					}
					var u lite_models.UserLiteRequest
					if UnmarshalMsgPackBytes(raw, &u) == nil {
						authors[req.AuthorIDs[i]] = u
					}
				}
				res.AuthorsByID = authors
				res.AuthorsLoaded = true
			}
		} else if len(st.authorsGets) > 0 {
			authors := make(map[int64]lite_models.UserLiteRequest, len(req.AuthorIDs))
			allOK := true
			for i, cmd := range st.authorsGets {
				raw, err := cmd.Result()
				if err == nil {
					var u lite_models.UserLiteRequest
					if UnmarshalMsgPackString(raw, &u) == nil {
						authors[req.AuthorIDs[i]] = u
					}
				} else if !numan_error.Is(err, goredis.Nil) {
					allOK = false
				}
			}
			if allOK {
				res.AuthorsByID = authors
				res.AuthorsLoaded = true
			}
		}
	}

	if st.usedWinLua && st.winLuaCmd != nil {
		rawCSV, errLua := st.winLuaCmd.Text()
		if errLua != nil && isSyncNoScriptErr(errLua) {
			// Recharge via EVAL une seule fois sur Redis froid.
			rawCSV, errLua = runAuthorWindowsLuaDirect(ctx, req)
		}
		if errLua == nil {
			counts := parseSyncCSVInt64(rawCSV)
			if len(counts) == len(req.WindowItems) {
				for i := range counts {
					if counts[i] < 1 {
						counts[i] = 1
					}
				}
				res.WindowCounts = counts
			} else {
				res.WindowCounts = runAuthorWindowsDirectFallback(ctx, req)
			}
		} else {
			res.WindowCounts = runAuthorWindowsDirectFallback(ctx, req)
		}
	} else if len(st.winCardCmds) > 0 {
		counts := make([]int64, len(st.winCardCmds))
		for i, cmd := range st.winCardCmds {
			v, err := cmd.Result()
			if err != nil || v < 1 {
				v = 1
			}
			counts[i] = v
		}
		res.WindowCounts = counts
	}

	if len(req.TagLookups) > 0 {
		res.TagResults = extractTagLookupsResult(st.tagState, len(req.TagLookups))
	}
}

func enqueueAuthorWindowsDirectToPipe(ctx context.Context, pipe goredis.Pipeliner, req *TelemetryPhase2Request) []*goredis.IntCmd {
	type authorWinMeta struct {
		key        string
		needExpire bool
		ttl        time.Duration
	}
	authorOrder := make([]int64, 0, min(len(req.WindowItems), 16))
	authors := make(map[int64]*authorWinMeta, min(len(req.WindowItems), 16))
	cutoffStr := strconv.FormatInt(req.WindowCutoffMs, 10)
	winCardCmds := make([]*goredis.IntCmd, len(req.WindowItems))

	for i, it := range req.WindowItems {
		am, exists := authors[it.ID]
		if !exists {
			am = &authorWinMeta{
				key: AuthorPostWindows.KeyInt64(it.ID),
				ttl: it.TTL,
			}
			if am.ttl <= 0 {
				am.ttl = AuthorPostWindows.DefaultTTL
			}
			authors[it.ID] = am
			authorOrder = append(authorOrder, it.ID)
			itemCutoff := cutoffStr
			if it.CutoffMs != req.WindowCutoffMs {
				itemCutoff = strconv.FormatInt(it.CutoffMs, 10)
			}
			pipe.ZRemRangeByScore(ctx, am.key, "-inf", itemCutoff)
		} else if it.CutoffMs != req.WindowCutoffMs {
			pipe.ZRemRangeByScore(ctx, am.key, "-inf", strconv.FormatInt(it.CutoffMs, 10))
		}

		if it.CreatedMs >= it.CutoffMs {
			pipe.ZAdd(ctx, am.key, goredis.Z{
				Score:  float64(it.CreatedMs),
				Member: it.Member,
			})
			am.needExpire = true
			if it.TTL > am.ttl {
				am.ttl = it.TTL
			}
		}
		winCardCmds[i] = pipe.ZCard(ctx, am.key)
	}

	for _, uid := range authorOrder {
		am := authors[uid]
		if am.needExpire && am.ttl >= time.Second {
			pipe.Expire(ctx, am.key, am.ttl)
		}
	}
	return winCardCmds
}

func runAuthorWindowsLuaDirect(ctx context.Context, req *TelemetryPhase2Request) (string, error) {
	buf := mgetPackedBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer releaseMGetPackedBuf(buf)
	buf.Grow(len(req.WindowItems) * 64)
	b := buf.AvailableBuffer()
	for _, it := range req.WindowItems {
		ttl := it.TTL
		if ttl <= 0 {
			ttl = AuthorPostWindows.DefaultTTL
		}
		ttlSec := int64(ttl / time.Second)
		b = strconv.AppendInt(b, it.ID, 10)
		b = append(b, '\t')
		b = strconv.AppendInt(b, it.CutoffMs, 10)
		b = append(b, '\t')
		b = strconv.AppendInt(b, it.CreatedMs, 10)
		b = append(b, '\t')
		b = append(b, it.Member...)
		b = append(b, '\t')
		b = strconv.AppendInt(b, ttlSec, 10)
		b = append(b, '\n')
	}
	blobStr := unsafe.String(unsafe.SliceData(b), len(b))
	return telemetryAuthorWindowsBatchScript.Run(ctx, AuthorPostWindows.client, nil, AuthorPostWindows.Prefix, blobStr).Text()
}

func runAuthorWindowsDirectFallback(ctx context.Context, req *TelemetryPhase2Request) []int64 {
	if !AuthorPostWindows.IsReady() || len(req.WindowItems) == 0 {
		return nil
	}
	pipe := AuthorPostWindows.client.Pipeline()
	cmds := enqueueAuthorWindowsDirectToPipe(ctx, pipe, req)
	_, _ = pipe.Exec(ctx)
	counts := make([]int64, len(cmds))
	for i, cmd := range cmds {
		v, err := cmd.Result()
		if err != nil || v < 1 {
			v = 1
		}
		counts[i] = v
	}
	return counts
}

// BatchLookupTags exécute un lot de vérifications HashtagCanon + Tags.SIsMember en 1 seul pipeline Redis.
// Utilisé par EvaluatePostsAfterViewBatch lorsque appelé directement hors ProcessSyncTelemetry.
func BatchLookupTags(ctx context.Context, lookups []TagLookupRequest) []TagLookupResult {
	if len(lookups) == 0 {
		return nil
	}
	var client goredis.UniversalClient
	if HashtagCanon.IsReady() {
		client = HashtagCanon.client
	} else if Tags.IsReady() {
		client = Tags.client
	}
	if client == nil {
		return make([]TagLookupResult, len(lookups))
	}
	pipe := client.Pipeline()
	ts := enqueueTagLookupsToPipe(ctx, pipe, lookups)
	_, _ = pipe.Exec(ctx)
	return extractTagLookupsResult(ts, len(lookups))
}

// BatchPromoteActiveTags promeut un lot de tags dans Tags (active:{lang}, active)
// et TagsLex (active:{lang}, active) en 1 seul pipeline Redis.
func BatchPromoteActiveTags(ctx context.Context, promotions []TagLookupRequest) {
	if len(promotions) == 0 {
		return
	}
	var client goredis.UniversalClient
	if Tags.IsReady() {
		client = Tags.client
	} else if TagsLex.IsReady() {
		client = TagsLex.client
	}
	if client == nil {
		return
	}
	pipe := client.Pipeline()
	enqueueTagPromotionsToPipe(ctx, pipe, promotions)
	_, _ = pipe.Exec(ctx)
}

func enqueueTagPromotionsToPipe(ctx context.Context, pipe goredis.Pipeliner, promotions []TagLookupRequest) {
	if len(promotions) == 0 {
		return
	}
	// Regroupement par langue pour émettre 1 SADD / ZADD multi-membres par langue + 1 legacy.
	langOrder := make([]int, 0, 4)
	langPos := make(map[int]int, 4)
	langTags := make([][]string, 0, 4)
	legacySeen := make(map[string]struct{}, len(promotions))
	legacyTags := make([]string, 0, len(promotions))

	for _, p := range promotions {
		pos, ok := langPos[p.Lang]
		if !ok {
			pos = len(langOrder)
			langPos[p.Lang] = pos
			langOrder = append(langOrder, p.Lang)
			langTags = append(langTags, make([]string, 0, 8))
		}
		langTags[pos] = append(langTags[pos], p.CleanTag)
		if _, seen := legacySeen[p.CleanTag]; !seen {
			legacySeen[p.CleanTag] = struct{}{}
			legacyTags = append(legacyTags, p.CleanTag)
		}
	}

	if Tags.IsReady() {
		for idx, lang := range langOrder {
			tags := langTags[idx]
			args := make([]any, len(tags))
			for i, t := range tags {
				args[i] = t
			}
			pipe.SAdd(ctx, Tags.Prefix+":"+variables.ActiveTagsSubKey(lang), args...)
		}
		if len(legacyTags) > 0 {
			args := make([]any, len(legacyTags))
			for i, t := range legacyTags {
				args[i] = t
			}
			pipe.SAdd(ctx, Tags.Prefix+":active", args...)
		}
	}

	if TagsLex.IsReady() {
		for idx, lang := range langOrder {
			tags := langTags[idx]
			zs := make([]goredis.Z, len(tags))
			for i, t := range tags {
				zs[i] = goredis.Z{Score: 0, Member: t}
			}
			pipe.ZAdd(ctx, TagsLex.Prefix+":"+variables.ActiveTagsLexSubKey(lang), zs...)
		}
		if len(legacyTags) > 0 {
			zs := make([]goredis.Z, len(legacyTags))
			for i, t := range legacyTags {
				zs[i] = goredis.Z{Score: 0, Member: t}
			}
			pipe.ZAdd(ctx, TagsLex.Prefix+":active", zs...)
		}
	}
}

// ============================================================================
// 4. RTT #3 : FINAL COMMIT PIPELINE (Profile + Rankings + Tag Promotions + EnqueueDB)
// ============================================================================

// TelemetryZAddItem évite le boxing string -> any sur ID et Member pour le batch MOST Cache.
type TelemetryZAddItem struct {
	Collection *Collection
	SubKey     string
	Score      float64
	Member     string
	MaxSize    int
}

// TelemetryCommitRequest regroupe toutes les écritures finales de ProcessSyncTelemetry
// en un seul pipeline CoreClient (+ ObjectClient si UserSettings n'a pas été écrit en Phase 2).
type TelemetryCommitRequest struct {
	CallerID int64

	SaveProfile bool
	Profile     lite_models.TelemetryProfileLite

	SaveUserSettings  bool // true uniquement si Phase 2 a été sautée
	UserSettingsBytes []byte

	InvalidateFeed bool // true uniquement si Phase 2 a été sautée

	PromoteTags []TagLookupRequest
	RankingOps  []TelemetryZAddItem

	EnqueueUserSettings   bool
	UserSettingsEnqueueID int64
	UserSettingsPayload   any

	TelemetryEvents []telemetry_models.TelemetryEvent

	// File persistante asynchrone WorkerQueue pour le traitement des vues/MOST Cache (NL-5).
	ViewJobQueueKey string
	ViewJobPayload  []byte
}

// TelemetryCommitResult expose les erreurs par opération afin de préserver exactement
// la granularité de logs et la sémantique HTTP 200/202/500 de ProcessSyncTelemetry.
type TelemetryCommitResult struct {
	ProfileErr             error
	SettingsCacheErr       error
	InvalidateFeedErr      error
	RankingErr             error
	UserSettingsEnqueueErr error
	TelemetryEnqueueErr    error
	ViewJobQueueErr        error
}

// ExecuteTelemetryCommit fusionne toutes les mutations finales (TelemetryProfile, Promotions tags,
// ZAddWithCap groupés par clé unique sans chunking préalable, Write-Behind UserSettings + Telemetry)
// en 1 seul pipeline Redis.
func ExecuteTelemetryCommit(ctx context.Context, req TelemetryCommitRequest) TelemetryCommitResult {
	var res TelemetryCommitResult

	coreClient := redisgo.CoreClient()
	var objClient goredis.UniversalClient
	if UserSettings.IsReady() {
		objClient = UserSettings.client
	}

	// Encodage MsgPack du profil (buffer poolé)
	var profileBuf *bytes.Buffer
	if req.SaveProfile {
		if !TelemetryProfiles.IsReady() {
			res.ProfileErr = ErrNotInitialized
		} else {
			var err error
			profileBuf, err = marshalMsgPackToBuf(req.Profile)
			if err != nil {
				res.ProfileErr = err
			} else {
				defer releaseMsgPackBuf(profileBuf)
			}
		}
	}

	// Encodage Write-Behind dans 1 seul buffer poolé (UserSettings + tous les TelemetryEvents)
	needEnqueue := req.EnqueueUserSettings || len(req.TelemetryEvents) > 0
	var queueBuf *bytes.Buffer
	var queuePayloads []any
	var queueShardKey, statsShardKey string
	var nowMs int64

	if needEnqueue {
		if coreClient == nil {
			notInit := numan_error.NewInternal(numan_error.New("redis core client not initialized"))
			if req.EnqueueUserSettings {
				res.UserSettingsEnqueueErr = notInit
			}
			if len(req.TelemetryEvents) > 0 {
				res.TelemetryEnqueueErr = notInit
			}
			needEnqueue = false
		} else {
			nowMs = domain.NowMillis()
			queueBuf = asyncBatchBufPool.Get().(*bytes.Buffer)
			queueBuf.Reset()
			defer func() {
				if queueBuf.Cap() <= 1<<20 {
					asyncBatchBufPool.Put(queueBuf)
				}
			}()

			totalEvents := len(req.TelemetryEvents)
			if req.EnqueueUserSettings {
				totalEvents++
			}
			type span struct{ start, end int }
			var stackSpans [64]span
			var spans []span
			if totalEvents <= len(stackSpans) {
				spans = stackSpans[:0]
			} else {
				spans = make([]span, 0, totalEvents)
			}

			if req.EnqueueUserSettings {
				ev := AsyncEvent{
					ID:        req.UserSettingsEnqueueID,
					Type:      EntityUserSettings,
					Action:    ActionUpdate,
					Payload:   req.UserSettingsPayload,
					Targets:   TargetAll,
					Timestamp: nowMs,
				}
				start := queueBuf.Len()
				enc := json.NewEncoder(queueBuf)
				if err := enc.Encode(&ev); err != nil {
					res.UserSettingsEnqueueErr = numan_error.NewInternal(err)
				} else {
					end := queueBuf.Len()
					if end > start && queueBuf.Bytes()[end-1] == '\n' {
						end--
					}
					spans = append(spans, span{start: start, end: end})
				}
			}

			// Encodage JSON direct sans réflexion ni boxing pour chaque TelemetryEvent
			if len(req.TelemetryEvents) > 0 {
				queueBuf.Grow(len(req.TelemetryEvents) * 180)
				for i := range req.TelemetryEvents {
					start := queueBuf.Len()
					evBuf := appendTelemetryAsyncEventJSON(queueBuf.AvailableBuffer(), &req.TelemetryEvents[i], nowMs)
					_, _ = queueBuf.Write(evBuf)
					spans = append(spans, span{start: start, end: queueBuf.Len()})
				}
			}

			if len(spans) > 0 {
				rawSlab := queueBuf.Bytes()
				slabStr := unsafe.String(unsafe.SliceData(rawSlab), len(rawSlab))
				queuePayloads = make([]any, len(spans))
				for i, sp := range spans {
					queuePayloads[i] = slabStr[sp.start:sp.end]
				}
				shardID := int(getShardID(req.CallerID))
				queueShardKey = QueueShardKey(shardID)
				statsShardKey = StatsShardKey(shardID)
			} else {
				needEnqueue = false
			}
		}
	}

	hasObjSettings := req.SaveUserSettings && UserSettings.IsReady()
	if req.SaveUserSettings && !UserSettings.IsReady() {
		res.SettingsCacheErr = ErrNotInitialized
	}

	hasViewJob := req.ViewJobQueueKey != "" && len(req.ViewJobPayload) > 0
	if hasViewJob && (WorkerQueue == nil || !WorkerQueue.IsReady()) {
		res.ViewJobQueueErr = numan_error.NewInternal(ErrNotInitialized)
		hasViewJob = false
	}

	hasCoreWork := profileBuf != nil ||
		(req.InvalidateFeed && FeedsPersonalized.IsReady()) ||
		len(req.PromoteTags) > 0 ||
		len(req.RankingOps) > 0 ||
		needEnqueue ||
		hasViewJob

	sameClient := hasObjSettings && coreClient != nil && objClient == coreClient

	// Si UserSettings est sur un client Object séparé, on l'exécute en parallèle du pipeline Core.
	var wg sync.WaitGroup
	if hasObjSettings && !sameClient && objClient != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := objClient.Set(ctx, UserSettings.KeyInt64(req.CallerID), req.UserSettingsBytes, UserSettings.DefaultTTL).Err(); err != nil {
				res.SettingsCacheErr = err
			}
		}()
	}

	if coreClient != nil && (hasCoreWork || sameClient) {
		pipe := coreClient.Pipeline()

		var profileCmd, settingsCmd *goredis.StatusCmd
		var invalidateCmd *goredis.IntCmd
		var rankingCmds []goredis.Cmder
		var rankingLuaCmd *goredis.Cmd
		var rankingLuaBuf *bytes.Buffer
		var usedRankingLua bool
		var rpushCmd *goredis.IntCmd
		var hincrCmd *goredis.IntCmd
		var hsetnxCmd *goredis.BoolCmd
		var viewJobCmd *goredis.IntCmd

		if profileBuf != nil {
			profileCmd = pipe.Set(ctx, TelemetryProfiles.KeyInt64(req.CallerID), profileBuf.Bytes(), TelemetryProfiles.DefaultTTL)
		}
		if sameClient {
			settingsCmd = pipe.Set(ctx, UserSettings.KeyInt64(req.CallerID), req.UserSettingsBytes, UserSettings.DefaultTTL)
		}
		if req.InvalidateFeed && FeedsPersonalized.IsReady() {
			invalidateCmd = pipe.Del(ctx, FeedsPersonalized.KeyInt64(req.CallerID))
		}
		if len(req.PromoteTags) > 0 {
			enqueueTagPromotionsToPipe(ctx, pipe, req.PromoteTags)
		}
		if len(req.RankingOps) > 0 {
			if len(req.RankingOps) > 1 && !redisgo.IsClusterClient(coreClient) {
				rankingLuaCmd, rankingLuaBuf = enqueueTelemetryRankingOpsLuaToPipe(ctx, pipe, coreClient, req.RankingOps)
				if rankingLuaCmd != nil {
					usedRankingLua = true
				}
			} else {
				rankingCmds = enqueueTelemetryRankingOpsToPipe(ctx, pipe, coreClient, req.RankingOps)
			}
		}
		if needEnqueue && len(queuePayloads) > 0 {
			rpushCmd = pipe.RPush(ctx, queueShardKey, queuePayloads...)
			hincrCmd = pipe.HIncrBy(ctx, statsShardKey, "count", int64(len(queuePayloads)))
			hsetnxCmd = pipe.HSetNX(ctx, statsShardKey, "ts", nowMs)
		}
		if hasViewJob {
			viewJobCmd = pipe.RPush(ctx, WorkerQueue.Key(req.ViewJobQueueKey), req.ViewJobPayload)
		}

		_, _ = pipe.Exec(ctx)

		if profileCmd != nil && profileCmd.Err() != nil {
			res.ProfileErr = profileCmd.Err()
		}
		if settingsCmd != nil && settingsCmd.Err() != nil {
			res.SettingsCacheErr = settingsCmd.Err()
		}
		if invalidateCmd != nil && invalidateCmd.Err() != nil {
			res.InvalidateFeedErr = invalidateCmd.Err()
		}
		if usedRankingLua {
			errLua := rankingLuaCmd.Err()
			if errLua != nil && isSyncNoScriptErr(errLua) && rankingLuaBuf != nil {
				blob := rankingLuaBuf.Bytes()
				blobStr := unsafe.String(unsafe.SliceData(blob), len(blob))
				errLua = telemetryRankingBatchScript.Run(ctx, coreClient, nil, blobStr).Err()
			}
			if rankingLuaBuf != nil {
				releaseMGetPackedBuf(rankingLuaBuf)
			}
			if errLua != nil {
				if numan_error.Is(errLua, goredis.Nil) {
					fbPipe := coreClient.Pipeline()
					fbCmds := enqueueTelemetryRankingOpsToPipe(ctx, fbPipe, coreClient, req.RankingOps)
					_, _ = fbPipe.Exec(ctx)
					for _, cmd := range fbCmds {
						if err := cmd.Err(); err != nil {
							res.RankingErr = err
							break
						}
					}
				} else {
					res.RankingErr = errLua
				}
			}
		} else {
			for _, cmd := range rankingCmds {
				if err := cmd.Err(); err != nil {
					res.RankingErr = err
					break
				}
			}
		}
		if rpushCmd != nil {
			var qErr error
			if err := rpushCmd.Err(); err != nil {
				qErr = err
			} else if hincrCmd != nil && hincrCmd.Err() != nil {
				qErr = hincrCmd.Err()
			} else if hsetnxCmd != nil && hsetnxCmd.Err() != nil {
				qErr = hsetnxCmd.Err()
			}
			if qErr != nil {
				wrapped := numan_error.NewInternal(qErr)
				if req.EnqueueUserSettings && res.UserSettingsEnqueueErr == nil {
					res.UserSettingsEnqueueErr = wrapped
				}
				if len(req.TelemetryEvents) > 0 {
					res.TelemetryEnqueueErr = wrapped
				}
			}
		}
		if viewJobCmd != nil && viewJobCmd.Err() != nil {
			res.ViewJobQueueErr = numan_error.NewInternal(viewJobCmd.Err())
		}
	} else if coreClient == nil {
		if req.InvalidateFeed {
			res.InvalidateFeedErr = ErrNotInitialized
		}
		if len(req.RankingOps) > 0 {
			res.RankingErr = ErrNotInitialized
		}
		if hasViewJob {
			res.ViewJobQueueErr = numan_error.NewInternal(ErrNotInitialized)
		}
	}

	wg.Wait()
	return res
}

// enqueueTelemetryRankingOpsLuaToPipe regroupe les opérations ZSET par clé unique et les sérialise
// dans 1 seul buffer poolé pour telemetryRankingBatchScript (1 commande EVALSHA au lieu de 3*K commandes).
func enqueueTelemetryRankingOpsLuaToPipe(
	ctx context.Context,
	pipe goredis.Pipeliner,
	coreClient goredis.UniversalClient,
	ops []TelemetryZAddItem,
) (*goredis.Cmd, *bytes.Buffer) {
	type groupKey struct {
		col    *Collection
		subKey string
	}
	type groupMeta struct {
		col     *Collection
		subKey  string
		count   int
		offset  int
		maxSize int
		ttl     time.Duration
	}

	groupIdx := make(map[groupKey]int, min(len(ops), 64))
	groups := make([]groupMeta, 0, min(len(ops), 64))

	validCount := 0
	for i := range ops {
		it := &ops[i]
		if it.Collection == nil || !it.Collection.IsReady() || it.Collection.client != coreClient {
			continue
		}
		validCount++
		gk := groupKey{col: it.Collection, subKey: it.SubKey}
		if idx, ok := groupIdx[gk]; ok {
			g := &groups[idx]
			g.count++
			if it.MaxSize > 0 && (g.maxSize == 0 || it.MaxSize < g.maxSize) {
				g.maxSize = it.MaxSize
			}
		} else {
			groupIdx[gk] = len(groups)
			groups = append(groups, groupMeta{
				col:     it.Collection,
				subKey:  it.SubKey,
				count:   1,
				maxSize: it.MaxSize,
				ttl:     it.Collection.DefaultTTL,
			})
		}
	}
	if validCount == 0 {
		return nil, nil
	}

	slab := make([]goredis.Z, validCount)
	cursor := 0
	for i := range groups {
		groups[i].offset = cursor
		cursor += groups[i].count
		groups[i].count = 0
	}
	for i := range ops {
		it := &ops[i]
		if it.Collection == nil || !it.Collection.IsReady() || it.Collection.client != coreClient {
			continue
		}
		idx := groupIdx[groupKey{col: it.Collection, subKey: it.SubKey}]
		g := &groups[idx]
		slab[g.offset+g.count] = goredis.Z{Score: it.Score, Member: it.Member}
		g.count++
	}

	buf := mgetPackedBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	buf.Grow(len(groups)*64 + validCount*32)
	b := buf.AvailableBuffer()
	for i := range groups {
		g := &groups[i]
		b = append(b, g.col.Prefix...)
		b = append(b, ':')
		b = append(b, g.subKey...)
		b = append(b, '\t')
		b = strconv.AppendInt(b, int64(g.maxSize), 10)
		b = append(b, '\t')
		ttlSec := int64(0)
		if g.ttl >= time.Second {
			ttlSec = int64(g.ttl / time.Second)
		}
		b = strconv.AppendInt(b, ttlSec, 10)
		members := slab[g.offset : g.offset+g.count]
		for j := range members {
			b = append(b, '\t')
			b = strconv.AppendFloat(b, members[j].Score, 'g', 17, 64)
			b = append(b, '\t')
			if s, ok := members[j].Member.(string); ok {
				b = append(b, s...)
			}
		}
		b = append(b, '\n')
	}
	_, _ = buf.Write(b)
	blob := buf.Bytes()
	blobStr := unsafe.String(unsafe.SliceData(blob), len(blob))
	return telemetryRankingBatchScript.Run(ctx, pipe, nil, blobStr), buf
}

// enqueueTelemetryRankingOpsToPipe regroupe TOUTES les opérations ZSET par couple unique
// (Collection, SubKey) avant d'émettre un seul ZADD multi-membres + ZREMRANGEBYRANK + EXPIRE
// par clé unique, avec une seule allocation []goredis.Z contiguë pour l'ensemble du lot.
func enqueueTelemetryRankingOpsToPipe(
	ctx context.Context,
	pipe goredis.Pipeliner,
	coreClient goredis.UniversalClient,
	ops []TelemetryZAddItem,
) []goredis.Cmder {
	type groupKey struct {
		col    *Collection
		subKey string
	}
	type groupMeta struct {
		col     *Collection
		subKey  string
		count   int
		offset  int
		maxSize int
		ttl     time.Duration
	}

	groupIdx := make(map[groupKey]int, min(len(ops), 64))
	groups := make([]groupMeta, 0, min(len(ops), 64))

	// Passe 1 : comptage par groupe unique (0 allocation de clé complète Redis)
	validCount := 0
	for i := range ops {
		it := &ops[i]
		if it.Collection == nil || !it.Collection.IsReady() || it.Collection.client != coreClient {
			continue
		}
		validCount++
		gk := groupKey{col: it.Collection, subKey: it.SubKey}
		if idx, ok := groupIdx[gk]; ok {
			g := &groups[idx]
			g.count++
			if it.MaxSize > 0 && (g.maxSize == 0 || it.MaxSize < g.maxSize) {
				g.maxSize = it.MaxSize
			}
		} else {
			groupIdx[gk] = len(groups)
			groups = append(groups, groupMeta{
				col:     it.Collection,
				subKey:  it.SubKey,
				count:   1,
				maxSize: it.MaxSize,
				ttl:     it.Collection.DefaultTTL,
			})
		}
	}
	if validCount == 0 {
		return nil
	}

	// Passe 2 : 1 seul slab []goredis.Z contigu pour tous les groupes
	slab := make([]goredis.Z, validCount)
	cursor := 0
	for i := range groups {
		groups[i].offset = cursor
		cursor += groups[i].count
		groups[i].count = 0 // réutilisé comme index d'écriture courant
	}
	for i := range ops {
		it := &ops[i]
		if it.Collection == nil || !it.Collection.IsReady() || it.Collection.client != coreClient {
			continue
		}
		idx := groupIdx[groupKey{col: it.Collection, subKey: it.SubKey}]
		g := &groups[idx]
		slab[g.offset+g.count] = goredis.Z{Score: it.Score, Member: it.Member}
		g.count++
	}

	// Passe 3 : émission dans le pipeline (1 ZADD + 1 ZREMRANGEBYRANK + 1 EXPIRE par clé unique)
	cmds := make([]goredis.Cmder, 0, len(groups)*3)
	for i := range groups {
		g := &groups[i]
		fullKey := g.col.Prefix + ":" + g.subKey
		members := slab[g.offset : g.offset+g.count]
		cmds = append(cmds, pipe.ZAdd(ctx, fullKey, members...))
		if g.maxSize > 0 {
			cmds = append(cmds, pipe.ZRemRangeByRank(ctx, fullKey, 0, -int64(g.maxSize)-1))
		}
		if g.ttl >= time.Second {
			cmds = append(cmds, pipe.Expire(ctx, fullKey, g.ttl))
		}
	}
	return cmds
}

// appendTelemetryAsyncEventJSON sérialise un AsyncEvent{EntityTelemetry, ActionCreate, ev, TargetAll}
// sans réflexion ni allocation, octet pour octet identique à json.Marshal.
func appendTelemetryAsyncEventJSON(dst []byte, ev *telemetry_models.TelemetryEvent, nowMs int64) []byte {
	dst = append(dst, `{"id":`...)
	dst = strconv.AppendInt(dst, ev.PostID, 10)
	dst = append(dst, `,"t":"Telemetry","a":"ADD","p":{"post_id":`...)
	dst = strconv.AppendInt(dst, ev.PostID, 10)
	dst = append(dst, `,"dwell_time_ms":`...)
	dst = strconv.AppendInt(dst, int64(ev.DwellTimeMs), 10)
	dst = append(dst, `,"is_clicked":`...)
	dst = strconv.AppendBool(dst, ev.IsClicked)
	dst = append(dst, `,"deep_scroll":`...)
	dst = strconv.AppendBool(dst, ev.DeepScroll)
	dst = append(dst, `,"profile_visit":`...)
	dst = strconv.AppendBool(dst, ev.ProfileVisit)
	if ev.ViaRepostID != nil {
		dst = append(dst, `,"via_repost_id":`...)
		dst = strconv.AppendInt(dst, *ev.ViaRepostID, 10)
	}
	dst = append(dst, `},"tg":`...)
	dst = strconv.AppendInt(dst, int64(TargetAll), 10)
	dst = append(dst, `,"ts":`...)
	dst = strconv.AppendInt(dst, nowMs, 10)
	dst = append(dst, '}')
	return dst
}

// MarshalUserSettingsPooled encode un UserSettingsPayload (ou tout objet MsgPack) dans un buffer poolé
// et retourne les octets ainsi qu'une fonction release à différer.
func MarshalMsgPackPooledBytes(data any) ([]byte, func(), error) {
	return marshalMsgPackPooled(data)
}
