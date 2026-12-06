package numan_log

// Canonical structured log field keys (all snake_case, one key per concept).
const (
	// Service & Topology
	LogKeyService    = "service"
	LogKeyServerRole = "server_role"
	LogKeyDatacenter = "datacenter"

	// Observability & Security
	LogKeyTraceID   = "trace_id"
	LogKeyUserID    = "user_id"
	LogKeyIPAddress = "ip_address"
	LogKeySessionID = "session_id"

	// HTTP / Transport
	LogKeyMethod     = "method"
	LogKeyRoute      = "route"
	LogKeyHTTPStatus = "http_status"
	LogKeyLatency    = "latency_ms"

	// Errors
	LogKeyErrorCode = "error_code"

	// Business Entities & Actions
	LogKeyEntityType     = "entity_type"
	LogKeyEntityID       = "entity_id"
	LogKeyAction         = "action"
	LogKeyConversationID = "conversation_id"
	LogKeyPostID         = "post_id"
	LogKeyCommentID      = "comment_id"
	LogKeyMessageID      = "message_id"
	LogKeyMediaID        = "media_id"
	LogKeyReportID       = "report_id"
	LogKeyTargetUserID   = "target_user_id"

	// Infrastructure & Workers
	LogKeyDependency = "dependency"
	LogKeyWorkerName = "worker_name"
	LogKeyShardID    = "shard_id"
	LogKeyCollection = "collection"
	LogKeyBucket     = "bucket"
	LogKeyJob        = "job"
	LogKeyOperation  = "operation"
	LogKeyCount      = "count"
	LogKeyLang       = "lang"
)

// Canonical dependency identifiers for LogBuilder.Dep(...).
const (
	DepPostgres  = "postgres"
	DepMongo     = "mongo"
	DepRedis     = "redis"
	DepMinIO     = "minio"
	DepFCM       = "fcm"
	DepSMTP      = "smtp"
	DepWatermark = "watermark"
	DepCuckoo    = "cuckoo"
	DepWebSocket = "websocket"
)

// Canonical action identifiers for LogBuilder.Action(...).
const (
	ActionCreate     = "CREATE"
	ActionUpdate     = "UPDATE"
	ActionDelete     = "DELETE"
	ActionSoftDelete = "SOFT_DELETE"
	ActionHydrate    = "HYDRATE"
	ActionFanOut     = "FAN_OUT"
	ActionSync       = "SYNC"
	ActionEvict      = "EVICT"
)
