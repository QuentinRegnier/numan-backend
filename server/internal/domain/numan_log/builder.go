package numan_log

import (
	// Documented import-cycle exception: numan_error/response.go imports numan_log,
	// so numan_log cannot import numan_error without creating a Go import cycle.
	"errors"
	"strconv"
	"time"

	"github.com/rs/zerolog"
)

// LogBuilder wraps zerolog.Event to provide a strictly typed DDD fluent logging API.
type LogBuilder struct {
	event *zerolog.Event
}

type codedLogError interface {
	GetCode() string
	GetHTTPStatus() int
	Unwrap() error
}

// Err inspects err. When err implements the AppError contract, it records the underlying cause
// (or err itself when no cause is wrapped) along with canonical error_code and http_status fields.
func (b *LogBuilder) Err(err error) *LogBuilder {
	if b == nil || b.event == nil || err == nil {
		return b
	}
	codeErr, ok := err.(codedLogError)
	if !ok {
		ok = errors.As(err, &codeErr)
	}
	if ok {
		if cause := codeErr.Unwrap(); cause != nil {
			b.event.Err(cause)
		} else {
			b.event.Err(err)
		}
		b.event.
			Str(LogKeyErrorCode, codeErr.GetCode()).
			Int(LogKeyHTTPStatus, codeErr.GetHTTPStatus())
	} else {
		b.event.Err(err)
	}
	return b
}

// --- Typed Domain & Observability Helpers ---

// Entity records the target entity type (e.g., "post", "user") and its numeric ID.
func (b *LogBuilder) Entity(entityType string, id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyEntityType, entityType).Int64(LogKeyEntityID, id)
	return b
}

// Action records a standardized action name (e.g., ActionCreate, ActionUpdate, ActionDelete).
func (b *LogBuilder) Action(actionType string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyAction, actionType)
	return b
}

// Worker records the canonical worker_name field.
func (b *LogBuilder) Worker(name string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyWorkerName, name)
	return b
}

// Shard records the canonical shard_id field.
func (b *LogBuilder) Shard(id int) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int(LogKeyShardID, id)
	return b
}

// Dep records the canonical dependency identifier (e.g., DepPostgres, DepMongo, DepRedis).
func (b *LogBuilder) Dep(dep string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyDependency, dep)
	return b
}

// Latency records duration in milliseconds under the canonical latency_ms key.
func (b *LogBuilder) Latency(d time.Duration) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Float64(LogKeyLatency, float64(d.Microseconds())/1000.0)
	return b
}

// Session records the canonical session_id string field.
func (b *LogBuilder) Session(sessionID string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	if sessionID != "" {
		b.event.Str(LogKeySessionID, sessionID)
	}
	return b
}

// SessionID records a numeric Snowflake session ID as the canonical session_id string field.
func (b *LogBuilder) SessionID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	if id != 0 {
		b.event.Str(LogKeySessionID, strconv.FormatInt(id, 10))
	}
	return b
}

// IP records the canonical ip_address field.
func (b *LogBuilder) IP(ip string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	if ip != "" {
		b.event.Str(LogKeyIPAddress, ip)
	}
	return b
}

// HTTP records canonical HTTP method, route template, and status code fields.
func (b *LogBuilder) HTTP(method, route string, status int) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyMethod, method).Str(LogKeyRoute, route).Int(LogKeyHTTPStatus, status)
	return b
}

// Method records the canonical HTTP method field.
func (b *LogBuilder) Method(method string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyMethod, method)
	return b
}

// Route records the canonical HTTP route template field.
func (b *LogBuilder) Route(route string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyRoute, route)
	return b
}

// Datacenter records the canonical datacenter identifier.
func (b *LogBuilder) Datacenter(dc string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	if dc != "" {
		b.event.Str(LogKeyDatacenter, dc)
	}
	return b
}

// ConversationID records the canonical conversation_id field.
func (b *LogBuilder) ConversationID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyConversationID, id)
	return b
}

// PostID records the canonical post_id field.
func (b *LogBuilder) PostID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyPostID, id)
	return b
}

// MessageID records the canonical message_id field.
func (b *LogBuilder) MessageID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyMessageID, id)
	return b
}

// CommentID records the canonical comment_id field.
func (b *LogBuilder) CommentID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyCommentID, id)
	return b
}

// MediaID records the canonical media_id field.
func (b *LogBuilder) MediaID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyMediaID, id)
	return b
}

// ReportID records the canonical report_id field.
func (b *LogBuilder) ReportID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyReportID, id)
	return b
}

// TargetUserID records the canonical target_user_id field (for actions affecting another user).
func (b *LogBuilder) TargetUserID(id int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(LogKeyTargetUserID, id)
	return b
}

// Collection records the canonical collection field (Mongo/Redis collection name).
func (b *LogBuilder) Collection(name string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyCollection, name)
	return b
}

// Bucket records the canonical bucket field (MinIO/S3 bucket name).
func (b *LogBuilder) Bucket(name string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyBucket, name)
	return b
}

// Job records the canonical job field (scheduler/cron job name).
func (b *LogBuilder) Job(name string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyJob, name)
	return b
}

// Operation records the canonical operation field.
func (b *LogBuilder) Operation(op string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyOperation, op)
	return b
}

// Count records the canonical count field.
func (b *LogBuilder) Count(n int) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int(LogKeyCount, n)
	return b
}

// Lang records the canonical lang field.
func (b *LogBuilder) Lang(lang string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(LogKeyLang, lang)
	return b
}

// Duration records a custom duration field.
func (b *LogBuilder) Duration(key string, d time.Duration) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Dur(key, d)
	return b
}

// --- Primitive Field Wrappers ---

func (b *LogBuilder) Str(key, val string) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Str(key, val)
	return b
}

func (b *LogBuilder) Int(key string, val int) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int(key, val)
	return b
}

func (b *LogBuilder) Int64(key string, val int64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Int64(key, val)
	return b
}

func (b *LogBuilder) Float64(key string, val float64) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Float64(key, val)
	return b
}

func (b *LogBuilder) Bool(key string, val bool) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Bool(key, val)
	return b
}

func (b *LogBuilder) Uint32(key string, val uint32) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Uint32(key, val)
	return b
}

func (b *LogBuilder) Bytes(key string, val []byte) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Bytes(key, val)
	return b
}

func (b *LogBuilder) Interface(key string, val any) *LogBuilder {
	if b == nil || b.event == nil {
		return b
	}
	b.event.Interface(key, val)
	return b
}

// --- Terminal Emission ---

// Msg finalizes and emits the structured log entry using a snake_case English event key.
func (b *LogBuilder) Msg(msg string) {
	if b == nil || b.event == nil {
		return
	}
	b.event.Msg(msg)
}
