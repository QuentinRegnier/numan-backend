package schemas

import "reflect"

// RepostsSchema représente la structure de la collection Mongo "content.reposts".
var RepostsSchema = map[string]reflect.Kind{
	"id":               reflect.Int64,
	"user_id":          reflect.Int64,
	"original_post_id": reflect.Int64,
	"created_at":       reflect.Int64,
	"deleted_at":       reflect.Int64,
}
