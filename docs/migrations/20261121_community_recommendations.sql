-- =============================================================================
-- Migration: Public Community Recommendation System (PostgreSQL 16 L3)
-- Idempotent rollout script for existing Numan databases.
-- =============================================================================

BEGIN;

-- 1. Extend messaging.conversations with lang, is_partner, pin_slot
ALTER TABLE messaging.conversations
    ADD COLUMN IF NOT EXISTS lang       varchar(8),
    ADD COLUMN IF NOT EXISTS is_partner boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS pin_slot   integer;

-- 2. Backfill existing active public communities without lang to default 'fr'
--    (Adjust or inspect before production rollout if multilingual historical communities exist)
UPDATE messaging.conversations
SET lang = 'fr'
WHERE type = 3 AND state = 0 AND (lang IS NULL OR btrim(lang) = '');

-- 3. Constraints (idempotent creation)
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'conversations_pin_slot_positive'
          AND conrelid = 'messaging.conversations'::regclass
    ) THEN
        ALTER TABLE messaging.conversations
            ADD CONSTRAINT conversations_pin_slot_positive
            CHECK (pin_slot IS NULL OR (pin_slot > 0 AND pin_slot <= 100));
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'conversations_community_fields_type_chk'
          AND conrelid = 'messaging.conversations'::regclass
    ) THEN
        ALTER TABLE messaging.conversations
            ADD CONSTRAINT conversations_community_fields_type_chk
            CHECK (type = 3 OR (lang IS NULL AND is_partner = false AND pin_slot IS NULL));
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'conversations_pin_requires_lang_chk'
          AND conrelid = 'messaging.conversations'::regclass
    ) THEN
        ALTER TABLE messaging.conversations
            ADD CONSTRAINT conversations_pin_requires_lang_chk
            CHECK (pin_slot IS NULL OR (lang IS NOT NULL AND btrim(lang) <> ''));
    END IF;
END
$$;

-- 4. Partial indexes
CREATE INDEX IF NOT EXISTS idx_conversations_active_pub_lang
    ON messaging.conversations (lang, id)
    WHERE type = 3 AND state = 0;

CREATE UNIQUE INDEX IF NOT EXISTS idx_conversations_active_pub_lang_pin
    ON messaging.conversations (lang, pin_slot)
    WHERE type = 3 AND state = 0 AND pin_slot IS NOT NULL;

-- 5. Updated JSON builders
CREATE OR REPLACE FUNCTION messaging.conv_json(c messaging.conversations) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT jsonb_build_object(
        'id', c.id, 'type', c.type, 'title', COALESCE(c.title, ''), 'description', COALESCE(c.description, ''),
        'avatar_id', COALESCE(c.avatar_id, 0), 'last_message_id', COALESCE(c.last_message_id, 0), 'state', c.state,
        'settings', c.settings, 'external_link', c.external_link,
        'lang', COALESCE(c.lang, ''), 'is_partner', c.is_partner, 'pin_slot', c.pin_slot,
        'created_at', c.created_at, 'updated_at', c.updated_at)
$$;

CREATE OR REPLACE FUNCTION messaging.conv_lite_json(c messaging.conversations) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT jsonb_build_object(
        'id', c.id, 'type', c.type, 'title', COALESCE(c.title, ''), 'description', COALESCE(c.description, ''),
        'avatar_id', COALESCE(c.avatar_id, 0), 'last_message_id', COALESCE(c.last_message_id, 0),
        'settings', c.settings, 'external_links', c.external_link,
        'lang', COALESCE(c.lang, ''), 'is_partner', c.is_partner, 'pin_slot', c.pin_slot,
        'mode', CASE
            WHEN c.type = 3 THEN
                CASE COALESCE((c.settings ->> 'write_permission')::int, 2)
                    WHEN 0 THEN 'free_chat'
                    WHEN 1 THEN 'announcement'
                    ELSE 'subreddit'
                END
            ELSE ''
        END)
$$;

