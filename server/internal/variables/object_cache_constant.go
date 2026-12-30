package variables

// Limites OBJECT Cache (Modifiables à chaud via PATCH /admin/variables/update ;
// les TTL Redis sont centralisés dans redis_ttl_constants.go).
var (
	MaxZsetPostComment     = 100
	MaxPreviewPostComments = 2
)
