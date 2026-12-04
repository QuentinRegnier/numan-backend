package postgres

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaSQL_Phase0AndPhase2ComplianceContracts(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "schema.sql")
	raw, err := os.ReadFile(schemaPath)
	require.NoError(t, err)
	sqlText := string(raw)

	// Phase 0 contracts
	assert.Contains(t, sqlText, "CREATE TABLE moderation.legal_holds")
	assert.Contains(t, sqlText, "CREATE UNIQUE INDEX idx_legal_holds_active_target")
	assert.NotContains(t, sqlText, "fk_legal_holds_post")

	assert.NotContains(t, sqlText, "stegano_Basic")
	assert.Contains(t, sqlText, "stegano_id     text   NOT NULL")
	assert.Contains(t, sqlText, "email_hash     text")
	assert.Contains(t, sqlText, "expires_at     bigint")

	assert.NotContains(t, sqlText, "WHERE r.state < 2")
	assert.Contains(t, sqlText, "WHERE r.state IN (0, 1)")

	assert.Contains(t, sqlText, "UPDATE content.posts SET visibility = -1, updated_at = util.now_ms() WHERE id = ANY(p_ids);")
	assert.Contains(t, sqlText, "UPDATE content.comments SET visibility = -1, updated_at = now() WHERE id = ANY(p_ids);")
	assert.Contains(t, sqlText, "p_entity_cutoffs jsonb   DEFAULT NULL")
	assert.Contains(t, sqlText, "lh.released_at IS NULL")

	// Phase 2.1 atomic bulk hard-delete SQL functions
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_bulk_hard_delete_posts(p_ids bigint[])")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_bulk_hard_delete_comments(p_ids bigint[])")
	assert.Contains(t, sqlText, "CREATE FUNCTION messaging.func_bulk_hard_delete_messages(p_ids bigint[])")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_bulk_hard_delete_pois(p_ids bigint[])")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_bulk_hard_delete_poi_reviews(p_ids bigint[])")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_bulk_hard_delete_articles(p_ids bigint[])")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_mark_media_pending_hard_delete(p_ids bigint[])")

	// Phase 2.3 2-phase S3 media purge
	assert.Contains(t, sqlText, "purge_claimed_at bigint")
	assert.Contains(t, sqlText, "CREATE INDEX idx_media_gc         ON content.media (visibility, updated_at, purge_claimed_at) WHERE visibility IN (-3, -2, -1, 0);")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_claim_media_for_hard_delete(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_confirm_media_hard_delete(p_ids bigint[])")
	assert.NotContains(t, sqlText, "CREATE FUNCTION content.func_delete_orphan_media()")

	// Phase 2.4 aligned foreign keys for GDPR account erasure & orphan conversation purge
	assert.Contains(t, sqlText, "FOREIGN KEY (primary_id)   REFERENCES auth.users(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "FOREIGN KEY (secondary_id) REFERENCES auth.users(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "ADD CONSTRAINT media_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES auth.users(id) ON DELETE SET NULL")
	assert.Contains(t, sqlText, "ADD CONSTRAINT reports_reporter_id_fkey FOREIGN KEY (reporter_id) REFERENCES auth.users(id) ON DELETE SET NULL")
	assert.Contains(t, sqlText, "ADD CONSTRAINT messages_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES messaging.conversations(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "ADD CONSTRAINT members_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES messaging.conversations(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "CONSTRAINT poi_reviews_poi_id_fkey FOREIGN KEY (poi_id) REFERENCES content.pois(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "CONSTRAINT poi_reviews_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE")

	// Standalone Watermark 61-bit BCH5 & HiLo allocator contracts
	assert.Contains(t, sqlText, "CREATE TABLE content.watermark_id_allocator")
	assert.Contains(t, sqlText, "CREATE TABLE content.watermark_id_leases")
	assert.Contains(t, sqlText, "CREATE TABLE content.watermark_deliveries")
	assert.Contains(t, sqlText, "ADD CONSTRAINT watermark_deliveries_canonical_scope_uq")
	assert.Contains(t, sqlText, "UNIQUE (media_id, media_version_or_etag, recipient_id, context_type, context_id)")
	assert.Contains(t, sqlText, "CREATE OR REPLACE FUNCTION content.func_allocate_watermark_id_lease(")
	assert.Contains(t, sqlText, "CREATE OR REPLACE FUNCTION content.func_resolve_watermark_delivery(")
	assert.Contains(t, sqlText, "CREATE OR REPLACE FUNCTION content.func_get_watermark_delivery_by_id(")
	assert.Contains(t, sqlText, "CREATE OR REPLACE FUNCTION content.func_record_watermark_render_event(")
}