-- 6. Recreate functions whose RETURNS TABLE signatures changed
DROP FUNCTION IF EXISTS messaging.func_load_active_conversations();
CREATE FUNCTION messaging.func_load_active_conversations()
RETURNS TABLE(id bigint, type smallint, title text, description text, avatar_id bigint, last_message_id bigint,
              settings jsonb, external_link jsonb, lang text, is_partner boolean, pin_slot integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.type, c.title, c.description, c.avatar_id, c.last_message_id, c.settings, c.external_link,
           c.lang::text, c.is_partner, c.pin_slot
    FROM messaging.conversations c WHERE c.state = 0
$$;

DROP FUNCTION IF EXISTS messaging.func_load_conversation_paginated(bigint, integer, integer);
CREATE FUNCTION messaging.func_load_conversation_paginated(p_user_id bigint, p_limit integer, p_offset integer)
RETURNS TABLE(conv_id bigint, conv_type smallint, conv_title text, conv_description text, conv_avatar_id bigint,
              conv_last_msg_id bigint, conv_state smallint, conv_settings jsonb, external_link jsonb,
              conv_lang text, conv_is_partner boolean, conv_pin_slot integer,
              conv_created bigint, conv_updated bigint,
              mem_id bigint, mem_conv_id bigint, mem_user_id bigint, mem_role smallint, mem_settings jsonb,
              mem_joined bigint, mem_frozen_id bigint, mem_last_read_message_id bigint, mem_unread integer,
              mem_created bigint, mem_updated bigint)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.type, c.title, c.description, c.avatar_id, c.last_message_id, c.state, c.settings, c.external_link,
           c.lang::text, c.is_partner, c.pin_slot,
           c.created_at, c.updated_at,
           m.id, m.conversation_id, m.user_id, m.role, m.settings, m.joined_at, m.frozen_message_id,
           m.last_read_message_id, m.unread_count, m.created_at, m.updated_at
    FROM messaging.members m JOIN messaging.conversations c ON c.id = m.conversation_id
    WHERE m.user_id = p_user_id AND c.state <> 1
    ORDER BY COALESCE(c.last_message_id, 0) DESC, c.id DESC
    LIMIT LEAST(GREATEST(p_limit, 1), 200) OFFSET GREATEST(p_offset, 0)
$$;

DROP FUNCTION IF EXISTS messaging.func_load_conversation_keyset(bigint, bigint, bigint, integer);
CREATE FUNCTION messaging.func_load_conversation_keyset(
    p_user_id bigint, p_before_key bigint DEFAULT NULL, p_before_conv_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE(conv_id bigint, conv_type smallint, conv_title text, conv_description text, conv_avatar_id bigint,
              conv_last_msg_id bigint, conv_state smallint, conv_settings jsonb, external_link jsonb,
              conv_lang text, conv_is_partner boolean, conv_pin_slot integer,
              conv_created bigint, conv_updated bigint,
              mem_id bigint, mem_conv_id bigint, mem_user_id bigint, mem_role smallint, mem_settings jsonb,
              mem_joined bigint, mem_frozen_id bigint, mem_last_read_message_id bigint, mem_unread integer,
              mem_created bigint, mem_updated bigint)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.type, c.title, c.description, c.avatar_id, c.last_message_id, c.state, c.settings, c.external_link,
           c.lang::text, c.is_partner, c.pin_slot,
           c.created_at, c.updated_at,
           m.id, m.conversation_id, m.user_id, m.role, m.settings, m.joined_at, m.frozen_message_id,
           m.last_read_message_id, m.unread_count, m.created_at, m.updated_at
    FROM messaging.members m JOIN messaging.conversations c ON c.id = m.conversation_id
    WHERE m.user_id = p_user_id AND c.state <> 1
      AND (COALESCE(c.last_message_id, 0), c.id) < (COALESCE(p_before_key, 9223372036854775807), COALESCE(p_before_conv_id, 9223372036854775807))
    ORDER BY COALESCE(c.last_message_id, 0) DESC, c.id DESC
    LIMIT LEAST(GREATEST(p_limit, 1), 100)
$$;

-- 7. New Public Community Recommendation SQL functions
CREATE OR REPLACE FUNCTION messaging.func_load_active_communities_for_reco()
RETURNS TABLE(id bigint, title text, description text, avatar_id bigint, lang text, is_partner boolean,
              pin_slot integer, settings jsonb, created_at bigint, member_count integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, COALESCE(c.title, ''), COALESCE(c.description, ''), COALESCE(c.avatar_id, 0),
           COALESCE(c.lang, '')::text, c.is_partner, c.pin_slot, c.settings, c.created_at,
           (SELECT count(*)::integer FROM messaging.members m WHERE m.conversation_id = c.id AND m.role >= 0)
    FROM messaging.conversations c
    WHERE c.type = 3 AND c.state = 0
    ORDER BY c.id ASC
$$;

CREATE OR REPLACE FUNCTION messaging.func_load_community_members_for_trust(p_conv_ids bigint[], p_member_cap integer DEFAULT 200)
RETURNS TABLE(conversation_id bigint, user_id bigint, role smallint)
LANGUAGE sql STABLE AS $$
    WITH leadership AS (
        SELECT m.conversation_id, m.user_id, m.role
        FROM messaging.members m
        WHERE m.conversation_id = ANY(p_conv_ids)
          AND m.role IN (1, 2)
    ),
    sampled_members AS (
        SELECT m.conversation_id, m.user_id, m.role
        FROM (
            SELECT m.conversation_id, m.user_id, m.role,
                   ROW_NUMBER() OVER (PARTITION BY m.conversation_id ORDER BY m.joined_at DESC, m.user_id ASC) AS rn
            FROM messaging.members m
            WHERE m.conversation_id = ANY(p_conv_ids)
              AND m.role = 0
        ) m
        WHERE m.rn <= GREATEST(p_member_cap, 1)
    )
    SELECT conversation_id, user_id, role FROM leadership
    UNION ALL
    SELECT conversation_id, user_id, role FROM sampled_members
$$;

CREATE OR REPLACE FUNCTION messaging.func_load_active_community_pins()
RETURNS TABLE(conversation_id bigint, lang text, pin_slot integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.lang::text, c.pin_slot
    FROM messaging.conversations c
    WHERE c.type = 3 AND c.state = 0 AND c.pin_slot IS NOT NULL AND c.lang IS NOT NULL AND btrim(c.lang) <> ''
    ORDER BY c.lang ASC, c.pin_slot ASC, c.id ASC
$$;

CREATE OR REPLACE FUNCTION messaging.func_load_active_public_community_memberships(p_limit integer, p_offset integer)
RETURNS TABLE(user_id bigint, conversation_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.user_id, m.conversation_id
    FROM messaging.members m
    JOIN messaging.conversations c ON c.id = m.conversation_id
    WHERE c.type = 3 AND c.state = 0 AND m.role >= 0
    ORDER BY m.id ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 50000) OFFSET GREATEST(p_offset, 0)
$$;

CREATE OR REPLACE FUNCTION messaging.func_set_community_pin(p_conv_id bigint, p_slot integer, p_force_replace boolean DEFAULT false)
RETURNS TABLE(status_code text, conv_lang text, old_pin_slot integer, displaced_conv_id bigint)
LANGUAGE plpgsql AS $$
DECLARE
    v_type        smallint;
    v_state       smallint;
    v_lang        text;
    v_old_slot    integer;
    v_displaced   bigint;
    v_now_ms      bigint := util.now_ms();
BEGIN
    IF p_slot IS NULL OR p_slot < 1 OR p_slot > 100 THEN
        RETURN QUERY SELECT 'INVALID_SLOT'::text, ''::text, NULL::integer, NULL::bigint;
        RETURN;
    END IF;

    SELECT c.type, c.state, c.lang::text, c.pin_slot
      INTO v_type, v_state, v_lang, v_old_slot
    FROM messaging.conversations c
    WHERE c.id = p_conv_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN QUERY SELECT 'NOT_FOUND'::text, ''::text, NULL::integer, NULL::bigint;
        RETURN;
    END IF;

    IF v_type <> 3 OR v_state <> 0 THEN
        RETURN QUERY SELECT 'NOT_ACTIVE_PUBLIC_COMMUNITY'::text, COALESCE(v_lang, ''), v_old_slot, NULL::bigint;
        RETURN;
    END IF;

    IF v_lang IS NULL OR btrim(v_lang) = '' THEN
        RETURN QUERY SELECT 'MISSING_LANG'::text, ''::text, v_old_slot, NULL::bigint;
        RETURN;
    END IF;

    IF v_old_slot = p_slot THEN
        RETURN QUERY SELECT 'OK'::text, v_lang, v_old_slot, NULL::bigint;
        RETURN;
    END IF;

    SELECT c.id INTO v_displaced
    FROM messaging.conversations c
    WHERE c.type = 3 AND c.state = 0 AND c.lang = v_lang AND c.pin_slot = p_slot AND c.id <> p_conv_id
    FOR UPDATE;

    IF v_displaced IS NOT NULL THEN
        IF NOT p_force_replace THEN
            RETURN QUERY SELECT 'CONFLICT'::text, v_lang, v_old_slot, v_displaced;
            RETURN;
        END IF;

        UPDATE messaging.conversations
        SET pin_slot = NULL, updated_at = v_now_ms
        WHERE id = v_displaced;
    END IF;

    UPDATE messaging.conversations
    SET pin_slot = p_slot, updated_at = v_now_ms
    WHERE id = p_conv_id;

    RETURN QUERY SELECT 'OK'::text, v_lang, v_old_slot, v_displaced;
END;
$$;

CREATE OR REPLACE FUNCTION messaging.func_unset_community_pin(p_conv_id bigint)
RETURNS TABLE(status_code text, conv_lang text, old_pin_slot integer)
LANGUAGE plpgsql AS $$
DECLARE
    v_type     smallint;
    v_lang     text;
    v_old_slot integer;
BEGIN
    SELECT c.type, c.lang::text, c.pin_slot
      INTO v_type, v_lang, v_old_slot
    FROM messaging.conversations c
    WHERE c.id = p_conv_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN QUERY SELECT 'NOT_FOUND'::text, ''::text, NULL::integer;
        RETURN;
    END IF;

    IF v_type <> 3 THEN
        RETURN QUERY SELECT 'NOT_PUBLIC_COMMUNITY'::text, COALESCE(v_lang, ''), v_old_slot;
        RETURN;
    END IF;

    IF v_old_slot IS NOT NULL THEN
        UPDATE messaging.conversations
        SET pin_slot = NULL, updated_at = util.now_ms()
        WHERE id = p_conv_id;
    END IF;

    RETURN QUERY SELECT 'OK'::text, COALESCE(v_lang, ''), v_old_slot;
END;
$$;

CREATE OR REPLACE FUNCTION messaging.func_set_community_partner(p_conv_id bigint, p_is_partner boolean)
RETURNS TABLE(status_code text, conv_lang text, is_partner boolean)
LANGUAGE plpgsql AS $$
DECLARE
    v_type  smallint;
    v_state smallint;
    v_lang  text;
BEGIN
    SELECT c.type, c.state, c.lang::text
      INTO v_type, v_state, v_lang
    FROM messaging.conversations c
    WHERE c.id = p_conv_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN QUERY SELECT 'NOT_FOUND'::text, ''::text, false;
        RETURN;
    END IF;

    IF v_type <> 3 OR v_state <> 0 THEN
        RETURN QUERY SELECT 'NOT_ACTIVE_PUBLIC_COMMUNITY'::text, COALESCE(v_lang, ''), false;
        RETURN;
    END IF;

    UPDATE messaging.conversations
    SET is_partner = p_is_partner, updated_at = util.now_ms()
    WHERE id = p_conv_id;

    RETURN QUERY SELECT 'OK'::text, COALESCE(v_lang, ''), p_is_partner;
END;
$$;

CREATE OR REPLACE FUNCTION messaging.func_update_community_lang(p_conv_id bigint, p_new_lang text)
RETURNS TABLE(status_code text, old_lang text, new_lang text, old_pin_slot integer)
LANGUAGE plpgsql AS $$
DECLARE
    v_type     smallint;
    v_state    smallint;
    v_old_lang text;
    v_old_slot integer;
BEGIN
    SELECT c.type, c.state, c.lang::text, c.pin_slot
      INTO v_type, v_state, v_old_lang, v_old_slot
    FROM messaging.conversations c
    WHERE c.id = p_conv_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN QUERY SELECT 'NOT_FOUND'::text, ''::text, ''::text, NULL::integer;
        RETURN;
    END IF;

    IF v_type <> 3 OR v_state <> 0 THEN
        RETURN QUERY SELECT 'NOT_ACTIVE_PUBLIC_COMMUNITY'::text, COALESCE(v_old_lang, ''), COALESCE(p_new_lang, ''), v_old_slot;
        RETURN;
    END IF;

    IF COALESCE(v_old_lang, '') = p_new_lang THEN
        RETURN QUERY SELECT 'OK'::text, COALESCE(v_old_lang, ''), p_new_lang, NULL::integer;
        RETURN;
    END IF;

    UPDATE messaging.conversations
    SET lang = p_new_lang,
        pin_slot = NULL,
        updated_at = util.now_ms()
    WHERE id = p_conv_id;

    RETURN QUERY SELECT 'OK'::text, COALESCE(v_old_lang, ''), p_new_lang, v_old_slot;
END;
$$;

COMMIT;
