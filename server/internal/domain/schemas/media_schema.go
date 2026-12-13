package schemas

import "reflect"

// MediaCache
var MediaSchema = map[string]reflect.Kind{
	"id":           reflect.Int64,
	"owner_id":     reflect.Int64,
	"blob_id":      reflect.Int64,
	"storage_path": reflect.String,
	"visibility":   reflect.Int,
	"ia_score":     reflect.Float64,
	"created_at":   reflect.Struct,
	"updated_at":   reflect.Struct,
}

// MediaBlobCache
var MediaBlobSchema = map[string]reflect.Kind{
	"id":               reflect.Int64,
	"sha256":           reflect.String,
	"storage_path":     reflect.String,
	"size_bytes":       reflect.Int64,
	"format":           reflect.String,
	"width":            reflect.Int,
	"height":           reflect.Int,
	"storage_status":   reflect.Int16,
	"ref_count":        reflect.Int64,
	"grace_until":      reflect.Int64,
	"purge_claimed_at": reflect.Int64,
	"created_at":       reflect.Int64,
	"updated_at":       reflect.Int64,
}
