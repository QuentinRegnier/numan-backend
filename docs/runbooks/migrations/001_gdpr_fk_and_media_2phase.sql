-- =============================================================================
-- Migration 001: GDPR Hard-Delete Foreign Keys & 2-Phase S3 Media Purge
-- Idempotent PostgreSQL 16 migration for existing clusters.
-- =============================================================================

BEGIN;

-- 1. content.media: add 2-phase S3 lease column & update partial GC index
ALTER TABLE content.media ADD COLUMN IF NOT EXISTS purge_claimed_at bigint;
DROP INDEX IF EXISTS content.idx_media_gc;
CREATE INDEX IF NOT EXISTS idx_media_gc
    ON content.media (visibility, updated_at, purge_claimed_at)
    WHERE visibility IN (-3, -2, -1, 0);

-- 2. Align blocking Foreign Keys on auth.users(id), messaging.conversations(id), content.pois(id)
-- auth.relations
ALTER TABLE auth.relations DROP CONSTRAINT IF EXISTS relations_primary_id_fkey;
ALTER TABLE auth.relations ADD CONSTRAINT relations_primary_id_fkey
    FOREIGN KEY (primary_id) REFERENCES auth.users(id) ON DELETE CASCADE;

ALTER TABLE auth.relations DROP CONSTRAINT IF EXISTS relations_secondary_id_fkey;
ALTER TABLE auth.relations ADD CONSTRAINT relations_secondary_id_fkey
    FOREIGN KEY (secondary_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- auth.sessions
ALTER TABLE auth.sessions DROP CONSTRAINT IF EXISTS sessions_user_id_fkey;
ALTER TABLE auth.sessions ADD CONSTRAINT sessions_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- content.posts
ALTER TABLE content.posts DROP CONSTRAINT IF EXISTS posts_user_id_fkey;
ALTER TABLE content.posts ADD CONSTRAINT posts_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- content.comments
ALTER TABLE content.comments DROP CONSTRAINT IF EXISTS comments_user_id_fkey;
ALTER TABLE content.comments ADD CONSTRAINT comments_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- content.media (owner_id nullable -> SET NULL so media lifecycle is driven by 2-phase S3 worker)
ALTER TABLE content.media DROP CONSTRAINT IF EXISTS media_owner_id_fkey;
ALTER TABLE content.media ADD CONSTRAINT media_owner_id_fkey
    FOREIGN KEY (owner_id) REFERENCES auth.users(id) ON DELETE SET NULL;

-- content.likes
ALTER TABLE content.likes DROP CONSTRAINT IF EXISTS likes_user_id_fkey;
ALTER TABLE content.likes ADD CONSTRAINT likes_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- content.poi_reviews
ALTER TABLE content.poi_reviews DROP CONSTRAINT IF EXISTS poi_reviews_poi_id_fkey;
ALTER TABLE content.poi_reviews ADD CONSTRAINT poi_reviews_poi_id_fkey
    FOREIGN KEY (poi_id) REFERENCES content.pois(id) ON DELETE CASCADE;

ALTER TABLE content.poi_reviews DROP CONSTRAINT IF EXISTS poi_reviews_user_id_fkey;
ALTER TABLE content.poi_reviews ADD CONSTRAINT poi_reviews_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- messaging.messages & messaging.members & messaging.message_reactions
ALTER TABLE messaging.messages DROP CONSTRAINT IF EXISTS messages_conversation_id_fkey;
ALTER TABLE messaging.messages ADD CONSTRAINT messages_conversation_id_fkey
    FOREIGN KEY (conversation_id) REFERENCES messaging.conversations(id) ON DELETE CASCADE;

ALTER TABLE messaging.message_reactions DROP CONSTRAINT IF EXISTS message_reactions_user_id_fkey;
ALTER TABLE messaging.message_reactions ADD CONSTRAINT message_reactions_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

ALTER TABLE messaging.members DROP CONSTRAINT IF EXISTS members_conversation_id_fkey;
ALTER TABLE messaging.members ADD CONSTRAINT members_conversation_id_fkey
    FOREIGN KEY (conversation_id) REFERENCES messaging.conversations(id) ON DELETE CASCADE;

ALTER TABLE messaging.members DROP CONSTRAINT IF EXISTS members_user_id_fkey;
ALTER TABLE messaging.members ADD CONSTRAINT members_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;

-- moderation.reports (reporter_id nullable -> SET NULL to preserve moderation evidence)
ALTER TABLE moderation.reports DROP CONSTRAINT IF EXISTS reports_reporter_id_fkey;
ALTER TABLE moderation.reports ADD CONSTRAINT reports_reporter_id_fkey
    FOREIGN KEY (reporter_id) REFERENCES auth.users(id) ON DELETE SET NULL;

COMMIT;
