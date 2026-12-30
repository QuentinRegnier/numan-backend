/* =============================================================================
   NUMAN — POSTGRESQL L3 SCHEMA  (refactor v2, bootstrap / fresh-install form)
   =============================================================================
   Target        : PostgreSQL >= 14 (validated on 16.13). No extensions required.
   Role of file  : creates a NEW database. It is NOT an in-place production
                   upgrade script — see review.md §12 for the migration plan.
   Design axis   : the Go workers/repositories are frozen, so the schema is shaped
                   to the contracts they ACTUALLY exercise (see review.md §2/§10).

   KEY DECISIONS (details + evidence in review.md)
     D1  Epoch-millisecond columns are BIGINT, not timestamptz, for every column
         the workers write from an int64 payload field (pq.CopyIn sends int64 as
         decimal text; PostgreSQL rejects '1717600000000' for timestamptz).
         comments/likes keep timestamptz because their payloads carry RFC3339
         strings. Functions that Go scans into time.Time convert on output.
     D2  "Not deleted" is `visibility >= 0` for posts (-1 = soft delete). The old
         `visibility != 2` filter hid friends-only posts (2 = friends) and let the
         orphan GC delete their likes/saves.
     D3  Read functions keep the exact column lists the repositories scan; where
         the Go scan can never succeed (column-count mismatch) a *_json function
         returning the exact Go payload is provided instead.
     D4  Explicit lookup functions replace catch-all loaders; thin legacy shims
         remain ONLY for catch-alls that Go still calls (SECTION 9).
     D5  Keyset pagination functions are added next to the legacy OFFSET ones.
   ============================================================================= */

SET statement_timeout                   = 0;
SET lock_timeout                        = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding                     = 'UTF8';
SET standard_conforming_strings         = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies               = on;      -- surface SQL-function errors at load time
SET xmloption                           = content;
SET client_min_messages                 = warning;
SET row_security                        = off;

/* ---------------------------------------------------------------------------
   SECTION 1 — SCHEMAS
   --------------------------------------------------------------------------- */
CREATE SCHEMA auth;        -- identity, sessions, social graph
CREATE SCHEMA content;     -- posts, comments, media, likes, saved, tags
CREATE SCHEMA messaging;   -- conversations, members, messages, reactions
CREATE SCHEMA moderation;  -- reports, legal holds
CREATE SCHEMA compliance;  -- CNIL intermediate archiving vault, LCEN logs, erasure saga, DPO audit (never in L1/L2)
CREATE SCHEMA views;       -- read-optimised projections + generic helpers
CREATE SCHEMA util;        -- time helpers shared by all domains

SET default_tablespace          = '';
SET default_table_access_method = heap;

/* ---------------------------------------------------------------------------
   SECTION 2 — UTIL (time helpers)
   Epoch-ms is the application's native time unit (domain.TimeToMillis).
   --------------------------------------------------------------------------- */
-- Transaction-stable "now" in epoch ms (STABLE so it can be a column DEFAULT and
-- is constant inside one statement, which keeps GC cut-offs consistent).
CREATE FUNCTION util.now_ms() RETURNS bigint
LANGUAGE sql STABLE PARALLEL SAFE
AS $$ SELECT (extract(epoch FROM pg_catalog.now()) * 1000)::bigint $$;

-- epoch-ms -> timestamptz (for Go scans into time.Time). NULL-safe.
CREATE FUNCTION util.ms_to_ts(p_ms bigint) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT pg_catalog.to_timestamp(p_ms / 1000.0) $$;

-- timestamptz -> epoch-ms (backs the optional ASSIGNMENT cast in SECTION 9b).
CREATE FUNCTION util.ts_to_ms(p_ts timestamptz) RETURNS bigint
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT (extract(epoch FROM p_ts) * 1000)::bigint $$;

-- epoch-ms -> RFC3339 UTC text (matches the string payloads of comments/likes).
CREATE FUNCTION util.ms_to_rfc3339(p_ms bigint) RETURNS text
LANGUAGE sql STABLE PARALLEL SAFE
AS $$ SELECT pg_catalog.to_char(pg_catalog.timezone('UTC', pg_catalog.to_timestamp(p_ms / 1000.0)),
                                'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') $$;

-- timestamptz -> RFC3339 UTC text.
CREATE FUNCTION util.ts_to_rfc3339(p_ts timestamptz) RETURNS text
LANGUAGE sql STABLE PARALLEL SAFE
AS $$ SELECT pg_catalog.to_char(pg_catalog.timezone('UTC', p_ts), 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') $$;

/* ---------------------------------------------------------------------------
   SECTION 3 — TABLES  (constraints/indexes follow in SECTIONS 4-5)
   NOT NULL/DEFAULT additions are limited to columns every writer always sets,
   so Go `Scan` into non-pointer types can never meet a NULL (see review §2).
   --------------------------------------------------------------------------- */

/* auth.users — central identity. birthdate/ban_expires_at/created_at/updated_at are
   epoch-ms (D1). profile_picture_id is a soft ref to content.media (cycle avoidance). */
CREATE TABLE auth.users (
    id                  bigint   NOT NULL,
    username            text     NOT NULL,
    email               text     NOT NULL,
    email_verified      boolean  NOT NULL DEFAULT false,
    phone               text,
    phone_verified      boolean  NOT NULL DEFAULT false,
    password_hash       text     NOT NULL,
    two_factor_enabled  boolean  NOT NULL DEFAULT false,
    two_factor_method   smallint NOT NULL DEFAULT 0, -- 0: Aucun, 1: Email, 2: TOTP, 3: Passkey
    totp_secret         text,
    first_name          text     NOT NULL,
    last_name           text     NOT NULL,
    birthdate           bigint,                       -- epoch ms (UTC midnight), NULL = unknown
    sex                 smallint NOT NULL DEFAULT 0,  -- 0 unspecified, 1 male, 2 female
    bio                 text,
    profile_picture_id  bigint,
    grade               smallint NOT NULL,
    location            text,
    school              text,
    work                text,
    badges              jsonb    NOT NULL DEFAULT '{}'::jsonb,
    desactivated        boolean          NOT NULL DEFAULT false,
    banned              boolean          NOT NULL DEFAULT false,
    ban_reason          text,
    ban_expires_at      bigint,                       -- epoch ms
    trust_score         double precision NOT NULL DEFAULT 0.20,
    last_infraction_at  bigint,                       -- epoch ms (utilisé par le cron mensuel +0.02)
    created_at          bigint           NOT NULL DEFAULT util.now_ms(),
    updated_at          bigint           NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT users_trust_score_range CHECK (trust_score >= 0.00 AND trust_score <= 1.00)
);

/* auth.relations — directed social edge. state: 0 none, 1 follower, 2 friend, -1 blocked. */
CREATE TABLE auth.relations (
    id            bigint   NOT NULL,
    primary_id    bigint   NOT NULL,   -- initiator (follower / blocker)
    secondary_id  bigint   NOT NULL,   -- target
    state         smallint NOT NULL DEFAULT 0,
    created_at    bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at    bigint   NOT NULL DEFAULT util.now_ms()
);

/* auth.user_settings — 1:1 with users; JSONB blobs allow additive evolution. */
CREATE TABLE auth.user_settings (
    id                  bigint NOT NULL,
    user_id             bigint NOT NULL,
    privacy             jsonb  NOT NULL DEFAULT '{}'::jsonb,
    notifications       jsonb  NOT NULL DEFAULT '{}'::jsonb,
    display_and_content jsonb  NOT NULL DEFAULT '{}'::jsonb,
    telemetry_vector       real[],
    telemetry_tags         text[],
    telemetry_timestamp    bigint,            -- client vector version (ms); NULL until first sync
    telemetry_lang_weights jsonb  NOT NULL DEFAULT '{}'::jsonb,
    created_at             bigint NOT NULL DEFAULT util.now_ms(),
    updated_at             bigint NOT NULL DEFAULT util.now_ms()
);

/* auth.sessions — one row per (user, device). Secrets rotate on refresh. */
CREATE TABLE auth.sessions (
    id                        bigint NOT NULL,
    user_id                   bigint NOT NULL,
    master_token              text   NOT NULL,
    firebase_installation_id  text   NOT NULL,
    device_info               jsonb,
    ip_history                inet[],
    current_secret            text,
    last_secret               text,
    last_jwt                  text,
    tolerance_time            bigint,      -- epoch ms
    created_at                bigint NOT NULL DEFAULT util.now_ms(),
    expires_at                bigint NOT NULL
);

/* auth.user_passkeys — one row per (id, credential_id, user_id). hardware keys FIDO2 / WebAuthn. */
CREATE TABLE auth.user_passkeys (
    id               bigint   NOT NULL,
    user_id          bigint   NOT NULL,
    credential_id    text     NOT NULL,
    public_key       bytea    NOT NULL,
    attestation_type text     NOT NULL DEFAULT 'none'::text,
    aaguid           bytea,
    sign_count       bigint   NOT NULL DEFAULT 0,
    device_name      text     NOT NULL DEFAULT ''::text,
    transports       text[],
    created_at       bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at       bigint   NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT user_passkeys_pkey PRIMARY KEY (id),
    CONSTRAINT user_passkeys_credential_id_key UNIQUE (credential_id)
);

/* content.posts — hot table. Visibility: 0 public, 1 followers, 2 friends, -1 soft-deleted.
   Counters are denormalised and maintained ATOMICALLY by the workers through
   content.func_increment_* (single owner of the state; no triggers). */
CREATE TABLE content.posts (
    id                  bigint   NOT NULL,
    user_id             bigint   NOT NULL,
    content             text,
    hashtags            text[],
    indirect_hashtags   text[],
    identifiers         bigint[],
    media_ids           bigint[],
    visibility          smallint NOT NULL DEFAULT 0,
    priority_level      smallint NOT NULL DEFAULT 0,
    location            text,
    like_count          integer  NOT NULL DEFAULT 0,
    comment_count       integer  NOT NULL DEFAULT 0,
    view_count          integer  NOT NULL DEFAULT 0,
    repost_count        integer  NOT NULL DEFAULT 0 CHECK (repost_count >= 0),
    report_count        integer  NOT NULL DEFAULT 0,
    has_media           boolean  NOT NULL DEFAULT false,
    vector              real[],
    vector_version      integer  NOT NULL DEFAULT 1,
    lang                smallint NOT NULL DEFAULT 0,
    telemetry_dwell_sum double precision NOT NULL DEFAULT 0.0,
    telemetry_dwell_sq  double precision NOT NULL DEFAULT 0.0,
    telemetry_clicks    integer  NOT NULL DEFAULT 0,
    created_at          bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at          bigint   NOT NULL DEFAULT util.now_ms()
) WITH (fillfactor = 85, autovacuum_vacuum_scale_factor = 0.02, autovacuum_analyze_scale_factor = 0.02);

/* content.comments — payload carries RFC3339 strings => timestamptz is kept (D1).
   visibility 0 visible, -1 soft-deleted. score mirrors like_count (worker keeps both). */
CREATE TABLE content.comments (
    id          bigint  NOT NULL,
    post_id     bigint  NOT NULL,
    user_id     bigint  NOT NULL,
    content     text    NOT NULL,
    visibility  integer NOT NULL DEFAULT 0,
    like_count    integer NOT NULL DEFAULT 0,
    score         integer NOT NULL DEFAULT 0,
    via_repost_id bigint,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
) WITH (fillfactor = 85, autovacuum_vacuum_scale_factor = 0.05);

/* content.media_blobs — physical content-addressed S3 blobs (SHA-256 deduplication).
   storage_status: 1 = active, 2 = pending_delete (grace_until), 3 = purging (2-phase S3 lease), 4 = archived.
   ref_count is indicative only (stats) and MUST NEVER be used as the source of truth for deletion. */
CREATE TABLE content.media_blobs (
   id               bigint   NOT NULL,
   sha256           char(64) NOT NULL,
   storage_path     text     NOT NULL,
   size_bytes       bigint   NOT NULL,
   format           text     NOT NULL,
   width            integer  NOT NULL,
   height           integer  NOT NULL,
   storage_status   smallint NOT NULL DEFAULT 1,
   ref_count        bigint   NOT NULL DEFAULT 0,
   grace_until      bigint,
   purge_claimed_at bigint,
   created_at       bigint   NOT NULL DEFAULT util.now_ms(),
   updated_at       bigint   NOT NULL DEFAULT util.now_ms(),
   CONSTRAINT media_blobs_sha256_hex_chk CHECK (sha256 ~ '^[0-9a-f]{64}$'),
   CONSTRAINT media_blobs_size_pos_chk   CHECK (size_bytes > 0),
   CONSTRAINT media_blobs_dims_pos_chk   CHECK (width > 0 AND height > 0),
   CONSTRAINT media_blobs_status_chk     CHECK (storage_status IN (1, 2, 3, 4)),
   CONSTRAINT media_blobs_ref_nonneg_chk CHECK (ref_count >= 0)
);

/* content.media_visual_index — perceptual & geometric visual fingerprints indexed by physical blob_id.
   index_status: 0 = pending, 1 = indexed, 2 = failed (retryable), 3 = quarantined (retry_count >= max). */
CREATE TABLE content.media_visual_index (
   blob_id             bigint   NOT NULL,
   sha256              char(64) NOT NULL,
   pdq_hash            bytea,
   pdq_quality         smallint,
   algo_version        text     NOT NULL DEFAULT 'pdq-v1',
   index_status        smallint NOT NULL DEFAULT 0,
   orb_keypoints_count integer  NOT NULL DEFAULT 0,
   orb_feature_path    text,
   retry_count         smallint NOT NULL DEFAULT 0,
   last_error          text,
   indexed_at          bigint,
   updated_at          bigint   NOT NULL DEFAULT util.now_ms(),
   CONSTRAINT media_visual_index_sha256_hex_chk CHECK (sha256 ~ '^[0-9a-f]{64}$'),
   CONSTRAINT media_visual_index_pdq_len_chk    CHECK (pdq_hash IS NULL OR octet_length(pdq_hash) = 32),
   CONSTRAINT media_visual_index_pdq_qual_chk   CHECK (pdq_quality IS NULL OR (pdq_quality >= 0 AND pdq_quality <= 100)),
   CONSTRAINT media_visual_index_status_chk     CHECK (index_status IN (0, 1, 2, 3)),
   CONSTRAINT media_visual_index_orb_kpts_chk   CHECK (orb_keypoints_count >= 0),
   CONSTRAINT media_visual_index_retry_chk      CHECK (retry_count >= 0)
);

/* content.media — logical media registry (multiple logical media rows may reference a single physical media_blobs row).
   visibility states: -3 pending hard delete (2-phase S3 lease), -2 rejected/moderated, -1 soft-deleted, 0 pending upload, 1 public/active, 2 quarantine (under review). */
CREATE TABLE content.media (
   id               bigint           NOT NULL,
   owner_id         bigint,
   blob_id          bigint,
   storage_path     text,
   visibility       smallint         NOT NULL DEFAULT 0,
   ia_score         double precision NOT NULL DEFAULT 0.0,
   purge_claimed_at bigint,
   created_at       bigint           NOT NULL DEFAULT util.now_ms(),
   updated_at       bigint           NOT NULL DEFAULT util.now_ms(),
   CONSTRAINT media_ia_score_range CHECK (ia_score >= 0.00 AND ia_score <= 1.00)
);

/* content.likes — polymorphic: target_type 0 = post, 1 = comment (matches the
   workers and the like GC; the old "2 = comment" comment was stale). */
CREATE TABLE content.likes (
    id           bigint   NOT NULL,
    target_type  smallint NOT NULL,
    target_id     bigint   NOT NULL,
    user_id       bigint   NOT NULL,
    via_repost_id bigint,
    created_at    timestamptz NOT NULL DEFAULT now()
);

/* content.saved — bookmarks. */
CREATE TABLE content.saved (
    id         bigint NOT NULL,
    user_id    bigint NOT NULL,
    post_id    bigint NOT NULL,
    created_at bigint NOT NULL DEFAULT util.now_ms()
);

/* content.reposts — pure lightweight alias pointers to root original posts (no content duplication, no chains). */
CREATE TABLE content.reposts (
    id               bigint NOT NULL,
    user_id          bigint NOT NULL,
    original_post_id bigint NOT NULL,
    created_at       bigint NOT NULL DEFAULT util.now_ms(),
    deleted_at       bigint
);

/* content.tags — canonical hashtag registry (worker inserts (slug,is_community) ON CONFLICT DO NOTHING). */
CREATE TABLE content.tags (
    slug         text PRIMARY KEY,
    created_at   timestamptz DEFAULT CURRENT_TIMESTAMP,
    is_community boolean     DEFAULT true
);

/* messaging.conversations — type 0 DM, 1 group, 2 private community, 3 public community. state 0 active, 1 archived. */
CREATE TABLE messaging.conversations (
    id              bigint     NOT NULL,
    type            smallint   NOT NULL,
    title           text,
    description     text,
    avatar_id       bigint,
    last_message_id bigint,
    state           smallint   NOT NULL DEFAULT 0,
    settings        jsonb      NOT NULL DEFAULT '{}'::jsonb,
    external_link   jsonb      NOT NULL DEFAULT '{}'::jsonb,
    lang            varchar(8),
    is_partner      boolean    NOT NULL DEFAULT false,
    pin_slot        integer,
    created_at      bigint     NOT NULL DEFAULT util.now_ms(),
    updated_at      bigint     NOT NULL DEFAULT util.now_ms()
);

/* messaging.messages — hyper-growth table (see review §9 for the partitioning decision).
   message_type: 0 text 1 vocal 2 image 3 gif 4 video 5 publication 6 invite 7 link 8 system 9 survey 10 widget.
   visibility=false is a soft delete. attachments may be NULL (worker writes NULL for empty). */
CREATE TABLE messaging.messages (
    id                  bigint   NOT NULL,
    conversation_id     bigint   NOT NULL,
    sender_id           bigint   NOT NULL,
    message_type        smallint NOT NULL,
    visibility          boolean  NOT NULL DEFAULT true,
    content             text,
    attachments         jsonb    DEFAULT '{}'::jsonb,
    allow_new_reactions boolean  NOT NULL DEFAULT true,
    created_at          bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at          bigint   NOT NULL DEFAULT util.now_ms()
);

/* messaging.message_reactions — one reaction per (message,user); worker UPSERTs on that pair. */
CREATE TABLE messaging.message_reactions (
    id         bigint NOT NULL,
    message_id bigint NOT NULL,
    user_id    bigint NOT NULL,
    reaction   text   NOT NULL,
    created_at bigint NOT NULL DEFAULT util.now_ms()
);

/* messaging.members — role: -2 banned, -1 left, 0 member, 1 admin, 2 owner.
   frozen_message_id = history ceiling for banned members; last_read_message_id = read watermark. */
CREATE TABLE messaging.members (
    id                   bigint   NOT NULL,
    conversation_id      bigint   NOT NULL,
    user_id              bigint   NOT NULL,
    role                 smallint NOT NULL DEFAULT 0,
    settings             jsonb    NOT NULL DEFAULT '{}'::jsonb,
    joined_at            bigint   NOT NULL DEFAULT util.now_ms(),
    unread_count         integer  NOT NULL DEFAULT 0,
    frozen_message_id    bigint,
    last_read_message_id bigint,
    created_at           bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at           bigint   NOT NULL DEFAULT util.now_ms()
) WITH (fillfactor = 85, autovacuum_vacuum_scale_factor = 0.02);

/* moderation.reports — state 0 pending, 1 in progress, -1 closed.
   report_origin: 0 = USER (signalement humain), 1 = AUTO_AI (signalement robot serveur), 2 = HYBRID (Auto-IA + Humain). */
CREATE TABLE moderation.reports (
    id                       bigint           NOT NULL,
    reporter_id              bigint,
    report_origin            smallint         NOT NULL DEFAULT 0,
    target_type              smallint         NOT NULL,
    target_ids               bigint[]         NOT NULL,
    target_owner_id          bigint           NOT NULL DEFAULT 0,
    author_trust_score       double precision NOT NULL DEFAULT 0.20,
    ia_score_max             double precision NOT NULL DEFAULT 0.00,
    accumulated_report_score double precision NOT NULL DEFAULT 0.00,
    report_count             integer          NOT NULL DEFAULT 1,
    category                 smallint         NOT NULL,
    reason                   text,
    rationale                text,
    state                    smallint         NOT NULL DEFAULT 0,
    importance               double precision NOT NULL DEFAULT 0.0,
    created_at               bigint           NOT NULL DEFAULT util.now_ms(),
    updated_at               bigint           NOT NULL DEFAULT util.now_ms()
);

/* moderation.posts_moderation — Table d'indexation rapide par colonne générée STORED. */
CREATE TABLE moderation.posts_moderation (
     target_id                bigint        NOT NULL,
     target_type              smallint      NOT NULL DEFAULT 0, -- 0: Post, 3: Message
     owner_id                 bigint        NOT NULL DEFAULT 0,
     author_trust_score       numeric(4, 3) NOT NULL DEFAULT 0.200,
     report_origin            smallint      NOT NULL DEFAULT 0, -- 0: USER, 1: AUTO_AI, 2: HYBRID
     ia_score_max             numeric(4, 3) NOT NULL DEFAULT 0.000,
     accumulated_report_score numeric(8, 3) NOT NULL DEFAULT 0.000,
     report_count             integer       NOT NULL DEFAULT 1,
     priority_score           numeric(8, 3) GENERATED ALWAYS AS (
         ROUND(
                 ((1.0 + 0.50 * (1.0 - author_trust_score)) / (1.0 + 1.50 * author_trust_score * author_trust_score))
                     * ((ia_score_max * 2.0) + accumulated_report_score),
                 3
         )
         ) STORED,
     status                   varchar(20)   NOT NULL DEFAULT 'pending',
     created_at               bigint        NOT NULL DEFAULT util.now_ms(),
     updated_at               bigint        NOT NULL DEFAULT util.now_ms(),
     CONSTRAINT posts_moderation_pkey PRIMARY KEY (target_type, target_id)
);

/* moderation.stegano_bans — registre borné des identifiants stéganographiques bannis (infraction majeure / DSA Art. 23). */
CREATE TABLE moderation.stegano_bans (
    user_id        bigint NOT NULL,
    stegano_id     text   NOT NULL,
    reason         text   NOT NULL,
    source_post_id bigint,
    email_hash     text,
    phone_hash     text,
    expires_at     bigint,
    created_at     bigint NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT stegano_bans_pkey PRIMARY KEY (user_id)
);

/* moderation.banned_devices — identifiants d'appareils bannis (Firebase Installation ID / hardware tokens) avec expiration RGPD. */
CREATE TABLE moderation.banned_devices (
    device_hash    text   NOT NULL,
    device_type    text   NOT NULL DEFAULT 'firebase_installation_id',
    user_id        bigint NOT NULL,
    reason         text   NOT NULL DEFAULT '',
    expires_at     bigint,
    created_at     bigint NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT banned_devices_pkey PRIMARY KEY (device_hash, device_type)
);

/* moderation.banned_certifications — empreintes HMAC(prestataire, certification_id) liées à des comptes hard-bannis. */
CREATE TABLE moderation.banned_certifications (
    cert_hash      text   NOT NULL,
    user_id        bigint NOT NULL,
    provider       text   NOT NULL DEFAULT '',
    reason         text   NOT NULL DEFAULT '',
    expires_at     bigint,
    created_at     bigint NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT banned_certifications_pkey PRIMARY KEY (cert_hash)
);

/* moderation.legal_holds — gels judiciaires et préservations LCEN art. 6 VI (polymorphique, sans ON DELETE CASCADE). */
CREATE TABLE moderation.legal_holds (
    id                bigint   PRIMARY KEY,
    target_type       smallint NOT NULL,
    target_id         bigint   NOT NULL,
    post_id           bigint,
    reason            text     NOT NULL,
    case_ref          text,
    created_by        bigint   NOT NULL,
    snapshot_json     jsonb,
    vault_media_paths text[],
    expires_at        bigint,
    released_at       bigint,
    created_at        bigint   NOT NULL DEFAULT util.now_ms()
);

/* moderation.visual_search_sessions — sessions de recherche visuelle admin à la demande (Phase 4). */
CREATE TABLE moderation.visual_search_sessions (
    search_id               bigint   PRIMARY KEY,
    admin_user_id           bigint   NOT NULL,
    source_media_id         bigint,
    source_blob_id          bigint,
    source_storage_path     text     NOT NULL,
    source_sha256           char(64) NOT NULL,
    source_pdq_hash         bytea,
    source_orb_feature_path text,
    current_limit           integer  NOT NULL DEFAULT 100,
    status                  smallint NOT NULL DEFAULT 1,
    created_at              bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at              bigint   NOT NULL DEFAULT util.now_ms(),
    expires_at              bigint   NOT NULL
);
/* =============================================================================
   SECTION 4 — PRIMARY KEYS, UNIQUE & FOREIGN KEYS  (unchanged guarantees vs v1)
   Every UNIQUE the workers rely on for ON CONFLICT / idempotency is preserved:
     message_reactions(message_id,user_id) · likes(target_type,target_id,user_id)
     saved(user_id,post_id) · members(conversation_id,user_id) · relations(secondary_id,primary_id)
   ============================================================================= */
-- auth
ALTER TABLE ONLY auth.users          ADD CONSTRAINT users_pkey PRIMARY KEY (id);
ALTER TABLE ONLY auth.users          ADD CONSTRAINT users_username_key UNIQUE (username);
ALTER TABLE ONLY auth.users          ADD CONSTRAINT users_email_key    UNIQUE (email);
ALTER TABLE ONLY auth.users          ADD CONSTRAINT users_phone_key    UNIQUE (phone);
ALTER TABLE ONLY auth.relations      ADD CONSTRAINT relations_pkey PRIMARY KEY (id);
ALTER TABLE ONLY auth.relations      ADD CONSTRAINT relations_secondary_id_primary_id_key UNIQUE (secondary_id, primary_id);
ALTER TABLE ONLY auth.relations      ADD CONSTRAINT relations_primary_id_fkey   FOREIGN KEY (primary_id)   REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY auth.relations      ADD CONSTRAINT relations_secondary_id_fkey FOREIGN KEY (secondary_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY auth.user_settings  ADD CONSTRAINT user_settings_pkey PRIMARY KEY (id);
ALTER TABLE ONLY auth.user_settings  ADD CONSTRAINT user_settings_user_id_key UNIQUE (user_id);
ALTER TABLE ONLY auth.user_settings  ADD CONSTRAINT user_settings_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY auth.sessions       ADD CONSTRAINT sessions_pkey PRIMARY KEY (id);
ALTER TABLE ONLY auth.sessions       ADD CONSTRAINT sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY auth.user_passkeys  ADD CONSTRAINT user_passkeys_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
-- content
ALTER TABLE ONLY content.posts       ADD CONSTRAINT posts_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.posts       ADD CONSTRAINT posts_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.comments    ADD CONSTRAINT comments_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.comments    ADD CONSTRAINT comments_post_id_fkey FOREIGN KEY (post_id) REFERENCES content.posts(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.comments    ADD CONSTRAINT comments_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.media_blobs ADD CONSTRAINT media_blobs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.media_blobs ADD CONSTRAINT media_blobs_sha256_key UNIQUE (sha256);
ALTER TABLE ONLY content.media_visual_index ADD CONSTRAINT media_visual_index_pkey PRIMARY KEY (blob_id);
ALTER TABLE ONLY content.media_visual_index ADD CONSTRAINT media_visual_index_blob_id_fkey FOREIGN KEY (blob_id) REFERENCES content.media_blobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.media       ADD CONSTRAINT media_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.media       ADD CONSTRAINT media_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES auth.users(id) ON DELETE SET NULL;
ALTER TABLE ONLY content.media       ADD CONSTRAINT media_blob_id_fkey FOREIGN KEY (blob_id) REFERENCES content.media_blobs(id) ON DELETE RESTRICT;
ALTER TABLE ONLY content.likes       ADD CONSTRAINT likes_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.likes       ADD CONSTRAINT likes_target_type_target_id_user_id_key UNIQUE (target_type, target_id, user_id);
ALTER TABLE ONLY content.likes       ADD CONSTRAINT likes_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.saved       ADD CONSTRAINT saved_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.saved       ADD CONSTRAINT saved_user_id_post_id_key UNIQUE (user_id, post_id);
ALTER TABLE ONLY content.saved       ADD CONSTRAINT saved_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.saved       ADD CONSTRAINT saved_post_id_fkey FOREIGN KEY (post_id) REFERENCES content.posts(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.reposts     ADD CONSTRAINT reposts_pkey PRIMARY KEY (id);
ALTER TABLE ONLY content.reposts     ADD CONSTRAINT reposts_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY content.reposts     ADD CONSTRAINT reposts_original_post_id_fkey FOREIGN KEY (original_post_id) REFERENCES content.posts(id) ON DELETE CASCADE;
-- messaging
ALTER TABLE ONLY messaging.conversations ADD CONSTRAINT conversations_pkey PRIMARY KEY (id);
ALTER TABLE ONLY messaging.conversations ADD CONSTRAINT conversations_last_message_id_key UNIQUE (last_message_id);
ALTER TABLE ONLY messaging.conversations ADD CONSTRAINT conversations_pin_slot_positive CHECK (pin_slot IS NULL OR (pin_slot > 0 AND pin_slot <= 100));
ALTER TABLE ONLY messaging.conversations ADD CONSTRAINT conversations_community_fields_type_chk CHECK (type = 3 OR (lang IS NULL AND is_partner = false AND pin_slot IS NULL));
ALTER TABLE ONLY messaging.conversations ADD CONSTRAINT conversations_pin_requires_lang_chk CHECK (pin_slot IS NULL OR (lang IS NOT NULL AND btrim(lang) <> ''));
ALTER TABLE ONLY messaging.messages  ADD CONSTRAINT messages_pkey PRIMARY KEY (id);
ALTER TABLE ONLY messaging.messages  ADD CONSTRAINT messages_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES messaging.conversations(id) ON DELETE CASCADE;
ALTER TABLE ONLY messaging.message_reactions ADD CONSTRAINT message_reactions_pkey PRIMARY KEY (id);
ALTER TABLE ONLY messaging.message_reactions ADD CONSTRAINT message_reactions_message_id_user_id_key UNIQUE (message_id, user_id);
ALTER TABLE ONLY messaging.message_reactions ADD CONSTRAINT message_reactions_message_id_fkey FOREIGN KEY (message_id) REFERENCES messaging.messages(id) ON DELETE CASCADE;
ALTER TABLE ONLY messaging.message_reactions ADD CONSTRAINT message_reactions_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY messaging.members   ADD CONSTRAINT members_pkey PRIMARY KEY (id);
ALTER TABLE ONLY messaging.members   ADD CONSTRAINT members_conversation_id_user_id_key UNIQUE (conversation_id, user_id);
ALTER TABLE ONLY messaging.members   ADD CONSTRAINT members_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES messaging.conversations(id) ON DELETE CASCADE;
ALTER TABLE ONLY messaging.members   ADD CONSTRAINT members_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE;
-- moderation (legal_holds is polymorphic with PK on id and deliberately has NO ON DELETE CASCADE FK to content.posts)
ALTER TABLE ONLY moderation.reports      ADD CONSTRAINT reports_pkey PRIMARY KEY (id);
ALTER TABLE ONLY moderation.reports      ADD CONSTRAINT reports_reporter_id_fkey FOREIGN KEY (reporter_id) REFERENCES auth.users(id) ON DELETE SET NULL;

/* =============================================================================
   SECTION 5 — INDEXES
   Each index names the access path it serves. Removed v1 indexes were exact
   duplicates (same leading columns as a UNIQUE/PK or as a new composite).
   ============================================================================= */
-- ---- auth -------------------------------------------------------------------
-- login by email: the lookup is case/space-insensitive, so the index must be on the same expression.
CREATE INDEX idx_users_email_norm ON auth.users (lower(btrim(email)));
-- badge containment (kept from v1; no SQL consumer in the supplied sources -> review §7 flags it for pg_stat check)
CREATE INDEX idx_users_badges ON auth.users USING gin (badges);
-- followers/friends/blocked lists: equality(user,state) + created_at DESC order + covering counterpart id.
CREATE INDEX idx_relations_out ON auth.relations (primary_id,   state, created_at DESC, id DESC) INCLUDE (secondary_id);
CREATE INDEX idx_relations_in  ON auth.relations (secondary_id, state, created_at DESC, id DESC) INCLUDE (primary_id);
-- one session per (user, device)
CREATE UNIQUE INDEX idx_sessions_user_device ON auth.sessions (user_id, firebase_installation_id);
-- per-request auth lookup by device id alone (not covered by the composite above) and by master token (equality only -> hash)
CREATE INDEX idx_sessions_fid          ON auth.sessions (firebase_installation_id, created_at DESC);
CREATE INDEX idx_sessions_master_token ON auth.sessions USING hash (master_token);
--
CREATE INDEX idx_user_passkeys_user_id ON auth.user_passkeys USING btree (user_id, created_at DESC);

-- ---- content ----------------------------------------------------------------
-- profile timeline (keyset on (created_at,id)); live rows only.
CREATE INDEX idx_posts_user_live    ON content.posts (user_id, created_at DESC, id DESC) WHERE visibility >= 0;
-- time-decay windows, recent-posts, global keyset; live rows only.
CREATE INDEX idx_posts_live_created ON content.posts (created_at DESC, id DESC)          WHERE visibility >= 0;
CREATE INDEX idx_posts_lang_vis_created ON content.posts (lang, visibility, created_at DESC, id DESC) WHERE visibility >= 0;
-- hashtag lookups use `col @> ARRAY[tag]` (indexable); `tag = ANY(col)` was not.
CREATE INDEX idx_posts_hashtags          ON content.posts USING gin (hashtags)          WHERE visibility >= 0;
CREATE INDEX idx_posts_indirect_hashtags ON content.posts USING gin (indirect_hashtags) WHERE visibility >= 0;
CREATE INDEX idx_posts_identifiers       ON content.posts USING gin (identifiers);
-- media GC "is this media referenced by a post?" probes
CREATE INDEX idx_posts_media_ids         ON content.posts USING gin (media_ids);
-- full-text search (French config, as in v1 func_search_post_ids_by_text)
CREATE INDEX idx_posts_content_fts       ON content.posts USING gin (to_tsvector('french', content)) WHERE visibility >= 0;
-- GC drivers: soft-deleted posts only (tiny relative to the table)
CREATE INDEX idx_posts_deleted           ON content.posts (id) WHERE visibility < 0;

-- comments: ranking order (score DESC, created_at ASC) + id tie-break for keyset.
CREATE INDEX idx_comments_post_score ON content.comments (post_id, score DESC, created_at ASC, id ASC) WHERE visibility <> -1;
-- likes of an entity (newest first) / likes by a user
CREATE INDEX idx_likes_target_created ON content.likes (target_type, target_id, created_at DESC) INCLUDE (user_id);
CREATE INDEX idx_likes_user           ON content.likes (user_id, target_type, created_at DESC)   INCLUDE (target_id);
-- saved: newest-first pages + reverse lookup (also serves the FK cascade from posts)
CREATE INDEX idx_saved_user_created ON content.saved (user_id, created_at DESC, id DESC);
CREATE INDEX idx_saved_post         ON content.saved (post_id);
-- reposts: active idempotency constraint + profile timeline + post reverse lookup
CREATE UNIQUE INDEX uq_reposts_user_post_active ON content.reposts (user_id, original_post_id) WHERE deleted_at IS NULL;
CREATE INDEX idx_reposts_user_created           ON content.reposts (user_id, created_at DESC, id DESC) WHERE deleted_at IS NULL;
CREATE INDEX idx_reposts_post_active            ON content.reposts (original_post_id) WHERE deleted_at IS NULL;
-- media_blobs: 2-phase GC scan (active=1, pending_delete=2, purging=3)
CREATE INDEX idx_media_blobs_gc   ON content.media_blobs (storage_status, grace_until, purge_claimed_at) WHERE storage_status IN (1, 2, 3);
-- media_visual_index: status/backlog scans & sha256 lookup
CREATE INDEX idx_media_visual_index_status      ON content.media_visual_index (index_status, updated_at ASC);
CREATE INDEX idx_media_visual_index_pdq_pending ON content.media_visual_index (blob_id) WHERE pdq_hash IS NULL AND index_status IN (0, 2);
CREATE INDEX idx_media_visual_index_orb_pending ON content.media_visual_index (blob_id) WHERE orb_feature_path IS NULL AND index_status IN (0, 2);
CREATE INDEX idx_media_visual_index_sha256      ON content.media_visual_index (sha256);
-- media: FK support + 2-phase GC candidate scan (pending_hard_delete=-3, rejected=-2, soft-deleted=-1, pending=0) + quarantine queue index (visibility=2)
CREATE INDEX idx_media_owner        ON content.media (owner_id);
CREATE INDEX idx_media_blob_id      ON content.media (blob_id) WHERE blob_id IS NOT NULL;
CREATE INDEX idx_media_storage_path ON content.media (storage_path) WHERE storage_path IS NOT NULL;
CREATE INDEX idx_media_gc         ON content.media (visibility, updated_at, purge_claimed_at) WHERE visibility IN (-3, -2, -1, 0);
CREATE INDEX idx_media_quarantine ON content.media (created_at ASC, id ASC) WHERE visibility = 2;

-- ---- messaging --------------------------------------------------------------
CREATE INDEX idx_conversations_created      ON messaging.conversations (created_at DESC);
CREATE INDEX idx_conversations_communities  ON messaging.conversations (id) WHERE type = 3 AND state = 0;
CREATE INDEX idx_conversations_active_pub_lang ON messaging.conversations (lang, id) WHERE type = 3 AND state = 0;
CREATE UNIQUE INDEX idx_conversations_active_pub_lang_pin ON messaging.conversations (lang, pin_slot)
    WHERE type = 3 AND state = 0 AND pin_slot IS NOT NULL;
-- history pagination is keyed on the Snowflake id (func_load_message_ids_paginated)
CREATE INDEX idx_messages_conv_id_live  ON messaging.messages (conversation_id, id DESC) WHERE visibility = true;
-- chronological access (unread recount, conversation_summary view)
CREATE INDEX idx_messages_conv_created  ON messaging.messages (conversation_id, created_at DESC);
-- media GC probe: only messages that carry attachments.media_id are indexed
CREATE INDEX idx_messages_media_ref     ON messaging.messages ((attachments -> 'media_id')) WHERE attachments ? 'media_id';
-- reaction GC driver
CREATE INDEX idx_messages_invisible     ON messaging.messages (id) WHERE visibility = false;
CREATE INDEX idx_members_user_conv        ON messaging.members (user_id, conversation_id);
CREATE INDEX idx_members_conv_role_joined ON messaging.members (conversation_id, role, joined_at DESC, id DESC) INCLUDE (user_id, updated_at);
-- muted-member listing: only rows with an active/previous restriction are indexed
CREATE INDEX idx_members_restricted ON messaging.members (conversation_id, ((settings ->> 'restricted_until')::bigint) DESC)
    WHERE (settings ->> 'restricted_until')::bigint > 0;
CREATE INDEX idx_message_reactions_msg_created ON messaging.message_reactions (message_id, created_at DESC, id DESC);
CREATE INDEX idx_message_reactions_user_id     ON messaging.message_reactions (user_id);

-- ---- moderation -------------------------------------------------------------
CREATE INDEX idx_reports_reporter ON moderation.reports (reporter_id);
CREATE INDEX idx_reports_targets  ON moderation.reports USING gin (target_ids);
CREATE INDEX idx_reports_created  ON moderation.reports (created_at);
CREATE INDEX idx_reports_state    ON moderation.reports (state);
CREATE INDEX idx_posts_priority ON moderation.posts_moderation (priority_score DESC, created_at ASC) WHERE status = 'pending';
CREATE INDEX idx_reports_pending_priority ON moderation.reports (importance DESC, created_at ASC) WHERE state = 0;
CREATE UNIQUE INDEX idx_legal_holds_active_target ON moderation.legal_holds (target_type, target_id) WHERE released_at IS NULL;
CREATE INDEX idx_legal_holds_active_post ON moderation.legal_holds (post_id) WHERE released_at IS NULL AND post_id IS NOT NULL;
CREATE INDEX idx_legal_holds_expires ON moderation.legal_holds (expires_at) WHERE released_at IS NULL AND expires_at IS NOT NULL;
CREATE INDEX idx_visual_search_sessions_admin ON moderation.visual_search_sessions (admin_user_id, created_at DESC);
CREATE INDEX idx_stegano_bans_expires ON moderation.stegano_bans (expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_stegano_bans_email_hash ON moderation.stegano_bans (email_hash) WHERE email_hash IS NOT NULL;
CREATE INDEX idx_stegano_bans_phone_hash ON moderation.stegano_bans (phone_hash) WHERE phone_hash IS NOT NULL;
CREATE INDEX idx_banned_devices_user_id ON moderation.banned_devices (user_id);
CREATE INDEX idx_banned_devices_expires ON moderation.banned_devices (expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_banned_certifications_expires ON moderation.banned_certifications (expires_at) WHERE expires_at IS NOT NULL;
/* =============================================================================
   SECTION 6 — ROW-SHAPE VIEWS (internal; single source of the column lists that
   the Go `Scan` calls depend on, so each shape is defined once)
   ============================================================================= */

/* content.posts_l3 — the 24-column shape of calls.go:scanPosts (ORDER IS THE CONTRACT).
   created_at/updated_at are epoch-ms int64 (PostPayload), content is never NULL (Go scans into string). */
CREATE VIEW content.posts_l3 AS
SELECT p.id, p.user_id, COALESCE(p.content, '')::text AS content,
       p.hashtags, p.indirect_hashtags, p.identifiers, p.media_ids,
       p.visibility, p.priority_level, p.location,
       p.created_at, p.updated_at,
       p.like_count, p.comment_count, p.view_count, p.report_count, p.has_media,
       p.vector, p.vector_version,
       p.telemetry_dwell_sum, p.telemetry_dwell_sq, p.telemetry_clicks,
       p.lang, p.repost_count
FROM content.posts p;

/* auth.users_l3 — the 24-column shape scanned by func_load_user.go.
   birthdate is RFC3339 text (Go parses it), the three timestamps are timestamptz (Go scans time.Time/NullTime). */
CREATE OR REPLACE VIEW auth.users_l3 AS
SELECT u.id,
       u.username,
       u.email,
       u.email_verified,
       COALESCE(u.phone, '')::text AS phone,
    u.phone_verified,
       u.password_hash,
       u.first_name,
       u.last_name,
       CASE
           WHEN (u.birthdate IS NULL) THEN NULL::text
           ELSE util.ms_to_rfc3339(u.birthdate)
           END AS birthdate,
       u.sex,
       u.bio,
       u.profile_picture_id,
       u.grade,
       u.location,
       u.school,
       u.work,
       u.badges,
       u.desactivated,
       u.banned,
       u.ban_reason,
       util.ms_to_ts(u.ban_expires_at) AS ban_expires_at,
       util.ms_to_ts(u.created_at)     AS created_at,
       util.ms_to_ts(u.updated_at)     AS updated_at,
       u.two_factor_enabled,
       u.two_factor_method,
       COALESCE(u.totp_secret, '')::text AS totp_secret,
       u.trust_score,
       COALESCE(u.last_infraction_at, 0) AS last_infraction_at
FROM auth.users u;

/* auth.sessions_l3 — the 8 non-secret columns scanned by func_load_session(s).go (secrets are never returned). */
CREATE VIEW auth.sessions_l3 AS
SELECT s.id, s.user_id, s.master_token, s.firebase_installation_id,
       s.device_info, s.ip_history, s.created_at, s.expires_at
FROM auth.sessions s;

/* =============================================================================
   SECTION 7 — FUNCTIONS, by domain
   Conventions: STABLE for reads, schema-qualified references only, LIMIT clamps on
   user-facing pages, keyset functions end in _keyset, jsonb readers end in _json.
   Sentinel 9223372036854775807 = "first page" for DESC keyset cursors.
   ============================================================================= */

/* ---------------------------------------------------------------------------
   7.1 AUTH
   --------------------------------------------------------------------------- */

/* Explicit user lookups — one predicate each, each backed by exactly one index. */
CREATE FUNCTION auth.func_get_user_by_id(p_id bigint) RETURNS SETOF auth.users_l3
LANGUAGE sql STABLE AS $$ SELECT * FROM auth.users_l3 WHERE id = p_id $$;

-- stored usernames are `alphanum` (validated at signup) => btrim(param) preserves v1's TRIM(both sides) semantics
CREATE FUNCTION auth.func_get_user_by_username(p_username text) RETURNS SETOF auth.users_l3
LANGUAGE sql STABLE AS $$ SELECT * FROM auth.users_l3 WHERE username = btrim(p_username) $$;

-- v1 semantics TRIM(LOWER(email)) = TRIM(LOWER(param)); same expression as idx_users_email_norm
CREATE FUNCTION auth.func_get_user_by_email(p_email text) RETURNS SETOF auth.users_l3
LANGUAGE sql STABLE AS $$ SELECT * FROM auth.users_l3 WHERE lower(btrim(email)) = lower(btrim(p_email)) $$;

-- stored phones are E.164 (validated) => equality on users_phone_key; resolved through the PK so the COALESCE in the view is not in the predicate
CREATE FUNCTION auth.func_get_user_by_phone(p_phone text) RETURNS SETOF auth.users_l3
LANGUAGE sql STABLE AS $$
    SELECT v.* FROM auth.users_l3 v WHERE v.id IN (SELECT u.id FROM auth.users u WHERE u.phone = btrim(p_phone))
$$;

/* Explicit session lookups. v1's "fast path" returned LIMIT 1 for a device id while ignoring every other
   filter, although the unique index is (user_id, firebase_installation_id) — i.e. a device shared by two
   accounts returned an arbitrary one. Each lookup below states exactly which key it uses. */
CREATE FUNCTION auth.func_get_session_by_id(p_id bigint) RETURNS SETOF auth.sessions_l3
LANGUAGE sql STABLE AS $$ SELECT * FROM auth.sessions_l3 WHERE id = p_id $$;

CREATE FUNCTION auth.func_get_session_by_user_device(p_user_id bigint, p_firebase_installation_id text)
RETURNS SETOF auth.sessions_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM auth.sessions_l3 WHERE user_id = p_user_id AND firebase_installation_id = p_firebase_installation_id
$$;

CREATE FUNCTION auth.func_get_session_by_master_token(p_master_token text) RETURNS SETOF auth.sessions_l3
LANGUAGE sql STABLE AS $$ SELECT * FROM auth.sessions_l3 WHERE master_token = p_master_token $$;

-- device id alone is NOT unique across users: newest session wins (deterministic, indexed by idx_sessions_fid)
CREATE FUNCTION auth.func_get_latest_session_by_device(p_firebase_installation_id text) RETURNS SETOF auth.sessions_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM auth.sessions_l3 WHERE firebase_installation_id = p_firebase_installation_id
    ORDER BY created_at DESC, id DESC LIMIT 1
$$;

CREATE FUNCTION auth.func_list_sessions_by_user(p_user_id bigint) RETURNS SETOF auth.sessions_l3
LANGUAGE sql STABLE AS $$ SELECT * FROM auth.sessions_l3 WHERE user_id = p_user_id ORDER BY created_at DESC, id DESC $$;

/* Sanitised session list for the client (no tokens). COALESCE(device_info) prevents the empty-bytes
   json.Unmarshal failure in func_load_sessions.go when device_info is NULL. */
CREATE FUNCTION auth.func_get_active_sessions_view(p_user_id bigint)
RETURNS TABLE(id bigint, device_info jsonb, ip_history inet[], created_at bigint, expires_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT s.id, COALESCE(s.device_info, '{}'::jsonb), s.ip_history, s.created_at, s.expires_at
    FROM auth.sessions s WHERE s.user_id = p_user_id ORDER BY s.created_at DESC, s.id DESC
$$;

/* Settings. telemetry_timestamp is NULL until the first telemetry sync; Go scans it into int64, so NULL -> 0. */
CREATE FUNCTION auth.func_get_user_settings(p_user_id bigint)
RETURNS TABLE(id bigint, user_id bigint, privacy jsonb, notifications jsonb, display_and_content jsonb,
              telemetry_vector real[], telemetry_tags text[], telemetry_timestamp bigint, telemetry_lang_weights jsonb)
LANGUAGE sql STABLE AS $$
    SELECT s.id, s.user_id, s.privacy, s.notifications, s.display_and_content,
           s.telemetry_vector, s.telemetry_tags, COALESCE(s.telemetry_timestamp, 0),
           COALESCE(s.telemetry_lang_weights, '{}'::jsonb)
    FROM auth.user_settings s WHERE s.user_id = p_user_id
$$;

/* Relation state of the directed edge caller -> target; 0 when absent. */
CREATE FUNCTION auth.func_get_relation_state(p_caller_id bigint, p_target_id bigint) RETURNS integer
LANGUAGE sql STABLE AS $$
    SELECT COALESCE((SELECT r.state::integer FROM auth.relations r
                     WHERE r.primary_id = p_caller_id AND r.secondary_id = p_target_id), 0)
$$;

/* Followers/friends (incoming) or blocked/following (outgoing), newest first. Branches (not UNION) so each
   one can stream an ordered index scan (idx_relations_in / idx_relations_out) and stop at LIMIT. */
CREATE FUNCTION auth.func_load_relations_paginated_by_direction(
    p_user_id bigint, p_state smallint, p_direction text, p_limit integer, p_offset integer)
RETURNS TABLE(matched_id bigint)
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF p_direction = 'incoming' THEN
        RETURN QUERY SELECT r.primary_id FROM auth.relations r
                     WHERE r.secondary_id = p_user_id AND r.state = p_state
                     ORDER BY r.created_at DESC, r.id DESC
                     LIMIT LEAST(GREATEST(p_limit, 1), 200) OFFSET GREATEST(p_offset, 0);
    ELSE
        RETURN QUERY SELECT r.secondary_id FROM auth.relations r
                     WHERE r.primary_id = p_user_id AND r.state = p_state
                     ORDER BY r.created_at DESC, r.id DESC
                     LIMIT LEAST(GREATEST(p_limit, 1), 200) OFFSET GREATEST(p_offset, 0);
    END IF;
END;
$$;

/* Keyset variant. Cursor = (created_at, relation_id) of the LAST row of the previous page (NULLs = first page). */
CREATE FUNCTION auth.func_load_relations_keyset(
    p_user_id bigint, p_state smallint, p_direction text,
    p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE(matched_id bigint, relation_id bigint, created_at bigint)
LANGUAGE plpgsql STABLE AS $$
DECLARE
    c_ts bigint := COALESCE(p_before_created_at, 9223372036854775807);
    c_id bigint := COALESCE(p_before_id,         9223372036854775807);
    n    integer := LEAST(GREATEST(p_limit, 1), 100);
BEGIN
    IF p_direction = 'incoming' THEN
        RETURN QUERY SELECT r.primary_id, r.id, r.created_at FROM auth.relations r
                     WHERE r.secondary_id = p_user_id AND r.state = p_state AND (r.created_at, r.id) < (c_ts, c_id)
                     ORDER BY r.created_at DESC, r.id DESC LIMIT n;
    ELSE
        RETURN QUERY SELECT r.secondary_id, r.id, r.created_at FROM auth.relations r
                     WHERE r.primary_id = p_user_id AND r.state = p_state AND (r.created_at, r.id) < (c_ts, c_id)
                     ORDER BY r.created_at DESC, r.id DESC LIMIT n;
    END IF;
END;
$$;

/* Followed/friended ids with state (1 follower, 2 friend) — covered by idx_relations_out. */
CREATE FUNCTION auth.func_load_addable_relations(p_user_id bigint) RETURNS TABLE(target_id bigint, state smallint)
LANGUAGE sql STABLE AS $$
    SELECT r.secondary_id, r.state FROM auth.relations r WHERE r.primary_id = p_user_id AND r.state IN (1, 2)
$$;

/* Cold-start seeders. v1 func_load_relations_paginated declared 4 columns but SELECTed 3 (always failed). */
CREATE FUNCTION auth.func_load_relations_paginated(p_limit integer, p_offset integer)
RETURNS TABLE(primary_id bigint, secondary_id bigint, state smallint, created_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT r.primary_id, r.secondary_id, r.state, util.ms_to_ts(r.created_at)
    FROM auth.relations r WHERE r.state <> 0 ORDER BY r.id LIMIT p_limit OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION auth.func_load_relations_seed_keyset(p_after_id bigint DEFAULT 0, p_limit integer DEFAULT 5000)
RETURNS TABLE(id bigint, primary_id bigint, secondary_id bigint, state smallint, created_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.primary_id, r.secondary_id, r.state, util.ms_to_ts(r.created_at)
    FROM auth.relations r WHERE r.id > COALESCE(p_after_id, 0) AND r.state <> 0 ORDER BY r.id LIMIT LEAST(GREATEST(p_limit, 1), 50000)
$$;

/* User-lite seeder (inclut désormais trust_score pour le Speed Cache L1). */
CREATE FUNCTION auth.func_load_users_paginated(p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, username text, first_name text, last_name text, profile_picture_id bigint, bio text,
              grade smallint, trust_score double precision, conversation_permission smallint,
              add_group_permission smallint, hide_connections smallint)
LANGUAGE sql STABLE AS $$
    SELECT  u.id, u.username, u.first_name, u.last_name, u.profile_picture_id, u.bio, u.grade, u.trust_score,
            COALESCE((s.privacy ->> 'conversation_permission')::smallint, 0::smallint),
            COALESCE((s.privacy ->> 'add_group_permission')::smallint,   0::smallint),
            COALESCE((s.privacy ->> 'hide_connections')::smallint,       0::smallint)
    FROM auth.users u LEFT JOIN auth.user_settings s ON s.user_id = u.id
    ORDER BY u.id LIMIT p_limit OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION auth.func_load_users_keyset(p_after_id bigint DEFAULT 0, p_limit integer DEFAULT 5000)
RETURNS TABLE(id bigint, username text, first_name text, last_name text, profile_picture_id bigint, bio text,
              grade smallint, trust_score double precision, conversation_permission smallint,
              add_group_permission smallint, hide_connections smallint)
LANGUAGE sql STABLE AS $$
    SELECT u.id, u.username, u.first_name, u.last_name, u.profile_picture_id, u.bio, u.grade, u.trust_score,
           COALESCE((s.privacy ->> 'conversation_permission')::smallint, 0::smallint),
           COALESCE((s.privacy ->> 'add_group_permission')::smallint,   0::smallint),
           COALESCE((s.privacy ->> 'hide_connections')::smallint,       0::smallint)
    FROM auth.users u LEFT JOIN auth.user_settings s ON s.user_id = u.id
    WHERE u.id > COALESCE(p_after_id, 0) ORDER BY u.id LIMIT LEAST(GREATEST(p_limit, 1), 50000)
$$;

/* Mise à jour atomique par lot des Trust Scores et récompense mensuelle (+0.02). */
CREATE FUNCTION auth.func_apply_trust_score_delta(p_user_id bigint, p_delta double precision, p_is_infraction boolean,
                                                  p_is_major_ban boolean, p_ban_reason text DEFAULT NULL)
RETURNS TABLE(new_score double precision, is_banned boolean)
LANGUAGE plpgsql AS $$
DECLARE
v_score  double precision;
    v_banned boolean;
    v_now    bigint := util.now_ms();
BEGIN
    IF p_is_major_ban THEN
        UPDATE auth.users u
        SET trust_score        = 0.00,
            banned             = true,
            ban_reason         = COALESCE(p_ban_reason, 'Infraction majeure confirmée'),
            last_infraction_at = v_now,
            updated_at         = v_now
        WHERE u.id = p_user_id
            RETURNING u.trust_score, u.banned INTO v_score, v_banned;
    ELSE
        -- NL-10 : ne jamais ré-augmenter le trust_score d'un utilisateur déjà banni via un événement positif en file.
        UPDATE auth.users u
        SET trust_score        = LEAST(1.00, GREATEST(0.00, u.trust_score + p_delta)),
            banned             = CASE WHEN LEAST(1.00, GREATEST(0.00, u.trust_score + p_delta)) <= 0.00 THEN true ELSE u.banned END,
            ban_reason         = CASE WHEN LEAST(1.00, GREATEST(0.00, u.trust_score + p_delta)) <= 0.00 THEN COALESCE(p_ban_reason, 'Trust Score tombé à 0.00') ELSE u.ban_reason END,
            last_infraction_at = CASE WHEN p_is_infraction THEN v_now ELSE u.last_infraction_at END,
            updated_at         = v_now
        WHERE u.id = p_user_id AND u.banned = false
            RETURNING u.trust_score, u.banned INTO v_score, v_banned;
        IF NOT FOUND THEN
            SELECT u.trust_score, u.banned INTO v_score, v_banned FROM auth.users u WHERE u.id = p_user_id;
        END IF;
    END IF;
RETURN QUERY SELECT COALESCE(v_score, 0.00), COALESCE(v_banned, false);
END;
$$;

/* Cron mensuel : +0.02 pour tous les utilisateurs actifs non bannis sans infraction depuis >= 30 jours. */
CREATE FUNCTION auth.func_increment_monthly_trust_scores()
RETURNS TABLE(user_id bigint, new_trust_score double precision)
LANGUAGE sql AS $$
    UPDATE auth.users u
    SET trust_score = LEAST(1.00, u.trust_score + 0.02),
        updated_at  = util.now_ms()
    WHERE u.banned = false
      AND u.desactivated = false
      AND u.trust_score > 0.00
      AND u.trust_score < 1.00
      AND u.created_at <= util.now_ms() - (30::bigint * 86400000)
      AND (u.last_infraction_at IS NULL OR u.last_infraction_at <= util.now_ms() - (30::bigint * 86400000))
        RETURNING u.id, u.trust_score
$$;

/* Cuckoo-filter warm-up (username/email/phone of every user). */
CREATE FUNCTION auth.func_load_all_user_identifiers() RETURNS TABLE(username text, email text, phone text)
LANGUAGE sql STABLE AS $$ SELECT u.username, u.email, u.phone FROM auth.users u $$;

/*  */
CREATE FUNCTION auth.func_get_user_passkeys(p_user_id bigint)
    RETURNS TABLE(
                     id bigint, user_id bigint, credential_id text, public_key bytea,
                     attestation_type text, aaguid bytea, sign_count bigint,
                     device_name text, transports text[], created_at bigint, updated_at bigint
                 )
    LANGUAGE sql STABLE AS $$
SELECT p.id, p.user_id, p.credential_id, p.public_key,
       p.attestation_type, p.aaguid, p.sign_count,
       p.device_name, p.transports, p.created_at, p.updated_at
FROM auth.user_passkeys p
WHERE p.user_id = p_user_id
ORDER BY p.created_at DESC, p.id DESC
$$;

/* NL-9: Distinct user IDs owning >= 1 passkey for Tier 1 Core passkey:users_with_passkeys SET warm-up. */
CREATE FUNCTION auth.func_load_passkey_user_ids_paginated(p_limit integer, p_offset integer)
RETURNS TABLE(user_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT DISTINCT p.user_id
    FROM auth.user_passkeys p
    ORDER BY p.user_id
    LIMIT GREATEST(p_limit, 1) OFFSET GREATEST(p_offset, 0)
$$;

/*  */
CREATE FUNCTION auth.func_get_passkey_by_credential_id(p_credential_id text)
    RETURNS TABLE(
                     id bigint, user_id bigint, credential_id text, public_key bytea,
                     attestation_type text, aaguid bytea, sign_count bigint,
                     device_name text, transports text[], created_at bigint, updated_at bigint
                 )
    LANGUAGE sql STABLE AS $$
SELECT p.id, p.user_id, p.credential_id, p.public_key,
       p.attestation_type, p.aaguid, p.sign_count,
       p.device_name, p.transports, p.created_at, p.updated_at
FROM auth.user_passkeys p
WHERE p.credential_id = btrim(p_credential_id)
$$;

/* ---------------------------------------------------------------------------
   7.2 CONTENT — posts
   All post readers return content.posts_l3 (22 columns, epoch-ms timestamps, report_count INCLUDED).
   v1 problems fixed here: (a) func_load_user_posts / _paginated / _recent returned 21 columns while
   scanPosts scans 22 -> every row skipped silently; (b) `visibility != 2` hid friends-only posts.
   --------------------------------------------------------------------------- */

-- Explicit batch hydration by id (getPostWithFallback). Live rows of ANY visibility class (0/1/2).
CREATE FUNCTION content.func_get_posts_by_ids(p_post_ids bigint[]) RETURNS SETOF content.posts_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM content.posts_l3 v
    WHERE v.id = ANY(p_post_ids) AND v.visibility >= 0
    ORDER BY v.created_at DESC, v.id DESC
$$;

-- Profile timeline, OFFSET form (kept for the current repository signature) and keyset form.
CREATE FUNCTION content.func_load_user_posts(p_user_id bigint, p_limit integer, p_offset integer)
RETURNS SETOF content.posts_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM content.posts_l3 v WHERE v.user_id = p_user_id AND v.visibility >= 0
    ORDER BY v.created_at DESC, v.id DESC
    LIMIT LEAST(GREATEST(p_limit, 1), 200) OFFSET GREATEST(p_offset, 0)
$$;

-- Cursor = (created_at, id) of the last row of the previous page; NULL/NULL = first page.
CREATE FUNCTION content.func_load_user_posts_keyset(
    p_user_id bigint, p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS SETOF content.posts_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM content.posts_l3 v
    WHERE v.user_id = p_user_id AND v.visibility >= 0
      AND (v.created_at, v.id) < (COALESCE(p_before_created_at, 9223372036854775807), COALESCE(p_before_id, 9223372036854775807))
    ORDER BY v.created_at DESC, v.id DESC
    LIMIT LEAST(GREATEST(p_limit, 1), 100)
$$;

-- Global post walker used by cold-start seeders (no clamp: operator-driven batch sizes).
CREATE FUNCTION content.func_load_posts_paginated(p_limit integer, p_offset integer) RETURNS SETOF content.posts_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM content.posts_l3 v WHERE v.visibility >= 0
    ORDER BY v.created_at DESC, v.id DESC LIMIT p_limit OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION content.func_load_posts_keyset(
    p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 1000)
RETURNS SETOF content.posts_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM content.posts_l3 v
    WHERE v.visibility >= 0
      AND (v.created_at, v.id) < (COALESCE(p_before_created_at, 9223372036854775807), COALESCE(p_before_id, 9223372036854775807))
    ORDER BY v.created_at DESC, v.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 50000)
$$;

CREATE FUNCTION content.func_load_recent_posts(p_days integer) RETURNS SETOF content.posts_l3
LANGUAGE sql STABLE AS $$
    SELECT * FROM content.posts_l3 v
    WHERE v.visibility >= 0 AND v.created_at >= util.now_ms() - (p_days::bigint * 86400000)
    ORDER BY v.created_at DESC, v.id DESC
$$;

/* Time-decay worker (runs every 2 min .. 6 h over 4 age tiers). Window is [now-max, now-min].
   Go scans created_at into time.Time, hence timestamptz on output. Served by idx_posts_live_created. */
CREATE FUNCTION content.func_load_posts_for_time_decay(p_min_age interval, p_max_age interval)
RETURNS TABLE(id bigint, like_count integer, comment_count integer, view_count integer, has_media boolean,
              created_at timestamptz, hashtags text[], indirect_hashtags text[], visibility smallint,
              priority_level smallint, report_count integer, lang smallint, media_count integer, user_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id, p.like_count, p.comment_count, p.view_count, p.has_media, util.ms_to_ts(p.created_at),
           p.hashtags, p.indirect_hashtags, p.visibility, p.priority_level, p.report_count,
           p.lang, COALESCE(cardinality(p.media_ids), 0)::integer AS media_count, p.user_id
    FROM content.posts p
    WHERE p.visibility = 0
      AND p.created_at <= util.ts_to_ms(pg_catalog.now() - p_min_age)
      AND p.created_at >  util.ts_to_ms(pg_catalog.now() - p_max_age)
$$;

/* Markov-graph seeding, chronological. Condition now equals the live path (handleGraphUpdate):
   direct + indirect tags >= 2. v1 required `direct > 1 OR indirect > 0` and, as written twice with different
   return types, failed to load at all. Unbounded by design (one pass at start-up). */
CREATE FUNCTION content.func_load_posts_for_graph_seeding()
RETURNS TABLE(id bigint, hashtags text[], indirect_hashtags text[], created_at timestamptz, lang smallint)
LANGUAGE sql STABLE AS $$
    SELECT p.id, p.hashtags, p.indirect_hashtags, util.ms_to_ts(p.created_at), p.lang
    FROM content.posts p
    WHERE p.visibility = 0
      AND COALESCE(cardinality(p.hashtags), 0) + COALESCE(cardinality(p.indirect_hashtags), 0) > 1
    ORDER BY p.created_at ASC, p.id ASC
$$;

CREATE FUNCTION content.func_load_timeline_seed_paginated(p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, user_id bigint, created_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT p.id, p.user_id, util.ms_to_ts(p.created_at) FROM content.posts p
    WHERE p.visibility >= 0 ORDER BY p.created_at DESC, p.id DESC LIMIT p_limit OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION content.func_load_timeline_seed_keyset(
    p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 5000)
RETURNS TABLE(id bigint, user_id bigint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id, p.user_id, p.created_at FROM content.posts p
    WHERE p.visibility >= 0
      AND (p.created_at, p.id) < (COALESCE(p_before_created_at, 9223372036854775807), COALESCE(p_before_id, 9223372036854775807))
    ORDER BY p.created_at DESC, p.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 50000)
$$;

/* ---------------------------------------------------------------------------
   7.2b CONTENT — tag / user / text / ranked search
   `col @> ARRAY[tag]` is GIN-indexable; v1's `tag = ANY(col)` forced a scan (measured in review §11).
   Sorted-by-counter searches stay OFFSET-based: their sort keys mutate between requests, so a keyset
   cursor would not be stable either (review §8).
   --------------------------------------------------------------------------- */
CREATE FUNCTION content.func_load_post_ids_by_tag_paginated(p_tag text, p_offset integer, p_limit integer, p_lang smallint DEFAULT NULL)
RETURNS TABLE(id bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id FROM content.posts p
    WHERE (p.hashtags @> ARRAY[p_tag] OR p.indirect_hashtags @> ARRAY[p_tag])
      AND p.visibility = 0
      AND (p_lang IS NULL OR p.lang = p_lang)
    ORDER BY p.created_at DESC, p.id DESC OFFSET GREATEST(p_offset, 0) LIMIT LEAST(GREATEST(p_limit, 1), 200)
$$;

CREATE FUNCTION content.func_load_ranked_post_ids_paginated(p_order_mode smallint, p_offset integer, p_limit integer, p_lang smallint DEFAULT NULL)
RETURNS TABLE(id bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id FROM content.posts p
    WHERE p.visibility = 0
      AND (p_lang IS NULL OR p.lang = p_lang)
    ORDER BY CASE WHEN p_order_mode = 0 THEN p.view_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 1 THEN p.like_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 2 THEN p.comment_count END DESC NULLS LAST,
             CASE WHEN p_order_mode = 3 THEN p.created_at    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 4 THEN p.created_at    END ASC  NULLS LAST,
             p.id DESC
    OFFSET GREATEST(p_offset, 0) LIMIT LEAST(GREATEST(p_limit, 1), 200)
$$;

CREATE FUNCTION content.func_load_post_ids_by_tag_keyset(
    p_tag text, p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE(id bigint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id, p.created_at FROM content.posts p
    WHERE (p.hashtags @> ARRAY[p_tag] OR p.indirect_hashtags @> ARRAY[p_tag]) AND p.visibility = 0
      AND (p.created_at, p.id) < (COALESCE(p_before_created_at, 9223372036854775807), COALESCE(p_before_id, 9223372036854775807))
    ORDER BY p.created_at DESC, p.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 100)
$$;

-- order modes: 0 views, 1 likes, 2 comments, 3 recent, 4 oldest
CREATE FUNCTION content.func_search_post_ids_by_tag(p_tag text, p_order_mode smallint, p_offset integer, p_limit integer, p_lang smallint DEFAULT NULL)
RETURNS TABLE(id bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id FROM content.posts p
    WHERE (p.hashtags @> ARRAY[p_tag] OR p.indirect_hashtags @> ARRAY[p_tag])
      AND p.visibility = 0
      AND (p_lang IS NULL OR p.lang = p_lang)
    ORDER BY CASE WHEN p_order_mode = 0 THEN p.view_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 1 THEN p.like_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 2 THEN p.comment_count END DESC NULLS LAST,
             CASE WHEN p_order_mode = 3 THEN p.created_at    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 4 THEN p.created_at    END ASC  NULLS LAST,
             p.id DESC
    OFFSET GREATEST(p_offset, 0) LIMIT LEAST(GREATEST(p_limit, 1), 200)
$$;

CREATE FUNCTION content.func_search_post_ids_by_users(p_user_ids bigint[], p_order_mode smallint, p_offset integer, p_limit integer)
RETURNS TABLE(id bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id FROM content.posts p
    WHERE p.user_id = ANY(p_user_ids) AND p.visibility >= 0
    ORDER BY CASE WHEN p_order_mode = 0 THEN p.view_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 1 THEN p.like_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 2 THEN p.comment_count END DESC NULLS LAST,
             CASE WHEN p_order_mode = 3 THEN p.created_at    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 4 THEN p.created_at    END ASC  NULLS LAST,
             p.id DESC
    OFFSET GREATEST(p_offset, 0) LIMIT LEAST(GREATEST(p_limit, 1), 200)
$$;

-- Go passes the order mode as ::integer here (see func_search_post_by_text.go); signature kept.
CREATE FUNCTION content.func_search_post_ids_by_text(p_query text, p_order_mode integer, p_offset integer, p_limit integer)
RETURNS TABLE(id bigint)
LANGUAGE sql STABLE AS $$
    SELECT p.id FROM content.posts p
    WHERE to_tsvector('french', p.content) @@ plainto_tsquery('french', p_query) AND p.visibility >= 0
    ORDER BY CASE WHEN p_order_mode = 0 THEN p.view_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 1 THEN p.like_count    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 2 THEN p.comment_count END DESC NULLS LAST,
             CASE WHEN p_order_mode = 3 THEN p.created_at    END DESC NULLS LAST,
             CASE WHEN p_order_mode = 4 THEN p.created_at    END ASC  NULLS LAST,
             p.id DESC
    OFFSET GREATEST(p_offset, 0) LIMIT LEAST(GREATEST(p_limit, 1), 200)
$$;

/* ---------------------------------------------------------------------------
   7.3 CONTENT — comments (timestamps stay timestamptz; Go scans them into string)
   --------------------------------------------------------------------------- */
CREATE FUNCTION content.func_get_comment(p_comment_id bigint)
RETURNS TABLE(id bigint, post_id bigint, user_id bigint, content text, visibility integer, like_count integer,
              score integer, created_at timestamptz, updated_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at
    FROM content.comments c WHERE c.id = p_comment_id
$$;

-- Ranking order score DESC, created_at ASC (+ id tie-break). Served by idx_comments_post_score.
CREATE FUNCTION content.func_load_comments_paginated(p_post_id bigint, p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, post_id bigint, user_id bigint, content text, visibility integer, like_count integer,
              score integer, created_at timestamptz, updated_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at
    FROM content.comments c WHERE c.post_id = p_post_id AND c.visibility <> -1
    ORDER BY c.score DESC, c.created_at ASC, c.id ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

/* Keyset: cursor = (score, created_at, id) of the last returned comment; all three NULL = first page.
   Mixed sort directions cannot use a row comparison, so the continuation predicate is expanded. */
CREATE FUNCTION content.func_load_comments_keyset(
    p_post_id bigint, p_after_score integer DEFAULT NULL, p_after_created_at timestamptz DEFAULT NULL,
    p_after_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE(id bigint, post_id bigint, user_id bigint, content text, visibility integer, like_count integer,
              score integer, created_at timestamptz, updated_at timestamptz)
LANGUAGE plpgsql STABLE AS $$
DECLARE n integer := LEAST(GREATEST(p_limit, 1), 100);
BEGIN
    IF p_after_id IS NULL THEN
        RETURN QUERY SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at
                     FROM content.comments c WHERE c.post_id = p_post_id AND c.visibility <> -1
                     ORDER BY c.score DESC, c.created_at ASC, c.id ASC LIMIT n;
    ELSE
        RETURN QUERY SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at
                     FROM content.comments c
                     WHERE c.post_id = p_post_id AND c.visibility <> -1
                       AND (c.score < p_after_score
                            OR (c.score = p_after_score AND c.created_at > p_after_created_at)
                            OR (c.score = p_after_score AND c.created_at = p_after_created_at AND c.id > p_after_id))
                     ORDER BY c.score DESC, c.created_at ASC, c.id ASC LIMIT n;
    END IF;
END;
$$;

CREATE FUNCTION content.func_load_top_comments_by_posts_batch(p_post_ids bigint[], p_limit integer DEFAULT 50)
RETURNS TABLE(id bigint, post_id bigint, user_id bigint, content text, visibility integer, like_count integer,
              score integer, created_at timestamptz, updated_at timestamptz)
LANGUAGE sql STABLE AS $$
    WITH ranked AS (
        SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at,
               ROW_NUMBER() OVER (PARTITION BY c.post_id ORDER BY c.score DESC, c.created_at ASC, c.id ASC) AS rn
        FROM content.comments c
        WHERE c.post_id = ANY(p_post_ids) AND c.visibility <> -1
    )
    SELECT r.id, r.post_id, r.user_id, r.content, r.visibility, r.like_count, r.score, r.created_at, r.updated_at
    FROM ranked r
    WHERE r.rn <= LEAST(GREATEST(p_limit, 1), 100)
    ORDER BY r.post_id ASC, r.rn ASC
$$;

CREATE FUNCTION content.func_increment_comment_metrics(p_comment_id bigint, p_delta integer) RETURNS void
LANGUAGE sql AS $$
    UPDATE content.comments SET like_count = GREATEST(0, like_count + p_delta), score = score + p_delta WHERE id = p_comment_id
$$;

/* ---------------------------------------------------------------------------
   7.4 CONTENT — likes (explicit readers; the catch-all func_load_likes stays in SECTION 9)
   Returned columns/types are those scanned by func_load_likes.go (created_at stays timestamptz).
   --------------------------------------------------------------------------- */
CREATE FUNCTION content.func_get_like(p_target_type smallint, p_target_id bigint, p_user_id bigint)
RETURNS TABLE(id bigint, target_type smallint, target_id bigint, user_id bigint, created_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT l.id, l.target_type, l.target_id, l.user_id, l.created_at FROM content.likes l
    WHERE l.target_type = p_target_type AND l.target_id = p_target_id AND l.user_id = p_user_id
$$;

CREATE FUNCTION content.func_list_likes_by_target(p_target_type smallint, p_target_id bigint, p_limit integer DEFAULT 100)
RETURNS TABLE(id bigint, target_type smallint, target_id bigint, user_id bigint, created_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT l.id, l.target_type, l.target_id, l.user_id, l.created_at FROM content.likes l
    WHERE l.target_type = p_target_type AND l.target_id = p_target_id
    ORDER BY l.created_at DESC LIMIT LEAST(GREATEST(p_limit, 1), 500)
$$;

CREATE FUNCTION content.func_list_likes_by_user(p_user_id bigint, p_target_type smallint, p_limit integer DEFAULT 100)
RETURNS TABLE(id bigint, target_type smallint, target_id bigint, user_id bigint, created_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT l.id, l.target_type, l.target_id, l.user_id, l.created_at FROM content.likes l
    WHERE l.user_id = p_user_id AND l.target_type = p_target_type
    ORDER BY l.created_at DESC LIMIT LEAST(GREATEST(p_limit, 1), 500)
$$;

CREATE FUNCTION content.func_check_user_likes_batch(p_target_type smallint, p_user_id bigint, p_target_ids bigint[])
RETURNS TABLE(target_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT l.target_id
    FROM content.likes l
    WHERE l.target_type = p_target_type
      AND l.user_id = p_user_id
      AND l.target_id = ANY(p_target_ids)
$$;

/* ---------------------------------------------------------------------------
   7.5 CONTENT — media & physical media_blobs
   --------------------------------------------------------------------------- */
-- name kept from v1 (content.get_media). blob_id NULL -> 0 and storage_path NULL -> '' for non-pointer Go Scans.
CREATE FUNCTION content.get_media(p_media_id bigint)
RETURNS TABLE(id bigint, owner_id bigint, blob_id bigint, storage_path text, visibility smallint, ia_score double precision,
              created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.owner_id, COALESCE(m.blob_id, 0)::bigint, COALESCE(m.storage_path, ''), m.visibility, COALESCE(m.ia_score, 0.0), m.created_at, m.updated_at
    FROM content.media m
    WHERE m.id = p_media_id
$$;

CREATE FUNCTION content.func_load_media_batch(p_media_ids bigint[])
RETURNS TABLE(id bigint, owner_id bigint, blob_id bigint, storage_path text, visibility smallint, ia_score double precision,
              created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.owner_id, COALESCE(m.blob_id, 0)::bigint, COALESCE(m.storage_path, ''), m.visibility, COALESCE(m.ia_score, 0.0), m.created_at, m.updated_at
    FROM content.media m
    WHERE m.id = ANY(p_media_ids)
$$;

CREATE FUNCTION content.func_get_media_blob_by_id(p_blob_id bigint)
RETURNS TABLE(id bigint, sha256 text, storage_path text, size_bytes bigint, format text,
              width integer, height integer, storage_status smallint, ref_count bigint,
              grace_until bigint, purge_claimed_at bigint, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT b.id, trim(b.sha256)::text, b.storage_path, b.size_bytes, b.format,
           b.width, b.height, b.storage_status, b.ref_count,
           COALESCE(b.grace_until, 0)::bigint, COALESCE(b.purge_claimed_at, 0)::bigint,
           b.created_at, b.updated_at
    FROM content.media_blobs b
    WHERE b.id = p_blob_id
$$;

CREATE FUNCTION content.func_get_media_blob_by_sha256(p_sha256 text)
RETURNS TABLE(id bigint, sha256 text, storage_path text, size_bytes bigint, format text,
              width integer, height integer, storage_status smallint, ref_count bigint,
              grace_until bigint, purge_claimed_at bigint, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT b.id, trim(b.sha256)::text, b.storage_path, b.size_bytes, b.format,
           b.width, b.height, b.storage_status, b.ref_count,
           COALESCE(b.grace_until, 0)::bigint, COALESCE(b.purge_claimed_at, 0)::bigint,
           b.created_at, b.updated_at
    FROM content.media_blobs b
    WHERE b.sha256 = lower(trim(p_sha256))::char(64)
$$;

-- Atomic, concurrency-safe blob resolution/creation by SHA-256.
-- Always returns the single canonical blob id across concurrent uploaders and reactivates
-- any blob previously marked pending_delete (2) or purging (3) back to active (1).
CREATE FUNCTION content.func_resolve_or_create_media_blob(
    p_id           bigint,
    p_sha256       text,
    p_storage_path text,
    p_size_bytes   bigint,
    p_format       text,
    p_width        integer,
    p_height       integer,
    p_now_ms       bigint
) RETURNS TABLE(
    id                  bigint,
    sha256              text,
    storage_path        text,
    size_bytes          bigint,
    format              text,
    width               integer,
    height              integer,
    storage_status      smallint,
    ref_count           bigint,
    grace_until         bigint,
    purge_claimed_at    bigint,
    created_at          bigint,
    updated_at          bigint,
    was_created         boolean,
    prev_storage_status smallint
)
LANGUAGE plpgsql AS $$
DECLARE
    v_sha        char(64) := lower(trim(p_sha256))::char(64);
    v_row        content.media_blobs%ROWTYPE;
    v_prev_stat  smallint := 0;
BEGIN
    INSERT INTO content.media_blobs (
        id, sha256, storage_path, size_bytes, format, width, height,
        storage_status, ref_count, grace_until, purge_claimed_at, created_at, updated_at
    ) VALUES (
        p_id, v_sha, p_storage_path, p_size_bytes, p_format, p_width, p_height,
        1, 1, NULL, NULL, p_now_ms, p_now_ms
    )
    ON CONFLICT (sha256) DO NOTHING
    RETURNING * INTO v_row;

    IF FOUND THEN
        RETURN QUERY
        SELECT v_row.id, trim(v_row.sha256)::text, v_row.storage_path, v_row.size_bytes, v_row.format,
               v_row.width, v_row.height, v_row.storage_status, v_row.ref_count,
               COALESCE(v_row.grace_until, 0)::bigint, COALESCE(v_row.purge_claimed_at, 0)::bigint,
               v_row.created_at, v_row.updated_at, true, 0::smallint;
        RETURN;
    END IF;

    SELECT b.* INTO v_row
    FROM content.media_blobs b
    WHERE b.sha256 = v_sha
    FOR UPDATE;

    v_prev_stat := v_row.storage_status;

    UPDATE content.media_blobs b
    SET storage_status   = 1,
        grace_until      = NULL,
        purge_claimed_at = NULL,
        ref_count        = b.ref_count + 1,
        updated_at       = GREATEST(b.updated_at, p_now_ms)
    WHERE b.id = v_row.id
    RETURNING * INTO v_row;

    RETURN QUERY
    SELECT v_row.id, trim(v_row.sha256)::text, v_row.storage_path, v_row.size_bytes, v_row.format,
           v_row.width, v_row.height, v_row.storage_status, v_row.ref_count,
           COALESCE(v_row.grace_until, 0)::bigint, COALESCE(v_row.purge_claimed_at, 0)::bigint,
           v_row.created_at, v_row.updated_at, false, v_prev_stat;
END;
$$;

-- Idempotent Write-Behind upsert for content.media_blobs (postgres_batch.go / DLQ replay).
CREATE FUNCTION content.func_upsert_media_blob(
    p_id             bigint,
    p_sha256         text,
    p_storage_path   text,
    p_size_bytes     bigint,
    p_format         text,
    p_width          integer,
    p_height         integer,
    p_storage_status smallint,
    p_ref_count      bigint,
    p_grace_until    bigint,
    p_created_at     bigint,
    p_updated_at     bigint
) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO content.media_blobs (
        id, sha256, storage_path, size_bytes, format, width, height,
        storage_status, ref_count, grace_until, created_at, updated_at
    ) VALUES (
        p_id, lower(trim(p_sha256))::char(64), p_storage_path, p_size_bytes, p_format, p_width, p_height,
        p_storage_status, GREATEST(p_ref_count, 0), NULLIF(p_grace_until, 0), p_created_at, p_updated_at
    )
    ON CONFLICT (sha256) DO UPDATE SET
        storage_status   = CASE WHEN EXCLUDED.storage_status = 1 THEN 1 ELSE content.media_blobs.storage_status END,
        grace_until      = CASE WHEN EXCLUDED.storage_status = 1 THEN NULL ELSE content.media_blobs.grace_until END,
        purge_claimed_at = CASE WHEN EXCLUDED.storage_status = 1 THEN NULL ELSE content.media_blobs.purge_claimed_at END,
        ref_count        = GREATEST(content.media_blobs.ref_count, EXCLUDED.ref_count),
        updated_at       = GREATEST(content.media_blobs.updated_at, EXCLUDED.updated_at)
$$;

-- Phase 2: Historical SHA-256 backfill, PDQ visual indexing, integrity verification, and debt observability.
CREATE FUNCTION content.func_list_legacy_media_without_blob(
    p_after_id bigint,
    p_limit    integer DEFAULT 100
) RETURNS TABLE(id bigint, owner_id bigint, storage_path text, visibility smallint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, COALESCE(m.owner_id, 0)::bigint, COALESCE(m.storage_path, ''), m.visibility, m.created_at
    FROM content.media m
    WHERE m.blob_id IS NULL
      AND m.visibility >= 0
      AND COALESCE(m.storage_path, '') <> ''
      AND COALESCE(m.storage_path, '') NOT LIKE 'articles/%'
      AND m.id > p_after_id
    ORDER BY m.id ASC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 100), 1), 500)
$$;

CREATE FUNCTION content.func_link_media_to_blob(
    p_media_id     bigint,
    p_blob_id      bigint,
    p_storage_path text,
    p_now_ms       bigint
) RETURNS boolean
LANGUAGE plpgsql AS $$
DECLARE v_updated integer := 0;
BEGIN
    UPDATE content.media
    SET blob_id      = p_blob_id,
        storage_path = p_storage_path,
        updated_at   = GREATEST(updated_at, p_now_ms)
    WHERE id = p_media_id
      AND blob_id IS NULL;
    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated > 0;
END;
$$;

CREATE FUNCTION content.func_list_blobs_pending_pdq(
    p_after_blob_id bigint,
    p_max_retries   smallint DEFAULT 5,
    p_limit         integer DEFAULT 100
) RETURNS TABLE(blob_id bigint, sha256 text, storage_path text, format text, retry_count smallint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT b.id, trim(b.sha256)::text, b.storage_path, b.format, COALESCE(v.retry_count, 0)::smallint, b.created_at
    FROM content.media_blobs b
    LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
    WHERE b.storage_status = 1
      AND b.id > p_after_blob_id
      AND (
          v.blob_id IS NULL
          OR (v.pdq_hash IS NULL AND v.index_status IN (0, 2) AND v.retry_count < GREATEST(COALESCE(p_max_retries, 5), 1))
      )
    ORDER BY b.id ASC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 100), 1), 500)
$$;

CREATE FUNCTION content.func_get_media_visual_index_by_blob(p_blob_id bigint)
RETURNS TABLE(
    blob_id             bigint,
    sha256              text,
    pdq_hash            bytea,
    pdq_quality         smallint,
    algo_version        text,
    index_status        smallint,
    orb_keypoints_count integer,
    orb_feature_path    text,
    retry_count         smallint,
    last_error          text,
    indexed_at          bigint,
    updated_at          bigint
)
LANGUAGE sql STABLE AS $$
    SELECT v.blob_id, trim(v.sha256)::text, v.pdq_hash, COALESCE(v.pdq_quality, 0)::smallint,
           v.algo_version, v.index_status, v.orb_keypoints_count, COALESCE(v.orb_feature_path, ''),
           v.retry_count, COALESCE(v.last_error, ''), COALESCE(v.indexed_at, 0)::bigint, v.updated_at
    FROM content.media_visual_index v
    WHERE v.blob_id = p_blob_id
$$;

CREATE FUNCTION content.func_upsert_media_visual_index_pdq(
    p_blob_id      bigint,
    p_sha256       text,
    p_pdq_hash     bytea,
    p_pdq_quality  smallint,
    p_algo_version text,
    p_now_ms       bigint
) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO content.media_visual_index (
        blob_id, sha256, pdq_hash, pdq_quality, algo_version,
        index_status, retry_count, last_error, indexed_at, updated_at
    ) VALUES (
        p_blob_id, lower(trim(p_sha256))::char(64), p_pdq_hash, p_pdq_quality, p_algo_version,
        1, 0, NULL, p_now_ms, p_now_ms
    )
    ON CONFLICT (blob_id) DO UPDATE SET
        pdq_hash     = EXCLUDED.pdq_hash,
        pdq_quality  = EXCLUDED.pdq_quality,
        algo_version = EXCLUDED.algo_version,
        index_status = 1,
        retry_count  = 0,
        last_error   = NULL,
        indexed_at   = EXCLUDED.indexed_at,
        updated_at   = GREATEST(content.media_visual_index.updated_at, EXCLUDED.updated_at)
$$;

CREATE FUNCTION content.func_record_media_visual_index_failure(
    p_blob_id      bigint,
    p_sha256       text,
    p_algo_version text,
    p_error        text,
    p_max_retries  smallint,
    p_now_ms       bigint
) RETURNS smallint
LANGUAGE plpgsql AS $$
DECLARE
    v_retry  smallint;
    v_status smallint;
    v_cap    smallint := GREATEST(COALESCE(p_max_retries, 5), 1);
BEGIN
    INSERT INTO content.media_visual_index (
        blob_id, sha256, algo_version, index_status, retry_count, last_error, updated_at
    ) VALUES (
        p_blob_id, lower(trim(p_sha256))::char(64), p_algo_version,
        CASE WHEN 1 >= v_cap THEN 3 ELSE 2 END,
        1, left(COALESCE(p_error, ''), 1024), p_now_ms
    )
    ON CONFLICT (blob_id) DO UPDATE SET
        retry_count  = LEAST(content.media_visual_index.retry_count + 1, 32767)::smallint,
        index_status = CASE WHEN content.media_visual_index.retry_count + 1 >= v_cap THEN 3 ELSE 2 END,
        last_error   = left(COALESCE(p_error, ''), 1024),
        updated_at   = GREATEST(content.media_visual_index.updated_at, p_now_ms)
    RETURNING retry_count, index_status INTO v_retry, v_status;
    RETURN v_status;
END;
$$;

CREATE FUNCTION content.func_list_active_blobs_for_integrity(
    p_after_blob_id bigint,
    p_limit         integer DEFAULT 100
) RETURNS TABLE(id bigint, sha256 text, storage_path text, size_bytes bigint)
LANGUAGE sql STABLE AS $$
    SELECT b.id, trim(b.sha256)::text, b.storage_path, b.size_bytes
    FROM content.media_blobs b
    WHERE b.storage_status = 1
      AND b.id > p_after_blob_id
    ORDER BY b.id ASC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 100), 1), 500)
$$;

CREATE FUNCTION content.func_get_vision_indexing_debt(p_now_ms bigint)
RETURNS TABLE(
    sha256_backlog_count    bigint,
    sha256_oldest_age_ms    bigint,
    pdq_backlog_count       bigint,
    pdq_oldest_age_ms       bigint,
    orb_backlog_count       bigint,
    orb_oldest_age_ms       bigint,
    quarantined_count       bigint,
    indexed_pdq_count       bigint,
    indexed_orb_count       bigint
)
LANGUAGE sql STABLE AS $$
    SELECT
        (SELECT count(*)::bigint FROM content.media m
         WHERE m.blob_id IS NULL AND m.visibility >= 0
           AND COALESCE(m.storage_path, '') <> ''
           AND COALESCE(m.storage_path, '') NOT LIKE 'articles/%'),
        COALESCE((SELECT GREATEST(p_now_ms - min(m.created_at), 0)::bigint FROM content.media m
         WHERE m.blob_id IS NULL AND m.visibility >= 0
           AND COALESCE(m.storage_path, '') <> ''
           AND COALESCE(m.storage_path, '') NOT LIKE 'articles/%'), 0)::bigint,
        (SELECT count(*)::bigint FROM content.media_blobs b
         LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
         WHERE b.storage_status = 1
           AND (v.blob_id IS NULL OR (v.pdq_hash IS NULL AND v.index_status IN (0, 2)))),
        COALESCE((SELECT GREATEST(p_now_ms - min(b.created_at), 0)::bigint FROM content.media_blobs b
         LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
         WHERE b.storage_status = 1
           AND (v.blob_id IS NULL OR (v.pdq_hash IS NULL AND v.index_status IN (0, 2)))), 0)::bigint,
        (SELECT count(*)::bigint FROM content.media_blobs b
         LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
         WHERE b.storage_status = 1
           AND (v.blob_id IS NULL OR ((v.orb_feature_path IS NULL OR v.orb_feature_path = '') AND v.index_status <> 3))),
        COALESCE((SELECT GREATEST(p_now_ms - min(b.created_at), 0)::bigint FROM content.media_blobs b
         LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
         WHERE b.storage_status = 1
           AND (v.blob_id IS NULL OR ((v.orb_feature_path IS NULL OR v.orb_feature_path = '') AND v.index_status <> 3))), 0)::bigint,
        (SELECT count(*)::bigint FROM content.media_visual_index v WHERE v.index_status = 3),
        (SELECT count(*)::bigint FROM content.media_visual_index v WHERE v.pdq_hash IS NOT NULL),
        (SELECT count(*)::bigint FROM content.media_visual_index v WHERE v.orb_feature_path IS NOT NULL AND v.orb_feature_path <> '')
$$;

CREATE FUNCTION content.func_list_blobs_pending_orb(
    p_after_blob_id bigint,
    p_max_retries smallint DEFAULT 5,
    p_limit integer DEFAULT 100
)
RETURNS TABLE(
    blob_id       bigint,
    sha256        text,
    storage_path  text,
    format        text,
    retry_count   smallint,
    created_at    bigint
)
LANGUAGE sql STABLE AS $$
    SELECT b.id, b.sha256::text, b.storage_path, b.format, COALESCE(v.retry_count, 0)::smallint, b.created_at
    FROM content.media_blobs b
    LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
    WHERE b.storage_status = 1
      AND b.id > p_after_blob_id
      AND (
          v.blob_id IS NULL
          OR (
              (v.orb_feature_path IS NULL OR v.orb_feature_path = '')
              AND v.index_status <> 3
              AND v.retry_count < GREATEST(COALESCE(p_max_retries, 5), 1)
          )
      )
    ORDER BY b.id ASC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 100), 1), 500)
$$;

CREATE FUNCTION content.func_upsert_media_visual_index_orb(
    p_blob_id bigint,
    p_sha256 text,
    p_orb_keypoints_count integer,
    p_orb_feature_path text,
    p_algo_version text,
    p_now_ms bigint
) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO content.media_visual_index (
        blob_id, sha256, algo_version, index_status,
        orb_keypoints_count, orb_feature_path, retry_count, last_error, indexed_at, updated_at
    ) VALUES (
        p_blob_id, lower(trim(p_sha256)), p_algo_version, 1,
        GREATEST(COALESCE(p_orb_keypoints_count, 0), 0), p_orb_feature_path, 0, NULL, p_now_ms, p_now_ms
    )
    ON CONFLICT (blob_id) DO UPDATE SET
        sha256              = EXCLUDED.sha256,
        algo_version        = EXCLUDED.algo_version,
        index_status        = 1,
        orb_keypoints_count = EXCLUDED.orb_keypoints_count,
        orb_feature_path    = EXCLUDED.orb_feature_path,
        retry_count         = 0,
        last_error          = NULL,
        indexed_at          = EXCLUDED.indexed_at,
        updated_at          = EXCLUDED.updated_at
$$;

CREATE FUNCTION content.func_list_blobs_for_visual_index_rebuild(
    p_after_blob_id bigint,
    p_limit integer DEFAULT 200
)
RETURNS TABLE(
    blob_id             bigint,
    sha256              text,
    storage_path        text,
    orb_feature_path    text,
    orb_keypoints_count integer
)
LANGUAGE sql STABLE AS $$
    SELECT b.id, b.sha256::text, b.storage_path, COALESCE(v.orb_feature_path, ''), COALESCE(v.orb_keypoints_count, 0)
    FROM content.media_blobs b
    LEFT JOIN content.media_visual_index v ON v.blob_id = b.id
    WHERE b.storage_status = 1
      AND b.id > p_after_blob_id
      AND COALESCE(v.index_status, 0) <> 3
    ORDER BY b.id ASC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 200), 1), 1000)
$$;

CREATE FUNCTION moderation.func_create_visual_search_session(
    p_search_id bigint,
    p_admin_user_id bigint,
    p_source_media_id bigint,
    p_source_blob_id bigint,
    p_source_storage_path text,
    p_source_sha256 text,
    p_source_pdq_hash bytea,
    p_source_orb_feature_path text,
    p_current_limit integer,
    p_now_ms bigint,
    p_expires_at bigint
) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO moderation.visual_search_sessions (
        search_id, admin_user_id, source_media_id, source_blob_id,
        source_storage_path, source_sha256, source_pdq_hash, source_orb_feature_path,
        current_limit, status, created_at, updated_at, expires_at
    ) VALUES (
        p_search_id, p_admin_user_id, NULLIF(p_source_media_id, 0), NULLIF(p_source_blob_id, 0),
        p_source_storage_path, lower(trim(p_source_sha256)), p_source_pdq_hash, NULLIF(trim(COALESCE(p_source_orb_feature_path, '')), ''),
        GREATEST(COALESCE(p_current_limit, 100), 1), 1, p_now_ms, p_now_ms, p_expires_at
    )
$$;

CREATE FUNCTION moderation.func_get_visual_search_session(p_search_id bigint)
RETURNS TABLE(
    search_id               bigint,
    admin_user_id           bigint,
    source_media_id         bigint,
    source_blob_id          bigint,
    source_storage_path     text,
    source_sha256           text,
    source_pdq_hash         bytea,
    source_orb_feature_path text,
    current_limit           integer,
    status                  smallint,
    created_at              bigint,
    updated_at              bigint,
    expires_at              bigint
)
LANGUAGE sql STABLE AS $$
    SELECT s.search_id, s.admin_user_id, COALESCE(s.source_media_id, 0), COALESCE(s.source_blob_id, 0),
           s.source_storage_path, s.source_sha256::text, s.source_pdq_hash, COALESCE(s.source_orb_feature_path, ''),
           s.current_limit, s.status, s.created_at, s.updated_at, s.expires_at
    FROM moderation.visual_search_sessions s
    WHERE s.search_id = p_search_id
$$;

CREATE FUNCTION moderation.func_update_visual_search_session_limit(
    p_search_id bigint,
    p_new_limit integer,
    p_now_ms bigint
) RETURNS void
LANGUAGE sql AS $$
    UPDATE moderation.visual_search_sessions
    SET current_limit = GREATEST(current_limit, COALESCE(p_new_limit, current_limit)),
        updated_at    = p_now_ms
    WHERE search_id = p_search_id
$$;

CREATE FUNCTION content.func_list_visual_index_pdq_candidates(
    p_after_blob_id bigint,
    p_limit integer DEFAULT 1000
)
RETURNS TABLE(
    blob_id             bigint,
    sha256              text,
    pdq_hash            bytea,
    pdq_quality         smallint,
    orb_feature_path    text,
    orb_keypoints_count integer
)
LANGUAGE sql STABLE AS $$
    SELECT v.blob_id, v.sha256::text, v.pdq_hash, COALESCE(v.pdq_quality, 0)::smallint,
           COALESCE(v.orb_feature_path, ''), COALESCE(v.orb_keypoints_count, 0)
    FROM content.media_visual_index v
    WHERE v.pdq_hash IS NOT NULL
      AND v.blob_id > p_after_blob_id
    ORDER BY v.blob_id ASC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 1000), 1), 5000)
$$;

CREATE FUNCTION content.func_find_media_occurrences_by_blob_ids(p_blob_ids bigint[])
RETURNS TABLE(
    media_id         bigint,
    blob_id          bigint,
    owner_id         bigint,
    storage_path     text,
    visibility       smallint,
    created_at       bigint,
    post_ids         bigint[],
    conversation_ids bigint[]
)
LANGUAGE sql STABLE AS $$
    SELECT
        m.id,
        COALESCE(m.blob_id, 0),
        m.owner_id,
        COALESCE(m.storage_path, ''),
        m.visibility::smallint,
        m.created_at,
        COALESCE((SELECT array_agg(DISTINCT p.id) FROM content.posts p WHERE p.media_ids @> ARRAY[m.id]), '{}'::bigint[]),
        COALESCE((SELECT array_agg(DISTINCT msg.conversation_id) FROM messaging.messages msg
                  WHERE msg.attachments ? 'media_id' AND msg.attachments -> 'media_id' = to_jsonb(m.id)), '{}'::bigint[])
    FROM content.media m
    WHERE m.blob_id = ANY(p_blob_ids)
    ORDER BY m.created_at DESC, m.id DESC
$$;

CREATE FUNCTION moderation.func_bulk_update_media_visibility(
    p_media_ids bigint[],
    p_new_visibility smallint,
    p_now_ms bigint
)
RETURNS TABLE(
    media_id       bigint,
    old_visibility smallint,
    new_visibility smallint
)
LANGUAGE sql AS $$
    WITH prev AS (
        SELECT id, visibility::smallint AS old_vis
        FROM content.media
        WHERE id = ANY(p_media_ids)
        FOR UPDATE
    ),
    upd AS (
        UPDATE content.media m
        SET visibility = p_new_visibility,
            updated_at = p_now_ms
        FROM prev
        WHERE m.id = prev.id
        RETURNING m.id
    )
    SELECT prev.id, prev.old_vis, p_new_visibility
    FROM prev
    JOIN upd ON upd.id = prev.id
$$;

/* ---------------------------------------------------------------------------
   7.6 CONTENT — saved
   --------------------------------------------------------------------------- */
CREATE FUNCTION content.func_save_post(p_id bigint, p_user_id bigint, p_post_id bigint) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO content.saved (id, user_id, post_id, created_at) VALUES (p_id, p_user_id, p_post_id, util.now_ms())
    ON CONFLICT (user_id, post_id) DO NOTHING
$$;

CREATE FUNCTION content.func_unsave_post(p_user_id bigint, p_post_id bigint) RETURNS void
LANGUAGE sql AS $$ DELETE FROM content.saved WHERE user_id = p_user_id AND post_id = p_post_id $$;

CREATE FUNCTION content.func_load_saved_posts(p_user_id bigint, p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, user_id bigint, post_id bigint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT s.id, s.user_id, s.post_id, s.created_at FROM content.saved s WHERE s.user_id = p_user_id
    ORDER BY s.created_at DESC, s.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION content.func_load_saved_posts_keyset(
    p_user_id bigint, p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE(id bigint, user_id bigint, post_id bigint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT s.id, s.user_id, s.post_id, s.created_at FROM content.saved s
    WHERE s.user_id = p_user_id
      AND (s.created_at, s.id) < (COALESCE(p_before_created_at, 9223372036854775807), COALESCE(p_before_id, 9223372036854775807))
    ORDER BY s.created_at DESC, s.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 100)
$$;

CREATE FUNCTION content.func_check_saved_posts_batch(p_user_id bigint, p_post_ids bigint[])
RETURNS TABLE(post_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT s.post_id
    FROM content.saved s
    WHERE s.user_id = p_user_id
      AND s.post_id = ANY(p_post_ids)
$$;

CREATE FUNCTION content.func_check_user_post_interactions_batch(p_user_id bigint, p_post_ids bigint[])
RETURNS TABLE(kind smallint, post_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT 0::smallint AS kind, l.target_id AS post_id
    FROM content.likes l
    WHERE l.target_type = 0
      AND l.user_id = p_user_id
      AND l.target_id = ANY(p_post_ids)
    UNION ALL
    SELECT 1::smallint AS kind, s.post_id AS post_id
    FROM content.saved s
    WHERE s.user_id = p_user_id
      AND s.post_id = ANY(p_post_ids)
$$;

/* ---------------------------------------------------------------------------
   7.7 CONTENT — tags + atomic counters
   --------------------------------------------------------------------------- */
CREATE FUNCTION content.func_load_all_tags() RETURNS TABLE(slug text)
LANGUAGE sql STABLE AS $$ SELECT t.slug FROM content.tags t $$;

-- Replacement for the raw INSERT in worker/hashtag_canon.go (bulk, idempotent). Returns rows inserted.
CREATE FUNCTION content.func_upsert_community_tags(p_slugs text[]) RETURNS integer
LANGUAGE sql AS $$
    WITH ins AS (
        INSERT INTO content.tags (slug, is_community) SELECT DISTINCT s, true FROM unnest(p_slugs) AS s
        ON CONFLICT (slug) DO NOTHING RETURNING 1)
    SELECT count(*)::integer FROM ins
$$;

-- Atomic, duplicate-free append (single UPDATE; the row lock serialises concurrent commenters).
CREATE FUNCTION content.func_add_indirect_tag_to_post(p_post_id bigint, p_tag text) RETURNS void
LANGUAGE sql AS $$
    UPDATE content.posts SET indirect_hashtags = array_append(COALESCE(indirect_hashtags, '{}'), p_tag)
    WHERE id = p_post_id AND NOT (COALESCE(indirect_hashtags, '{}') @> ARRAY[p_tag]::text[])
$$;

CREATE FUNCTION content.func_increment_post_like(p_post_id bigint, p_delta integer) RETURNS void
LANGUAGE sql AS $$ UPDATE content.posts SET like_count = GREATEST(0, like_count + p_delta) WHERE id = p_post_id $$;
CREATE FUNCTION content.func_increment_post_comment(p_post_id bigint, p_delta integer) RETURNS void
LANGUAGE sql AS $$ UPDATE content.posts SET comment_count = GREATEST(0, comment_count + p_delta) WHERE id = p_post_id $$;
CREATE FUNCTION content.func_increment_post_view(p_post_id bigint, p_delta integer) RETURNS void
LANGUAGE sql AS $$ UPDATE content.posts SET view_count = GREATEST(0, view_count + p_delta) WHERE id = p_post_id $$;
CREATE FUNCTION content.func_increment_post_report(p_post_id bigint, p_delta integer) RETURNS void
LANGUAGE sql AS $$ UPDATE content.posts SET report_count = GREATEST(0, report_count + p_delta) WHERE id = p_post_id $$;
CREATE FUNCTION content.func_increment_post_repost(p_post_id bigint, p_delta integer) RETURNS void
LANGUAGE sql AS $$ UPDATE content.posts SET repost_count = GREATEST(0, repost_count + p_delta) WHERE id = p_post_id $$;

-- Reposts CRUD & query functions (pure alias pointers, zero COUNT(*))
CREATE FUNCTION content.func_get_repost_by_id(p_repost_id bigint)
RETURNS TABLE(id bigint, user_id bigint, original_post_id bigint, created_at bigint, deleted_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.user_id, r.original_post_id, r.created_at, r.deleted_at
    FROM content.reposts r
    WHERE r.id = p_repost_id
    LIMIT 1
$$;

CREATE FUNCTION content.func_get_user_repost_for_post(p_user_id bigint, p_original_post_id bigint)
RETURNS TABLE(id bigint, user_id bigint, original_post_id bigint, created_at bigint, deleted_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.user_id, r.original_post_id, r.created_at, r.deleted_at
    FROM content.reposts r
    WHERE r.user_id = p_user_id
      AND r.original_post_id = p_original_post_id
      AND r.deleted_at IS NULL
    LIMIT 1
$$;

CREATE FUNCTION content.func_load_user_reposts_keyset(p_user_id bigint, p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, user_id bigint, original_post_id bigint, created_at bigint, deleted_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.user_id, r.original_post_id, r.created_at, r.deleted_at
    FROM content.reposts r
    WHERE r.user_id = p_user_id
      AND r.deleted_at IS NULL
    ORDER BY r.created_at DESC, r.id DESC
    LIMIT p_limit OFFSET p_offset
$$;

CREATE FUNCTION content.func_load_post_reposters(p_original_post_id bigint, p_limit integer)
RETURNS TABLE(user_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.user_id
    FROM content.reposts r
    WHERE r.original_post_id = p_original_post_id
      AND r.deleted_at IS NULL
    ORDER BY r.created_at DESC
    LIMIT p_limit
$$;

CREATE FUNCTION content.func_soft_delete_repost(p_user_id bigint, p_original_post_id bigint, p_deleted_at bigint) RETURNS void
LANGUAGE sql AS $$
    UPDATE content.reposts
    SET deleted_at = p_deleted_at
    WHERE user_id = p_user_id
      AND original_post_id = p_original_post_id
      AND deleted_at IS NULL
$$;
CREATE FUNCTION content.func_increment_post_telemetry(p_post_id bigint, p_dwell_sum double precision,
                                                      p_dwell_sq double precision, p_clicks integer) RETURNS void
LANGUAGE sql AS $$
    UPDATE content.posts SET telemetry_dwell_sum = telemetry_dwell_sum + p_dwell_sum,
                             telemetry_dwell_sq  = telemetry_dwell_sq  + p_dwell_sq,
                             telemetry_clicks    = telemetry_clicks    + p_clicks
    WHERE id = p_post_id
$$;

/* Counter reconciliation (MAINTENANCE — not called by any current worker). The workers apply deltas for every
   event of a batch even when the row insert later fails (duplicate -> DLQ), and treat comment UPDATE events as
   +1 (review §10, WB-5/6), so stored counters can drift. This recomputes like/comment counts from the source
   rows for an explicit id list (bounded) and returns how many posts were corrected. Run off-peak. */
CREATE FUNCTION content.func_reconcile_post_counters(p_post_ids bigint[]) RETURNS integer
LANGUAGE plpgsql AS $$
DECLARE v_fixed integer;
BEGIN
    IF cardinality(p_post_ids) > 10000 THEN
        RAISE EXCEPTION 'func_reconcile_post_counters: at most 10000 ids per call' USING ERRCODE = '22023';
    END IF;
    WITH real AS (
        SELECT p.id,
               (SELECT count(*) FROM content.likes l    WHERE l.target_type = 0 AND l.target_id = p.id)::integer AS lc,
               (SELECT count(*) FROM content.comments c WHERE c.post_id = p.id AND c.visibility <> -1)::integer  AS cc
        FROM content.posts p WHERE p.id = ANY(p_post_ids))
    UPDATE content.posts p SET like_count = r.lc, comment_count = r.cc
    FROM real r WHERE p.id = r.id AND (p.like_count <> r.lc OR p.comment_count <> r.cc);
    GET DIAGNOSTICS v_fixed = ROW_COUNT;
    RETURN v_fixed;
END;
$$;

CREATE FUNCTION content.func_reconcile_comment_likes(p_comment_ids bigint[]) RETURNS integer
LANGUAGE plpgsql AS $$
DECLARE v_fixed integer;
BEGIN
    IF cardinality(p_comment_ids) > 10000 THEN
        RAISE EXCEPTION 'func_reconcile_comment_likes: at most 10000 ids per call' USING ERRCODE = '22023';
    END IF;
    WITH real AS (
        SELECT c.id, (SELECT count(*) FROM content.likes l WHERE l.target_type = 1 AND l.target_id = c.id)::integer AS lc
        FROM content.comments c WHERE c.id = ANY(p_comment_ids))
    UPDATE content.comments c SET like_count = r.lc, score = r.lc
    FROM real r WHERE c.id = r.id AND (c.like_count <> r.lc OR c.score <> r.lc);
    GET DIAGNOSTICS v_fixed = ROW_COUNT;
    RETURN v_fixed;
END;
$$;

/* ---------------------------------------------------------------------------
   7.8 CONTENT — garbage collectors (called by worker cleanup workers)
   Same signatures and result shapes as v1. Changes:
     * D2: `visibility != 2` removed — v1 DELETED the likes/saves of friends-only posts (data loss).
     * Likes/saved/reactions are now DRIVEN FROM THE SOFT-DELETED PARENTS (small, partial-indexed set)
       instead of anti-joining every like/save/reaction row on every run. Hard-deleted parents are covered by
       FK cascades (saved, reactions) or by the *_full maintenance variant (likes, polymorphic => no FK).
   --------------------------------------------------------------------------- */
CREATE FUNCTION content.func_delete_orphan_likes() RETURNS TABLE(target_type smallint, target_id bigint)
LANGUAGE plpgsql AS $$
BEGIN
    RETURN QUERY
    WITH del AS (
        DELETE FROM content.likes l USING content.posts p
        WHERE l.target_type = 0 AND l.target_id = p.id AND p.visibility < 0
        RETURNING l.target_type, l.target_id
    ), del_c AS (
        DELETE FROM content.likes l USING content.comments c
        WHERE l.target_type = 1 AND l.target_id = c.id AND c.visibility < 0
        RETURNING l.target_type, l.target_id
    )
    SELECT DISTINCT d.target_type, d.target_id FROM del d
    UNION
    SELECT DISTINCT d.target_type, d.target_id FROM del_c d;
END;
$$;

-- Full anti-join (catches likes whose target row no longer exists at all). Scans all likes: run rarely, off-peak.
CREATE FUNCTION content.func_delete_orphan_likes_full() RETURNS TABLE(target_type smallint, target_id bigint)
LANGUAGE sql AS $$
    WITH del AS (
        DELETE FROM content.likes l
        WHERE (l.target_type = 0 AND NOT EXISTS (SELECT 1 FROM content.posts p    WHERE p.id = l.target_id AND p.visibility >= 0))
           OR (l.target_type = 1 AND NOT EXISTS (SELECT 1 FROM content.comments c WHERE c.id = l.target_id AND c.visibility >= 0))
        RETURNING l.target_type, l.target_id)
    SELECT DISTINCT d.target_type, d.target_id FROM del d
$$;

-- saved.post_id has FK ON DELETE CASCADE, so the only orphans are soft-deleted posts: exact equivalent of v1.
CREATE FUNCTION content.func_delete_orphan_saved() RETURNS TABLE(post_id bigint)
LANGUAGE sql AS $$
    WITH del AS (
        DELETE FROM content.saved s USING content.posts p WHERE s.post_id = p.id AND p.visibility < 0
        RETURNING s.post_id)
    SELECT DISTINCT d.post_id FROM del d
$$;

-- Asynchronous orphan repost cleanup: soft-deletes active reposts whose parent post is deleted, moderated, or non-public.
CREATE FUNCTION content.func_delete_orphan_reposts() RETURNS TABLE(repost_id bigint, user_id bigint, original_post_id bigint)
LANGUAGE sql AS $$
    WITH del AS (
        UPDATE content.reposts r
        SET deleted_at = util.now_ms()
        FROM content.posts p
        WHERE r.original_post_id = p.id
          AND r.deleted_at IS NULL
          AND p.visibility <> 0
        RETURNING r.id, r.user_id, r.original_post_id
    )
    SELECT d.id, d.user_id, d.original_post_id FROM del d
$$;

/* 2-phase anti-orphan S3 media purge:
   Phase 1 (Claim): atomically leases eligible media rows (visibility IN (-3, -2, -1, 0)) with
   purge_claimed_at = p_now_ms (skipping rows locked by concurrent workers or within an active lease),
   strictly excluding rows protected by active moderation.legal_holds, open moderation.reports (state IN (0, 1)),
   or active content.articles. All cutoffs are passed dynamically from Go runtime variables (0s => immediate).
   Phase 2 (Confirm): deletes content.media rows ONLY AFTER physical S3/MinIO deletion succeeds. */
CREATE FUNCTION content.func_claim_media_for_hard_delete(
    p_now_ms                    bigint,
    p_soft_del_cutoff_ms        bigint,
    p_rejected_cutoff_ms        bigint,
    p_pending_cutoff_ms         bigint,
    p_article_pending_cutoff_ms bigint,
    p_lease_cutoff_ms           bigint,
    p_limit                     integer DEFAULT 200
) RETURNS TABLE(id bigint, blob_id bigint, storage_path text)
LANGUAGE plpgsql AS $$
BEGIN
RETURN QUERY
    WITH candidates AS (
        SELECT m.id
        FROM content.media m
        WHERE m.visibility IN (-3, -2, -1, 0)
          AND (m.purge_claimed_at IS NULL OR m.purge_claimed_at <= p_lease_cutoff_ms)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND (
                    (lh.target_type = 4 AND lh.target_id = m.id)
                    OR (lh.target_type = 0 AND EXISTS (SELECT 1 FROM content.posts p WHERE p.id = lh.target_id AND p.media_ids @> ARRAY[m.id]))
                    OR (lh.post_id IS NOT NULL AND EXISTS (SELECT 1 FROM content.posts p WHERE p.id = lh.post_id AND p.media_ids @> ARRAY[m.id]))
                    OR (lh.target_type = 3 AND EXISTS (SELECT 1 FROM messaging.messages msg WHERE msg.id = lh.target_id AND msg.attachments ? 'media_id' AND msg.attachments -> 'media_id' = to_jsonb(m.id)))
                )
          )
          AND NOT EXISTS (
              SELECT 1 FROM moderation.reports r
              WHERE r.state IN (0, 1)
                AND (
                    (r.target_type IN (3, 4) AND r.target_ids @> ARRAY[m.id])
                    OR (r.target_type IN (0, 1) AND EXISTS (
                        SELECT 1 FROM content.posts p
                        WHERE p.id = ANY(r.target_ids) AND p.media_ids @> ARRAY[m.id]
                    ))
                )
          )
          AND NOT EXISTS (
              SELECT 1 FROM content.articles a
              WHERE a.visibility >= 0
                AND (a.cover_media_id = m.id
                  OR a.markdown_media_id = m.id
                  OR a.attachment_media_ids @> ARRAY[m.id])
          )
          AND (
                m.visibility = -3
                OR (m.visibility = -2 AND m.updated_at <= p_rejected_cutoff_ms)
                OR (m.visibility = -1 AND m.updated_at <= p_soft_del_cutoff_ms)
                OR (m.visibility = 0
                    AND (
                        (COALESCE(m.storage_path, '') LIKE 'articles/%' AND m.updated_at <= p_article_pending_cutoff_ms)
                        OR (COALESCE(m.storage_path, '') NOT LIKE 'articles/%' AND m.updated_at <= p_pending_cutoff_ms)
                    )
                    AND NOT EXISTS (SELECT 1 FROM content.posts p WHERE p.media_ids @> ARRAY[m.id])
                    AND NOT EXISTS (SELECT 1 FROM messaging.messages msg
                                    WHERE msg.attachments ? 'media_id' AND msg.attachments -> 'media_id' = to_jsonb(m.id))
                    AND NOT EXISTS (SELECT 1 FROM auth.users u WHERE u.profile_picture_id = m.id))
              )
        ORDER BY m.visibility ASC, m.updated_at ASC, m.id ASC
        LIMIT GREATEST(COALESCE(p_limit, 200), 1)
        FOR UPDATE SKIP LOCKED
    ),
    claimed AS (
        UPDATE content.media m
        SET visibility = -3,
            purge_claimed_at = p_now_ms
        FROM candidates c
        WHERE m.id = c.id
        RETURNING m.id, m.blob_id, m.storage_path
    )
    SELECT cl.id, COALESCE(cl.blob_id, 0)::bigint, COALESCE(cl.storage_path, '')::text FROM claimed cl;
END;
$$;

CREATE FUNCTION content.func_confirm_media_hard_delete(p_ids bigint[]) RETURNS bigint
LANGUAGE plpgsql AS $$
DECLARE v_deleted bigint := 0;
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN 0;
    END IF;
    WITH deleted_rows AS (
        DELETE FROM content.media
        WHERE id = ANY(p_ids)
          AND visibility = -3
        RETURNING id, blob_id
    ),
    blob_decrements AS (
        SELECT blob_id, count(*)::bigint AS cnt
        FROM deleted_rows
        WHERE blob_id IS NOT NULL
        GROUP BY blob_id
    ),
    updated_blobs AS (
        UPDATE content.media_blobs b
        SET ref_count  = GREATEST(b.ref_count - d.cnt, 0),
            updated_at = util.now_ms()
        FROM blob_decrements d
        WHERE b.id = d.blob_id
        RETURNING b.id
    )
    SELECT count(*)::bigint INTO v_deleted FROM deleted_rows;
    RETURN v_deleted;
END;
$$;

/* 2-phase physical S3 blob garbage collection (strictly decoupled from logical content.media deletion).
   NEVER trusts ref_count; always verifies NOT EXISTS against content.media, moderation.legal_holds,
   and compliance.moderation_archive both when marking grace_until and again when claiming purge_claimed_at. */
CREATE FUNCTION content.func_mark_unreferenced_media_blobs_for_gc(
    p_now_ms         bigint,
    p_grace_until_ms bigint,
    p_limit          integer DEFAULT 200
) RETURNS TABLE(id bigint, sha256 text)
LANGUAGE plpgsql AS $$
BEGIN
    -- 1. Self-heal any pending_delete (2) blob that regained a real reference during grace_until.
    UPDATE content.media_blobs b
    SET storage_status   = 1,
        grace_until      = NULL,
        purge_claimed_at = NULL,
        updated_at       = p_now_ms
    WHERE b.storage_status = 2
      AND (
          EXISTS (SELECT 1 FROM content.media m WHERE m.blob_id = b.id OR m.storage_path = b.storage_path)
          OR EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND (
                    (lh.vault_media_paths IS NOT NULL AND lh.vault_media_paths @> ARRAY[b.storage_path])
                    OR (lh.snapshot_json IS NOT NULL AND (lh.snapshot_json ->> 'blob_id' = b.id::text OR lh.snapshot_json ->> 'storage_path' = b.storage_path))
                )
          )
          OR EXISTS (
              SELECT 1 FROM compliance.moderation_archive ma
              WHERE ma.expires_at > p_now_ms
                AND (
                    ma.decision_summary_json ->> 'blob_id' = b.id::text
                    OR ma.decision_summary_json ->> 'storage_path' = b.storage_path
                )
          )
      );

    -- 2. Mark active (1) blobs with zero real references as pending_delete (2) with grace_until.
    RETURN QUERY
    WITH candidates AS (
        SELECT b.id
        FROM content.media_blobs b
        WHERE b.storage_status = 1
          AND NOT EXISTS (SELECT 1 FROM content.media m WHERE m.blob_id = b.id OR m.storage_path = b.storage_path)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND (
                    (lh.vault_media_paths IS NOT NULL AND lh.vault_media_paths @> ARRAY[b.storage_path])
                    OR (lh.snapshot_json IS NOT NULL AND (lh.snapshot_json ->> 'blob_id' = b.id::text OR lh.snapshot_json ->> 'storage_path' = b.storage_path))
                )
          )
          AND NOT EXISTS (
              SELECT 1 FROM compliance.moderation_archive ma
              WHERE ma.expires_at > p_now_ms
                AND (
                    ma.decision_summary_json ->> 'blob_id' = b.id::text
                    OR ma.decision_summary_json ->> 'storage_path' = b.storage_path
                )
          )
        ORDER BY b.updated_at ASC, b.id ASC
        LIMIT GREATEST(COALESCE(p_limit, 200), 1)
        FOR UPDATE SKIP LOCKED
    ),
    marked AS (
        UPDATE content.media_blobs b
        SET storage_status   = 2,
            grace_until      = p_grace_until_ms,
            purge_claimed_at = NULL,
            ref_count        = 0,
            updated_at       = p_now_ms
        FROM candidates c
        WHERE b.id = c.id
        RETURNING b.id, trim(b.sha256)::text AS sha256
    )
    SELECT mk.id, mk.sha256 FROM marked mk;
END;
$$;

CREATE FUNCTION content.func_claim_media_blobs_for_hard_delete(
    p_now_ms          bigint,
    p_lease_cutoff_ms bigint,
    p_limit           integer DEFAULT 200
) RETURNS TABLE(id bigint, sha256 text, storage_path text)
LANGUAGE plpgsql AS $$
BEGIN
    -- Second-pass safety check: resurrect any expired candidate that regained a reference before lease claim.
    UPDATE content.media_blobs b
    SET storage_status   = 1,
        grace_until      = NULL,
        purge_claimed_at = NULL,
        updated_at       = p_now_ms
    WHERE b.storage_status IN (2, 3)
      AND (
          EXISTS (SELECT 1 FROM content.media m WHERE m.blob_id = b.id OR m.storage_path = b.storage_path)
          OR EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND (
                    (lh.vault_media_paths IS NOT NULL AND lh.vault_media_paths @> ARRAY[b.storage_path])
                    OR (lh.snapshot_json IS NOT NULL AND (lh.snapshot_json ->> 'blob_id' = b.id::text OR lh.snapshot_json ->> 'storage_path' = b.storage_path))
                )
          )
          OR EXISTS (
              SELECT 1 FROM compliance.moderation_archive ma
              WHERE ma.expires_at > p_now_ms
                AND (
                    ma.decision_summary_json ->> 'blob_id' = b.id::text
                    OR ma.decision_summary_json ->> 'storage_path' = b.storage_path
                )
          )
      );

    RETURN QUERY
    WITH candidates AS (
        SELECT b.id
        FROM content.media_blobs b
        WHERE (
            (b.storage_status = 2 AND b.grace_until IS NOT NULL AND b.grace_until <= p_now_ms)
            OR (b.storage_status = 3 AND (b.purge_claimed_at IS NULL OR b.purge_claimed_at <= p_lease_cutoff_ms))
        )
          AND NOT EXISTS (SELECT 1 FROM content.media m WHERE m.blob_id = b.id OR m.storage_path = b.storage_path)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND (
                    (lh.vault_media_paths IS NOT NULL AND lh.vault_media_paths @> ARRAY[b.storage_path])
                    OR (lh.snapshot_json IS NOT NULL AND (lh.snapshot_json ->> 'blob_id' = b.id::text OR lh.snapshot_json ->> 'storage_path' = b.storage_path))
                )
          )
          AND NOT EXISTS (
              SELECT 1 FROM compliance.moderation_archive ma
              WHERE ma.expires_at > p_now_ms
                AND (
                    ma.decision_summary_json ->> 'blob_id' = b.id::text
                    OR ma.decision_summary_json ->> 'storage_path' = b.storage_path
                )
          )
        ORDER BY b.storage_status DESC, COALESCE(b.grace_until, 0) ASC, b.id ASC
        LIMIT GREATEST(COALESCE(p_limit, 200), 1)
        FOR UPDATE SKIP LOCKED
    ),
    claimed AS (
        UPDATE content.media_blobs b
        SET storage_status   = 3,
            purge_claimed_at = p_now_ms,
            updated_at       = p_now_ms
        FROM candidates c
        WHERE b.id = c.id
        RETURNING b.id, trim(b.sha256)::text AS sha256, b.storage_path
    )
    SELECT cl.id, cl.sha256, cl.storage_path FROM claimed cl;
END;
$$;

CREATE FUNCTION content.func_confirm_media_blob_hard_delete(p_ids bigint[]) RETURNS bigint
LANGUAGE plpgsql AS $$
DECLARE v_deleted bigint := 0;
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN 0;
    END IF;
    DELETE FROM content.media_blobs b
    WHERE b.id = ANY(p_ids)
      AND b.storage_status = 3
      AND NOT EXISTS (SELECT 1 FROM content.media m WHERE m.blob_id = b.id OR m.storage_path = b.storage_path);
    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;
/* ---------------------------------------------------------------------------
   7.9 MESSAGING — JSON payload builders (IMMUTABLE: pure functions of their row argument)
   Keys equal the Go json tags of conversation_models.ConversationPayload, lite_models.ConvLiteRequest and
   lite_models.MemberLiteRequest. Missing member-setting keys fall back to member_models.DefaultMemberSettings
   (pinned = -1, not Go's zero value 0 which would mean "pinned at index 0").
   --------------------------------------------------------------------------- */
CREATE FUNCTION messaging.conv_json(c messaging.conversations) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT jsonb_build_object(
        'id', c.id, 'type', c.type, 'title', COALESCE(c.title, ''), 'description', COALESCE(c.description, ''),
        'avatar_id', COALESCE(c.avatar_id, 0), 'last_message_id', COALESCE(c.last_message_id, 0), 'state', c.state,
        'settings', c.settings, 'external_link', c.external_link,
        'lang', COALESCE(c.lang, ''), 'is_partner', c.is_partner, 'pin_slot', c.pin_slot,
        'created_at', c.created_at, 'updated_at', c.updated_at)
$$;

CREATE FUNCTION messaging.conv_lite_json(c messaging.conversations) RETURNS jsonb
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

CREATE FUNCTION messaging.member_lite_json(m messaging.members) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT jsonb_build_object(
        'conversation_id', m.conversation_id, 'user_id', m.user_id, 'role', m.role,
        'settings', jsonb_build_object('is_muted', 0, 'mute_expire_at', 0, 'pinned', -1,
                                       'media_auto_download', true, 'restricted_until', 0) || m.settings,
        'unread_count', m.unread_count, 'frozen_message_id', COALESCE(m.frozen_message_id, 0),
        'last_read_message_id', COALESCE(m.last_read_message_id, 0), 'joined_at', m.joined_at)
$$;

/* Conversation by id -> conversation_models.ConversationPayload. SQL NULL when the row does not exist. */
CREATE FUNCTION messaging.func_get_conversation_json(p_conv_id bigint) RETURNS jsonb
LANGUAGE sql STABLE AS $$
    SELECT messaging.conv_json(c) FROM messaging.conversations c WHERE c.id = p_conv_id
$$;

/* Active 1:1 conversation of two users -> ConversationPayload (NULL if none). Both member probes use idx_members_user_conv. */
CREATE FUNCTION messaging.func_get_direct_conversation_json(p_user1 bigint, p_user2 bigint) RETURNS jsonb
LANGUAGE sql STABLE AS $$
    SELECT messaging.conv_json(c)
    FROM messaging.conversations c
    WHERE c.type = 0 AND c.state = 0
      AND EXISTS (SELECT 1 FROM messaging.members m1 WHERE m1.conversation_id = c.id AND m1.user_id = p_user1)
      AND EXISTS (SELECT 1 FROM messaging.members m2 WHERE m2.conversation_id = c.id AND m2.user_id = p_user2)
    LIMIT 1
$$;

/* Inbox fallback for specific conversation ids -> JSON array (never NULL) of
   {"conversation": ConvLiteRequest, "member": MemberLiteRequest}, newest conversation first. Bounded input. */
CREATE FUNCTION messaging.func_load_conversation_fallback_json(p_user_id bigint, p_conv_ids bigint[]) RETURNS jsonb
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF cardinality(p_conv_ids) > 200 THEN
        RAISE EXCEPTION 'func_load_conversation_fallback_json: at most 200 conversation ids' USING ERRCODE = '22023';
    END IF;
    RETURN (SELECT COALESCE(jsonb_agg(jsonb_build_object('conversation', messaging.conv_lite_json(c),
                                                         'member',       messaging.member_lite_json(m))
                                      ORDER BY COALESCE(c.last_message_id, 0) DESC, c.id DESC), '[]'::jsonb)
            FROM messaging.members m JOIN messaging.conversations c ON c.id = m.conversation_id
            WHERE m.user_id = p_user_id AND m.conversation_id = ANY(p_conv_ids) AND c.state <> 1);
END;
$$;

/* ---------------------------------------------------------------------------
   7.10 MESSAGING — messages
   --------------------------------------------------------------------------- */
-- History keyed on the Snowflake id. Served by idx_messages_conv_id_live. frozen_id = ceiling for banned members.
CREATE FUNCTION messaging.func_load_message_ids_paginated(
    p_conv_id bigint, p_offset_id bigint, p_limit integer, p_direction text, p_frozen_id bigint DEFAULT NULL)
RETURNS TABLE(id bigint)
LANGUAGE plpgsql STABLE AS $$
DECLARE n integer := LEAST(GREATEST(p_limit, 1), 500);
BEGIN
    IF p_direction = 'top' THEN
        RETURN QUERY SELECT m.id FROM messaging.messages m
                     WHERE m.conversation_id = p_conv_id AND m.visibility = true
                       AND (p_offset_id = 0 OR m.id < p_offset_id)
                       AND (p_frozen_id IS NULL OR m.id <= p_frozen_id)
                     ORDER BY m.id DESC LIMIT n;
    ELSE
        RETURN QUERY SELECT m.id FROM messaging.messages m
                     WHERE m.conversation_id = p_conv_id AND m.visibility = true
                       AND (p_offset_id = 0 OR m.id > p_offset_id)
                       AND (p_frozen_id IS NULL OR m.id <= p_frozen_id)
                     ORDER BY m.id ASC LIMIT n;
    END IF;
END;
$$;

/* L3 hydration by ids. Includes soft-deleted rows (as v1). content NULL -> '' : Go scans it into string and a NULL
   silently dropped every media/attachment-only message (rows.Scan error swallowed). */
CREATE FUNCTION messaging.func_load_messages_by_ids(p_message_ids bigint[])
RETURNS TABLE(id bigint, conversation_id bigint, sender_id bigint, message_type smallint, visibility boolean,
              content text, attachments jsonb, allow_new_reactions boolean, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.conversation_id, m.sender_id, m.message_type, m.visibility, COALESCE(m.content, ''),
           m.attachments, m.allow_new_reactions, m.created_at, m.updated_at
    FROM messaging.messages m WHERE m.id = ANY(p_message_ids) ORDER BY m.id ASC
$$;

/* Same rows as ONE JSON array of message_models.MessagePayload, attachments fully parsed (the typed Go path never parsed them). */
CREATE FUNCTION messaging.func_load_messages_by_ids_json(p_message_ids bigint[]) RETURNS jsonb
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF cardinality(p_message_ids) > 500 THEN
        RAISE EXCEPTION 'func_load_messages_by_ids_json: at most 500 ids' USING ERRCODE = '22023';
    END IF;
    RETURN (SELECT COALESCE(jsonb_agg(jsonb_build_object(
                'attachments', COALESCE(m.attachments, '{}'::jsonb), 'content', COALESCE(m.content, ''),
                'id', m.id, 'conversation_id', m.conversation_id, 'sender_id', m.sender_id,
                'message_type', m.message_type, 'created_at', m.created_at, 'updated_at', m.updated_at,
                'visibility', m.visibility, 'allow_new_reactions', m.allow_new_reactions) ORDER BY m.id ASC), '[]'::jsonb)
            FROM messaging.messages m WHERE m.id = ANY(p_message_ids));
END;
$$;

/* ---------------------------------------------------------------------------
   7.11 MESSAGING — reactions
   --------------------------------------------------------------------------- */
CREATE FUNCTION messaging.func_get_message_reactions_paginated(p_message_id bigint, p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, message_id bigint, user_id bigint, reaction text, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.message_id, r.user_id, r.reaction, r.created_at FROM messaging.message_reactions r
    WHERE r.message_id = p_message_id ORDER BY r.created_at DESC, r.id DESC
    LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION messaging.func_get_message_reactions_keyset(
    p_message_id bigint, p_before_created_at bigint DEFAULT NULL, p_before_id bigint DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE(id bigint, message_id bigint, user_id bigint, reaction text, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.message_id, r.user_id, r.reaction, r.created_at FROM messaging.message_reactions r
    WHERE r.message_id = p_message_id
      AND (r.created_at, r.id) < (COALESCE(p_before_created_at, 9223372036854775807), COALESCE(p_before_id, 9223372036854775807))
    ORDER BY r.created_at DESC, r.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 100)
$$;

/* Applies {"emoji": delta} to attachments.reaction_counts. v1 read the counts and wrote them back without a row lock
   (lost update if two flushes interleaved); SELECT ... FOR UPDATE makes the read-modify-write atomic. */
CREATE FUNCTION messaging.func_apply_reaction_delta(p_message_id bigint, p_deltas jsonb) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    v_counts jsonb;
    v_key text; v_val text; v_new integer;
BEGIN
    SELECT COALESCE(msg.attachments -> 'reaction_counts', '{}'::jsonb) INTO v_counts
    FROM messaging.messages msg WHERE msg.id = p_message_id FOR UPDATE;
    IF NOT FOUND THEN RETURN; END IF;

    FOR v_key, v_val IN SELECT * FROM jsonb_each_text(p_deltas) LOOP
        v_new := COALESCE((v_counts ->> v_key)::integer, 0) + v_val::integer;
        IF v_new <= 0 THEN v_counts := v_counts - v_key;
        ELSE v_counts := jsonb_set(v_counts, ARRAY[v_key], to_jsonb(v_new), true);
        END IF;
    END LOOP;

    UPDATE messaging.messages msg
    SET attachments = jsonb_set(COALESCE(msg.attachments, '{}'::jsonb), '{reaction_counts}', v_counts, true)
    WHERE msg.id = p_message_id;
END;
$$;

CREATE FUNCTION messaging.func_update_message_reaction_counts(p_message_id bigint) RETURNS void
LANGUAGE sql AS $$
    UPDATE messaging.messages msg
    SET attachments = jsonb_set(COALESCE(msg.attachments, '{}'::jsonb), '{reaction_counts}',
        (SELECT COALESCE(jsonb_object_agg(s.reaction, s.n), '{}'::jsonb)
         FROM (SELECT r.reaction, count(*) AS n FROM messaging.message_reactions r
               WHERE r.message_id = p_message_id GROUP BY r.reaction) s), true)
    WHERE msg.id = p_message_id
$$;

-- Driven from invisible messages (idx_messages_invisible); FK ON DELETE CASCADE already covers hard-deleted messages.
CREATE FUNCTION messaging.func_delete_orphan_reactions() RETURNS TABLE(message_id bigint)
LANGUAGE sql AS $$
    WITH del AS (
        DELETE FROM messaging.message_reactions r USING messaging.messages m
        WHERE r.message_id = m.id AND m.visibility = false RETURNING r.message_id)
    SELECT DISTINCT d.message_id FROM del d
$$;

/* ---------------------------------------------------------------------------
   7.12 MESSAGING — members / inbox
   --------------------------------------------------------------------------- */
-- Direct member read without COUNT(*) / Smart Re-Count aggregation on messaging.messages
-- (unread_count is maintained synchronously in Redis L1 and persisted via Write-Behind).
CREATE FUNCTION messaging.func_get_member(p_conv_id bigint, p_user_id bigint)
RETURNS TABLE(id bigint, conversation_id bigint, user_id bigint, role smallint, settings jsonb, joined_at bigint,
              unread_count integer, frozen_message_id bigint, last_read_message_id bigint, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.conversation_id, m.user_id, m.role, m.settings, m.joined_at,
           m.unread_count, m.frozen_message_id, m.last_read_message_id, m.created_at, m.updated_at
    FROM messaging.members m
    WHERE m.conversation_id = p_conv_id AND m.user_id = p_user_id
$$;

CREATE FUNCTION messaging.func_load_members_by_ids_batch(p_conv_id bigint, p_user_ids bigint[])
RETURNS TABLE(id bigint, conversation_id bigint, user_id bigint, role smallint, settings jsonb, joined_at bigint,
              unread_count integer, frozen_message_id bigint, last_read_message_id bigint, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.conversation_id, m.user_id, m.role, m.settings, m.joined_at,
           m.unread_count, m.frozen_message_id, m.last_read_message_id, m.created_at, m.updated_at
    FROM messaging.members m
    WHERE m.conversation_id = p_conv_id AND m.user_id = ANY(p_user_ids)
$$;

CREATE FUNCTION messaging.func_get_conversation_participant_ids(p_conv_id bigint) RETURNS TABLE(user_id bigint)
LANGUAGE sql STABLE AS $$ SELECT m.user_id FROM messaging.members m WHERE m.conversation_id = p_conv_id AND m.role >= 0 $$;

-- Pin positions of a user: replacement for the raw SELECT in repository/postgres/func_get_pinned_indices.go
CREATE FUNCTION messaging.func_get_pinned_indices(p_user_id bigint) RETURNS TABLE(pinned integer)
LANGUAGE sql STABLE AS $$
    SELECT (m.settings ->> 'pinned')::integer FROM messaging.members m
    WHERE m.user_id = p_user_id AND (m.settings ->> 'pinned')::integer >= 0
$$;

-- Cold-start seeders. v1 func_load_active_conversations had an untyped `external_link` column => schema failed to load.
CREATE FUNCTION messaging.func_load_active_conversations()
RETURNS TABLE(id bigint, type smallint, title text, description text, avatar_id bigint, last_message_id bigint,
              settings jsonb, external_link jsonb, lang text, is_partner boolean, pin_slot integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.type, c.title, c.description, c.avatar_id, c.last_message_id, c.settings, c.external_link,
           c.lang::text, c.is_partner, c.pin_slot
    FROM messaging.conversations c WHERE c.state = 0
$$;

CREATE FUNCTION messaging.func_load_active_communities()
RETURNS TABLE(id bigint, name text, description text, avatar_id bigint, member_count integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, COALESCE(c.title, ''), COALESCE(c.description, ''), COALESCE(c.avatar_id, 0),
           (SELECT count(*)::integer FROM messaging.members m WHERE m.conversation_id = c.id AND m.role >= 0)
    FROM messaging.conversations c WHERE c.type = 3 AND c.state = 0
$$;

-- Public Community Recommendation System: full active public community snapshot for scoring worker.
CREATE FUNCTION messaging.func_load_active_communities_for_reco()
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

-- Batched member role loader for hierarchical trust computation (all owners/admins + bounded sample of normal members).
CREATE FUNCTION messaging.func_load_community_members_for_trust(p_conv_ids bigint[], p_member_cap integer DEFAULT 200)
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

-- Cold-start seeder: active pinned public communities by language.
CREATE FUNCTION messaging.func_load_active_community_pins()
RETURNS TABLE(conversation_id bigint, lang text, pin_slot integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.lang::text, c.pin_slot
    FROM messaging.conversations c
    WHERE c.type = 3 AND c.state = 0 AND c.pin_slot IS NOT NULL AND c.lang IS NOT NULL AND btrim(c.lang) <> ''
    ORDER BY c.lang ASC, c.pin_slot ASC, c.id ASC
$$;

-- Cold-start seeder: paginated active public community memberships for user:public_comms:{user_id}.
CREATE FUNCTION messaging.func_load_active_public_community_memberships(p_limit integer, p_offset integer)
RETURNS TABLE(user_id bigint, conversation_id bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.user_id, m.conversation_id
    FROM messaging.members m
    JOIN messaging.conversations c ON c.id = m.conversation_id
    WHERE c.type = 3 AND c.state = 0 AND m.role >= 0
    ORDER BY m.id ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 50000) OFFSET GREATEST(p_offset, 0)
$$;

-- Atomic admin pin with collision check and optional force replacement.
CREATE FUNCTION messaging.func_set_community_pin(p_conv_id bigint, p_slot integer, p_force_replace boolean DEFAULT false)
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

-- Atomic idempotent admin unpin.
CREATE FUNCTION messaging.func_unset_community_pin(p_conv_id bigint)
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

-- Atomic admin partner toggle.
CREATE FUNCTION messaging.func_set_community_partner(p_conv_id bigint, p_is_partner boolean)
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

-- Atomic community language update: persists new language and clears any active pin_slot.
CREATE FUNCTION messaging.func_update_community_lang(p_conv_id bigint, p_new_lang text)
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

-- joined_at is timestamptz on output: func_load_active_members.go scans it into time.Time
CREATE FUNCTION messaging.func_load_active_members()
RETURNS TABLE(conversation_id bigint, user_id bigint, role smallint, settings jsonb, unread_count integer,
              frozen_message_id bigint, last_read_message_id bigint, last_message_id bigint, joined_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT m.conversation_id, m.user_id, m.role, m.settings, m.unread_count, m.frozen_message_id,
           m.last_read_message_id, c.last_message_id, util.ms_to_ts(m.joined_at)
    FROM messaging.members m JOIN messaging.conversations c ON c.id = m.conversation_id
    WHERE c.state = 0 AND m.role >= 0
$$;

/* User inbox, newest conversation first. Sort key = COALESCE(last_message_id,0) DESC, conversation id DESC
   (v1: last_message_id DESC NULLS LAST; identical order, now with a deterministic tie-break). */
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

-- Keyset: cursor = (sort key, conversation id) of the last row, where sort key = COALESCE(conv_last_msg_id, 0).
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

CREATE FUNCTION messaging.func_load_members_by_role_paginated(p_conv_id bigint, p_role smallint, p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, conversation_id bigint, user_id bigint, role smallint, joined_at bigint, unread_count integer,
              frozen_message_id bigint, last_read_message_id bigint, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.conversation_id, m.user_id, m.role, m.joined_at, m.unread_count, m.frozen_message_id,
           m.last_read_message_id, m.created_at, m.updated_at
    FROM messaging.members m WHERE m.conversation_id = p_conv_id AND m.role = p_role
    ORDER BY m.joined_at DESC, m.id DESC LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

-- Both `> 0` and `> now` appear so the planner can prove the partial-index predicate of idx_members_restricted.
CREATE FUNCTION messaging.func_load_muted_members_paginated(p_conv_id bigint, p_limit integer, p_offset integer)
RETURNS TABLE(user_id bigint, restricted_until bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.user_id, (m.settings ->> 'restricted_until')::bigint
    FROM messaging.members m
    WHERE m.conversation_id = p_conv_id
      AND (m.settings ->> 'restricted_until')::bigint > 0
      AND (m.settings ->> 'restricted_until')::bigint > util.now_ms()
    ORDER BY (m.settings ->> 'restricted_until')::bigint DESC, m.user_id
    LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

/* ---------------------------------------------------------------------------
   7.13 MODERATION
   v1 proc_create_report inserted into non-existent columns (actor_id, target_id): it could never run.
   --------------------------------------------------------------------------- */
CREATE PROCEDURE moderation.proc_create_report(
    IN p_id bigint, IN p_reporter_id bigint, IN p_target_type smallint, IN p_target_ids bigint[],
    IN p_category smallint, IN p_reason text, IN p_state smallint DEFAULT 0, IN p_importance double precision DEFAULT 0.0)
LANGUAGE sql AS $$
    INSERT INTO moderation.reports (id, reporter_id, target_type, target_ids, category, reason, rationale, state, importance)
    VALUES (p_id, p_reporter_id, p_target_type, p_target_ids, p_category, p_reason, NULL, p_state, p_importance)
$$;

CREATE PROCEDURE moderation.proc_update_report(IN p_report_id bigint, IN p_new_state smallint, IN p_new_rationale text)
LANGUAGE sql AS $$
    UPDATE moderation.reports SET state = p_new_state, rationale = p_new_rationale, updated_at = util.now_ms() WHERE id = p_report_id
$$;

CREATE FUNCTION moderation.func_archive_closed_report(
    p_report_id bigint,
    p_state smallint,
    p_rationale text
)
RETURNS boolean
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE moderation.reports
    SET state = p_state,
        rationale = p_rationale,
        updated_at = util.now_ms()
    WHERE id = p_report_id;
    RETURN FOUND;
END;
$$;

CREATE FUNCTION moderation.func_register_stegano_ban(p_user_id bigint, p_stegano_id text, p_reason text,
                                                     p_source_post_id bigint DEFAULT NULL,
                                                     p_email_hash text DEFAULT NULL,
                                                     p_phone_hash text DEFAULT NULL,
                                                     p_expires_at bigint DEFAULT NULL)
RETURNS void
LANGUAGE sql AS $$
    INSERT INTO moderation.stegano_bans (user_id, stegano_id, reason, source_post_id, email_hash, phone_hash, expires_at, created_at)
    VALUES (p_user_id, p_stegano_id, p_reason, p_source_post_id, p_email_hash, p_phone_hash, p_expires_at, util.now_ms())
    ON CONFLICT (user_id) DO UPDATE
      SET stegano_id = EXCLUDED.stegano_id,
          reason     = EXCLUDED.reason,
          email_hash = COALESCE(EXCLUDED.email_hash, moderation.stegano_bans.email_hash),
          phone_hash = COALESCE(EXCLUDED.phone_hash, moderation.stegano_bans.phone_hash),
          expires_at = COALESCE(EXCLUDED.expires_at, moderation.stegano_bans.expires_at),
          created_at = EXCLUDED.created_at
      $$;

CREATE FUNCTION moderation.func_is_stegano_banned(p_user_id bigint)
RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS(SELECT 1 FROM moderation.stegano_bans b WHERE b.user_id = p_user_id)
$$;

CREATE FUNCTION moderation.func_is_identity_banned(p_email_hash text, p_phone_hash text, p_now_ms bigint)
RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS(
        SELECT 1
        FROM moderation.stegano_bans b
        WHERE (b.expires_at IS NULL OR b.expires_at > p_now_ms)
          AND (
              (p_email_hash IS NOT NULL AND p_email_hash <> '' AND b.email_hash = p_email_hash)
              OR
              (p_phone_hash IS NOT NULL AND p_phone_hash <> '' AND b.phone_hash = p_phone_hash)
          )
    )
$$;

CREATE FUNCTION moderation.func_register_banned_device(
    p_device_hash text,
    p_device_type text,
    p_user_id bigint,
    p_reason text,
    p_expires_at bigint DEFAULT NULL
)
RETURNS void
LANGUAGE sql AS $$
    INSERT INTO moderation.banned_devices (device_hash, device_type, user_id, reason, expires_at, created_at)
    VALUES (p_device_hash, COALESCE(NULLIF(p_device_type, ''), 'firebase_installation_id'), p_user_id, COALESCE(p_reason, ''), p_expires_at, util.now_ms())
    ON CONFLICT (device_hash, device_type) DO UPDATE
      SET user_id    = EXCLUDED.user_id,
          reason     = EXCLUDED.reason,
          expires_at = COALESCE(EXCLUDED.expires_at, moderation.banned_devices.expires_at),
          created_at = EXCLUDED.created_at
$$;

CREATE FUNCTION moderation.func_is_device_banned(p_device_hash text, p_device_type text, p_now_ms bigint)
RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS(
        SELECT 1
        FROM moderation.banned_devices d
        WHERE d.device_hash = p_device_hash
          AND d.device_type = COALESCE(NULLIF(p_device_type, ''), 'firebase_installation_id')
          AND (d.expires_at IS NULL OR d.expires_at > p_now_ms)
    )
$$;

CREATE FUNCTION moderation.func_purge_expired_banned_devices(p_now_ms bigint, p_limit integer DEFAULT 1000)
RETURNS TABLE(device_hash text, device_type text)
LANGUAGE plpgsql AS $$
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 1000;
    END IF;
    RETURN QUERY
    WITH doomed AS (
        SELECT d.device_hash, d.device_type
        FROM moderation.banned_devices d
        WHERE d.expires_at IS NOT NULL
          AND d.expires_at <= p_now_ms
        LIMIT p_limit
    )
    DELETE FROM moderation.banned_devices d
    USING doomed x
    WHERE d.device_hash = x.device_hash AND d.device_type = x.device_type
    RETURNING d.device_hash, d.device_type;
END;
$$;

CREATE FUNCTION moderation.func_register_banned_certification(
    p_cert_hash text,
    p_user_id bigint,
    p_provider text,
    p_reason text,
    p_expires_at bigint DEFAULT NULL
)
RETURNS void
LANGUAGE sql AS $$
    INSERT INTO moderation.banned_certifications (cert_hash, user_id, provider, reason, expires_at, created_at)
    VALUES (p_cert_hash, p_user_id, COALESCE(p_provider, ''), COALESCE(p_reason, ''), p_expires_at, util.now_ms())
    ON CONFLICT (cert_hash) DO UPDATE
      SET user_id    = EXCLUDED.user_id,
          provider   = COALESCE(NULLIF(EXCLUDED.provider, ''), moderation.banned_certifications.provider),
          reason     = EXCLUDED.reason,
          expires_at = COALESCE(EXCLUDED.expires_at, moderation.banned_certifications.expires_at),
          created_at = EXCLUDED.created_at
$$;

CREATE FUNCTION moderation.func_is_certification_banned(p_cert_hash text, p_now_ms bigint)
RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS(
        SELECT 1
        FROM moderation.banned_certifications c
        WHERE c.cert_hash = p_cert_hash
          AND (c.expires_at IS NULL OR c.expires_at > p_now_ms)
    )
$$;

CREATE FUNCTION moderation.func_purge_expired_banned_certifications(p_now_ms bigint, p_limit integer DEFAULT 1000)
RETURNS TABLE(cert_hash text)
LANGUAGE plpgsql AS $$
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 1000;
    END IF;
    RETURN QUERY
    WITH doomed AS (
        SELECT c.cert_hash
        FROM moderation.banned_certifications c
        WHERE c.expires_at IS NOT NULL
          AND c.expires_at <= p_now_ms
        LIMIT p_limit
    )
    DELETE FROM moderation.banned_certifications c
    USING doomed x
    WHERE c.cert_hash = x.cert_hash
    RETURNING c.cert_hash;
END;
$$;

CREATE FUNCTION content.func_list_banned_user_media_pdq(p_after_blob_id bigint, p_limit integer DEFAULT 500)
RETURNS TABLE(blob_id bigint, owner_id bigint, sha256 text, pdq_hash bytea)
LANGUAGE sql STABLE AS $$
    SELECT DISTINCT ON (v.blob_id)
        v.blob_id,
        m.owner_id,
        v.sha256::text,
        v.pdq_hash
    FROM content.media_visual_index v
    INNER JOIN content.media m ON m.blob_id = v.blob_id
    INNER JOIN moderation.stegano_bans sb ON sb.user_id = m.owner_id
    WHERE v.blob_id > COALESCE(p_after_blob_id, 0)
      AND v.pdq_hash IS NOT NULL
      AND v.index_status = 1
    ORDER BY v.blob_id ASC
    LIMIT GREATEST(COALESCE(p_limit, 500), 1)
$$;

CREATE FUNCTION moderation.func_load_quarantined_media_paginated(p_limit integer, p_offset integer)
RETURNS TABLE(id bigint, owner_id bigint, blob_id bigint, storage_path text, visibility smallint, ia_score double precision, created_at bigint, updated_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.owner_id, COALESCE(m.blob_id, 0)::bigint, COALESCE(m.storage_path, ''), m.visibility, COALESCE(m.ia_score, 0.0), m.created_at, m.updated_at
    FROM content.media m
    WHERE m.visibility = 2
    ORDER BY m.ia_score DESC, m.created_at ASC, m.id ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

CREATE FUNCTION moderation.func_load_pending_reports_paginated(
    p_limit integer,
    p_offset integer,
    p_origin_filter smallint DEFAULT NULL,
    p_target_type_filter smallint DEFAULT NULL
)
RETURNS TABLE(
    id bigint, reporter_id bigint, report_origin smallint, target_type smallint, target_ids bigint[],
    target_owner_id bigint, author_trust_score double precision, ia_score_max double precision,
    accumulated_report_score double precision, report_count integer, category smallint,
    reason text, rationale text, state smallint, importance double precision,
    created_at bigint, updated_at bigint
)
LANGUAGE sql STABLE AS $$
    SELECT r.id, COALESCE(r.reporter_id, 0), r.report_origin, r.target_type, r.target_ids,
           r.target_owner_id, r.author_trust_score, r.ia_score_max,
           r.accumulated_report_score, r.report_count, r.category,
           COALESCE(r.reason, ''), COALESCE(r.rationale, ''), r.state, r.importance,
           r.created_at, r.updated_at
    FROM moderation.reports r
    WHERE r.state = 0
      AND (p_origin_filter IS NULL OR r.report_origin = p_origin_filter)
      AND (p_target_type_filter IS NULL OR r.target_type = p_target_type_filter)
    ORDER BY r.importance DESC, r.created_at ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 100) OFFSET GREATEST(p_offset, 0)
$$;

/* ---------------------------------------------------------------------------
   7.14 VIEWS schema — read projections
   post_engagement_view now READS the denormalised counters instead of re-aggregating likes/comments per row.
   Consistency model: counters are worker-maintained (eventually consistent, drift repairable with
   content.func_reconcile_post_counters). conversation_summary lost a comma in v1 (syntax error).
   --------------------------------------------------------------------------- */
CREATE VIEW views.user_public_profile AS
SELECT u.id AS user_id, u.username, u.first_name, u.last_name, u.birthdate, u.sex, u.bio, u.profile_picture_id,
       u.grade, u.location, u.school, u.work, u.badges
FROM auth.users u;

CREATE VIEW views.user_relations_view AS
SELECT r.id AS relation_id, r.primary_id AS follower_id, u1.username AS follower_username,
       r.secondary_id AS followed_id, u2.username AS followed_username, r.state, r.created_at
FROM auth.relations r JOIN auth.users u1 ON r.primary_id = u1.id JOIN auth.users u2 ON r.secondary_id = u2.id;

CREATE VIEW views.conversation_participants_view AS
SELECT cm.conversation_id, cm.user_id, u.username, u.first_name, u.last_name, cm.role, cm.settings, cm.joined_at,
       cm.unread_count, cm.last_read_message_id, conv.type AS conversation_type, conv.title AS conversation_title,
       conv.description AS conversation_description, conv.avatar_id AS conversation_avatar_id,
       conv.state AS conversation_state, conv.created_at AS conversation_created_at
FROM messaging.members cm JOIN messaging.conversations conv ON cm.conversation_id = conv.id JOIN auth.users u ON cm.user_id = u.id;

CREATE VIEW views.conversation_summary AS
SELECT cm.conversation_id, cm.user_id, cm.role, cm.settings, cm.joined_at, cm.unread_count,
       last_msg.id AS last_message_id, last_msg.sender_id AS last_sender_id, last_msg.message_type AS last_message_type,
       last_msg.content AS last_message_content, last_msg.created_at AS last_message_time
FROM messaging.members cm
LEFT JOIN LATERAL (
    SELECT m.id, m.sender_id, m.message_type, m.content, m.created_at
    FROM messaging.messages m
    WHERE m.conversation_id = cm.conversation_id AND (cm.frozen_message_id IS NULL OR m.id <= cm.frozen_message_id)
    ORDER BY m.created_at DESC LIMIT 1) last_msg ON true;

CREATE VIEW views.conversation_user_view AS
SELECT cm.user_id, array_agg(cm.conversation_id ORDER BY last_msg.created_at DESC NULLS LAST) AS conversation_ids
FROM messaging.members cm
LEFT JOIN LATERAL (
    SELECT m.created_at FROM messaging.messages m
    WHERE m.conversation_id = cm.conversation_id AND m.sender_id <> cm.user_id
      AND (cm.frozen_message_id IS NULL OR m.id <= cm.frozen_message_id)
    ORDER BY m.created_at DESC LIMIT 1) last_msg ON true
GROUP BY cm.user_id;

CREATE VIEW views.post_engagement_view AS
SELECT p.id AS post_id, p.user_id, p.content, p.media_ids, p.visibility, p.location, p.created_at, p.updated_at,
       p.vector, p.vector_version, p.report_count,
       p.like_count::bigint AS like_count, p.comment_count::bigint AS comment_count
FROM content.posts p;

/* Dynamic uniqueness probe. %I quoting makes it injection-safe; kept as-is (callers pass an entity->table map). */
CREATE FUNCTION views.func_check_unique(p_schema text, p_table text, p_field text, p_value text) RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
DECLARE v_exists boolean;
BEGIN
    EXECUTE format('SELECT EXISTS(SELECT 1 FROM %I.%I WHERE %I = $1)', p_schema, p_table, p_field) INTO v_exists USING p_value;
    RETURN v_exists;
END;
$$;

/* =============================================================================
   SECTION 8 — views.func_* wrappers (unreferenced by the supplied Go sources; retained, types aligned)
   ============================================================================= */
CREATE FUNCTION views.func_load_user_public_profile(p_user_id bigint DEFAULT NULL)
RETURNS TABLE(user_id bigint, username text, first_name text, last_name text, birthdate bigint, sex smallint, bio text,
              profile_picture_id bigint, grade smallint, location text, school text, work text, badges jsonb)
LANGUAGE sql STABLE AS $$ SELECT * FROM views.user_public_profile v WHERE p_user_id IS NULL OR v.user_id = p_user_id $$;

CREATE FUNCTION views.func_load_user_relations_view(p_follower_id bigint DEFAULT NULL, p_followed_id bigint DEFAULT NULL)
RETURNS TABLE(relation_id bigint, follower_id bigint, follower_username text, followed_id bigint, followed_username text,
              state smallint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT * FROM views.user_relations_view v
    WHERE (p_follower_id IS NULL OR v.follower_id = p_follower_id) AND (p_followed_id IS NULL OR v.followed_id = p_followed_id)
$$;

CREATE FUNCTION views.func_load_conversation_participants_view(p_conversation_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL)
RETURNS TABLE(conversation_id bigint, user_id bigint, username text, first_name text, last_name text, role smallint,
              settings jsonb, joined_at bigint, unread_count integer, last_read_message_id bigint, conversation_type smallint,
              conversation_title text, conversation_description text, conversation_avatar_id bigint,
              conversation_state smallint, conversation_created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT * FROM views.conversation_participants_view v
    WHERE (p_conversation_id IS NULL OR v.conversation_id = p_conversation_id) AND (p_user_id IS NULL OR v.user_id = p_user_id)
$$;

CREATE FUNCTION views.func_load_conversation_summary(p_conversation_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL)
RETURNS TABLE(conversation_id bigint, user_id bigint, role smallint, settings jsonb, joined_at bigint, unread_count integer,
              last_message_id bigint, last_sender_id bigint, last_message_type smallint, last_message_content text,
              last_message_time bigint)
LANGUAGE sql STABLE AS $$
    SELECT * FROM views.conversation_summary s
    WHERE (p_conversation_id IS NULL OR s.conversation_id = p_conversation_id) AND (p_user_id IS NULL OR s.user_id = p_user_id)
$$;

CREATE FUNCTION views.func_load_conversation_user_view(p_user_id bigint DEFAULT NULL)
RETURNS TABLE(user_id bigint, conversation_ids bigint[])
LANGUAGE sql STABLE AS $$ SELECT * FROM views.conversation_user_view v WHERE p_user_id IS NULL OR v.user_id = p_user_id $$;

CREATE FUNCTION views.func_load_post_engagement_view(p_post_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL)
RETURNS TABLE(post_id bigint, user_id bigint, content text, media_ids bigint[], visibility smallint, location text,
              created_at bigint, updated_at bigint, vector real[], vector_version integer, report_count integer,
              like_count bigint, comment_count bigint)
LANGUAGE sql STABLE AS $$
    SELECT * FROM views.post_engagement_view v
    WHERE (p_post_id IS NULL OR v.post_id = p_post_id) AND (p_user_id IS NULL OR v.user_id = p_user_id)
$$;
/* =============================================================================
   SECTION 9 — LEGACY COMPATIBILITY (remove after the Go repositories adopt the explicit API; review §12 step 12)
   9a  Catch-all entry points STILL CALLED by the current repository. Same name/args, deterministic dispatch to the
       explicit functions above. Behaviour change common to all: when EVERY filter is NULL they return NO ROWS
       (v1 returned the entire table).
   ============================================================================= */

/* func_load_user.go: SELECT * FROM auth.func_load_user($1,$2,$3,$4). First non-NULL key picks the index, the rest filter. */
CREATE FUNCTION auth.func_load_user(
    p_id bigint DEFAULT NULL, p_username text DEFAULT NULL, p_email text DEFAULT NULL, p_phone text DEFAULT NULL)
RETURNS SETOF auth.users_l3
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF p_id IS NOT NULL THEN
        RETURN QUERY SELECT u.* FROM auth.func_get_user_by_id(p_id) u
                     WHERE (p_username IS NULL OR u.username = btrim(p_username))
                       AND (p_email IS NULL OR lower(btrim(u.email)) = lower(btrim(p_email)))
                       AND (p_phone IS NULL OR u.phone = btrim(p_phone));
    ELSIF p_username IS NOT NULL THEN
        RETURN QUERY SELECT u.* FROM auth.func_get_user_by_username(p_username) u
                     WHERE (p_email IS NULL OR lower(btrim(u.email)) = lower(btrim(p_email)))
                       AND (p_phone IS NULL OR u.phone = btrim(p_phone));
    ELSIF p_email IS NOT NULL THEN
        RETURN QUERY SELECT u.* FROM auth.func_get_user_by_email(p_email) u
                     WHERE (p_phone IS NULL OR u.phone = btrim(p_phone));
    ELSIF p_phone IS NOT NULL THEN
        RETURN QUERY SELECT u.* FROM auth.func_get_user_by_phone(p_phone) u;
    END IF;
END;
$$;

/* func_load_session.go / func_load_all_user_sessions.go. Unlike v1, a device id no longer bypasses the other filters. */
CREATE FUNCTION auth.func_load_sessions(
    p_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL,
    p_firebase_installation_id text DEFAULT NULL, p_master_token text DEFAULT NULL)
RETURNS SETOF auth.sessions_l3
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF p_id IS NOT NULL THEN
        RETURN QUERY SELECT s.* FROM auth.func_get_session_by_id(p_id) s
                     WHERE (p_user_id IS NULL OR s.user_id = p_user_id)
                       AND (p_firebase_installation_id IS NULL OR s.firebase_installation_id = p_firebase_installation_id)
                       AND (p_master_token IS NULL OR s.master_token = p_master_token);
    ELSIF p_user_id IS NOT NULL AND p_firebase_installation_id IS NOT NULL THEN
        RETURN QUERY SELECT s.* FROM auth.func_get_session_by_user_device(p_user_id, p_firebase_installation_id) s
                     WHERE (p_master_token IS NULL OR s.master_token = p_master_token);
    ELSIF p_master_token IS NOT NULL THEN
        RETURN QUERY SELECT s.* FROM auth.func_get_session_by_master_token(p_master_token) s
                     WHERE (p_user_id IS NULL OR s.user_id = p_user_id)
                       AND (p_firebase_installation_id IS NULL OR s.firebase_installation_id = p_firebase_installation_id);
    ELSIF p_firebase_installation_id IS NOT NULL THEN
        RETURN QUERY SELECT s.* FROM auth.func_get_latest_session_by_device(p_firebase_installation_id) s;
    ELSIF p_user_id IS NOT NULL THEN
        RETURN QUERY SELECT s.* FROM auth.func_list_sessions_by_user(p_user_id) s;
    END IF;
END;
$$;

/* func_load_user_settings.go: called as (NULL, user_id). */
CREATE FUNCTION auth.func_load_user_settings(p_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL)
RETURNS TABLE(id bigint, user_id bigint, privacy jsonb, notifications jsonb, display_and_content jsonb,
              telemetry_vector real[], telemetry_tags text[], telemetry_timestamp bigint, telemetry_lang_weights jsonb)
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF p_user_id IS NOT NULL THEN
        RETURN QUERY SELECT g.* FROM auth.func_get_user_settings(p_user_id) g WHERE (p_id IS NULL OR g.id = p_id);
    ELSIF p_id IS NOT NULL THEN
        RETURN QUERY SELECT s.id, s.user_id, s.privacy, s.notifications, s.display_and_content,
                            s.telemetry_vector, s.telemetry_tags, COALESCE(s.telemetry_timestamp, 0),
                            COALESCE(s.telemetry_lang_weights, '{}'::jsonb)
                     FROM auth.user_settings s WHERE s.id = p_id;
    END IF;
END;
$$;

/* func_load_posts.go calls (NULL, $ids, NULL, 0) and expects "all hydratable posts". In v1 an explicit NULL
   p_visibility did NOT select the DEFAULT array: `visibility = ANY(NULL)` is NULL, so the call returned ZERO rows.
   Now NULL = any live visibility (0/1/2). Default of p_visibility changed ARRAY[0,1] -> NULL accordingly. */
CREATE FUNCTION content.func_load_posts(
    p_user_id bigint DEFAULT NULL, p_post_ids bigint[] DEFAULT NULL,
    p_visibility smallint[] DEFAULT NULL, p_order_mode integer DEFAULT 0)
RETURNS SETOF content.posts_l3
LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF p_order_mode = 1 THEN
        RETURN QUERY SELECT * FROM content.posts_l3 v
                     WHERE v.visibility >= 0 AND (p_user_id IS NULL OR v.user_id = p_user_id)
                       AND (p_post_ids IS NULL OR v.id = ANY(p_post_ids))
                       AND (p_visibility IS NULL OR v.visibility = ANY(p_visibility))
                     ORDER BY v.created_at ASC, v.id ASC;
    ELSE
        RETURN QUERY SELECT * FROM content.posts_l3 v
                     WHERE v.visibility >= 0 AND (p_user_id IS NULL OR v.user_id = p_user_id)
                       AND (p_post_ids IS NULL OR v.id = ANY(p_post_ids))
                       AND (p_visibility IS NULL OR v.visibility = ANY(p_visibility))
                     ORDER BY v.created_at DESC, v.id DESC;
    END IF;
END;
$$;

/* func_load_likes.go: filters by target_type/target_id/user_id, newest(0)/oldest(1) first. created_at stays timestamptz. */
CREATE FUNCTION content.func_load_likes(
    p_target_type smallint DEFAULT NULL, p_target_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL,
    p_limit integer DEFAULT 100, p_order_mode smallint DEFAULT 0)
RETURNS TABLE(id bigint, target_type smallint, target_id bigint, user_id bigint, created_at timestamptz)
LANGUAGE plpgsql STABLE AS $$
BEGIN
    RETURN QUERY
    SELECT l.id, l.target_type, l.target_id, l.user_id, l.created_at FROM content.likes l
    WHERE (p_target_type IS NULL OR l.target_type = p_target_type)
      AND (p_target_id   IS NULL OR l.target_id   = p_target_id)
      AND (p_user_id     IS NULL OR l.user_id     = p_user_id)
    ORDER BY CASE WHEN p_order_mode = 0 THEN l.created_at END DESC, CASE WHEN p_order_mode = 1 THEN l.created_at END ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 1000);
END;
$$;

/* ---------------------------------------------------------------------------
   9a' Functions with NO caller in the supplied Go sources. Retained (a service outside the supplied tree may use
   them); types aligned with the new storage. Candidates for removal after `track_functions = 'all'` shows zero calls.
   --------------------------------------------------------------------------- */
CREATE FUNCTION auth.func_load_relations(
    p_id bigint DEFAULT NULL, p_primary_id bigint DEFAULT NULL, p_secondary_id bigint DEFAULT NULL, p_state smallint DEFAULT NULL)
RETURNS TABLE(id bigint, primary_id bigint, secondary_id bigint, state smallint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT r.id, r.primary_id, r.secondary_id, r.state, r.created_at FROM auth.relations r
    WHERE (p_id IS NULL OR r.id = p_id) AND (p_primary_id IS NULL OR r.primary_id = p_primary_id)
      AND (p_secondary_id IS NULL OR r.secondary_id = p_secondary_id) AND (p_state IS NULL OR r.state = p_state)
$$;

CREATE FUNCTION content.func_load_comments(
    p_post_id bigint DEFAULT NULL, p_user_id bigint DEFAULT NULL, p_limit integer DEFAULT 100, p_order_mode smallint DEFAULT 0)
RETURNS TABLE(id bigint, post_id bigint, user_id bigint, content text, visibility integer, like_count integer,
              score integer, created_at timestamptz, updated_at timestamptz)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at
    FROM content.comments c
    WHERE c.visibility = 0 AND (p_post_id IS NULL OR c.post_id = p_post_id) AND (p_user_id IS NULL OR c.user_id = p_user_id)
    ORDER BY CASE WHEN p_order_mode = 0 THEN c.created_at END DESC, CASE WHEN p_order_mode = 1 THEN c.score END DESC,
             CASE WHEN p_order_mode = 2 THEN c.created_at END ASC
    LIMIT LEAST(GREATEST(p_limit, 1), 1000)
$$;

CREATE FUNCTION content.func_load_media(p_owner_id bigint DEFAULT NULL, p_media_ids bigint[] DEFAULT NULL,
                                        p_order_mode smallint DEFAULT 0)
RETURNS TABLE(id bigint, owner_id bigint, storage_path text, visibility smallint, created_at bigint)
LANGUAGE sql STABLE AS $$
    SELECT m.id, m.owner_id, m.storage_path, m.visibility, m.created_at FROM content.media m
    WHERE m.visibility = 1 AND (p_owner_id IS NULL OR m.owner_id = p_owner_id)
                           AND (p_media_ids IS NULL OR m.id = ANY(p_media_ids))
    ORDER BY CASE WHEN p_order_mode = 0 THEN m.created_at END DESC, CASE WHEN p_order_mode = 1 THEN m.created_at END ASC
$$;

CREATE FUNCTION messaging.func_load_conversation(p_user_id bigint)
RETURNS TABLE(conversation_id bigint, title text, description text, avatar_id bigint, type smallint, conversation_settings jsonb,
              external_link jsonb, state smallint, created_at bigint, last_message_id bigint, joined_at bigint,
              frozen_message_id bigint, last_read_message_id bigint, role smallint, settings jsonb, unread_count integer)
LANGUAGE sql STABLE AS $$
    SELECT c.id, c.title, c.description, c.avatar_id, c.type, c.settings, c.external_link, c.state, c.created_at,
           c.last_message_id, m.joined_at, m.frozen_message_id, m.last_read_message_id, m.role, m.settings, m.unread_count
    FROM messaging.members m JOIN messaging.conversations c ON c.id = m.conversation_id
    WHERE m.user_id = p_user_id AND c.state <> 1
$$;

CREATE FUNCTION messaging.func_load_members(p_conversation_id bigint)
RETURNS TABLE(user_id bigint, username text, grade smallint, banned boolean, desactivated boolean,
              profile_picture_storage_path text, role smallint, settings jsonb, joined_at bigint, unread_count integer)
LANGUAGE sql STABLE AS $$
    SELECT u.id, u.username, u.grade, u.banned, u.desactivated, med.storage_path, m.role, m.settings, m.joined_at, m.unread_count
    FROM messaging.members m JOIN auth.users u ON u.id = m.user_id LEFT JOIN content.media med ON med.id = u.profile_picture_id
    WHERE m.conversation_id = p_conversation_id
$$;

CREATE FUNCTION messaging.func_load_messages(p_conversation_id bigint) RETURNS SETOF messaging.messages
LANGUAGE sql STABLE AS $$
    SELECT * FROM messaging.messages WHERE conversation_id = p_conversation_id AND visibility = true ORDER BY created_at ASC
$$;

/* =============================================================================
   SECTION 9b — OPTIONAL: ASSIGNMENT CAST timestamptz -> bigint
   worker/postgres_batch.go runs `UPDATE content.media|messaging.messages SET updated_at = NOW()` while the very same
   columns are COPY-loaded with epoch-ms integers (D1). A plain column type cannot satisfy both. ASSIGNMENT casts apply
   only to INSERT/UPDATE target conversion (never to expressions/comparisons), so this makes NOW() land as epoch-ms.
   Needs superuser (owner of the built-in types). On managed PostgreSQL where it is refused, the block only RAISES A
   NOTICE: message soft-delete and the media cascade then require the Go change documented in review §10 (WB-2).
   ============================================================================= */
DO $$
BEGIN
    CREATE CAST (timestamptz AS bigint) WITH FUNCTION util.ts_to_ms(timestamptz) AS ASSIGNMENT;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'numan: CREATE CAST (timestamptz AS bigint) refused (%). See review.md WB-2.', SQLERRM;
    WHEN duplicate_object THEN
        NULL;
END;
$$;

/* =============================================================================
   MIGRATION DDD : FONCTIONS DE MUTATION BATCH (DML)
   ============================================================================= */

-- 1. Upsert pour les réactions de messages
CREATE FUNCTION messaging.func_upsert_message_reaction(p_id bigint, p_message_id bigint, p_user_id bigint, p_reaction text, p_created_at bigint) RETURNS void
    LANGUAGE sql AS $$
    INSERT INTO messaging.message_reactions (id, message_id, user_id, reaction, created_at)
    VALUES (p_id, p_message_id, p_user_id, p_reaction, p_created_at)
    ON CONFLICT (message_id, user_id)
    DO UPDATE SET reaction = EXCLUDED.reaction, created_at = EXCLUDED.created_at;
$$;

-- 2. Suppression physique d'un like (cible polymorphe)
CREATE FUNCTION content.func_delete_like(p_target_type smallint, p_target_id bigint, p_user_id bigint) RETURNS void
    LANGUAGE sql AS $$
DELETE FROM content.likes WHERE target_type = p_target_type AND target_id = p_target_id AND user_id = p_user_id;
$$;

-- 3. Suppression physique d'une relation
CREATE FUNCTION auth.func_delete_relation(p_primary_id bigint, p_secondary_id bigint) RETURNS void
    LANGUAGE sql AS $$
DELETE FROM auth.relations WHERE primary_id = p_primary_id AND secondary_id = p_secondary_id;
$$;

-- 4. Suppression physique d'une réaction de message
CREATE FUNCTION messaging.func_delete_message_reaction(p_message_id bigint, p_user_id bigint) RETURNS void
    LANGUAGE sql AS $$
DELETE FROM messaging.message_reactions WHERE message_id = p_message_id AND user_id = p_user_id;
$$;

-- 5. Suppression logique (Soft Delete) en masse pour les Posts et exécution des cascades
CREATE FUNCTION content.func_bulk_soft_delete_posts(p_ids bigint[], p_media_visibility smallint) RETURNS void
    LANGUAGE sql AS $$
UPDATE content.posts SET visibility = -1, updated_at = util.now_ms() WHERE id = ANY(p_ids);
UPDATE content.comments SET visibility = -1, updated_at = now() WHERE post_id = ANY(p_ids);
DELETE FROM content.likes WHERE target_type = 0 AND target_id = ANY(p_ids);
DELETE FROM content.saved WHERE post_id = ANY(p_ids);
UPDATE content.media SET visibility = p_media_visibility, updated_at = util.now_ms() WHERE id IN (SELECT unnest(media_ids) FROM content.posts WHERE id = ANY(p_ids));
$$;

-- 6. Suppression logique en masse pour les Messages et purge des réactions
CREATE FUNCTION messaging.func_bulk_soft_delete_messages(p_ids bigint[]) RETURNS void
    LANGUAGE sql AS $$
UPDATE messaging.messages SET visibility = false, updated_at = util.now_ms() WHERE id = ANY(p_ids);
DELETE FROM messaging.message_reactions WHERE message_id = ANY(p_ids);
$$;

-- 7. Suppression logique en masse pour les Commentaires
CREATE FUNCTION content.func_bulk_soft_delete_comments(p_ids bigint[]) RETURNS void
    LANGUAGE sql AS $$
UPDATE content.comments SET visibility = -1, updated_at = now() WHERE id = ANY(p_ids);
$$;

-- 8. Utilitaire dynamique (PL/pgSQL) pour centraliser les Hard Deletes génériques
CREATE FUNCTION util.func_bulk_hard_delete(p_schema text, p_table text, p_ids bigint[]) RETURNS void
    LANGUAGE plpgsql AS $$
BEGIN
EXECUTE format('DELETE FROM %I.%I WHERE id = ANY($1)', p_schema, p_table) USING p_ids;
END;
$$;

-- 9. Hard Delete atomique en masse pour les Posts (hors legal_holds actifs) + bascule médias non partagés vers visibility = -3
CREATE FUNCTION content.func_bulk_hard_delete_posts(p_ids bigint[]) RETURNS void
    LANGUAGE plpgsql AS $$
DECLARE
    v_eligible_ids bigint[];
    v_now          bigint := util.now_ms();
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN;
    END IF;

    SELECT ARRAY(
        SELECT p.id
        FROM content.posts p
        WHERE p.id = ANY(p_ids)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND ((lh.target_type = 0 AND lh.target_id = p.id) OR lh.post_id = p.id)
          )
    ) INTO v_eligible_ids;

    IF v_eligible_ids IS NULL OR cardinality(v_eligible_ids) = 0 THEN
        RETURN;
    END IF;

    -- Bascule les médias liés non partagés vers visibility = -3 (2-phase S3 worker)
    UPDATE content.media m
    SET visibility = -3, updated_at = v_now, purge_claimed_at = NULL
    WHERE m.id IN (SELECT DISTINCT unnest(p.media_ids) FROM content.posts p WHERE p.id = ANY(v_eligible_ids))
      AND NOT EXISTS (
          SELECT 1 FROM moderation.legal_holds lh
          WHERE lh.released_at IS NULL AND lh.target_type = 4 AND lh.target_id = m.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM content.posts op
          WHERE op.id <> ALL(v_eligible_ids) AND op.media_ids @> ARRAY[m.id]
      )
      AND NOT EXISTS (
          SELECT 1 FROM content.articles a
          WHERE a.visibility >= 0
            AND (a.cover_media_id = m.id OR a.markdown_media_id = m.id OR a.attachment_media_ids @> ARRAY[m.id])
      )
      AND NOT EXISTS (
          SELECT 1 FROM auth.users u WHERE u.profile_picture_id = m.id
      );

    -- Purge des likes sur les commentaires enfants et sur les posts
    DELETE FROM content.likes
    WHERE (target_type = 0 AND target_id = ANY(v_eligible_ids))
       OR (target_type = 1 AND target_id IN (SELECT c.id FROM content.comments c WHERE c.post_id = ANY(v_eligible_ids)));

    DELETE FROM content.saved WHERE post_id = ANY(v_eligible_ids);
    DELETE FROM content.comments WHERE post_id = ANY(v_eligible_ids);
    DELETE FROM content.posts WHERE id = ANY(v_eligible_ids);
END;
$$;

-- 10. Hard Delete atomique en masse pour les Commentaires (hors legal_holds actifs)
CREATE FUNCTION content.func_bulk_hard_delete_comments(p_ids bigint[]) RETURNS void
    LANGUAGE plpgsql AS $$
DECLARE
    v_eligible_ids bigint[];
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN;
    END IF;

    SELECT ARRAY(
        SELECT c.id
        FROM content.comments c
        WHERE c.id = ANY(p_ids)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL AND lh.target_type = 1 AND lh.target_id = c.id
          )
    ) INTO v_eligible_ids;

    IF v_eligible_ids IS NULL OR cardinality(v_eligible_ids) = 0 THEN
        RETURN;
    END IF;

    DELETE FROM content.likes WHERE target_type = 1 AND target_id = ANY(v_eligible_ids);
    DELETE FROM content.comments WHERE id = ANY(v_eligible_ids);
END;
$$;

-- 11. Hard Delete atomique en masse pour les Messages (hors legal_holds actifs) + bascule médias joints vers visibility = -3
CREATE FUNCTION messaging.func_bulk_hard_delete_messages(p_ids bigint[]) RETURNS void
    LANGUAGE plpgsql AS $$
DECLARE
    v_eligible_ids bigint[];
    v_now          bigint := util.now_ms();
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN;
    END IF;

    SELECT ARRAY(
        SELECT m.id
        FROM messaging.messages m
        WHERE m.id = ANY(p_ids)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL AND lh.target_type = 3 AND lh.target_id = m.id
          )
    ) INTO v_eligible_ids;

    IF v_eligible_ids IS NULL OR cardinality(v_eligible_ids) = 0 THEN
        RETURN;
    END IF;

    -- Bascule les médias joints (attachments->>'media_id') non partagés vers visibility = -3
    UPDATE content.media med
    SET visibility = -3, updated_at = v_now, purge_claimed_at = NULL
    WHERE med.id IN (
        SELECT DISTINCT (msg.attachments ->> 'media_id')::bigint
        FROM messaging.messages msg
        WHERE msg.id = ANY(v_eligible_ids)
          AND msg.attachments ? 'media_id'
          AND (msg.attachments ->> 'media_id') ~ '^[0-9]+$'
    )
      AND NOT EXISTS (
          SELECT 1 FROM moderation.legal_holds lh
          WHERE lh.released_at IS NULL AND lh.target_type = 4 AND lh.target_id = med.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM messaging.messages om
          WHERE om.id <> ALL(v_eligible_ids)
            AND om.attachments ? 'media_id'
            AND om.attachments -> 'media_id' = to_jsonb(med.id)
      )
      AND NOT EXISTS (
          SELECT 1 FROM content.posts p WHERE p.media_ids @> ARRAY[med.id]
      );

    DELETE FROM messaging.message_reactions WHERE message_id = ANY(v_eligible_ids);
    UPDATE messaging.conversations SET last_message_id = NULL WHERE last_message_id = ANY(v_eligible_ids);
    DELETE FROM messaging.messages WHERE id = ANY(v_eligible_ids);
END;
$$;

-- 12. Marquage des médias pour purge physique 2-phase S3 (visibility = -3), hors legal_holds actifs
CREATE FUNCTION content.func_mark_media_pending_hard_delete(p_ids bigint[]) RETURNS void
    LANGUAGE sql AS $$
    UPDATE content.media m
    SET visibility = -3,
        updated_at = util.now_ms(),
        purge_claimed_at = NULL
    WHERE m.id = ANY(p_ids)
      AND NOT EXISTS (
          SELECT 1 FROM moderation.legal_holds lh
          WHERE lh.released_at IS NULL
            AND lh.target_type = 4
            AND lh.target_id = m.id
      );
$$;

/* =============================================================================
   SECTION 10 — DISCOVERY MAP & POINTS OF INTEREST (POI - L3 AUTHORITATIVE)
   ============================================================================= */

DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS postgis;
EXCEPTION
    WHEN OTHERS THEN
        RAISE NOTICE 'numan: PostGIS extension unavailable (%). Falling back to B-Tree spatial coordinate indexing.', SQLERRM;
END;
$$;

CREATE TABLE content.pois (
    id               bigint           NOT NULL,
    type             smallint         DEFAULT 0 NOT NULL,
    title            varchar(200)     NOT NULL,
    description      varchar(500)     DEFAULT ''::varchar NOT NULL,
    latitude         double precision NOT NULL,
    longitude        double precision NOT NULL,
    address          varchar(500)     DEFAULT ''::varchar NOT NULL,
    phone            varchar(64),
    website          varchar(512),
    rating           double precision DEFAULT 0.0 NOT NULL,
    comment_count    integer          DEFAULT 0 NOT NULL,
    media_ids        bigint[]         DEFAULT '{}'::bigint[] NOT NULL,
    google_maps_link varchar(512),
    apple_maps_link  varchar(512),
    visibility       smallint         DEFAULT 0 NOT NULL,
    created_at       bigint           DEFAULT util.now_ms() NOT NULL,
    updated_at       bigint           DEFAULT util.now_ms() NOT NULL,
    CONSTRAINT pois_pkey PRIMARY KEY (id),
    CONSTRAINT pois_latitude_range CHECK (latitude >= -90.0 AND latitude <= 90.0),
    CONSTRAINT pois_longitude_range CHECK (longitude >= -180.0 AND longitude <= 180.0),
    CONSTRAINT pois_rating_range CHECK (rating >= 0.0 AND rating <= 5.0),
    CONSTRAINT pois_comment_count_nonneg CHECK (comment_count >= 0),
    CONSTRAINT pois_visibility_valid CHECK (visibility IN (-1, 0))
);

CREATE INDEX idx_pois_lat_lng ON content.pois USING btree (latitude, longitude);
CREATE INDEX idx_pois_live_lat_lng ON content.pois USING btree (latitude, longitude) WHERE (visibility >= 0);
CREATE INDEX idx_pois_type ON content.pois USING btree (type);

CREATE TABLE content.poi_reviews (
    id         bigint   NOT NULL,
    poi_id     bigint   NOT NULL,
    user_id    bigint   NOT NULL,
    rating     smallint NOT NULL,
    content    text     DEFAULT ''::text NOT NULL,
    visibility smallint DEFAULT 0 NOT NULL,
    created_at bigint   DEFAULT util.now_ms() NOT NULL,
    updated_at bigint   DEFAULT util.now_ms() NOT NULL,
    CONSTRAINT poi_reviews_pkey PRIMARY KEY (id),
    CONSTRAINT poi_reviews_poi_id_fkey FOREIGN KEY (poi_id) REFERENCES content.pois(id) ON DELETE CASCADE,
    CONSTRAINT poi_reviews_user_id_fkey FOREIGN KEY (user_id) REFERENCES auth.users(id) ON DELETE CASCADE,
    CONSTRAINT poi_reviews_rating_range CHECK (rating >= 1 AND rating <= 5),
    CONSTRAINT poi_reviews_visibility_valid CHECK (visibility IN (-1, 0))
);

CREATE UNIQUE INDEX idx_poi_reviews_active_poi_user_unique ON content.poi_reviews USING btree (poi_id, user_id) WHERE (visibility >= 0);
CREATE INDEX idx_poi_reviews_poi_text ON content.poi_reviews USING btree (poi_id, created_at DESC, id DESC) WHERE (visibility >= 0 AND btrim(content) <> '');
CREATE INDEX idx_poi_reviews_user_id ON content.poi_reviews USING btree (user_id);

-- Vue L3 exposant les métriques pré-calculées de content.pois (sans AVG() coûteux)
CREATE VIEW content.pois_l3 AS
SELECT
    p.id,
    p.type,
    p.title,
    p.description,
    p.latitude,
    p.longitude,
    p.address,
    p.phone,
    p.website,
    p.rating,
    p.comment_count,
    p.media_ids,
    p.google_maps_link,
    p.apple_maps_link,
    p.visibility,
    p.created_at,
    p.updated_at
FROM content.pois p;

-- Mise à jour atomique par lots des compteurs pré-calculés (Rating moyen + CommentCount) sans AVG() global
CREATE FUNCTION content.func_increment_poi_counters(
    p_poi_id       bigint,
    p_rating_sum   bigint,
    p_review_count integer
) RETURNS void
    LANGUAGE sql AS $$
    UPDATE content.pois
    SET
        rating = CASE
            WHEN GREATEST(0, comment_count + p_review_count) = 0 THEN 0.0
            ELSE GREATEST(
                0.0,
                LEAST(
                    5.0,
                    ((rating * comment_count::double precision) + p_rating_sum::double precision)
                    / GREATEST(0, comment_count + p_review_count)::double precision
                )
            )
        END,
        comment_count = GREATEST(0, comment_count + p_review_count),
        updated_at = util.now_ms()
    WHERE id = p_poi_id;
$$;

-- Upsert atomique d'un avis/note POI actif (1 seul avis actif par utilisateur et par POI ; conserve les anciens avis soft-deleted)
CREATE FUNCTION content.func_upsert_poi_review(
    p_id         bigint,
    p_poi_id     bigint,
    p_user_id    bigint,
    p_rating     smallint,
    p_content    text,
    p_visibility smallint,
    p_created_at bigint,
    p_updated_at bigint
) RETURNS void
    LANGUAGE sql AS $$
    INSERT INTO content.poi_reviews (id, poi_id, user_id, rating, content, visibility, created_at, updated_at)
    VALUES (p_id, p_poi_id, p_user_id, p_rating, COALESCE(p_content, ''), COALESCE(p_visibility, 0), p_created_at, p_updated_at)
    ON CONFLICT (poi_id, user_id) WHERE (visibility >= 0) DO UPDATE SET
        rating     = EXCLUDED.rating,
        content    = EXCLUDED.content,
        visibility = EXCLUDED.visibility,
        updated_at = EXCLUDED.updated_at;
$$;

-- Suppression logique (Soft Delete) de l'avis/note actif d'un utilisateur pour un POI (conservation légale)
CREATE FUNCTION content.func_soft_delete_poi_review(p_poi_id bigint, p_user_id bigint) RETURNS void
    LANGUAGE sql AS $$
    UPDATE content.poi_reviews
    SET visibility = -1, updated_at = util.now_ms()
    WHERE poi_id = p_poi_id AND user_id = p_user_id AND visibility >= 0;
$$;

-- Récupération de l'avis actif unique d'un utilisateur pour un POI actif donné
CREATE FUNCTION content.func_get_poi_review_by_user(p_poi_id bigint, p_user_id bigint)
    RETURNS SETOF content.poi_reviews
    LANGUAGE sql STABLE AS $$
    SELECT r.id, r.poi_id, r.user_id, r.rating, r.content, r.visibility, r.created_at, r.updated_at
    FROM content.poi_reviews r
    WHERE r.poi_id = p_poi_id
      AND r.user_id = p_user_id
      AND r.visibility >= 0
      AND EXISTS (SELECT 1 FROM content.pois p WHERE p.id = r.poi_id AND p.visibility >= 0)
    LIMIT 1;
$$;

-- Récupération paginée des avis textuels actifs (ignore les notes pures sans texte et les lignes soft-deleted)
CREATE FUNCTION content.func_get_poi_reviews_paginated(
    p_poi_id bigint,
    p_limit  integer DEFAULT 20,
    p_offset integer DEFAULT 0
) RETURNS SETOF content.poi_reviews
    LANGUAGE sql STABLE AS $$
    SELECT r.id, r.poi_id, r.user_id, r.rating, r.content, r.visibility, r.created_at, r.updated_at
    FROM content.poi_reviews r
    WHERE r.poi_id = p_poi_id
      AND r.visibility >= 0
      AND r.content IS NOT NULL
      AND btrim(r.content) <> ''
      AND EXISTS (SELECT 1 FROM content.pois p WHERE p.id = r.poi_id AND p.visibility >= 0)
    ORDER BY r.created_at DESC, r.id DESC
    LIMIT COALESCE(NULLIF(p_limit, 0), 20)
    OFFSET GREATEST(0, p_offset);
$$;

-- Récupération en lot des avis textuels actifs par IDs (auto-guérison L3 -> L1)
CREATE FUNCTION content.func_get_poi_reviews_by_ids(p_ids bigint[])
    RETURNS SETOF content.poi_reviews
    LANGUAGE sql STABLE AS $$
    SELECT r.id, r.poi_id, r.user_id, r.rating, r.content, r.visibility, r.created_at, r.updated_at
    FROM content.poi_reviews r
    WHERE r.id = ANY(p_ids)
      AND r.visibility >= 0
      AND r.content IS NOT NULL
      AND btrim(r.content) <> ''
      AND EXISTS (SELECT 1 FROM content.pois p WHERE p.id = r.poi_id AND p.visibility >= 0)
    ORDER BY r.created_at DESC, r.id DESC;
$$;

-- Récupération en lot de POIs actifs par identifiants (utilisé lors d'un cache miss partiel L1)
CREATE FUNCTION content.func_get_pois_by_ids(p_poi_ids bigint[]) RETURNS SETOF content.pois_l3
    LANGUAGE sql STABLE AS $$
    SELECT
        id, type, title, description, latitude, longitude, address,
        phone, website, rating, comment_count, media_ids, google_maps_link, apple_maps_link, visibility, created_at, updated_at
    FROM content.pois_l3
    WHERE id = ANY(p_poi_ids)
      AND visibility >= 0
    ORDER BY id ASC;
$$;

-- Récupération spatiale par Bounding Box en PostgreSQL L3 (utilisé en fallback lors d'un cache miss GEO L1)
CREATE FUNCTION content.func_get_pois_in_bbox(
    p_sw_lat double precision,
    p_sw_lng double precision,
    p_ne_lat double precision,
    p_ne_lng double precision,
    p_limit  integer DEFAULT 500
) RETURNS SETOF content.pois_l3
    LANGUAGE sql STABLE AS $$
    SELECT
        id, type, title, description, latitude, longitude, address,
        phone, website, rating, comment_count, media_ids, google_maps_link, apple_maps_link, visibility, created_at, updated_at
    FROM content.pois_l3
    WHERE visibility >= 0
      AND latitude >= p_sw_lat
      AND latitude <= p_ne_lat
      AND longitude >= p_sw_lng
      AND longitude <= p_ne_lng
    ORDER BY rating DESC, id ASC
    LIMIT COALESCE(NULLIF(p_limit, 0), 500);
$$;

-- Upsert atomique d'un POI (idempotent pour les imports et créations asynchrones)
CREATE FUNCTION content.func_upsert_poi(
    p_id               bigint,
    p_type             smallint,
    p_title            varchar,
    p_description      varchar,
    p_latitude         double precision,
    p_longitude        double precision,
    p_address          varchar,
    p_phone            varchar,
    p_website          varchar,
    p_rating           double precision,
    p_comment_count    integer,
    p_media_ids        bigint[],
    p_google_maps_link varchar,
    p_apple_maps_link  varchar,
    p_visibility       smallint,
    p_created_at       bigint,
    p_updated_at       bigint
) RETURNS void
    LANGUAGE sql AS $$
    INSERT INTO content.pois (
        id, type, title, description, latitude, longitude, address,
        phone, website, rating, comment_count, media_ids, google_maps_link, apple_maps_link, visibility, created_at, updated_at
    ) VALUES (
        p_id, p_type, p_title, p_description, p_latitude, p_longitude, p_address,
        p_phone, p_website, p_rating, p_comment_count, COALESCE(p_media_ids, '{}'::bigint[]), p_google_maps_link, p_apple_maps_link, COALESCE(p_visibility, 0), p_created_at, p_updated_at
    )
    ON CONFLICT (id) DO UPDATE SET
        type             = EXCLUDED.type,
        title            = EXCLUDED.title,
        description      = EXCLUDED.description,
        latitude         = EXCLUDED.latitude,
        longitude        = EXCLUDED.longitude,
        address          = EXCLUDED.address,
        phone            = EXCLUDED.phone,
        website          = EXCLUDED.website,
        rating           = EXCLUDED.rating,
        comment_count    = EXCLUDED.comment_count,
        media_ids        = EXCLUDED.media_ids,
        google_maps_link = EXCLUDED.google_maps_link,
        apple_maps_link  = EXCLUDED.apple_maps_link,
        visibility       = EXCLUDED.visibility,
        updated_at       = EXCLUDED.updated_at;
$$;

-- Suppression logique (Soft Delete) en masse de POIs et de leurs avis associés (conservation légale)
CREATE FUNCTION content.func_bulk_soft_delete_pois(p_ids bigint[]) RETURNS void
    LANGUAGE sql AS $$
    UPDATE content.pois
    SET visibility = -1, updated_at = util.now_ms()
    WHERE id = ANY(p_ids) AND visibility >= 0;

    UPDATE content.poi_reviews
    SET visibility = -1, updated_at = util.now_ms()
    WHERE poi_id = ANY(p_ids) AND visibility >= 0;
$$;

-- Hard Delete atomique en masse de POIs (hors legal_holds actifs) + bascule médias non partagés vers visibility = -3
CREATE FUNCTION content.func_bulk_hard_delete_pois(p_ids bigint[]) RETURNS void
    LANGUAGE plpgsql AS $$
DECLARE
    v_eligible_ids bigint[];
    v_now          bigint := util.now_ms();
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN;
    END IF;

    SELECT ARRAY(
        SELECT p.id
        FROM content.pois p
        WHERE p.id = ANY(p_ids)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL AND lh.target_type = 6 AND lh.target_id = p.id
          )
    ) INTO v_eligible_ids;

    IF v_eligible_ids IS NULL OR cardinality(v_eligible_ids) = 0 THEN
        RETURN;
    END IF;

    UPDATE content.media m
    SET visibility = -3, updated_at = v_now, purge_claimed_at = NULL
    WHERE m.id IN (SELECT DISTINCT unnest(p.media_ids) FROM content.pois p WHERE p.id = ANY(v_eligible_ids))
      AND NOT EXISTS (
          SELECT 1 FROM moderation.legal_holds lh
          WHERE lh.released_at IS NULL AND lh.target_type = 4 AND lh.target_id = m.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM content.pois op
          WHERE op.id <> ALL(v_eligible_ids) AND op.media_ids @> ARRAY[m.id]
      );

    DELETE FROM content.poi_reviews WHERE poi_id = ANY(v_eligible_ids);
    DELETE FROM content.pois WHERE id = ANY(v_eligible_ids);
END;
$$;

-- Hard Delete atomique en masse d'avis POI (hors legal_holds actifs)
CREATE FUNCTION content.func_bulk_hard_delete_poi_reviews(p_ids bigint[]) RETURNS void
    LANGUAGE plpgsql AS $$
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN;
    END IF;

    DELETE FROM content.poi_reviews r
    WHERE r.id = ANY(p_ids)
      AND NOT EXISTS (
          SELECT 1 FROM moderation.legal_holds lh
          WHERE lh.released_at IS NULL AND lh.target_type = 7 AND lh.target_id = r.id
      );
END;
$$;

/* =============================================================================
   10. ARTICLES MANAGEMENT SYSTEM (L3 PERSISTENCE)
   ============================================================================= */

CREATE TABLE content.articles (
    id                   bigint       PRIMARY KEY,
    title                varchar(200) NOT NULL,
    summary              varchar(500) NOT NULL DEFAULT '',
    cover_media_id       bigint       REFERENCES content.media(id) ON DELETE SET NULL,
    markdown_media_id    bigint       REFERENCES content.media(id) ON DELETE SET NULL,
    attachment_media_ids bigint[]     NOT NULL DEFAULT '{}'::bigint[],
    partner_url          varchar(512),
    visibility           smallint     NOT NULL DEFAULT 0, -- 0: published, 1: draft, -1: soft-deleted
    expires_at           bigint,
    created_at           bigint       NOT NULL DEFAULT util.now_ms(),
    updated_at           bigint       NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT chk_articles_visibility      CHECK (visibility IN (-1, 0, 1)),
    CONSTRAINT chk_articles_id_pos          CHECK (id > 0),
    CONSTRAINT chk_articles_cover_id_pos    CHECK (cover_media_id IS NULL OR cover_media_id > 0),
    CONSTRAINT chk_articles_markdown_id_pos CHECK (markdown_media_id IS NULL OR markdown_media_id > 0),
    CONSTRAINT chk_articles_attachments_max CHECK (cardinality(attachment_media_ids) <= 50),
    CONSTRAINT chk_articles_title_nonempty  CHECK (char_length(btrim(title)) BETWEEN 1 AND 200),
    CONSTRAINT chk_articles_summary_len     CHECK (char_length(summary) <= 500),
    CONSTRAINT chk_articles_partner_url     CHECK (partner_url IS NULL OR partner_url ~* '^https?://'),
    CONSTRAINT chk_articles_timestamps      CHECK (created_at > 0 AND updated_at > 0)
);

-- Index partiel sur les articles actifs ordonnés par date de création décroissante
CREATE INDEX idx_articles_active_created_at
    ON content.articles (created_at DESC, id DESC)
    WHERE visibility >= 0;

-- Index partiel sur les articles publiés ordonnés par date de création décroissante
CREATE INDEX idx_articles_published_created_at
    ON content.articles (created_at DESC, id DESC)
    WHERE visibility = 0;

-- Index GIN sur les pièces jointes pour l'anti-join rapide lors du Garbage Collection des médias
CREATE INDEX idx_articles_attachment_media_gin
    ON content.articles USING gin (attachment_media_ids);

-- Index sur les clés étrangères de médias (cover et markdown)
CREATE INDEX idx_articles_cover_media
    ON content.articles (cover_media_id)
    WHERE cover_media_id IS NOT NULL;

CREATE INDEX idx_articles_markdown_media
    ON content.articles (markdown_media_id)
    WHERE markdown_media_id IS NOT NULL;

-- Index partiel pour la vérification d'expiration
CREATE INDEX idx_articles_expires_at
    ON content.articles (expires_at)
    WHERE expires_at IS NOT NULL AND visibility >= 0;

-- Vue L3 normalisée avec valeurs par défaut non-nulles pour un scan Go déterministe
CREATE VIEW content.articles_l3 AS
SELECT
    a.id,
    a.title,
    COALESCE(a.summary, '')                            AS summary,
    COALESCE(a.cover_media_id, 0::bigint)              AS cover_media_id,
    COALESCE(a.markdown_media_id, 0::bigint)           AS markdown_media_id,
    COALESCE(a.attachment_media_ids, '{}'::bigint[])   AS attachment_media_ids,
    COALESCE(a.partner_url, '')                        AS partner_url,
    a.visibility,
    a.expires_at,
    a.created_at,
    a.updated_at
FROM content.articles a;

-- 1. Upsert atomique et idempotent d'un article (protégé contre l'écrasement par un événement plus ancien)
CREATE FUNCTION content.func_upsert_article(
    p_id                   bigint,
    p_title                varchar,
    p_summary              varchar,
    p_cover_media_id       bigint,
    p_markdown_media_id    bigint,
    p_attachment_media_ids bigint[],
    p_partner_url          varchar,
    p_visibility           smallint,
    p_expires_at           bigint,
    p_created_at           bigint,
    p_updated_at           bigint
) RETURNS void
    LANGUAGE sql AS $$
    INSERT INTO content.articles (
        id, title, summary, cover_media_id, markdown_media_id,
        attachment_media_ids, partner_url, visibility, expires_at, created_at, updated_at
    ) VALUES (
        p_id,
        p_title,
        COALESCE(p_summary, ''),
        NULLIF(p_cover_media_id, 0),
        NULLIF(p_markdown_media_id, 0),
        COALESCE(p_attachment_media_ids, '{}'::bigint[]),
        NULLIF(btrim(COALESCE(p_partner_url, '')), ''),
        COALESCE(p_visibility, 0),
        CASE WHEN p_expires_at IS NOT NULL AND p_expires_at > 0 THEN p_expires_at ELSE NULL END,
        p_created_at,
        p_updated_at
    )
    ON CONFLICT (id) DO UPDATE SET
        title                = EXCLUDED.title,
        summary              = EXCLUDED.summary,
        cover_media_id       = EXCLUDED.cover_media_id,
        markdown_media_id    = EXCLUDED.markdown_media_id,
        attachment_media_ids = EXCLUDED.attachment_media_ids,
        partner_url          = EXCLUDED.partner_url,
        visibility           = EXCLUDED.visibility,
        expires_at           = EXCLUDED.expires_at,
        updated_at           = EXCLUDED.updated_at
    WHERE content.articles.updated_at <= EXCLUDED.updated_at
      AND (content.articles.visibility >= 0 OR EXCLUDED.visibility < 0);
$$;

-- 2. Récupération d'un article actif par son identifiant (publié ou brouillon ; exclut les soft-deleted)
CREATE FUNCTION content.func_get_article_by_id(p_id bigint)
    RETURNS SETOF content.articles_l3
    LANGUAGE sql STABLE AS $$
    SELECT
        id, title, summary, cover_media_id, markdown_media_id,
        attachment_media_ids, partner_url, visibility, expires_at, created_at, updated_at
    FROM content.articles_l3
    WHERE id = p_id
      AND visibility >= 0
    LIMIT 1;
$$;

-- 3. Récupération en lot d'articles actifs par leurs identifiants
CREATE FUNCTION content.func_get_articles_by_ids(p_ids bigint[])
    RETURNS SETOF content.articles_l3
    LANGUAGE sql STABLE AS $$
    SELECT
        id, title, summary, cover_media_id, markdown_media_id,
        attachment_media_ids, partner_url, visibility, expires_at, created_at, updated_at
    FROM content.articles_l3
    WHERE id = ANY(p_ids)
      AND visibility >= 0
    ORDER BY created_at DESC, id DESC;
$$;

-- 4. Chargement complet des articles actifs (publiés et brouillons) pour le seeding et la reconstruction L1
CREATE FUNCTION content.func_load_active_articles()
    RETURNS SETOF content.articles_l3
    LANGUAGE sql STABLE AS $$
    SELECT
        id, title, summary, cover_media_id, markdown_media_id,
        attachment_media_ids, partner_url, visibility, expires_at, created_at, updated_at
    FROM content.articles_l3
    WHERE visibility >= 0
    ORDER BY created_at DESC, id DESC;
$$;

-- 5. Suppression logique (Soft Delete) en masse d'articles
CREATE FUNCTION content.func_bulk_soft_delete_articles(p_ids bigint[])
    RETURNS void
    LANGUAGE sql AS $$
    UPDATE content.articles
    SET visibility = -1, updated_at = util.now_ms()
    WHERE id = ANY(p_ids)
      AND visibility >= 0;
$$;

-- 5b. Hard Delete atomique en masse d'articles (hors legal_holds actifs) + bascule médias orphelins vers visibility = -3
CREATE FUNCTION content.func_bulk_hard_delete_articles(p_ids bigint[])
    RETURNS void
    LANGUAGE plpgsql AS $$
DECLARE
    v_eligible_ids bigint[];
    v_now          bigint := util.now_ms();
BEGIN
    IF p_ids IS NULL OR cardinality(p_ids) = 0 THEN
        RETURN;
    END IF;

    SELECT ARRAY(
        SELECT a.id
        FROM content.articles a
        WHERE a.id = ANY(p_ids)
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL AND lh.target_type = 8 AND lh.target_id = a.id
          )
    ) INTO v_eligible_ids;

    IF v_eligible_ids IS NULL OR cardinality(v_eligible_ids) = 0 THEN
        RETURN;
    END IF;

    UPDATE content.media m
    SET visibility = -3, updated_at = v_now, purge_claimed_at = NULL
    WHERE m.id IN (
        SELECT DISTINCT mid FROM (
            SELECT cover_media_id AS mid FROM content.articles WHERE id = ANY(v_eligible_ids) AND cover_media_id IS NOT NULL
            UNION ALL
            SELECT markdown_media_id AS mid FROM content.articles WHERE id = ANY(v_eligible_ids) AND markdown_media_id IS NOT NULL
            UNION ALL
            SELECT unnest(attachment_media_ids) AS mid FROM content.articles WHERE id = ANY(v_eligible_ids)
        ) sub
        WHERE mid > 0
    )
      AND NOT EXISTS (
          SELECT 1 FROM moderation.legal_holds lh
          WHERE lh.released_at IS NULL AND lh.target_type = 4 AND lh.target_id = m.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM content.articles oa
          WHERE oa.id <> ALL(v_eligible_ids)
            AND oa.visibility >= 0
            AND (oa.cover_media_id = m.id OR oa.markdown_media_id = m.id OR oa.attachment_media_ids @> ARRAY[m.id])
      );

    DELETE FROM content.articles WHERE id = ANY(v_eligible_ids);
END;
$$;

-- 6. Filtre les identifiants de médias candidats qui ne sont référencés par aucun article actif (hors p_exclude_article_id)
CREATE FUNCTION content.func_filter_unreferenced_article_media(
    p_media_ids          bigint[],
    p_exclude_article_id bigint DEFAULT 0
) RETURNS TABLE(media_id bigint)
    LANGUAGE sql STABLE AS $$
    SELECT DISTINCT m_id AS media_id
    FROM unnest(p_media_ids) AS m_id
    WHERE m_id > 0
      AND NOT EXISTS (
          SELECT 1
          FROM content.articles a
          WHERE a.visibility >= 0
            AND (p_exclude_article_id <= 0 OR a.id <> p_exclude_article_id)
            AND (a.cover_media_id = m_id
              OR a.markdown_media_id = m_id
              OR a.attachment_media_ids @> ARRAY[m_id])
      );
$$;

-- =============================================================================
-- ACTIVITY-AWARE SCHEDULER MAINTENANCE FUNCTIONS
-- =============================================================================

-- 1. Purge par lots des sessions expirées (auth.sessions)
CREATE FUNCTION auth.func_purge_expired_sessions(
    p_cutoff_ms bigint,
    p_limit     integer DEFAULT 5000
) RETURNS bigint
    LANGUAGE plpgsql AS $$
DECLARE
    v_deleted bigint := 0;
BEGIN
    WITH victims AS (
        SELECT id
        FROM auth.sessions
        WHERE expires_at < p_cutoff_ms
        ORDER BY expires_at ASC
        LIMIT GREATEST(1, COALESCE(p_limit, 5000))
    )
    DELETE FROM auth.sessions s
    USING victims v
    WHERE s.id = v.id;

    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;

-- 2. Réconciliation des bannissements temporaires expirés (auth.users)
CREATE FUNCTION auth.func_reconcile_expired_temp_bans(
    p_now_ms bigint,
    p_limit  integer DEFAULT 500
) RETURNS TABLE(user_id bigint)
    LANGUAGE sql AS $$
    WITH candidates AS (
        SELECT id
        FROM auth.users
        WHERE banned = true
          AND ban_expires_at IS NOT NULL
          AND ban_expires_at <= p_now_ms
        ORDER BY ban_expires_at ASC
        LIMIT GREATEST(1, COALESCE(p_limit, 500))
    ),
    updated AS (
        UPDATE auth.users u
        SET banned = false,
            ban_reason = NULL,
            ban_expires_at = NULL,
            updated_at = p_now_ms
        FROM candidates c
        WHERE u.id = c.id
        RETURNING u.id
    )
    SELECT id AS user_id FROM updated;
$$;

-- 3. Purge RGPD par lots des enregistrements soft-deleted anciens (posts, comments, messages, pois, poi_reviews, articles)
-- Supporte des cutoffs distincts par entité via p_entity_cutoffs JSONB (repli sur p_cutoff_ms).
-- Protège systématiquement tout contenu sous moderation.legal_holds actif (released_at IS NULL) ou moderation.reports ouvert (state IN (0, 1)).
CREATE FUNCTION util.func_purge_old_soft_deletes(
    p_cutoff_ms      bigint,
    p_limit          integer DEFAULT 500,
    p_entity_cutoffs jsonb   DEFAULT NULL
) RETURNS bigint
    LANGUAGE plpgsql AS $$
DECLARE
    v_lim                integer := GREATEST(1, COALESCE(p_limit, 500));
    v_total              bigint  := 0;
    v_cnt                bigint  := 0;
    v_poi_review_cutoff  bigint  := COALESCE((p_entity_cutoffs ->> 'poi_reviews')::bigint, p_cutoff_ms);
    v_comment_cutoff     bigint  := COALESCE((p_entity_cutoffs ->> 'comments')::bigint, p_cutoff_ms);
    v_post_cutoff        bigint  := COALESCE((p_entity_cutoffs ->> 'posts')::bigint, p_cutoff_ms);
    v_message_cutoff     bigint  := COALESCE((p_entity_cutoffs ->> 'messages')::bigint, p_cutoff_ms);
    v_poi_cutoff         bigint  := COALESCE((p_entity_cutoffs ->> 'pois')::bigint, p_cutoff_ms);
    v_article_cutoff     bigint  := COALESCE((p_entity_cutoffs ->> 'articles')::bigint, p_cutoff_ms);
    v_comment_cutoff_ts  timestamptz := to_timestamp(v_comment_cutoff / 1000.0);
BEGIN
    WITH victims AS (
        SELECT t.id FROM content.poi_reviews t
        WHERE t.visibility = -1 AND t.updated_at <= v_poi_review_cutoff
          AND NOT EXISTS (SELECT 1 FROM moderation.legal_holds lh WHERE lh.released_at IS NULL AND lh.target_type = 7 AND lh.target_id = t.id)
          AND NOT EXISTS (SELECT 1 FROM moderation.reports r WHERE r.state IN (0, 1) AND r.target_type = 7 AND r.target_ids @> ARRAY[t.id])
        LIMIT v_lim
    )
    DELETE FROM content.poi_reviews t USING victims v WHERE t.id = v.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    WITH victims AS (
        SELECT t.id FROM content.comments t
        WHERE t.visibility = -1 AND t.updated_at <= v_comment_cutoff_ts
          AND NOT EXISTS (SELECT 1 FROM moderation.legal_holds lh WHERE lh.released_at IS NULL AND lh.target_type = 1 AND lh.target_id = t.id)
          AND NOT EXISTS (SELECT 1 FROM moderation.reports r WHERE r.state IN (0, 1) AND r.target_type = 1 AND r.target_ids @> ARRAY[t.id])
        LIMIT v_lim
    )
    DELETE FROM content.comments t USING victims v WHERE t.id = v.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    WITH victims AS (
        SELECT t.id FROM content.posts t
        WHERE t.visibility = -1 AND t.updated_at <= v_post_cutoff
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND ((lh.target_type = 0 AND lh.target_id = t.id) OR lh.post_id = t.id)
          )
          AND NOT EXISTS (SELECT 1 FROM moderation.reports r WHERE r.state IN (0, 1) AND r.target_type = 0 AND r.target_ids @> ARRAY[t.id])
        LIMIT v_lim
    )
    DELETE FROM content.posts t USING victims v WHERE t.id = v.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    WITH victims AS (
        SELECT t.id FROM messaging.messages t
        WHERE t.visibility = false AND t.updated_at <= v_message_cutoff
          AND NOT EXISTS (SELECT 1 FROM moderation.legal_holds lh WHERE lh.released_at IS NULL AND lh.target_type = 3 AND lh.target_id = t.id)
          AND NOT EXISTS (SELECT 1 FROM moderation.reports r WHERE r.state IN (0, 1) AND r.target_type = 3 AND r.target_ids @> ARRAY[t.id])
        LIMIT v_lim
    ),
    clear_last AS (
        UPDATE messaging.conversations c
        SET last_message_id = NULL
        WHERE c.last_message_id IN (SELECT id FROM victims)
    )
    DELETE FROM messaging.messages t USING victims v WHERE t.id = v.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    WITH victims AS (
        SELECT t.id FROM content.pois t
        WHERE t.visibility = -1 AND t.updated_at <= v_poi_cutoff
          AND NOT EXISTS (SELECT 1 FROM moderation.legal_holds lh WHERE lh.released_at IS NULL AND lh.target_type = 6 AND lh.target_id = t.id)
          AND NOT EXISTS (SELECT 1 FROM moderation.reports r WHERE r.state IN (0, 1) AND r.target_type = 6 AND r.target_ids @> ARRAY[t.id])
        LIMIT v_lim
    )
    DELETE FROM content.pois t USING victims v WHERE t.id = v.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    WITH victims AS (
        SELECT t.id FROM content.articles t
        WHERE t.visibility = -1 AND t.updated_at <= v_article_cutoff
          AND NOT EXISTS (SELECT 1 FROM moderation.legal_holds lh WHERE lh.released_at IS NULL AND lh.target_type = 8 AND lh.target_id = t.id)
          AND NOT EXISTS (SELECT 1 FROM moderation.reports r WHERE r.state IN (0, 1) AND r.target_type = 8 AND r.target_ids @> ARRAY[t.id])
        LIMIT v_lim
    )
    DELETE FROM content.articles t USING victims v WHERE t.id = v.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    RETURN v_total;
END;
$$;

-- 4. Auto-guérison par lots des compteurs dérivés (POIs rating/comment_count, Posts like_count/comment_count)
CREATE FUNCTION util.func_reconcile_derived_counters(
    p_limit integer DEFAULT 200
) RETURNS bigint
    LANGUAGE plpgsql AS $$
DECLARE
    v_lim   integer := GREATEST(1, COALESCE(p_limit, 200));
    v_total bigint := 0;
    v_cnt   bigint := 0;
BEGIN
    WITH agg AS (
        SELECT
            p.id,
            COALESCE(AVG(r.rating), 0.0)::double precision AS calc_rating,
            COUNT(r.id)::integer AS calc_count
        FROM content.pois p
        LEFT JOIN content.poi_reviews r
          ON r.poi_id = p.id AND r.visibility >= 0
        WHERE p.visibility >= 0
        GROUP BY p.id
        HAVING ABS(p.rating - COALESCE(AVG(r.rating), 0.0)) > 0.001
            OR p.comment_count <> COUNT(r.id)
        LIMIT v_lim
    )
    UPDATE content.pois p
    SET rating = a.calc_rating,
        comment_count = a.calc_count
    FROM agg a
    WHERE p.id = a.id;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    WITH post_agg AS (
        SELECT
            p.id,
            (SELECT COUNT(*)::integer FROM content.likes l WHERE l.target_id = p.id AND l.target_type = 0) AS calc_likes,
            (SELECT COUNT(*)::integer FROM content.comments c WHERE c.post_id = p.id AND c.visibility >= 0) AS calc_comments
        FROM content.posts p
        WHERE p.visibility >= 0
        ORDER BY p.updated_at DESC
        LIMIT v_lim
    )
    UPDATE content.posts p
    SET like_count = a.calc_likes,
        comment_count = a.calc_comments
    FROM post_agg a
    WHERE p.id = a.id
      AND (p.like_count <> a.calc_likes OR p.comment_count <> a.calc_comments);
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    v_total := v_total + v_cnt;

    RETURN v_total;
END;
$$;

-- 5) Verrous consultatifs globaux multi-DC pour l'Activity-Aware Job Scheduler
CREATE OR REPLACE FUNCTION util.func_try_scheduler_advisory_lock(p_lock_id BIGINT)
RETURNS BOOLEAN
LANGUAGE sql
AS $$
    SELECT pg_try_advisory_lock(p_lock_id);
$$;

CREATE OR REPLACE FUNCTION util.func_release_scheduler_advisory_lock(p_lock_id BIGINT)
RETURNS BOOLEAN
LANGUAGE sql
AS $$
    SELECT pg_advisory_unlock(p_lock_id);
$$;

-- 6) Vérification batch L3 d'existence d'entités pour le Redis Orphan Cleaner (Phase 4)
-- NB : 'post_physical' ne filtre PAS sur visibility >= 0 afin de préserver le Tombstone Pattern de redis.Posts.
CREATE OR REPLACE FUNCTION util.func_filter_existing_entity_ids(p_entity TEXT, p_ids BIGINT[])
RETURNS TABLE(id BIGINT)
LANGUAGE plpgsql
STABLE
AS $$
BEGIN
    IF p_ids IS NULL OR COALESCE(array_length(p_ids, 1), 0) = 0 THEN
        RETURN;
    END IF;

    CASE p_entity
        WHEN 'user' THEN
            RETURN QUERY SELECT u.id FROM auth.users u WHERE u.id = ANY(p_ids);
        WHEN 'post_physical' THEN
            RETURN QUERY SELECT p.id FROM content.posts p WHERE p.id = ANY(p_ids);
        WHEN 'post_active' THEN
            RETURN QUERY SELECT p.id FROM content.posts p WHERE p.id = ANY(p_ids) AND p.visibility >= 0;
        WHEN 'comment_active' THEN
            RETURN QUERY SELECT c.id FROM content.comments c WHERE c.id = ANY(p_ids) AND c.visibility <> -1;
        WHEN 'media_active' THEN
            RETURN QUERY SELECT m.id FROM content.media m WHERE m.id = ANY(p_ids) AND m.visibility >= 0;
        WHEN 'conversation' THEN
            RETURN QUERY SELECT c.id FROM messaging.conversations c WHERE c.id = ANY(p_ids);
        WHEN 'message_active' THEN
            RETURN QUERY SELECT m.id FROM messaging.messages m WHERE m.id = ANY(p_ids) AND m.visibility = true;
        WHEN 'poi_active' THEN
            RETURN QUERY SELECT p.id FROM content.pois p WHERE p.id = ANY(p_ids) AND p.visibility >= 0;
        WHEN 'poi_review_active' THEN
            RETURN QUERY SELECT r.id FROM content.poi_reviews r WHERE r.id = ANY(p_ids) AND r.visibility >= 0;
        ELSE
            RAISE EXCEPTION 'Unsupported entity type for func_filter_existing_entity_ids: %', p_entity;
    END CASE;
END;
$$;

/* =============================================================================
   SECTION 10 — COMPLIANCE SCHEMA (CNIL INTERMEDIATE ARCHIVING & LCEN LOGS)
   Strictly isolated from public `views.*`, NEVER replicated to Redis L1 or Mongo L2.
   All timestamps are Unix epoch milliseconds (BIGINT).
   ============================================================================= */

-- 10.1 Coffre-fort d'identité civile & métadonnées de compte (Décret 2021-1362 art. 2 & 3)
-- Chiffrement applicatif AES-256-GCM (COMPLIANCE_VAULT_ENCRYPTION_KEY, key_version).
CREATE TABLE compliance.lcen_identity_vault (
    user_id            bigint    PRIMARY KEY,
    email_sha256       text      NOT NULL,
    civil_identity_enc bytea,
    account_meta_enc   bytea,
    key_version        smallint  NOT NULL DEFAULT 1,
    closed_at          bigint    NOT NULL,
    account_expires_at bigint    NOT NULL,
    civil_expires_at   bigint    NOT NULL,
    created_at         bigint    NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX idx_lcen_identity_vault_account_exp ON compliance.lcen_identity_vault (account_expires_at) WHERE account_meta_enc IS NOT NULL;
CREATE INDEX idx_lcen_identity_vault_civil_exp   ON compliance.lcen_identity_vault (civil_expires_at);
CREATE INDEX idx_lcen_identity_vault_email_hash  ON compliance.lcen_identity_vault (email_sha256);

-- 10.2 Journal technique LCEN partitionné par mois (Décret 2021-1362 art. 4 : 1 an glissant)
-- action_type: 1=LOGIN, 2=LOGOUT, 3=CREATE, 4=UPDATE, 5=DELETE, 6=ACCOUNT_CLOSE, 7=MODERATION_TAKEDOWN
CREATE TABLE compliance.lcen_activity_logs (
    id              bigint   NOT NULL,
    user_id         bigint   NOT NULL,
    session_id      bigint,
    ip_addr         inet     NOT NULL,
    source_port     integer  NOT NULL DEFAULT 0,
    action_type     smallint NOT NULL,
    entity_type     smallint NOT NULL,
    entity_id       bigint   NOT NULL,
    user_agent_hash text,
    occurred_at     bigint   NOT NULL,
    PRIMARY KEY (id, occurred_at)
) PARTITION BY RANGE (occurred_at);

CREATE TABLE compliance.lcen_activity_logs_default PARTITION OF compliance.lcen_activity_logs DEFAULT;

CREATE INDEX idx_lcen_activity_logs_user_time   ON compliance.lcen_activity_logs (user_id, occurred_at DESC);
CREATE INDEX idx_lcen_activity_logs_entity_time ON compliance.lcen_activity_logs (entity_type, entity_id, occurred_at DESC);

-- 10.3 Saga d'effacement de compte RGPD Art. 17 (résumable & idempotent)
-- request_type: 1=USER_SELF, 2=GDPR_ART17_IMMEDIATE, 3=ADMIN_FORCED
CREATE TABLE compliance.erasure_requests (
    id             bigint      PRIMARY KEY,
    user_id        bigint      NOT NULL,
    email_sha256   text        NOT NULL,
    request_type   smallint    NOT NULL,
    state          varchar(32) NOT NULL,
    grace_until_ms bigint      NOT NULL,
    requested_by   bigint      NOT NULL,
    reason         text,
    progress_json  jsonb       NOT NULL DEFAULT '{}'::jsonb,
    report_json    jsonb       NOT NULL DEFAULT '{}'::jsonb,
    last_error     text,
    created_at     bigint      NOT NULL DEFAULT util.now_ms(),
    updated_at     bigint      NOT NULL DEFAULT util.now_ms(),
    completed_at   bigint
);

CREATE UNIQUE INDEX idx_erasure_requests_active_user
    ON compliance.erasure_requests (user_id)
    WHERE state NOT IN ('COMPLETED', 'CANCELED', 'FAILED');
CREATE INDEX idx_erasure_requests_state_grace ON compliance.erasure_requests (state, grace_until_ms);
CREATE INDEX idx_erasure_requests_completed   ON compliance.erasure_requests (completed_at) WHERE state = 'COMPLETED';

-- 10.4 Archive probatoire intermédiaire des dossiers de modération clôturés (DSA art. 20 / RGPD art. 17.3.e)
CREATE TABLE compliance.moderation_archive (
    id                      bigint   PRIMARY KEY,
    original_report_id      bigint   NOT NULL,
    target_type             smallint NOT NULL,
    target_id               bigint   NOT NULL,
    moderator_id            bigint,
    decision_summary_json   jsonb    NOT NULL DEFAULT '{}'::jsonb,
    dsa_statement_of_reasons text,
    closed_at               bigint   NOT NULL,
    archived_at             bigint   NOT NULL DEFAULT util.now_ms(),
    expires_at              bigint   NOT NULL
);

CREATE INDEX idx_moderation_archive_expires ON compliance.moderation_archive (expires_at);
CREATE INDEX idx_moderation_archive_report  ON compliance.moderation_archive (original_report_id);

-- 10.5 Journal d'audit d'accès privilégié aux coffres-forts (CNIL Délib. 2021-122)
CREATE TABLE compliance.vault_access_audit (
    id              bigint      PRIMARY KEY,
    actor_user_id   bigint      NOT NULL,
    actor_ip        inet,
    action          varchar(64) NOT NULL,
    target_type     smallint    NOT NULL,
    target_id       bigint      NOT NULL,
    legal_basis_ref text        NOT NULL,
    created_at      bigint      NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX idx_vault_access_audit_created ON compliance.vault_access_audit (created_at);
CREATE INDEX idx_vault_access_audit_actor   ON compliance.vault_access_audit (actor_user_id, created_at DESC);

-- ---------------------------------------------------------------------------
-- 10.6 Fonctions de maintenance & purge des coffres-forts
-- ---------------------------------------------------------------------------

-- Crée les partitions mensuelles compliance.lcen_activity_logs_YYYY_MM à l'avance (idempotent).
CREATE OR REPLACE FUNCTION compliance.func_ensure_lcen_log_partitions(p_months_ahead integer DEFAULT 3)
RETURNS integer
LANGUAGE plpgsql
AS $$
DECLARE
    v_created     integer := 0;
    v_month_idx   integer;
    v_start_ts    timestamptz;
    v_end_ts      timestamptz;
    v_start_ms    bigint;
    v_end_ms      bigint;
    v_part_name   text;
BEGIN
    IF p_months_ahead < 0 THEN
        p_months_ahead := 0;
    END IF;

    FOR v_month_idx IN 0..p_months_ahead LOOP
        v_start_ts  := date_trunc('month', pg_catalog.now() AT TIME ZONE 'UTC') + make_interval(months => v_month_idx);
        v_end_ts    := v_start_ts + INTERVAL '1 month';
        v_start_ms  := (extract(epoch FROM (v_start_ts AT TIME ZONE 'UTC')) * 1000)::bigint;
        v_end_ms    := (extract(epoch FROM (v_end_ts   AT TIME ZONE 'UTC')) * 1000)::bigint;
        v_part_name := 'lcen_activity_logs_' || to_char(v_start_ts, 'YYYY_MM');

        IF to_regclass('compliance.' || v_part_name) IS NULL THEN
            EXECUTE format(
                'CREATE TABLE IF NOT EXISTS compliance.%I PARTITION OF compliance.lcen_activity_logs FOR VALUES FROM (%s) TO (%s)',
                v_part_name, v_start_ms, v_end_ms
            );
            v_created := v_created + 1;
        END IF;
    END LOOP;

    RETURN v_created;
END;
$$;

-- Supprime instantanément (DROP TABLE) les partitions mensuelles entièrement antérieures à p_cutoff_ms,
-- et exécute un DELETE borné sur les lignes restantes < p_cutoff_ms (supporte LCENActivityLogRetention = 0s).
CREATE OR REPLACE FUNCTION compliance.func_drop_expired_lcen_log_partitions(
    p_cutoff_ms bigint,
    p_limit     integer DEFAULT 5000
) RETURNS bigint
LANGUAGE plpgsql
AS $$
DECLARE
    v_rec         RECORD;
    v_year        integer;
    v_month       integer;
    v_part_end_ms bigint;
    v_dropped     bigint := 0;
    v_deleted     bigint := 0;
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 5000;
    END IF;

    FOR v_rec IN
        SELECT c.relname
        FROM pg_inherits i
        JOIN pg_class c ON c.oid = i.inhrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE i.inhparent = 'compliance.lcen_activity_logs'::regclass
          AND n.nspname = 'compliance'
          AND c.relname ~ '^lcen_activity_logs_[0-9]{4}_[0-9]{2}$'
    LOOP
        v_year  := substring(v_rec.relname FROM '^lcen_activity_logs_([0-9]{4})_[0-9]{2}$')::integer;
        v_month := substring(v_rec.relname FROM '^lcen_activity_logs_[0-9]{4}_([0-9]{2})$')::integer;
        v_part_end_ms := (extract(epoch FROM ((make_timestamptz(v_year, v_month, 1, 0, 0, 0, 'UTC') + INTERVAL '1 month'))) * 1000)::bigint;

        IF v_part_end_ms <= p_cutoff_ms THEN
            EXECUTE format('DROP TABLE IF EXISTS compliance.%I', v_rec.relname);
            v_dropped := v_dropped + 1;
        END IF;
    END LOOP;

    -- Purge bornée sur la partition courante / default (indispensable quand rétention = 0s)
    WITH doomed AS (
        SELECT id, occurred_at
        FROM compliance.lcen_activity_logs
        WHERE occurred_at < p_cutoff_ms
        LIMIT p_limit
    )
    DELETE FROM compliance.lcen_activity_logs l
    USING doomed d
    WHERE l.id = d.id AND l.occurred_at = d.occurred_at;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;

    RETURN v_dropped + v_deleted;
END;
$$;

-- Purge les entrées d'audit d'accès au coffre-fort au-delà de VaultAccessAuditRetention.
CREATE OR REPLACE FUNCTION compliance.func_purge_expired_vault_audit(
    p_cutoff_ms bigint,
    p_limit     integer DEFAULT 5000
) RETURNS bigint
LANGUAGE plpgsql
AS $$
DECLARE
    v_deleted bigint := 0;
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 5000;
    END IF;

    WITH doomed AS (
        SELECT id
        FROM compliance.vault_access_audit
        WHERE created_at < p_cutoff_ms
        LIMIT p_limit
    )
    DELETE FROM compliance.vault_access_audit a
    USING doomed d
    WHERE a.id = d.id;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;

    RETURN v_deleted;
END;
$$;

-- Purge à 2 niveaux du coffre d'identité LCEN :
--  1) À account_expires_at (1 an) : efface account_meta_enc (SET NULL)
--  2) À civil_expires_at   (5 ans) : supprime physiquement la ligne
CREATE OR REPLACE FUNCTION compliance.func_purge_expired_lcen_vault(
    p_now_ms bigint,
    p_limit  integer DEFAULT 1000
) RETURNS TABLE(scrubbed_account_meta bigint, deleted_civil_rows bigint)
LANGUAGE plpgsql
AS $$
DECLARE
    v_scrubbed bigint := 0;
    v_deleted  bigint := 0;
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 1000;
    END IF;

    WITH to_scrub AS (
        SELECT user_id
        FROM compliance.lcen_identity_vault
        WHERE account_meta_enc IS NOT NULL
          AND account_expires_at <= p_now_ms
        LIMIT p_limit
    )
    UPDATE compliance.lcen_identity_vault v
    SET account_meta_enc = NULL
    FROM to_scrub s
    WHERE v.user_id = s.user_id;
    GET DIAGNOSTICS v_scrubbed = ROW_COUNT;

    WITH to_delete AS (
        SELECT user_id
        FROM compliance.lcen_identity_vault
        WHERE civil_expires_at <= p_now_ms
        LIMIT p_limit
    )
    DELETE FROM compliance.lcen_identity_vault v
    USING to_delete d
    WHERE v.user_id = d.user_id;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;

    RETURN QUERY SELECT v_scrubbed, v_deleted;
END;
$$;

-- Archive les dossiers de modération clôturés (state = -1) au-delà de DSAModerationActiveRetention
-- vers compliance.moderation_archive, puis purge les archives expirées.
CREATE OR REPLACE FUNCTION compliance.func_archive_and_purge_moderation(
    p_active_cutoff_ms bigint,
    p_archive_ttl_ms   bigint,
    p_now_ms           bigint,
    p_limit            integer DEFAULT 1000
) RETURNS TABLE(archived_count bigint, purged_archive_count bigint)
LANGUAGE plpgsql
AS $$
DECLARE
    v_archived bigint := 0;
    v_purged   bigint := 0;
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 1000;
    END IF;

    WITH eligible AS (
        SELECT r.*
        FROM moderation.reports r
        WHERE r.state = -1
          AND r.updated_at < p_active_cutoff_ms
          AND NOT EXISTS (
              SELECT 1 FROM moderation.legal_holds lh
              WHERE lh.released_at IS NULL
                AND lh.target_type = r.target_type
                AND lh.target_id = ANY(r.target_ids)
          )
        LIMIT p_limit
    ),
    ins AS (
        INSERT INTO compliance.moderation_archive (
            id, original_report_id, target_type, target_id, moderator_id,
            decision_summary_json, dsa_statement_of_reasons, closed_at, archived_at, expires_at
        )
        SELECT
            e.id,
            e.id,
            e.target_type,
            COALESCE(e.target_ids[1], 0),
            NULL,
            jsonb_build_object(
                'category', e.category,
                'report_origin', e.report_origin,
                'report_count', e.report_count,
                'ia_score_max', e.ia_score_max,
                'target_owner_id', e.target_owner_id
            ),
            COALESCE(e.rationale, e.reason),
            e.updated_at,
            p_now_ms,
            p_now_ms + GREATEST(p_archive_ttl_ms, 0)
        FROM eligible e
        WHERE p_archive_ttl_ms > 0
        ON CONFLICT (id) DO NOTHING
        RETURNING original_report_id
    ),
    del_reports AS (
        DELETE FROM moderation.reports r
        USING eligible e
        WHERE r.id = e.id
        RETURNING r.id
    )
    SELECT count(*) INTO v_archived FROM del_reports;

    WITH expired_arch AS (
        SELECT id
        FROM compliance.moderation_archive
        WHERE expires_at <= p_now_ms
        LIMIT p_limit
    )
    DELETE FROM compliance.moderation_archive a
    USING expired_arch x
    WHERE a.id = x.id;
    GET DIAGNOSTICS v_purged = ROW_COUNT;

    RETURN QUERY SELECT v_archived, v_purged;
END;
$$;

-- Purge les bannissements stéganographiques expirés et retourne (user_id, email_hash, phone_hash)
-- pour SRem atomique sur Redis SteganoBanlist ET BanEvasionIdentityBlacklist (NL-6).
CREATE OR REPLACE FUNCTION moderation.func_purge_expired_stegano_bans(
    p_now_ms bigint,
    p_limit  integer DEFAULT 1000
) RETURNS TABLE(user_id bigint, email_hash text, phone_hash text)
LANGUAGE plpgsql
AS $$
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 1000;
    END IF;

    RETURN QUERY
    WITH doomed AS (
        SELECT sb.user_id
        FROM moderation.stegano_bans sb
        WHERE sb.expires_at IS NOT NULL
          AND sb.expires_at <= p_now_ms
        LIMIT p_limit
    )
    DELETE FROM moderation.stegano_bans sb
    USING doomed d
    WHERE sb.user_id = d.user_id
    RETURNING sb.user_id, COALESCE(sb.email_hash, ''), COALESCE(sb.phone_hash, '');
END;
$$;

-- Clôture les gels juridiques expirés et retourne les chemins vault_media_paths à supprimer en lot sur minio-legal-vault (zéro ListObjects).
CREATE OR REPLACE FUNCTION moderation.func_expire_legal_holds(
    p_now_ms bigint,
    p_limit  integer DEFAULT 500
) RETURNS TABLE(hold_id bigint, vault_media_paths text[])
LANGUAGE plpgsql
AS $$
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 500;
    END IF;

    RETURN QUERY
    WITH expiring AS (
        SELECT lh.id
        FROM moderation.legal_holds lh
        WHERE lh.released_at IS NULL
          AND lh.expires_at IS NOT NULL
          AND lh.expires_at <= p_now_ms
        LIMIT p_limit
    )
    UPDATE moderation.legal_holds lh
    SET released_at = p_now_ms
    FROM expiring e
    WHERE lh.id = e.id
    RETURNING lh.id, COALESCE(lh.vault_media_paths, ARRAY[]::text[]);
END;
$$;

-- Supprime physiquement les conversations orphelines (0 membre actif depuis > OrphanConversationRetention)
-- et bascule leurs médias attachés en visibility = -3 pour la purge S3 2-phase.
CREATE OR REPLACE FUNCTION messaging.func_purge_orphan_conversations(
    p_cutoff_ms bigint,
    p_limit     integer DEFAULT 500
) RETURNS TABLE(conversation_id bigint, media_ids bigint[])
LANGUAGE plpgsql
AS $$
DECLARE
    v_conv_id   bigint;
    v_media_ids bigint[];
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 500;
    END IF;

    FOR v_conv_id IN
        SELECT c.id
        FROM messaging.conversations c
        WHERE NOT EXISTS (
            SELECT 1 FROM messaging.members m WHERE m.conversation_id = c.id
        )
        AND COALESCE(c.updated_at, c.created_at) <= p_cutoff_ms
        AND NOT EXISTS (
            SELECT 1 FROM moderation.legal_holds lh
            WHERE lh.released_at IS NULL
              AND lh.target_type = 3
              AND lh.target_id IN (SELECT msg.id FROM messaging.messages msg WHERE msg.conversation_id = c.id)
        )
        LIMIT p_limit
    LOOP
        SELECT COALESCE(array_agg(DISTINCT mid), ARRAY[]::bigint[])
        INTO v_media_ids
        FROM (
            SELECT c.avatar_id AS mid FROM messaging.conversations c WHERE c.id = v_conv_id AND c.avatar_id IS NOT NULL
            UNION
            SELECT (elem)::bigint AS mid
            FROM messaging.messages msg,
                 LATERAL jsonb_array_elements_text(
                     CASE WHEN jsonb_typeof(msg.attachments->'media_ids') = 'array' THEN msg.attachments->'media_ids' ELSE '[]'::jsonb END
                 ) AS elem
            WHERE msg.conversation_id = v_conv_id
              AND elem ~ '^[0-9]+$'
        ) s;

        IF COALESCE(array_length(v_media_ids, 1), 0) > 0 THEN
            UPDATE content.media
            SET visibility = -3, updated_at = util.now_ms(), purge_claimed_at = NULL
            WHERE id = ANY(v_media_ids);
        END IF;

        DELETE FROM messaging.conversations WHERE id = v_conv_id;

        RETURN QUERY SELECT v_conv_id, v_media_ids;
    END LOOP;
END;
$$;

-- Liste les effacements achevés depuis p_since_ms pour le rejeu post-restauration de backup (POST /admin/gdpr/replay-erasures).
CREATE OR REPLACE FUNCTION compliance.func_list_completed_erasures_since(p_since_ms bigint)
RETURNS TABLE(request_id bigint, user_id bigint, email_sha256 text, completed_at bigint)
LANGUAGE sql
STABLE
AS $$
    SELECT er.id, er.user_id, er.email_sha256, COALESCE(er.completed_at, er.updated_at)
    FROM compliance.erasure_requests er
    WHERE er.state = 'COMPLETED'
      AND COALESCE(er.completed_at, er.updated_at) >= p_since_ms
    ORDER BY COALESCE(er.completed_at, er.updated_at) ASC;
$$;

-- =============================================================================
-- WATERMARK DELIVERIES & 61-BIT HILO LEASE ALLOCATOR (BCH5 FORENSIC PIPELINE)
-- =============================================================================
-- Enforces 0 < watermark_id < 2^61 (2305843009213693952) using a dedicated
-- durable PostgreSQL allocator rather than the 63-bit Snowflake generator.
-- Canonical delivery identity is guaranteed by the unique constraint:
--   (media_id, media_version_or_etag, recipient_id, context_type, context_id).

CREATE TABLE content.watermark_id_allocator (
    allocator_key  smallint PRIMARY KEY CHECK (allocator_key = 1),
    next_id        bigint   NOT NULL DEFAULT 1 CHECK (next_id >= 1 AND next_id <= 2305843009213693952),
    updated_at     bigint   NOT NULL DEFAULT util.now_ms()
);

INSERT INTO content.watermark_id_allocator (allocator_key, next_id, updated_at)
VALUES (1, 1, util.now_ms())
ON CONFLICT (allocator_key) DO NOTHING;

CREATE TABLE content.watermark_id_leases (
    lease_id       uuid    PRIMARY KEY,
    datacenter_id  text    NOT NULL,
    start_id       bigint  NOT NULL CHECK (start_id > 0 AND start_id < 2305843009213693952),
    end_id         bigint  NOT NULL CHECK (end_id >= start_id AND end_id < 2305843009213693952),
    issued_by_pod  text    NOT NULL DEFAULT '',
    issued_at      bigint  NOT NULL DEFAULT util.now_ms(),
    expires_at     bigint  NOT NULL,
    created_at     bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX idx_watermark_id_leases_dc_created
    ON content.watermark_id_leases (datacenter_id, created_at DESC);

CREATE TABLE content.watermark_deliveries (
    watermark_id            bigint   PRIMARY KEY CHECK (watermark_id > 0 AND watermark_id < 2305843009213693952),
    media_id                bigint   NOT NULL,
    media_version_or_etag   text     NOT NULL,
    author_id               bigint   NOT NULL,
    recipient_id            bigint   NOT NULL,
    context_type            smallint NOT NULL CHECK (context_type IN (0, 1, 2)),
    context_id              bigint   NOT NULL CHECK (context_id >= 0),
    idempotency_key         text     NOT NULL,
    issued_at               bigint   NOT NULL,
    rendered_at             bigint,
    status                  smallint NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)),
    datacenter_id           text     NOT NULL,
    render_count            bigint   NOT NULL DEFAULT 0,
    last_render_duration_ms integer,
    last_error_code         text,
    created_at              bigint   NOT NULL DEFAULT util.now_ms(),
    updated_at              bigint   NOT NULL DEFAULT util.now_ms()
);

ALTER TABLE ONLY content.watermark_deliveries
    ADD CONSTRAINT watermark_deliveries_canonical_scope_uq
    UNIQUE (media_id, media_version_or_etag, recipient_id, context_type, context_id);

CREATE INDEX idx_watermark_deliveries_media
    ON content.watermark_deliveries (media_id, created_at DESC);

CREATE INDEX idx_watermark_deliveries_recipient
    ON content.watermark_deliveries (recipient_id, created_at DESC);

CREATE INDEX idx_watermark_deliveries_dc_status
    ON content.watermark_deliveries (datacenter_id, status, updated_at DESC);

-- Atomically allocates a durable, non-overlapping 61-bit HiLo lease range.
CREATE OR REPLACE FUNCTION content.func_allocate_watermark_id_lease(
    p_lease_id       uuid,
    p_datacenter_id  text,
    p_block_size     bigint,
    p_ttl_ms         bigint,
    p_issued_by_pod  text DEFAULT ''
) RETURNS TABLE(
    lease_id       uuid,
    datacenter_id  text,
    start_id       bigint,
    end_id         bigint,
    issued_at      bigint,
    expires_at     bigint
)
LANGUAGE plpgsql
AS $$
DECLARE
    v_max_id    CONSTANT bigint := 2305843009213693951; -- 2^61 - 1
    v_next_id   bigint;
    v_start_id  bigint;
    v_end_id    bigint;
    v_now_ms    bigint := util.now_ms();
    v_exp_ms    bigint;
BEGIN
    IF p_block_size IS NULL OR p_block_size <= 0 OR p_block_size > 1000000 THEN
        RAISE EXCEPTION 'invalid watermark lease block_size: %', p_block_size;
    END IF;
    IF p_ttl_ms IS NULL OR p_ttl_ms <= 0 THEN
        p_ttl_ms := 3600000;
    END IF;
    IF p_datacenter_id IS NULL OR length(trim(p_datacenter_id)) = 0 THEN
        RAISE EXCEPTION 'datacenter_id is required for watermark lease allocation';
    END IF;

    INSERT INTO content.watermark_id_allocator (allocator_key, next_id, updated_at)
    VALUES (1, 1, v_now_ms)
    ON CONFLICT (allocator_key) DO NOTHING;

    SELECT a.next_id INTO v_next_id
    FROM content.watermark_id_allocator a
    WHERE a.allocator_key = 1
    FOR UPDATE;

    v_start_id := v_next_id;
    v_end_id := v_next_id + p_block_size - 1;

    IF v_start_id <= 0 OR v_end_id > v_max_id OR v_end_id < v_start_id THEN
        RAISE EXCEPTION 'watermark 61-bit ID space exhausted (next_id=%, block_size=%)', v_next_id, p_block_size;
    END IF;

    UPDATE content.watermark_id_allocator
    SET next_id = v_end_id + 1,
        updated_at = v_now_ms
    WHERE allocator_key = 1;

    v_exp_ms := v_now_ms + p_ttl_ms;

    INSERT INTO content.watermark_id_leases (
        lease_id, datacenter_id, start_id, end_id, issued_by_pod, issued_at, expires_at, created_at
    ) VALUES (
        p_lease_id, lower(trim(p_datacenter_id)), v_start_id, v_end_id, COALESCE(p_issued_by_pod, ''), v_now_ms, v_exp_ms, v_now_ms
    );

    RETURN QUERY SELECT p_lease_id, lower(trim(p_datacenter_id)), v_start_id, v_end_id, v_now_ms, v_exp_ms;
END;
$$;

-- Atomically resolves or inserts the canonical watermark delivery for
-- (media_id, media_version_or_etag, recipient_id, context_type, context_id).
-- Concurrency-safe across all worker replicas: concurrent callers racing for the same
-- scope serialize on the unique index and ALWAYS receive the single canonical watermark_id.
CREATE OR REPLACE FUNCTION content.func_resolve_watermark_delivery(
    p_candidate_watermark_id bigint,
    p_media_id               bigint,
    p_media_version_or_etag  text,
    p_author_id              bigint,
    p_recipient_id           bigint,
    p_context_type           smallint,
    p_context_id             bigint,
    p_idempotency_key        text,
    p_issued_at              bigint,
    p_datacenter_id          text
) RETURNS TABLE(
    watermark_id           bigint,
    media_id               bigint,
    media_version_or_etag  text,
    author_id              bigint,
    recipient_id           bigint,
    context_type           smallint,
    context_id             bigint,
    status                 smallint,
    datacenter_id          text,
    created_new            boolean
)
LANGUAGE plpgsql
AS $$
DECLARE
    v_max_id CONSTANT bigint := 2305843009213693951; -- 2^61 - 1
    v_now_ms bigint := util.now_ms();
BEGIN
    IF p_candidate_watermark_id IS NULL OR p_candidate_watermark_id <= 0 OR p_candidate_watermark_id > v_max_id THEN
        RAISE EXCEPTION 'candidate_watermark_id % out of 61-bit bounds', p_candidate_watermark_id;
    END IF;
    IF p_issued_at IS NULL OR p_issued_at <= 0 THEN
        p_issued_at := v_now_ms;
    END IF;

    RETURN QUERY
    INSERT INTO content.watermark_deliveries (
        watermark_id, media_id, media_version_or_etag, author_id, recipient_id,
        context_type, context_id, idempotency_key, issued_at, status,
        datacenter_id, created_at, updated_at
    ) VALUES (
        p_candidate_watermark_id, p_media_id, p_media_version_or_etag, p_author_id, p_recipient_id,
        p_context_type, p_context_id, p_idempotency_key, p_issued_at, 1,
        lower(trim(p_datacenter_id)), v_now_ms, v_now_ms
    )
    ON CONFLICT ON CONSTRAINT watermark_deliveries_canonical_scope_uq
    DO UPDATE SET updated_at = content.watermark_deliveries.updated_at
    RETURNING
        content.watermark_deliveries.watermark_id,
        content.watermark_deliveries.media_id,
        content.watermark_deliveries.media_version_or_etag,
        content.watermark_deliveries.author_id,
        content.watermark_deliveries.recipient_id,
        content.watermark_deliveries.context_type,
        content.watermark_deliveries.context_id,
        content.watermark_deliveries.status,
        content.watermark_deliveries.datacenter_id,
        (xmax = 0) AS created_new;
END;
$$;

-- Forensic lookup by canonical 61-bit watermark_id.
CREATE OR REPLACE FUNCTION content.func_get_watermark_delivery_by_id(p_watermark_id bigint)
RETURNS TABLE(
    watermark_id            bigint,
    media_id                bigint,
    media_version_or_etag   text,
    author_id               bigint,
    recipient_id            bigint,
    context_type            smallint,
    context_id              bigint,
    idempotency_key         text,
    issued_at               bigint,
    rendered_at             bigint,
    status                  smallint,
    datacenter_id           text,
    render_count            bigint,
    updated_at              bigint
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        wd.watermark_id,
        wd.media_id,
        wd.media_version_or_etag,
        wd.author_id,
        wd.recipient_id,
        wd.context_type,
        wd.context_id,
        wd.idempotency_key,
        wd.issued_at,
        COALESCE(wd.rendered_at, 0),
        wd.status,
        wd.datacenter_id,
        wd.render_count,
        wd.updated_at
    FROM content.watermark_deliveries wd
    WHERE wd.watermark_id = p_watermark_id;
$$;

-- Idempotent non-critical post-render telemetry update executed by the Write-Behind worker batch.
CREATE OR REPLACE FUNCTION content.func_record_watermark_render_event(
    p_watermark_id  bigint,
    p_rendered_at   bigint,
    p_status        smallint,
    p_duration_ms   integer,
    p_error_code    text
) RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    v_now_ms bigint := util.now_ms();
BEGIN
    IF p_rendered_at IS NULL OR p_rendered_at <= 0 THEN
        p_rendered_at := v_now_ms;
    END IF;

    UPDATE content.watermark_deliveries wd
    SET rendered_at = CASE
            WHEN p_status = 2 THEN COALESCE(wd.rendered_at, p_rendered_at)
            ELSE wd.rendered_at
        END,
        status = CASE
            WHEN wd.status = 2 THEN 2
            ELSE p_status
        END,
        render_count = CASE
            WHEN p_status = 2 THEN wd.render_count + 1
            ELSE wd.render_count
        END,
        last_render_duration_ms = COALESCE(p_duration_ms, wd.last_render_duration_ms),
        last_error_code = CASE
            WHEN p_status = 2 THEN NULL
            ELSE NULLIF(p_error_code, '')
        END,
        updated_at = GREATEST(wd.updated_at, v_now_ms)
    WHERE wd.watermark_id = p_watermark_id;
END;
$$;

-- Verifies whether a media_id belongs to a given active conversation (either as the
-- conversation avatar or referenced by a visible message within the member's frozen ceiling).
-- Used by media_service.GetSignedURLForClient to prevent conversation media IDOR.
CREATE OR REPLACE FUNCTION messaging.func_conversation_contains_media(
    p_conversation_id   bigint,
    p_media_id          bigint,
    p_frozen_message_id bigint DEFAULT 0
) RETURNS boolean
LANGUAGE sql
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM messaging.conversations c
        WHERE c.id = p_conversation_id
          AND c.state <> 2
          AND c.avatar_id = p_media_id
    )
    OR EXISTS (
        SELECT 1
        FROM messaging.messages m
        WHERE m.conversation_id = p_conversation_id
          AND m.visibility = true
          AND (p_frozen_message_id IS NULL OR p_frozen_message_id <= 0 OR m.id <= p_frozen_message_id)
          AND (
              m.attachments->>'media_id' = p_media_id::text
              OR m.attachments->'visuals'->>'cover_media_id' = p_media_id::text
          )
    );
$$;

/* =============================================================================
   BILLING SCHEMA (EUROPEAN PAYMENT PLATFORM — ACID CANONICAL LEDGER)
   ============================================================================= */

CREATE SCHEMA IF NOT EXISTS billing;

-- 0. Multi-currency commercial price catalog (authoritative pricing definitions independent of future articles/products)
-- Supports one_time and subscription prices in integer minor units (cents/pence/centimes; zero floating point).
-- Manual mode (auto_convert = false): explicitly configured EUR/GBP/CHF amounts; NULL means intentionally unconfigured.
-- Automatic mode (auto_convert = true): EUR canonical reference converted via Frankfurter v2 blended rate + commercial margin + rounding;
-- manual GBP/CHF columns MUST be NULL so manual and auto-converted values never silently compete.
CREATE TABLE IF NOT EXISTS billing.prices (
    id                     uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    name                   text    NOT NULL CHECK (length(trim(name)) > 0 AND length(name) <= 128),
    description            text    NOT NULL DEFAULT '' CHECK (length(description) <= 512),
    price_type             text    NOT NULL CHECK (price_type IN ('one_time', 'subscription')),
    active                 boolean NOT NULL DEFAULT true,
    billing_interval       text    CHECK (billing_interval IS NULL OR billing_interval IN ('month', 'year')),
    billing_interval_count integer CHECK (billing_interval_count IS NULL OR (billing_interval_count >= 1 AND billing_interval_count <= 120)),
    amount_eur_minor       bigint  NOT NULL CHECK (amount_eur_minor > 0),
    amount_gbp_minor       bigint  CHECK (amount_gbp_minor IS NULL OR amount_gbp_minor > 0),
    amount_chf_minor       bigint  CHECK (amount_chf_minor IS NULL OR amount_chf_minor > 0),
    auto_convert           boolean NOT NULL DEFAULT false,
    rounding_policy        text    NOT NULL DEFAULT 'half_up' CHECK (rounding_policy IN ('half_up', 'ceil_99', 'ceil_95', 'ceil_00')),
    version                bigint  NOT NULL DEFAULT 1 CHECK (version >= 1),
    deactivated_at_ms      bigint  NOT NULL DEFAULT 0 CHECK (deactivated_at_ms >= 0),
    deactivation_reason    text    NOT NULL DEFAULT '',
    created_by_user_id     bigint  NOT NULL DEFAULT 0,
    updated_by_user_id     bigint  NOT NULL DEFAULT 0,
    created_at_ms          bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms          bigint  NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT chk_billing_prices_interval_by_type CHECK (
        (price_type = 'one_time' AND billing_interval IS NULL AND billing_interval_count IS NULL)
        OR
        (price_type = 'subscription' AND billing_interval IS NOT NULL AND billing_interval_count IS NOT NULL)
    ),
    CONSTRAINT chk_billing_prices_auto_convert_no_manual_fx CHECK (
        (auto_convert = false)
        OR
        (auto_convert = true AND amount_gbp_minor IS NULL AND amount_chf_minor IS NULL)
    )
);

CREATE INDEX IF NOT EXISTS idx_billing_prices_active_type
    ON billing.prices (active, price_type, created_at_ms DESC);

-- 0b. Immutable transactional audit log for administrative price catalog operations (append-only)
CREATE TABLE IF NOT EXISTS billing.price_audit_events (
    id             bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    price_id       uuid   NOT NULL REFERENCES billing.prices(id),
    actor_user_id  bigint NOT NULL,
    action         text   NOT NULL CHECK (action IN ('create', 'update', 'deactivate')),
    previous_state jsonb  NOT NULL DEFAULT '{}'::jsonb,
    new_state      jsonb  NOT NULL DEFAULT '{}'::jsonb,
    reason         text   NOT NULL DEFAULT '',
    created_at_ms  bigint NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_price_audit_events_price_created
    ON billing.price_audit_events (price_id, created_at_ms DESC);

CREATE OR REPLACE FUNCTION billing.func_enforce_price_audit_immutability()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'billing.price_audit_events records are strictly append-only and cannot be deleted';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'billing.price_audit_events records are strictly append-only and cannot be updated';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_price_audit_events_immutable ON billing.price_audit_events;
CREATE TRIGGER trg_price_audit_events_immutable
    BEFORE UPDATE OR DELETE ON billing.price_audit_events
    FOR EACH ROW
    EXECUTE FUNCTION billing.func_enforce_price_audit_immutability();

-- 0c. Durable transactional outbox for crash-safe Redis price cache invalidation & multi-replica convergence.
-- Inserted inside the SAME ACID transaction as billing.prices create/update/deactivate.
-- Drained immediately post-commit (best-effort) and reliably retried by scheduler job
-- billing_reconcile_price_cache_outbox if the process crashes or Redis is unreachable after commit.
CREATE TABLE IF NOT EXISTS billing.price_cache_outbox (
    id              bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    price_id        uuid    NOT NULL REFERENCES billing.prices(id),
    price_version   bigint  NOT NULL CHECK (price_version >= 1),
    action          text    NOT NULL CHECK (action IN ('create', 'update', 'deactivate')),
    created_at_ms   bigint  NOT NULL DEFAULT util.now_ms(),
    processed_at_ms bigint  NOT NULL DEFAULT 0 CHECK (processed_at_ms >= 0),
    attempts        integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error      text    NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_billing_price_cache_outbox_pending
    ON billing.price_cache_outbox (id ASC)
    WHERE processed_at_ms = 0;

-- 1. Webhook events (strict ACID deduplication per provider + event_id)
CREATE TABLE IF NOT EXISTS billing.webhook_events (
    id              bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    provider        text   NOT NULL,
    event_id        text   NOT NULL,
    external_ref_id text   NOT NULL DEFAULT '',
    event_type      text   NOT NULL,
    status          text   NOT NULL DEFAULT 'claimed' CHECK (status IN ('claimed', 'processed', 'ignored', 'failed')),
    payload_sha256  text   NOT NULL,
    occurred_at_ms  bigint NOT NULL,
    processed_at_ms bigint NOT NULL DEFAULT 0,
    created_at_ms   bigint NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT uq_billing_webhook_events_provider_event UNIQUE (provider, event_id)
);

CREATE INDEX IF NOT EXISTS idx_billing_webhook_events_ext_ref
    ON billing.webhook_events (provider, external_ref_id);

-- 2. Checkouts (idempotent checkout initialization & tax quote lock)
CREATE TABLE IF NOT EXISTS billing.checkouts (
    id                  bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    user_id             bigint,
    idempotency_key     text    NOT NULL,
    provider            text    NOT NULL,
    mode                text    NOT NULL CHECK (mode IN ('recurring', 'one_off')),
    plan_code           text    NOT NULL,
    price_id            uuid    REFERENCES billing.prices(id),
    price_snapshot_json jsonb   NOT NULL DEFAULT '{}'::jsonb,
    status              text    NOT NULL DEFAULT 'created' CHECK (status IN ('creating', 'created', 'pending', 'completed', 'expired', 'failed', 'cancelled')),
    currency            text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    net_amount_minor    bigint  NOT NULL CHECK (net_amount_minor >= 0),
    vat_amount_minor    bigint  NOT NULL CHECK (vat_amount_minor >= 0),
    gross_amount_minor  bigint  NOT NULL CHECK (gross_amount_minor >= 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    vat_rate_bps        bigint  NOT NULL CHECK (vat_rate_bps >= 0 AND vat_rate_bps <= 5000),
    tax_country_code    text    NOT NULL,
    oss_applied         boolean NOT NULL DEFAULT false,
    fx_rate_micros      bigint  NOT NULL DEFAULT 1000000 CHECK (fx_rate_micros > 0),
    external_session_id text    NOT NULL DEFAULT '',
    external_ref_id     text    NOT NULL DEFAULT '',
    redirect_url        text    NOT NULL DEFAULT '',
    disable_auto_renew  boolean NOT NULL DEFAULT false,
    consent_id          bigint,
    expires_at_ms       bigint  NOT NULL DEFAULT 0,
    created_at_ms       bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms       bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_checkouts_user_idempotency
    ON billing.checkouts (user_id, idempotency_key)
    WHERE user_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_checkouts_provider_ext_ref
    ON billing.checkouts (provider, external_ref_id)
    WHERE external_ref_id <> '';

CREATE INDEX IF NOT EXISTS idx_billing_checkouts_provider_ext_session
    ON billing.checkouts (provider, external_session_id)
    WHERE external_session_id <> '';

CREATE INDEX IF NOT EXISTS idx_billing_checkouts_user_created
    ON billing.checkouts (user_id, created_at_ms DESC)
    WHERE user_id IS NOT NULL;

-- 3. Mandates (SEPA Direct Debit / BACS / recurring authorization evidence)
CREATE TABLE IF NOT EXISTS billing.mandates (
    id                   bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    user_id              bigint,
    provider              text   NOT NULL,
    external_mandate_ref  text   NOT NULL,
    external_customer_ref text   NOT NULL DEFAULT '',
    mandate_rum           text   NOT NULL DEFAULT '',
    status               text   NOT NULL CHECK (status IN ('pending', 'active', 'cancelled', 'failed', 'expired')),
    iban_hash            text   NOT NULL DEFAULT '',
    bank_country_code    text   NOT NULL DEFAULT '',
    signed_at_ms         bigint NOT NULL DEFAULT 0,
    cancelled_at_ms      bigint NOT NULL DEFAULT 0,
    evidence_json        jsonb  NOT NULL DEFAULT '{}'::jsonb,
    created_at_ms        bigint NOT NULL DEFAULT util.now_ms(),
    updated_at_ms        bigint NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT uq_billing_mandates_provider_ext_ref UNIQUE (provider, external_mandate_ref)
);

CREATE INDEX IF NOT EXISTS idx_billing_mandates_status_updated
    ON billing.mandates (status, updated_at_ms ASC);

CREATE INDEX IF NOT EXISTS idx_billing_mandates_user
    ON billing.mandates (user_id, updated_at_ms DESC)
    WHERE user_id IS NOT NULL;

-- 4. Subscriptions (authoritative entitlement state machine)
CREATE TABLE IF NOT EXISTS billing.subscriptions (
    id                           bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    user_id                      bigint,
    provider                     text    NOT NULL,
    plan_code                    text    NOT NULL,
    price_id                     uuid    REFERENCES billing.prices(id),
    price_snapshot_json          jsonb   NOT NULL DEFAULT '{}'::jsonb,
    tier                         text    NOT NULL CHECK (tier IN ('free', 'plus', 'premium')),
    mode                         text    NOT NULL CHECK (mode IN ('recurring', 'one_off')),
    status                       text    NOT NULL CHECK (status IN ('pending_mandate', 'active', 'grace_period', 'cancelled_at_period_end', 'suspended', 'revoked_chargeback', 'expired')),
    mandate_id                   bigint  REFERENCES billing.mandates(id),
    currency                     text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    net_amount_minor             bigint  NOT NULL CHECK (net_amount_minor >= 0),
    vat_amount_minor             bigint  NOT NULL CHECK (vat_amount_minor >= 0),
    gross_amount_minor           bigint  NOT NULL CHECK (gross_amount_minor >= 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    vat_rate_bps                 bigint  NOT NULL CHECK (vat_rate_bps >= 0 AND vat_rate_bps <= 5000),
    tax_country_code             text    NOT NULL,
    oss_applied                  boolean NOT NULL DEFAULT false,
    current_period_start_ms      bigint  NOT NULL DEFAULT 0,
    current_period_end_ms        bigint  NOT NULL DEFAULT 0,
    grace_until_ms               bigint  NOT NULL DEFAULT 0,
    cancel_at_period_end         boolean NOT NULL DEFAULT false,
    cancelled_at_ms              bigint  NOT NULL DEFAULT 0,
    next_retry_at_ms             bigint  NOT NULL DEFAULT 0,
    retry_count                  integer NOT NULL DEFAULT 0,
    annual_renewal_notified_at_ms bigint NOT NULL DEFAULT 0,
    sepa_prenotified_at_ms       bigint  NOT NULL DEFAULT 0,
    expiry_reminder_sent_at_ms   bigint  NOT NULL DEFAULT 0,
    version                      bigint  NOT NULL DEFAULT 1,
    created_at_ms                bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms                bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_user_updated
    ON billing.subscriptions (user_id, updated_at_ms DESC)
    WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_subscriptions_user_active
    ON billing.subscriptions (user_id)
    WHERE user_id IS NOT NULL
      AND status IN ('active', 'grace_period', 'cancelled_at_period_end');

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_provider
    ON billing.subscriptions (provider);

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_mandate
    ON billing.subscriptions (mandate_id)
    WHERE mandate_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_status_grace
    ON billing.subscriptions (status, grace_until_ms)
    WHERE status = 'grace_period';

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_status_retry
    ON billing.subscriptions (status, next_retry_at_ms)
    WHERE next_retry_at_ms > 0;

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_status_period_end
    ON billing.subscriptions (status, current_period_end_ms);

-- 5. Payments (authoritative settlement, refund, and chargeback ledger)
CREATE TABLE IF NOT EXISTS billing.payments (
    id                   bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    user_id              bigint,
    subscription_id      bigint  REFERENCES billing.subscriptions(id),
    checkout_id          bigint  REFERENCES billing.checkouts(id),
    provider             text    NOT NULL,
    external_payment_ref text    NOT NULL,
    idempotency_key      text    NOT NULL DEFAULT '',
    status               text    NOT NULL CHECK (status IN ('initiated', 'pending_settlement', 'settled', 'partially_refunded', 'failed', 'refunded', 'chargeback')),
    currency             text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    net_amount_minor     bigint  NOT NULL CHECK (net_amount_minor >= 0),
    vat_amount_minor     bigint  NOT NULL CHECK (vat_amount_minor >= 0),
    gross_amount_minor   bigint  NOT NULL CHECK (gross_amount_minor >= 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    vat_rate_bps         bigint  NOT NULL CHECK (vat_rate_bps >= 0 AND vat_rate_bps <= 5000),
    fx_rate_micros       bigint  NOT NULL DEFAULT 1000000 CHECK (fx_rate_micros > 0),
    eur_net_amount_minor bigint  NOT NULL DEFAULT 0 CHECK (eur_net_amount_minor >= 0),
    tax_country_code     text    NOT NULL,
    bank_country_code    text    NOT NULL DEFAULT '',
    iban_hash            text    NOT NULL DEFAULT '',
    failure_reason       text    NOT NULL DEFAULT '',
    failure_recoverable  boolean NOT NULL DEFAULT false,
    settled_at_ms        bigint  NOT NULL DEFAULT 0,
    created_at_ms        bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms        bigint  NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT uq_billing_payments_provider_ext_ref UNIQUE (provider, external_payment_ref)
);

CREATE INDEX IF NOT EXISTS idx_billing_payments_status_updated
    ON billing.payments (status, updated_at_ms ASC);

CREATE INDEX IF NOT EXISTS idx_billing_payments_subscription
    ON billing.payments (subscription_id, created_at_ms DESC)
    WHERE subscription_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_payments_user
    ON billing.payments (user_id, created_at_ms DESC)
    WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_payments_idempotency
    ON billing.payments (idempotency_key)
    WHERE idempotency_key <> '';

-- 5c. Generic Commerce Catalog & Orders (Products, Orders, Order Items)
CREATE TABLE IF NOT EXISTS billing.products (
    id            uuid    PRIMARY KEY,
    sku           text    NOT NULL UNIQUE,
    kind          text    NOT NULL CHECK (kind IN ('subscription', 'pass', 'digital_good', 'bundle')),
    name          text    NOT NULL,
    description   text    NOT NULL DEFAULT '',
    plan_code     text    NOT NULL DEFAULT '',
    price_id      uuid    REFERENCES billing.prices(id),
    active        boolean NOT NULL DEFAULT true,
    metadata_json jsonb   NOT NULL DEFAULT '{}'::jsonb,
    created_at_ms bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_products_active_kind
    ON billing.products (active, kind);

CREATE INDEX IF NOT EXISTS idx_billing_products_plan_code
    ON billing.products (plan_code)
    WHERE plan_code <> '';

CREATE TABLE IF NOT EXISTS billing.orders (
    id                 bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    order_number       text    NOT NULL UNIQUE,
    user_id            bigint,
    checkout_id        bigint  REFERENCES billing.checkouts(id),
    payment_id         bigint  REFERENCES billing.payments(id),
    status             text    NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'paid', 'fulfilled', 'cancelled', 'refunded', 'partially_refunded')),
    currency           text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    net_amount_minor   bigint  NOT NULL CHECK (net_amount_minor >= 0),
    vat_amount_minor   bigint  NOT NULL CHECK (vat_amount_minor >= 0),
    gross_amount_minor bigint  NOT NULL CHECK (gross_amount_minor >= 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    tax_country_code   text    NOT NULL DEFAULT '',
    metadata_json      jsonb   NOT NULL DEFAULT '{}'::jsonb,
    fulfilled_at_ms    bigint  NOT NULL DEFAULT 0,
    created_at_ms      bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms      bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_orders_user_created
    ON billing.orders (user_id, created_at_ms DESC)
    WHERE user_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_orders_checkout
    ON billing.orders (checkout_id)
    WHERE checkout_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_orders_payment
    ON billing.orders (payment_id)
    WHERE payment_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS billing.order_items (
    id                 bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    order_id           bigint  NOT NULL REFERENCES billing.orders(id) ON DELETE CASCADE,
    product_id         uuid    REFERENCES billing.products(id),
    price_id           uuid    REFERENCES billing.prices(id),
    sku                text    NOT NULL,
    title              text    NOT NULL,
    quantity           integer NOT NULL CHECK (quantity > 0),
    unit_gross_minor   bigint  NOT NULL CHECK (unit_gross_minor >= 0),
    net_amount_minor   bigint  NOT NULL CHECK (net_amount_minor >= 0),
    vat_amount_minor   bigint  NOT NULL CHECK (vat_amount_minor >= 0),
    gross_amount_minor bigint  NOT NULL CHECK (gross_amount_minor >= 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    vat_rate_bps       bigint  NOT NULL DEFAULT 0 CHECK (vat_rate_bps >= 0 AND vat_rate_bps <= 5000),
    metadata_json      jsonb   NOT NULL DEFAULT '{}'::jsonb,
    created_at_ms      bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_order_items_order
    ON billing.order_items (order_id);

-- 5b. Refunds (durable partial & full refund ledger preventing cumulative over-refunds)
CREATE TABLE IF NOT EXISTS billing.refunds (
    id                    bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    payment_id            bigint  NOT NULL REFERENCES billing.payments(id),
    idempotency_key       text    NOT NULL,
    provider              text    NOT NULL,
    external_refund_ref   text    NOT NULL DEFAULT '',
    amount_minor          bigint  NOT NULL CHECK (amount_minor > 0),
    currency              text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    reason                text    NOT NULL DEFAULT '',
    status                text    NOT NULL CHECK (status IN ('pending', 'succeeded', 'failed', 'ambiguous')),
    authorized_by_user_id bigint  NOT NULL DEFAULT 0,
    requested_full        boolean NOT NULL DEFAULT false,
    request_hash          text    NOT NULL DEFAULT '',
    created_at_ms         bigint  NOT NULL DEFAULT util.now_ms(),
    updated_at_ms         bigint  NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT uq_billing_refunds_idempotency UNIQUE (idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_billing_refunds_payment_status
    ON billing.refunds (payment_id, status);

CREATE INDEX IF NOT EXISTS idx_billing_refunds_status_updated
    ON billing.refunds (status, updated_at_ms ASC)
    WHERE status IN ('pending', 'ambiguous');

CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_refunds_provider_ext_ref
    ON billing.refunds (provider, external_refund_ref)
    WHERE external_refund_ref <> '';

-- 6. Invoice & credit note sequential gap-free allocator (French CGI Art. 242 nonies A)
CREATE TABLE IF NOT EXISTS billing.invoice_sequences (
    doc_kind      text    NOT NULL CHECK (doc_kind IN ('FAC', 'AVO')),
    fiscal_year   integer NOT NULL CHECK (fiscal_year >= 2020 AND fiscal_year <= 2100),
    last_seq      bigint  NOT NULL DEFAULT 0 CHECK (last_seq >= 0),
    updated_at_ms bigint  NOT NULL DEFAULT util.now_ms(),
    PRIMARY KEY (doc_kind, fiscal_year)
);

-- 7. Invoices (immutable financial record — 10-year statutory retention, NO ON DELETE CASCADE)
CREATE TABLE IF NOT EXISTS billing.invoices (
    id                      bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    invoice_number          text    NOT NULL UNIQUE,
    fiscal_year             integer NOT NULL,
    user_id                 bigint,
    customer_ref_hash       text    NOT NULL,
    customer_snapshot_json  jsonb   NOT NULL,
    payment_id              bigint  NOT NULL UNIQUE REFERENCES billing.payments(id),
    subscription_id         bigint,
    provider                text    NOT NULL,
    external_ref_id         text    NOT NULL,
    currency                text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    net_amount_minor        bigint  NOT NULL CHECK (net_amount_minor >= 0),
    vat_amount_minor        bigint  NOT NULL CHECK (vat_amount_minor >= 0),
    gross_amount_minor      bigint  NOT NULL CHECK (gross_amount_minor >= 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    vat_rate_bps            bigint  NOT NULL CHECK (vat_rate_bps >= 0 AND vat_rate_bps <= 5000),
    fx_rate_micros          bigint  NOT NULL DEFAULT 1000000 CHECK (fx_rate_micros > 0),
    eur_net_amount_minor    bigint  NOT NULL DEFAULT 0 CHECK (eur_net_amount_minor >= 0),
    customer_country_code   text    NOT NULL,
    oss_applied             boolean NOT NULL DEFAULT false,
    franchise_applied       boolean NOT NULL DEFAULT false,
    legal_mention           text    NOT NULL DEFAULT '',
    service_period_start_ms bigint  NOT NULL DEFAULT 0,
    service_period_end_ms   bigint  NOT NULL DEFAULT 0,
    issued_at_ms            bigint  NOT NULL,
    settled_at_ms           bigint  NOT NULL DEFAULT 0,
    pdf_storage_key         text    NOT NULL DEFAULT '',
    pdf_sha256              text    NOT NULL DEFAULT '',
    archive_status          text    NOT NULL DEFAULT 'pending' CHECK (archive_status IN ('pending', 'archived', 'failed')),
    retention_until_ms      bigint  NOT NULL,
    anonymized_at_ms        bigint  NOT NULL DEFAULT 0,
    created_at_ms           bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_invoices_user_issued
    ON billing.invoices (user_id, issued_at_ms DESC)
    WHERE user_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_invoices_fiscal_country
    ON billing.invoices (fiscal_year, customer_country_code);

CREATE INDEX IF NOT EXISTS idx_billing_invoices_archive_pending
    ON billing.invoices (archive_status, created_at_ms ASC)
    WHERE archive_status IN ('pending', 'failed');

CREATE INDEX IF NOT EXISTS idx_billing_invoices_issued
    ON billing.invoices (issued_at_ms ASC);

CREATE OR REPLACE FUNCTION billing.func_enforce_invoice_immutability()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'billing.invoices records are immutable and cannot be deleted (10-year statutory retention)';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.invoice_number IS DISTINCT FROM OLD.invoice_number
        OR NEW.fiscal_year IS DISTINCT FROM OLD.fiscal_year
        OR NEW.customer_ref_hash IS DISTINCT FROM OLD.customer_ref_hash
        OR NEW.payment_id IS DISTINCT FROM OLD.payment_id
        OR NEW.subscription_id IS DISTINCT FROM OLD.subscription_id
        OR NEW.provider IS DISTINCT FROM OLD.provider
        OR NEW.external_ref_id IS DISTINCT FROM OLD.external_ref_id
        OR NEW.currency IS DISTINCT FROM OLD.currency
        OR NEW.net_amount_minor IS DISTINCT FROM OLD.net_amount_minor
        OR NEW.vat_amount_minor IS DISTINCT FROM OLD.vat_amount_minor
        OR NEW.gross_amount_minor IS DISTINCT FROM OLD.gross_amount_minor
        OR NEW.vat_rate_bps IS DISTINCT FROM OLD.vat_rate_bps
        OR NEW.fx_rate_micros IS DISTINCT FROM OLD.fx_rate_micros
        OR NEW.eur_net_amount_minor IS DISTINCT FROM OLD.eur_net_amount_minor
        OR NEW.customer_country_code IS DISTINCT FROM OLD.customer_country_code
        OR NEW.oss_applied IS DISTINCT FROM OLD.oss_applied
        OR NEW.franchise_applied IS DISTINCT FROM OLD.franchise_applied
        OR NEW.legal_mention IS DISTINCT FROM OLD.legal_mention
        OR NEW.service_period_start_ms IS DISTINCT FROM OLD.service_period_start_ms
        OR NEW.service_period_end_ms IS DISTINCT FROM OLD.service_period_end_ms
        OR NEW.issued_at_ms IS DISTINCT FROM OLD.issued_at_ms
        OR NEW.settled_at_ms IS DISTINCT FROM OLD.settled_at_ms
        OR NEW.retention_until_ms IS DISTINCT FROM OLD.retention_until_ms
        OR NEW.created_at_ms IS DISTINCT FROM OLD.created_at_ms
    THEN
        RAISE EXCEPTION 'billing.invoices financial and numbering columns are immutable';
    END IF;

    IF (NEW.pdf_storage_key IS DISTINCT FROM OLD.pdf_storage_key
        OR NEW.pdf_sha256 IS DISTINCT FROM OLD.pdf_sha256
        OR NEW.archive_status IS DISTINCT FROM OLD.archive_status)
        AND OLD.archive_status NOT IN ('pending', 'failed')
    THEN
        RAISE EXCEPTION 'billing.invoices archive metadata cannot be modified once archived';
    END IF;

    IF (NEW.user_id IS DISTINCT FROM OLD.user_id
        OR NEW.customer_snapshot_json IS DISTINCT FROM OLD.customer_snapshot_json
        OR NEW.anonymized_at_ms IS DISTINCT FROM OLD.anonymized_at_ms)
    THEN
        IF OLD.anonymized_at_ms > 0 OR NEW.user_id IS NOT NULL OR NEW.anonymized_at_ms <= 0 THEN
            RAISE EXCEPTION 'billing.invoices customer identity update is restricted to one-way GDPR anonymization';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_invoices_immutable ON billing.invoices;
CREATE TRIGGER trg_invoices_immutable
    BEFORE UPDATE OR DELETE ON billing.invoices
    FOR EACH ROW
    EXECUTE FUNCTION billing.func_enforce_invoice_immutability();

-- 8. Credit notes (immutable corrective document — AVO-YYYY-XXXXXX, NO ON DELETE CASCADE)
CREATE TABLE IF NOT EXISTS billing.credit_notes (
    id                    bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    credit_note_number    text    NOT NULL UNIQUE,
    fiscal_year           integer NOT NULL,
    original_invoice_id   bigint  NOT NULL REFERENCES billing.invoices(id),
    user_id               bigint,
    payment_id            bigint,
    reason                text    NOT NULL,
    currency              text    NOT NULL CHECK (currency IN ('EUR', 'GBP', 'CHF')),
    net_amount_minor      bigint  NOT NULL,
    vat_amount_minor      bigint  NOT NULL,
    gross_amount_minor    bigint  NOT NULL CHECK (gross_amount_minor <> 0 AND gross_amount_minor = net_amount_minor + vat_amount_minor),
    vat_rate_bps          bigint  NOT NULL CHECK (vat_rate_bps >= 0 AND vat_rate_bps <= 5000),
    fx_rate_micros        bigint  NOT NULL DEFAULT 1000000 CHECK (fx_rate_micros > 0),
    eur_net_amount_minor  bigint  NOT NULL DEFAULT 0,
    customer_country_code text    NOT NULL,
    issued_at_ms          bigint  NOT NULL,
    pdf_storage_key       text    NOT NULL DEFAULT '',
    pdf_sha256            text    NOT NULL DEFAULT '',
    archive_status        text    NOT NULL DEFAULT 'pending' CHECK (archive_status IN ('pending', 'archived', 'failed')),
    retention_until_ms    bigint  NOT NULL,
    anonymized_at_ms      bigint  NOT NULL DEFAULT 0,
    created_at_ms         bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_credit_notes_orig_invoice
    ON billing.credit_notes (original_invoice_id);

CREATE INDEX IF NOT EXISTS idx_billing_credit_notes_fiscal_country
    ON billing.credit_notes (fiscal_year, customer_country_code);

CREATE INDEX IF NOT EXISTS idx_billing_credit_notes_issued
    ON billing.credit_notes (issued_at_ms ASC);

CREATE INDEX IF NOT EXISTS idx_billing_credit_notes_archive_pending
    ON billing.credit_notes (archive_status, created_at_ms ASC)
    WHERE archive_status IN ('pending', 'failed');

CREATE INDEX IF NOT EXISTS idx_billing_credit_notes_user
    ON billing.credit_notes (user_id)
    WHERE user_id IS NOT NULL;

CREATE OR REPLACE FUNCTION billing.func_enforce_credit_note_immutability()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'billing.credit_notes records are immutable and cannot be deleted (10-year statutory retention)';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.credit_note_number IS DISTINCT FROM OLD.credit_note_number
        OR NEW.fiscal_year IS DISTINCT FROM OLD.fiscal_year
        OR NEW.original_invoice_id IS DISTINCT FROM OLD.original_invoice_id
        OR NEW.payment_id IS DISTINCT FROM OLD.payment_id
        OR NEW.reason IS DISTINCT FROM OLD.reason
        OR NEW.currency IS DISTINCT FROM OLD.currency
        OR NEW.net_amount_minor IS DISTINCT FROM OLD.net_amount_minor
        OR NEW.vat_amount_minor IS DISTINCT FROM OLD.vat_amount_minor
        OR NEW.gross_amount_minor IS DISTINCT FROM OLD.gross_amount_minor
        OR NEW.vat_rate_bps IS DISTINCT FROM OLD.vat_rate_bps
        OR NEW.fx_rate_micros IS DISTINCT FROM OLD.fx_rate_micros
        OR NEW.eur_net_amount_minor IS DISTINCT FROM OLD.eur_net_amount_minor
        OR NEW.customer_country_code IS DISTINCT FROM OLD.customer_country_code
        OR NEW.issued_at_ms IS DISTINCT FROM OLD.issued_at_ms
        OR NEW.retention_until_ms IS DISTINCT FROM OLD.retention_until_ms
        OR NEW.created_at_ms IS DISTINCT FROM OLD.created_at_ms
    THEN
        RAISE EXCEPTION 'billing.credit_notes financial and numbering columns are immutable';
    END IF;

    IF (NEW.pdf_storage_key IS DISTINCT FROM OLD.pdf_storage_key
        OR NEW.pdf_sha256 IS DISTINCT FROM OLD.pdf_sha256
        OR NEW.archive_status IS DISTINCT FROM OLD.archive_status)
        AND OLD.archive_status NOT IN ('pending', 'failed')
    THEN
        RAISE EXCEPTION 'billing.credit_notes archive metadata cannot be modified once archived';
    END IF;

    IF (NEW.user_id IS DISTINCT FROM OLD.user_id
        OR NEW.anonymized_at_ms IS DISTINCT FROM OLD.anonymized_at_ms)
    THEN
        IF OLD.anonymized_at_ms > 0 OR NEW.user_id IS NOT NULL OR NEW.anonymized_at_ms <= 0 THEN
            RAISE EXCEPTION 'billing.credit_notes customer identity update is restricted to one-way GDPR anonymization';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_credit_notes_immutable ON billing.credit_notes;
CREATE TRIGGER trg_credit_notes_immutable
    BEFORE UPDATE OR DELETE ON billing.credit_notes
    FOR EACH ROW
    EXECUTE FUNCTION billing.func_enforce_credit_note_immutability();

-- 9. EU VAT 2-proof country evidence (Council Implementing Regulation 282/2011 Art. 24b — 10-year retention)
CREATE TABLE IF NOT EXISTS billing.vat_country_proofs (
    id                       bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    user_id                  bigint,
    checkout_id              bigint,
    payment_id               bigint,
    ip_country_code          text   NOT NULL,
    bank_country_code        text   NOT NULL DEFAULT '',
    third_proof_type         text   NOT NULL DEFAULT '',
    third_proof_country_code text   NOT NULL DEFAULT '',
    resolved_country_code    text   NOT NULL,
    decision_policy          text   NOT NULL,
    evidence_hash            text   NOT NULL,
    retention_until_ms       bigint NOT NULL,
    created_at_ms            bigint NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_vat_country_proofs_checkout
    ON billing.vat_country_proofs (checkout_id)
    WHERE checkout_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_vat_country_proofs_payment
    ON billing.vat_country_proofs (payment_id)
    WHERE payment_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_billing_vat_country_proofs_user
    ON billing.vat_country_proofs (user_id)
    WHERE user_id IS NOT NULL;

-- 10. IBAN fraud / chargeback blacklist (salted HMAC-SHA256 hash only — zero raw IBAN stored)
CREATE TABLE IF NOT EXISTS billing.iban_blacklist (
    iban_hash         text   PRIMARY KEY,
    reason            text   NOT NULL,
    source_payment_id bigint,
    source_user_id    bigint,
    created_at_ms     bigint NOT NULL DEFAULT util.now_ms(),
    retention_until_ms bigint NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_billing_iban_blacklist_source_user
    ON billing.iban_blacklist (source_user_id)
    WHERE source_user_id IS NOT NULL;

-- 11. Consumer law consent & withdrawal-waiver proofs (French Code de la consommation Art. L221-28)
CREATE TABLE IF NOT EXISTS billing.consumer_consents (
    id                         bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    user_id                    bigint,
    checkout_id                bigint  NOT NULL,
    terms_version              text    NOT NULL,
    terms_accepted             boolean NOT NULL,
    auto_renewal_accepted      boolean NOT NULL,
    withdrawal_waiver_accepted boolean NOT NULL,
    waiver_text_hash           text    NOT NULL,
    ip_hash                    text    NOT NULL DEFAULT '',
    ua_hash                    text    NOT NULL DEFAULT '',
    consented_at_ms            bigint  NOT NULL,
    durable_medium_sent_at_ms  bigint  NOT NULL DEFAULT 0,
    retention_until_ms         bigint  NOT NULL,
    created_at_ms              bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_billing_consumer_consents_checkout
    ON billing.consumer_consents (checkout_id);

CREATE INDEX IF NOT EXISTS idx_billing_consumer_consents_user
    ON billing.consumer_consents (user_id, consented_at_ms DESC)
    WHERE user_id IS NOT NULL;

-- 12. Versioned VAT rate table (basis points: 2000 = 20.00%)
CREATE TABLE IF NOT EXISTS billing.vat_rates (
    id                bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    country_code      text   NOT NULL CHECK (country_code ~ '^[A-Z]{2}$'),
    rate_bps          bigint NOT NULL CHECK (rate_bps >= 0 AND rate_bps <= 5000),
    rate_type         text   NOT NULL CHECK (rate_type IN ('standard', 'digital', 'franchise_zero')),
    effective_from_ms bigint NOT NULL,
    effective_to_ms   bigint CHECK (effective_to_ms IS NULL OR effective_to_ms > effective_from_ms),
    legislation_ref   text   NOT NULL,
    created_at_ms     bigint NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT uq_billing_vat_rates_country_type_from UNIQUE (country_code, rate_type, effective_from_ms)
);

CREATE INDEX IF NOT EXISTS idx_billing_vat_rates_lookup
    ON billing.vat_rates (country_code, rate_type, effective_from_ms DESC);

-- Idempotent baseline European VAT rate seeds (effective 2025-01-01T00:00:00Z = 1735689600000)
INSERT INTO billing.vat_rates (country_code, rate_bps, rate_type, effective_from_ms, effective_to_ms, legislation_ref)
VALUES
    ('FR', 2000, 'standard',       1735689600000, NULL, 'FR CGI Art. 278'),
    ('FR',    0, 'franchise_zero', 1735689600000, NULL, 'FR CGI Art. 293 B - TVA non applicable'),
    ('DE', 1900, 'standard',       1735689600000, NULL, 'DE UStG §12(1)'),
    ('ES', 2100, 'standard',       1735689600000, NULL, 'ES Ley 37/1992 Art. 90'),
    ('IT', 2200, 'standard',       1735689600000, NULL, 'IT DPR 633/1972 Art. 16'),
    ('NL', 2100, 'standard',       1735689600000, NULL, 'NL Wet OB 1968 Art. 9'),
    ('BE', 2100, 'standard',       1735689600000, NULL, 'BE CTVA Art. 37'),
    ('AT', 2000, 'standard',       1735689600000, NULL, 'AT UStG 1994 §10(1)'),
    ('IE', 2300, 'standard',       1735689600000, NULL, 'IE VATCA 2010 s.46(1)(a)'),
    ('PT', 2300, 'standard',       1735689600000, NULL, 'PT CIVA Art. 18'),
    ('PL', 2300, 'standard',       1735689600000, NULL, 'PL VAT Act Art. 41(1)'),
    ('SE', 2500, 'standard',       1735689600000, NULL, 'SE ML 2023:200 Ch.9'),
    ('DK', 2500, 'standard',       1735689600000, NULL, 'DK Momsloven §33'),
    ('FI', 2550, 'standard',       1735689600000, NULL, 'FI AVL 1501/1993 §84'),
    ('LU', 1700, 'standard',       1735689600000, NULL, 'LU Loi TVA Art. 39'),
    ('BG', 2000, 'standard',       1735689600000, NULL, 'BG ZDDS Art. 66(1)'),
    ('CY', 1900, 'standard',       1735689600000, NULL, 'CY VAT Law 95(I)/2000 s.17'),
    ('CZ', 2100, 'standard',       1735689600000, NULL, 'CZ ZDPH §47'),
    ('EE', 2200, 'standard',       1735689600000, NULL, 'EE KMS §15(1) (note: verify statutory rate effective date)'),
    ('GR', 2400, 'standard',       1735689600000, NULL, 'GR Law 2859/2000 Art. 21'),
    ('HR', 2500, 'standard',       1735689600000, NULL, 'HR ZPDV Art. 38(1)'),
    ('HU', 2700, 'standard',       1735689600000, NULL, 'HU Áfa tv. §82(1)'),
    ('LT', 2100, 'standard',       1735689600000, NULL, 'LT PVMĮ Art. 19(1)'),
    ('LV', 2100, 'standard',       1735689600000, NULL, 'LV PVNL s.41(1)'),
    ('MT', 1800, 'standard',       1735689600000, NULL, 'MT VAT Act Cap. 406 Art. 19'),
    ('RO', 1900, 'standard',       1735689600000, NULL, 'RO Fiscal Code Art. 291(1)'),
    ('SI', 2200, 'standard',       1735689600000, NULL, 'SI ZDDV-1 Art. 41(1)'),
    ('SK', 2300, 'standard',       1735689600000, NULL, 'SK Act 222/2004 §27(1)'),
    ('GB', 2000, 'standard',       1735689600000, NULL, 'UK VATA 1994 s.2(1)'),
    ('CH',  810, 'standard',       1735689600000, NULL, 'CH MWSTG Art. 25(1)')
ON CONFLICT (country_code, rate_type, effective_from_ms) DO NOTHING;

-- 13. Reproducible integer FX rates (micros: 1_000_000 = 1.000000)
-- Supports coexisting Frankfurter v2 blended commercial rates (is_blended = true) and
-- official provider-specific rates such as ECB (is_blended = false) per date without silent substitution.
CREATE TABLE IF NOT EXISTS billing.fx_rates (
    id               bigint  GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    base_currency    text    NOT NULL CHECK (base_currency IN ('EUR', 'GBP', 'CHF')),
    quote_currency   text    NOT NULL CHECK (quote_currency IN ('EUR', 'GBP', 'CHF')),
    rate_micros      bigint  NOT NULL CHECK (rate_micros > 0),
    effective_date   text    NOT NULL CHECK (effective_date ~ '^\d{4}-\d{2}-\d{2}$'),
    source           text    NOT NULL DEFAULT 'frankfurter',
    provider         text    NOT NULL DEFAULT 'frankfurter_v2_blended',
    series_key       text    NOT NULL DEFAULT '',
    is_blended       boolean NOT NULL DEFAULT true,
    attribution_json jsonb   NOT NULL DEFAULT '[]'::jsonb,
    retrieved_at_ms  bigint  NOT NULL DEFAULT 0,
    rounding_rule    text    NOT NULL DEFAULT 'half_up_integer_micros',
    created_at_ms    bigint  NOT NULL DEFAULT util.now_ms(),
    CONSTRAINT uq_billing_fx_rates_pair_date_provider UNIQUE (base_currency, quote_currency, effective_date, provider)
);

CREATE INDEX IF NOT EXISTS idx_billing_fx_rates_pair_provider_date
    ON billing.fx_rates (base_currency, quote_currency, provider, effective_date DESC);

INSERT INTO billing.fx_rates (base_currency, quote_currency, rate_micros, effective_date, source, provider, series_key, is_blended, attribution_json, retrieved_at_ms, rounding_rule)
VALUES
    ('EUR', 'EUR', 1000000, '2025-01-01', 'identity', 'identity', 'IDENTITY.EUR.EUR', false, '[]'::jsonb, 0, 'exact')
ON CONFLICT (base_currency, quote_currency, effective_date, provider) DO NOTHING;

-- -----------------------------------------------------------------------------
-- BILLING STORED FUNCTIONS
-- -----------------------------------------------------------------------------

-- Gap-free atomic document number allocator (FAC-YYYY-XXXXXX / AVO-YYYY-XXXXXX)
CREATE OR REPLACE FUNCTION billing.func_allocate_document_number(
    p_doc_kind    text,
    p_fiscal_year integer
) RETURNS TABLE(
    doc_number text,
    seq_val    bigint
)
LANGUAGE plpgsql
AS $$
DECLARE
    v_kind   text := upper(trim(p_doc_kind));
    v_seq    bigint;
    v_now_ms bigint := util.now_ms();
BEGIN
    IF v_kind NOT IN ('FAC', 'AVO') THEN
        RAISE EXCEPTION 'unsupported billing document kind: %', p_doc_kind;
    END IF;
    IF p_fiscal_year IS NULL OR p_fiscal_year < 2020 OR p_fiscal_year > 2100 THEN
        RAISE EXCEPTION 'invalid fiscal_year: %', p_fiscal_year;
    END IF;

    INSERT INTO billing.invoice_sequences (doc_kind, fiscal_year, last_seq, updated_at_ms)
    VALUES (v_kind, p_fiscal_year, 0, v_now_ms)
    ON CONFLICT (doc_kind, fiscal_year) DO NOTHING;

    SELECT s.last_seq INTO v_seq
    FROM billing.invoice_sequences s
    WHERE s.doc_kind = v_kind
      AND s.fiscal_year = p_fiscal_year
    FOR UPDATE;

    v_seq := v_seq + 1;

    UPDATE billing.invoice_sequences
    SET last_seq = v_seq,
        updated_at_ms = v_now_ms
    WHERE doc_kind = v_kind
      AND fiscal_year = p_fiscal_year;

    RETURN QUERY SELECT
        v_kind || '-' || p_fiscal_year::text || '-' || CASE WHEN v_seq < 1000000 THEN lpad(v_seq::text, 6, '0') ELSE v_seq::text END,
        v_seq;
END;
$$;

-- Authoritative user entitlement projection from billing.subscriptions
-- Returns raw paid period end for active/cancelled_at_period_end and grace_until_ms for grace_period
-- while prioritizing active/entitling subscriptions over non-active rows (e.g. pending_mandate checkouts).
CREATE OR REPLACE FUNCTION billing.func_get_user_entitlement(
    p_user_id bigint
) RETURNS TABLE(
    user_id        bigint,
    tier           text,
    status         text,
    valid_until_ms bigint,
    updated_at_ms  bigint
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        p_user_id AS user_id,
        CASE
            WHEN s.status IN ('active', 'grace_period', 'cancelled_at_period_end') THEN s.tier
            ELSE 'free'
        END AS tier,
        s.status,
        CASE
            WHEN s.status = 'grace_period' AND s.grace_until_ms > 0 THEN s.grace_until_ms
            WHEN s.status IN ('active', 'cancelled_at_period_end', 'grace_period') THEN s.current_period_end_ms
            ELSE 0
        END AS valid_until_ms,
        s.updated_at_ms
    FROM billing.subscriptions s
    WHERE s.user_id = p_user_id
    ORDER BY
        CASE WHEN s.status IN ('active', 'grace_period', 'cancelled_at_period_end') THEN 0 ELSE 1 END ASC,
        s.updated_at_ms DESC,
        s.id DESC
    LIMIT 1;
$$;

-- Idempotent ACID webhook event claim
CREATE OR REPLACE FUNCTION billing.func_claim_webhook_event(
    p_provider       text,
    p_event_id       text,
    p_external_ref_id text,
    p_event_type     text,
    p_payload_sha256 text,
    p_occurred_at_ms bigint
) RETURNS TABLE(
    claimed boolean
)
LANGUAGE plpgsql
AS $$
DECLARE
    v_rows integer := 0;
BEGIN
    INSERT INTO billing.webhook_events (
        provider, event_id, external_ref_id, event_type, status,
        payload_sha256, occurred_at_ms, created_at_ms
    ) VALUES (
        lower(trim(p_provider)),
        trim(p_event_id),
        COALESCE(trim(p_external_ref_id), ''),
        trim(p_event_type),
        'claimed',
        trim(p_payload_sha256),
        p_occurred_at_ms,
        util.now_ms()
    )
    ON CONFLICT (provider, event_id) DO NOTHING;

    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN QUERY SELECT (v_rows > 0);
END;
$$;

-- Active IBAN blacklist check
CREATE OR REPLACE FUNCTION billing.func_is_iban_blacklisted(
    p_iban_hash text
) RETURNS TABLE(
    blacklisted boolean
)
LANGUAGE sql
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM billing.iban_blacklist b
        WHERE b.iban_hash = trim(p_iban_hash)
          AND (b.retention_until_ms = 0 OR b.retention_until_ms > util.now_ms())
    );
$$;

-- Versioned VAT rate lookup at a specific timestamp
CREATE OR REPLACE FUNCTION billing.func_get_active_vat_rate(
    p_country_code text,
    p_rate_type    text,
    p_at_ms        bigint
) RETURNS TABLE(
    id                bigint,
    country_code      text,
    rate_bps          bigint,
    rate_type         text,
    effective_from_ms bigint,
    effective_to_ms   bigint,
    legislation_ref   text,
    created_at_ms     bigint
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        r.id,
        r.country_code,
        r.rate_bps,
        r.rate_type,
        r.effective_from_ms,
        r.effective_to_ms,
        r.legislation_ref,
        r.created_at_ms
    FROM billing.vat_rates r
    WHERE r.country_code = upper(trim(p_country_code))
      AND r.rate_type = lower(trim(p_rate_type))
      AND r.effective_from_ms <= p_at_ms
      AND (r.effective_to_ms IS NULL OR r.effective_to_ms > p_at_ms)
    ORDER BY r.effective_from_ms DESC
    LIMIT 1;
$$;

-- Rolling EU B2C cross-border net revenue (excluding FR) for OSS EUR 10,000 threshold monitoring
CREATE OR REPLACE FUNCTION billing.func_get_rolling_eu_crossborder_eur_net(
    p_year integer
) RETURNS TABLE(
    current_year_eur_minor bigint,
    prev_year_eur_minor    bigint
)
LANGUAGE sql
STABLE
AS $$
    WITH eu_countries AS (
        SELECT unnest(ARRAY[
            'AT','BE','BG','CY','CZ','DE','DK','EE','ES','FI','GR','HR','HU',
            'IE','IT','LT','LU','LV','MT','NL','PL','PT','RO','SE','SI','SK'
        ]) AS code
    ),
    inv AS (
        SELECT
            COALESCE(SUM(CASE WHEN i.fiscal_year = p_year THEN i.eur_net_amount_minor ELSE 0 END), 0)::bigint AS curr_net,
            COALESCE(SUM(CASE WHEN i.fiscal_year = p_year - 1 THEN i.eur_net_amount_minor ELSE 0 END), 0)::bigint AS prev_net
        FROM billing.invoices i
        INNER JOIN eu_countries ec ON ec.code = i.customer_country_code
        WHERE i.fiscal_year IN (p_year, p_year - 1)
    ),
    cn AS (
        SELECT
            COALESCE(SUM(CASE WHEN c.fiscal_year = p_year THEN ABS(c.eur_net_amount_minor) ELSE 0 END), 0)::bigint AS curr_cn,
            COALESCE(SUM(CASE WHEN c.fiscal_year = p_year - 1 THEN ABS(c.eur_net_amount_minor) ELSE 0 END), 0)::bigint AS prev_cn
        FROM billing.credit_notes c
        INNER JOIN eu_countries ec ON ec.code = c.customer_country_code
        WHERE c.fiscal_year IN (p_year, p_year - 1)
    )
    SELECT
        GREATEST((inv.curr_net - cn.curr_cn)::bigint, 0) AS current_year_eur_minor,
        GREATEST((inv.prev_net - cn.prev_cn)::bigint, 0) AS prev_year_eur_minor
    FROM inv, cn;
$$;

-- Rolling Swiss turnover in CHF minor units for CHF 100,000 threshold monitoring
-- Uses authoritative EUR/CHF or inverse CHF/EUR rates from billing.fx_rates bounded by fiscal year (never a 1:1 proxy).
CREATE OR REPLACE FUNCTION billing.func_get_rolling_ch_turnover_chf(
    p_year integer
) RETURNS TABLE(
    current_year_chf_minor bigint
)
LANGUAGE plpgsql
STABLE
AS $$
DECLARE
    v_chf_net             bigint := 0;
    v_non_chf_eur_net     bigint := 0;
    v_direct_rate_micros  numeric;
    v_inverse_rate_micros numeric;
    v_converted_chf       bigint := 0;
    v_year_cutoff         text := p_year::text || '-12-31';
BEGIN
    SELECT
        COALESCE(SUM(CASE WHEN i.currency = 'CHF' THEN i.net_amount_minor ELSE 0 END), 0)::bigint,
        COALESCE(SUM(CASE WHEN i.currency <> 'CHF' THEN i.eur_net_amount_minor ELSE 0 END), 0)::bigint
    INTO v_chf_net, v_non_chf_eur_net
    FROM billing.invoices i
    WHERE i.fiscal_year = p_year;

    SELECT
        v_chf_net - COALESCE(SUM(CASE WHEN c.currency = 'CHF' THEN ABS(c.net_amount_minor) ELSE 0 END), 0)::bigint,
        v_non_chf_eur_net - COALESCE(SUM(CASE WHEN c.currency <> 'CHF' THEN ABS(c.eur_net_amount_minor) ELSE 0 END), 0)::bigint
    INTO v_chf_net, v_non_chf_eur_net
    FROM billing.credit_notes c
    WHERE c.fiscal_year = p_year;

    IF v_non_chf_eur_net <> 0 THEN
        -- Statutory Swiss turnover threshold strictly requires an official non-blended reference rate (never commercial blended rates).
        SELECT r.rate_micros::numeric INTO v_direct_rate_micros
        FROM billing.fx_rates r
        WHERE r.base_currency = 'EUR'
          AND r.quote_currency = 'CHF'
          AND r.is_blended = false
          AND r.effective_date <= v_year_cutoff
          AND r.rate_micros > 0
        ORDER BY r.effective_date DESC, r.id DESC
        LIMIT 1;

        IF v_direct_rate_micros IS NOT NULL THEN
            v_converted_chf := ROUND((v_non_chf_eur_net::numeric * v_direct_rate_micros) / 1000000.0)::bigint;
        ELSE
            SELECT r.rate_micros::numeric INTO v_inverse_rate_micros
            FROM billing.fx_rates r
            WHERE r.base_currency = 'CHF'
              AND r.quote_currency = 'EUR'
              AND r.is_blended = false
              AND r.effective_date <= v_year_cutoff
              AND r.rate_micros > 0
            ORDER BY r.effective_date DESC, r.id DESC
            LIMIT 1;

            IF v_inverse_rate_micros IS NULL OR v_inverse_rate_micros <= 0 THEN
                RAISE EXCEPTION 'missing official non-blended EUR/CHF or CHF/EUR FX rate in billing.fx_rates for rolling Swiss turnover';
            END IF;

            -- Direct exact division without intermediate reciprocal truncation.
            v_converted_chf := ROUND((v_non_chf_eur_net::numeric * 1000000.0) / v_inverse_rate_micros)::bigint;
        END IF;
    END IF;

    RETURN QUERY SELECT GREATEST((v_chf_net + v_converted_chf)::bigint, 0);
END;
$$;

-- Retrieve user's highest-priority current subscription
CREATE OR REPLACE FUNCTION billing.func_get_user_active_subscription(
    p_user_id bigint
) RETURNS TABLE(
    id                            bigint,
    user_id                       bigint,
    provider                      text,
    plan_code                     text,
    price_id                      text,
    price_snapshot_json           text,
    tier                          text,
    mode                          text,
    status                        text,
    mandate_id                    bigint,
    currency                      text,
    net_amount_minor              bigint,
    vat_amount_minor              bigint,
    gross_amount_minor            bigint,
    vat_rate_bps                  bigint,
    tax_country_code              text,
    oss_applied                   boolean,
    current_period_start_ms       bigint,
    current_period_end_ms         bigint,
    grace_until_ms                bigint,
    cancel_at_period_end          boolean,
    cancelled_at_ms               bigint,
    next_retry_at_ms              bigint,
    retry_count                   integer,
    annual_renewal_notified_at_ms bigint,
    sepa_prenotified_at_ms        bigint,
    version                       bigint,
    created_at_ms                 bigint,
    updated_at_ms                 bigint
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        s.id,
        s.user_id,
        s.provider,
        s.plan_code,
        s.price_id::text,
        s.price_snapshot_json::text,
        s.tier,
        s.mode,
        s.status,
        s.mandate_id,
        s.currency,
        s.net_amount_minor,
        s.vat_amount_minor,
        s.gross_amount_minor,
        s.vat_rate_bps,
        s.tax_country_code,
        s.oss_applied,
        s.current_period_start_ms,
        s.current_period_end_ms,
        s.grace_until_ms,
        s.cancel_at_period_end,
        s.cancelled_at_ms,
        s.next_retry_at_ms,
        s.retry_count,
        s.annual_renewal_notified_at_ms,
        s.sepa_prenotified_at_ms,
        s.version,
        s.created_at_ms,
        s.updated_at_ms
    FROM billing.subscriptions s
    WHERE s.user_id = p_user_id
    ORDER BY
        CASE WHEN s.status IN ('active', 'grace_period', 'cancelled_at_period_end') THEN 0 ELSE 1 END ASC,
        s.updated_at_ms DESC,
        s.id DESC
    LIMIT 1;
$$;

-- Paginated user invoice listing
CREATE OR REPLACE FUNCTION billing.func_list_user_invoices(
    p_user_id bigint,
    p_limit   integer,
    p_offset  integer
) RETURNS TABLE(
    id                      bigint,
    invoice_number          text,
    fiscal_year             integer,
    user_id                 bigint,
    customer_ref_hash       text,
    customer_snapshot_json  text,
    payment_id              bigint,
    subscription_id         bigint,
    provider                text,
    external_ref_id         text,
    currency                text,
    net_amount_minor        bigint,
    vat_amount_minor        bigint,
    gross_amount_minor      bigint,
    vat_rate_bps            bigint,
    fx_rate_micros          bigint,
    eur_net_amount_minor    bigint,
    customer_country_code   text,
    oss_applied             boolean,
    franchise_applied       boolean,
    legal_mention           text,
    service_period_start_ms bigint,
    service_period_end_ms   bigint,
    issued_at_ms            bigint,
    settled_at_ms           bigint,
    pdf_storage_key         text,
    pdf_sha256              text,
    archive_status          text,
    retention_until_ms      bigint,
    anonymized_at_ms        bigint,
    created_at_ms           bigint
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        i.id,
        i.invoice_number,
        i.fiscal_year,
        i.user_id,
        i.customer_ref_hash,
        i.customer_snapshot_json::text,
        i.payment_id,
        i.subscription_id,
        i.provider,
        i.external_ref_id,
        i.currency,
        i.net_amount_minor,
        i.vat_amount_minor,
        i.gross_amount_minor,
        i.vat_rate_bps,
        i.fx_rate_micros,
        i.eur_net_amount_minor,
        i.customer_country_code,
        i.oss_applied,
        i.franchise_applied,
        i.legal_mention,
        i.service_period_start_ms,
        i.service_period_end_ms,
        i.issued_at_ms,
        i.settled_at_ms,
        i.pdf_storage_key,
        i.pdf_sha256,
        i.archive_status,
        i.retention_until_ms,
        i.anonymized_at_ms,
        i.created_at_ms
    FROM billing.invoices i
    WHERE i.user_id = p_user_id
    ORDER BY i.issued_at_ms DESC, i.id DESC
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 20), 1), 100)
    OFFSET GREATEST(COALESCE(p_offset, 0), 0);
$$;

-- Fetch single invoice by ID
CREATE OR REPLACE FUNCTION billing.func_get_invoice_by_id(
    p_invoice_id bigint
) RETURNS TABLE(
    id                      bigint,
    invoice_number          text,
    fiscal_year             integer,
    user_id                 bigint,
    customer_ref_hash       text,
    customer_snapshot_json  text,
    payment_id              bigint,
    subscription_id         bigint,
    provider                text,
    external_ref_id         text,
    currency                text,
    net_amount_minor        bigint,
    vat_amount_minor        bigint,
    gross_amount_minor      bigint,
    vat_rate_bps            bigint,
    fx_rate_micros          bigint,
    eur_net_amount_minor    bigint,
    customer_country_code   text,
    oss_applied             boolean,
    franchise_applied       boolean,
    legal_mention           text,
    service_period_start_ms bigint,
    service_period_end_ms   bigint,
    issued_at_ms            bigint,
    settled_at_ms           bigint,
    pdf_storage_key         text,
    pdf_sha256              text,
    archive_status          text,
    retention_until_ms      bigint,
    anonymized_at_ms        bigint,
    created_at_ms           bigint
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        i.id,
        i.invoice_number,
        i.fiscal_year,
        i.user_id,
        i.customer_ref_hash,
        i.customer_snapshot_json::text,
        i.payment_id,
        i.subscription_id,
        i.provider,
        i.external_ref_id,
        i.currency,
        i.net_amount_minor,
        i.vat_amount_minor,
        i.gross_amount_minor,
        i.vat_rate_bps,
        i.fx_rate_micros,
        i.eur_net_amount_minor,
        i.customer_country_code,
        i.oss_applied,
        i.franchise_applied,
        i.legal_mention,
        i.service_period_start_ms,
        i.service_period_end_ms,
        i.issued_at_ms,
        i.settled_at_ms,
        i.pdf_storage_key,
        i.pdf_sha256,
        i.archive_status,
        i.retention_until_ms,
        i.anonymized_at_ms,
        i.created_at_ms
    FROM billing.invoices i
    WHERE i.id = p_invoice_id
    LIMIT 1;
$$;

-- Auditable OSS / French e-reporting accounting export (invoices + credit notes)
CREATE OR REPLACE FUNCTION billing.func_list_accounting_export(
    p_start_ms bigint,
    p_end_ms   bigint,
    p_oss_only boolean
) RETURNS TABLE(
    document_type         text,
    document_number       text,
    original_invoice_ref  text,
    settled_at_ms         bigint,
    issued_at_ms          bigint,
    currency              text,
    net_amount_minor      bigint,
    vat_amount_minor      bigint,
    vat_rate_bps          bigint,
    gross_amount_minor    bigint,
    fx_rate_micros        bigint,
    eur_net_amount_minor  bigint,
    customer_country_code text,
    oss_applied           boolean,
    franchise_applied     boolean,
    provider              text,
    external_ref_id       text
)
LANGUAGE sql
STABLE
AS $$
    SELECT
        'invoice'::text AS document_type,
        i.invoice_number AS document_number,
        ''::text AS original_invoice_ref,
        i.settled_at_ms,
        i.issued_at_ms,
        i.currency,
        i.net_amount_minor,
        i.vat_amount_minor,
        i.vat_rate_bps,
        i.gross_amount_minor,
        i.fx_rate_micros,
        i.eur_net_amount_minor,
        i.customer_country_code,
        i.oss_applied,
        i.franchise_applied,
        i.provider,
        i.external_ref_id
    FROM billing.invoices i
    WHERE i.issued_at_ms >= p_start_ms
      AND i.issued_at_ms < p_end_ms
      AND (NOT p_oss_only OR i.oss_applied = true)

    UNION ALL

    SELECT
        'credit_note'::text AS document_type,
        cn.credit_note_number AS document_number,
        orig.invoice_number AS original_invoice_ref,
        orig.settled_at_ms,
        cn.issued_at_ms,
        cn.currency,
        -ABS(cn.net_amount_minor) AS net_amount_minor,
        -ABS(cn.vat_amount_minor) AS vat_amount_minor,
        cn.vat_rate_bps,
        -ABS(cn.gross_amount_minor) AS gross_amount_minor,
        cn.fx_rate_micros,
        -ABS(cn.eur_net_amount_minor) AS eur_net_amount_minor,
        cn.customer_country_code,
        orig.oss_applied,
        orig.franchise_applied,
        orig.provider,
        orig.external_ref_id
    FROM billing.credit_notes cn
    INNER JOIN billing.invoices orig ON orig.id = cn.original_invoice_id
    WHERE cn.issued_at_ms >= p_start_ms
      AND cn.issued_at_ms < p_end_ms
      AND (NOT p_oss_only OR orig.oss_applied = true)

    ORDER BY issued_at_ms ASC, document_number ASC;
$$;

-- GDPR 10-year statutory carve-out: decouple user_id and scrub PII while preserving immutable financial ledger
CREATE OR REPLACE FUNCTION billing.func_anonymize_user_billing_records(
    p_user_id bigint,
    p_now_ms  bigint
) RETURNS TABLE(
    invoices_anonymized     bigint,
    credit_notes_anonymized bigint,
    consents_decoupled      bigint
)
LANGUAGE plpgsql
AS $$
DECLARE
    v_now_ms   bigint := COALESCE(NULLIF(p_now_ms, 0), util.now_ms());
    v_inv      bigint := 0;
    v_cn       bigint := 0;
    v_consents bigint := 0;
BEGIN
    UPDATE billing.invoices
    SET user_id = NULL,
        customer_snapshot_json = jsonb_strip_nulls(jsonb_build_object(
            'anonymized', true,
            'anonymized_at_ms', v_now_ms,
            'country_code', customer_country_code,
            'line_description', customer_snapshot_json->>'line_description'
        )),
        anonymized_at_ms = v_now_ms
    WHERE user_id = p_user_id
      AND anonymized_at_ms = 0;
    GET DIAGNOSTICS v_inv = ROW_COUNT;

    UPDATE billing.credit_notes
    SET user_id = NULL,
        anonymized_at_ms = v_now_ms
    WHERE user_id = p_user_id
      AND anonymized_at_ms = 0;
    GET DIAGNOSTICS v_cn = ROW_COUNT;

    UPDATE billing.consumer_consents
    SET user_id = NULL
    WHERE user_id = p_user_id;
    GET DIAGNOSTICS v_consents = ROW_COUNT;

    UPDATE billing.vat_country_proofs
    SET user_id = NULL
    WHERE user_id = p_user_id;

    UPDATE billing.checkouts
    SET user_id = NULL,
        updated_at_ms = v_now_ms
    WHERE user_id = p_user_id;

    UPDATE billing.mandates
    SET user_id = NULL,
        status = CASE WHEN status IN ('pending', 'active') THEN 'cancelled' ELSE status END,
        cancelled_at_ms = CASE WHEN status IN ('pending', 'active') AND cancelled_at_ms = 0 THEN v_now_ms ELSE cancelled_at_ms END,
        evidence_json = '{}'::jsonb,
        updated_at_ms = v_now_ms
    WHERE user_id = p_user_id;

    UPDATE billing.subscriptions
    SET user_id = NULL,
        status = CASE WHEN status IN ('pending_mandate', 'active', 'grace_period', 'cancelled_at_period_end') THEN 'expired' ELSE status END,
        cancel_at_period_end = false,
        cancelled_at_ms = CASE WHEN status IN ('pending_mandate', 'active', 'grace_period', 'cancelled_at_period_end') AND cancelled_at_ms = 0 THEN v_now_ms ELSE cancelled_at_ms END,
        grace_until_ms = 0,
        next_retry_at_ms = 0,
        version = version + 1,
        updated_at_ms = v_now_ms
    WHERE user_id = p_user_id;

    UPDATE billing.payments
    SET user_id = NULL,
        updated_at_ms = v_now_ms
    WHERE user_id = p_user_id;

    UPDATE billing.orders
    SET user_id = NULL,
        updated_at_ms = v_now_ms
    WHERE user_id = p_user_id;

    UPDATE billing.iban_blacklist
    SET source_user_id = NULL
    WHERE source_user_id = p_user_id;

    RETURN QUERY SELECT v_inv, v_cn, v_consents;
END;
$$;

/* =============================================================================
   NL-6 : SIGNUP RISK EVALUATIONS (POSTGRESQL SOURCE DE VÉRITÉ) & WARM-UP BLACKLISTS
   ============================================================================= */

/* auth.signup_risk_evaluations — état durable et autoritaire de l'évaluation anti-ban-evasion à l'inscription (NL-6).
   Cardinalité stricte 1:1 avec auth.users. Verrouillable via FOR UPDATE dans la transaction webhook billing.
   status : 0=pending, 1=approved, 2=rejected, 3=failed (erreur technique retryable avec backoff exponentiel). */
CREATE TABLE auth.signup_risk_evaluations (
    user_id bigint PRIMARY KEY,
    status smallint NOT NULL DEFAULT 0 CHECK (status IN (0, 1, 2, 3)),
    risk_score integer NOT NULL DEFAULT 0,
    signals text[] NOT NULL DEFAULT ARRAY[]::text[],
    subnet_prefix text NOT NULL DEFAULT '',
    eval_context jsonb NOT NULL DEFAULT '{}'::jsonb,
    attempts integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 5,
    next_retry_at bigint NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT '',
    created_at bigint NOT NULL,
    updated_at bigint NOT NULL,
    evaluated_at bigint NOT NULL DEFAULT 0
);

CREATE INDEX idx_signup_risk_eval_pending
    ON auth.signup_risk_evaluations (status, next_retry_at)
    WHERE status IN (0, 3);

CREATE OR REPLACE FUNCTION auth.func_upsert_signup_risk_pending(
    p_user_id bigint,
    p_eval_context jsonb,
    p_max_attempts integer,
    p_now_ms bigint
) RETURNS void
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO auth.signup_risk_evaluations (
        user_id, status, eval_context, attempts, max_attempts, next_retry_at, created_at, updated_at
    ) VALUES (
        p_user_id,
        0,
        COALESCE(p_eval_context, '{}'::jsonb),
        0,
        GREATEST(COALESCE(p_max_attempts, 5), 1),
        p_now_ms,
        p_now_ms,
        p_now_ms
    )
    ON CONFLICT (user_id) DO NOTHING;
END;
$$;

CREATE OR REPLACE FUNCTION auth.func_get_signup_risk_status(
    p_user_id bigint
) RETURNS TABLE(status smallint, risk_score integer, attempts integer, next_retry_at bigint, updated_at bigint)
LANGUAGE sql
STABLE
AS $$
    SELECT e.status, e.risk_score, e.attempts, e.next_retry_at, e.updated_at
    FROM auth.signup_risk_evaluations e
    WHERE e.user_id = p_user_id;
$$;

CREATE OR REPLACE FUNCTION auth.func_claim_pending_signup_risk_batch(
    p_now_ms bigint,
    p_limit integer DEFAULT 50,
    p_lease_ms bigint DEFAULT 30000
) RETURNS TABLE(user_id bigint, status smallint, eval_context jsonb, attempts integer, max_attempts integer)
LANGUAGE plpgsql
AS $$
BEGIN
    IF p_limit <= 0 THEN
        p_limit := 50;
    END IF;
    IF p_lease_ms <= 0 THEN
        p_lease_ms := 30000;
    END IF;

    RETURN QUERY
    WITH claimed AS (
        SELECT e.user_id
        FROM auth.signup_risk_evaluations e
        WHERE (e.status = 0 OR (e.status = 3 AND e.attempts < e.max_attempts))
          AND e.next_retry_at <= p_now_ms
        ORDER BY e.next_retry_at ASC, e.user_id ASC
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE auth.signup_risk_evaluations e
    SET next_retry_at = p_now_ms + p_lease_ms,
        updated_at = p_now_ms
    FROM claimed c
    WHERE e.user_id = c.user_id
    RETURNING e.user_id, e.status, e.eval_context, e.attempts, e.max_attempts;
END;
$$;

CREATE OR REPLACE FUNCTION auth.func_finalize_signup_risk_decision(
    p_user_id bigint,
    p_status smallint,
    p_risk_score integer,
    p_signals text[],
    p_subnet_prefix text,
    p_attempts integer,
    p_next_retry_at bigint,
    p_last_error text,
    p_now_ms bigint
) RETURNS boolean
LANGUAGE plpgsql
AS $$
DECLARE
    v_rows integer;
BEGIN
    UPDATE auth.signup_risk_evaluations
    SET status = p_status,
        risk_score = p_risk_score,
        signals = COALESCE(p_signals, ARRAY[]::text[]),
        subnet_prefix = COALESCE(p_subnet_prefix, ''),
        attempts = GREATEST(p_attempts, 0),
        next_retry_at = GREATEST(p_next_retry_at, 0),
        last_error = COALESCE(p_last_error, ''),
        updated_at = p_now_ms,
        evaluated_at = CASE WHEN p_status IN (1, 2) THEN p_now_ms ELSE evaluated_at END
    WHERE user_id = p_user_id
      AND status IN (0, 3);

    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows > 0;
END;
$$;

-- Charge par lots paginés les empreintes email/téléphone bannies actives pour le warm-up autoritaire Tier 1 Core (NL-6).
CREATE OR REPLACE FUNCTION moderation.func_load_active_banned_identities_paginated(
    p_now_ms bigint,
    p_limit integer DEFAULT 5000,
    p_offset integer DEFAULT 0
) RETURNS TABLE(email_hash text, phone_hash text)
LANGUAGE sql
STABLE
AS $$
    SELECT COALESCE(sb.email_hash, ''), COALESCE(sb.phone_hash, '')
    FROM moderation.stegano_bans sb
    WHERE (sb.expires_at IS NULL OR sb.expires_at > p_now_ms)
      AND (sb.email_hash IS NOT NULL OR sb.phone_hash IS NOT NULL)
    ORDER BY sb.user_id ASC
    LIMIT GREATEST(p_limit, 1)
    OFFSET GREATEST(p_offset, 0);
$$;

-- Charge par lots paginés les appareils bannis actifs pour le warm-up autoritaire Tier 1 Core (NL-6).
CREATE OR REPLACE FUNCTION moderation.func_load_active_banned_devices_paginated(
    p_now_ms bigint,
    p_limit integer DEFAULT 5000,
    p_offset integer DEFAULT 0
) RETURNS TABLE(device_hash text, device_type text)
LANGUAGE sql
STABLE
AS $$
    SELECT d.device_hash, d.device_type
    FROM moderation.banned_devices d
    WHERE d.expires_at IS NULL OR d.expires_at > p_now_ms
    ORDER BY d.device_type ASC, d.device_hash ASC
    LIMIT GREATEST(p_limit, 1)
    OFFSET GREATEST(p_offset, 0);
$$;

-- Charge par lots paginés les certifications bannies actives pour le warm-up autoritaire Tier 1 Core (NL-6).
CREATE OR REPLACE FUNCTION moderation.func_load_active_banned_certifications_paginated(
    p_now_ms bigint,
    p_limit integer DEFAULT 5000,
    p_offset integer DEFAULT 0
) RETURNS TABLE(cert_hash text)
LANGUAGE sql
STABLE
AS $$
    SELECT c.cert_hash
    FROM moderation.banned_certifications c
    WHERE c.expires_at IS NULL OR c.expires_at > p_now_ms
    ORDER BY c.cert_hash ASC
    LIMIT GREATEST(p_limit, 1)
    OFFSET GREATEST(p_offset, 0);
$$;

/* =============================================================================
   NL-11 : RÉVISIONS LOGIQUES PAR DOMAINE (SOURCE DURABLE L3 4 COUCHES)
   ============================================================================= */

CREATE TABLE auth.user_domain_revisions (
    user_id          bigint PRIMARY KEY,
    profile_rev      bigint NOT NULL DEFAULT 1,
    settings_rev     bigint NOT NULL DEFAULT 1,
    permissions_rev  bigint NOT NULL DEFAULT 1,
    interactions_rev bigint NOT NULL DEFAULT 1,
    updated_at       bigint NOT NULL DEFAULT util.now_ms()
);

CREATE TABLE messaging.conversation_domain_revisions (
    conversation_id    bigint PRIMARY KEY,
    conv_meta_rev      bigint   NOT NULL DEFAULT 1,
    conv_members_rev   bigint   NOT NULL DEFAULT 1,
    preview_member_ids bigint[] NOT NULL DEFAULT ARRAY[]::bigint[],
    preview_rev        bigint   NOT NULL DEFAULT 1,
    deleted_at         bigint   NOT NULL DEFAULT 0,
    updated_at         bigint   NOT NULL DEFAULT util.now_ms()
);

CREATE OR REPLACE FUNCTION auth.func_get_user_domain_revisions(
    p_user_id bigint
) RETURNS TABLE(profile_rev bigint, settings_rev bigint, permissions_rev bigint, interactions_rev bigint, updated_at bigint)
LANGUAGE sql
STABLE
AS $$
    SELECT r.profile_rev, r.settings_rev, r.permissions_rev, r.interactions_rev, r.updated_at
    FROM auth.user_domain_revisions r
    WHERE r.user_id = p_user_id;
$$;

CREATE OR REPLACE FUNCTION auth.func_bump_user_domain_revision(
    p_user_id bigint,
    p_domain  text,
    p_now_ms  bigint
) RETURNS TABLE(prev_rev bigint, new_rev bigint)
LANGUAGE plpgsql
AS $$
DECLARE
    v_prev bigint;
    v_new  bigint;
BEGIN
    INSERT INTO auth.user_domain_revisions (user_id, updated_at)
    VALUES (p_user_id, p_now_ms)
    ON CONFLICT (user_id) DO NOTHING;

    IF p_domain = 'profile' THEN
        SELECT r.profile_rev INTO v_prev FROM auth.user_domain_revisions r WHERE r.user_id = p_user_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE auth.user_domain_revisions SET profile_rev = v_new, updated_at = GREATEST(updated_at, p_now_ms) WHERE user_id = p_user_id;
    ELSIF p_domain = 'settings' THEN
        SELECT r.settings_rev INTO v_prev FROM auth.user_domain_revisions r WHERE r.user_id = p_user_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE auth.user_domain_revisions SET settings_rev = v_new, updated_at = GREATEST(updated_at, p_now_ms) WHERE user_id = p_user_id;
    ELSIF p_domain = 'permissions' THEN
        SELECT r.permissions_rev INTO v_prev FROM auth.user_domain_revisions r WHERE r.user_id = p_user_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE auth.user_domain_revisions SET permissions_rev = v_new, updated_at = GREATEST(updated_at, p_now_ms) WHERE user_id = p_user_id;
    ELSIF p_domain = 'interactions' THEN
        SELECT r.interactions_rev INTO v_prev FROM auth.user_domain_revisions r WHERE r.user_id = p_user_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE auth.user_domain_revisions SET interactions_rev = v_new, updated_at = GREATEST(updated_at, p_now_ms) WHERE user_id = p_user_id;
    ELSE
        RAISE EXCEPTION 'unknown user domain revision: %', p_domain;
    END IF;

    RETURN QUERY SELECT v_prev, v_new;
END;
$$;

CREATE OR REPLACE FUNCTION messaging.func_get_conv_domain_revisions(
    p_conv_id bigint
) RETURNS TABLE(conv_meta_rev bigint, conv_members_rev bigint, preview_member_ids bigint[], preview_rev bigint, deleted_at bigint, updated_at bigint)
LANGUAGE sql
STABLE
AS $$
    SELECT r.conv_meta_rev, r.conv_members_rev, r.preview_member_ids, r.preview_rev, r.deleted_at, r.updated_at
    FROM messaging.conversation_domain_revisions r
    WHERE r.conversation_id = p_conv_id;
$$;

CREATE OR REPLACE FUNCTION messaging.func_bump_conv_domain_revision(
    p_conv_id bigint,
    p_domain  text,
    p_now_ms  bigint
) RETURNS TABLE(prev_rev bigint, new_rev bigint)
LANGUAGE plpgsql
AS $$
DECLARE
    v_prev bigint;
    v_new  bigint;
BEGIN
    INSERT INTO messaging.conversation_domain_revisions (conversation_id, updated_at)
    VALUES (p_conv_id, p_now_ms)
    ON CONFLICT (conversation_id) DO NOTHING;

    IF p_domain = 'conv_meta' THEN
        SELECT r.conv_meta_rev INTO v_prev FROM messaging.conversation_domain_revisions r WHERE r.conversation_id = p_conv_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE messaging.conversation_domain_revisions SET conv_meta_rev = v_new, updated_at = GREATEST(updated_at, p_now_ms) WHERE conversation_id = p_conv_id;
    ELSIF p_domain = 'conv_members' THEN
        SELECT r.conv_members_rev INTO v_prev FROM messaging.conversation_domain_revisions r WHERE r.conversation_id = p_conv_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE messaging.conversation_domain_revisions SET conv_members_rev = v_new, updated_at = GREATEST(updated_at, p_now_ms) WHERE conversation_id = p_conv_id;
    ELSIF p_domain = 'conv_deleted' THEN
        SELECT r.conv_meta_rev INTO v_prev FROM messaging.conversation_domain_revisions r WHERE r.conversation_id = p_conv_id FOR UPDATE;
        v_new := v_prev + 1;
        UPDATE messaging.conversation_domain_revisions SET conv_meta_rev = v_new, deleted_at = p_now_ms, updated_at = GREATEST(updated_at, p_now_ms) WHERE conversation_id = p_conv_id;
    ELSE
        RAISE EXCEPTION 'unknown conversation domain revision: %', p_domain;
    END IF;

    RETURN QUERY SELECT v_prev, v_new;
END;
$$;

CREATE OR REPLACE FUNCTION messaging.func_set_conv_avatar_preview(
    p_conv_id            bigint,
    p_preview_member_ids bigint[],
    p_now_ms             bigint
) RETURNS bigint
LANGUAGE plpgsql
AS $$
DECLARE
    v_rev bigint;
BEGIN
    INSERT INTO messaging.conversation_domain_revisions (conversation_id, preview_member_ids, preview_rev, updated_at)
    VALUES (p_conv_id, COALESCE(p_preview_member_ids, ARRAY[]::bigint[]), 1, p_now_ms)
    ON CONFLICT (conversation_id) DO UPDATE
    SET preview_member_ids = EXCLUDED.preview_member_ids,
        preview_rev = CASE
            WHEN messaging.conversation_domain_revisions.preview_member_ids IS DISTINCT FROM EXCLUDED.preview_member_ids
            THEN messaging.conversation_domain_revisions.preview_rev + 1
            ELSE messaging.conversation_domain_revisions.preview_rev
        END,
        updated_at = GREATEST(messaging.conversation_domain_revisions.updated_at, EXCLUDED.updated_at)
    RETURNING preview_rev INTO v_rev;

    RETURN v_rev;
END;
$$;

/* =============================================================================
   NL-7 : JOURNAL DURABLE DES INTERACTIONS, IDEMPOTENCE, CURSEURS & SNAPSHOTS
   ============================================================================= */

ALTER TABLE auth.user_domain_revisions
    ADD COLUMN IF NOT EXISTS min_retained_interactions_rev bigint NOT NULL DEFAULT 0;

CREATE TABLE auth.interaction_change_log (
    user_id            bigint   NOT NULL,
    rev                bigint   NOT NULL,
    op                 smallint NOT NULL CHECK (op IN (1, 2, 3, 4)),
    post_id            bigint   NOT NULL,
    occurred_at_ms     bigint   NOT NULL,
    client_mutation_id text,
    PRIMARY KEY (user_id, rev)
);

CREATE INDEX idx_interaction_change_log_occurred
    ON auth.interaction_change_log (occurred_at_ms);

/* Table d'idempotence indépendante (compatible avec un partitionnement mensuel de interaction_change_log). */
CREATE TABLE auth.interaction_mutation_idempotency (
    user_id            bigint   NOT NULL,
    client_mutation_id text     NOT NULL,
    op                 smallint NOT NULL CHECK (op IN (1, 2, 3, 4)),
    post_id            bigint   NOT NULL,
    rev                bigint   NOT NULL,
    created_at_ms      bigint   NOT NULL,
    PRIMARY KEY (user_id, client_mutation_id)
);

CREATE TABLE auth.device_sync_cursors (
    user_id        bigint  NOT NULL,
    device_id      text    NOT NULL,
    last_acked_rev bigint  NOT NULL DEFAULT 0,
    last_seen_at_ms bigint NOT NULL,
    invalidated    boolean NOT NULL DEFAULT false,
    PRIMARY KEY (user_id, device_id)
);

CREATE INDEX idx_device_sync_cursors_last_seen
    ON auth.device_sync_cursors (last_seen_at_ms)
    WHERE invalidated = false;

CREATE TABLE auth.interaction_snapshots (
    snapshot_id      bigint  PRIMARY KEY,
    user_id          bigint  NOT NULL,
    base_rev         bigint  NOT NULL,
    mode             text    NOT NULL CHECK (mode IN ('direct', 'async')),
    status           text    NOT NULL CHECK (status IN ('pending', 'ready', 'failed', 'expired')),
    total_likes      integer NOT NULL DEFAULT 0,
    total_saved      integer NOT NULL DEFAULT 0,
    storage_key      text    NOT NULL DEFAULT '',
    created_at_ms    bigint  NOT NULL,
    expires_at_ms    bigint  NOT NULL,
    last_error       text    NOT NULL DEFAULT ''
);

CREATE INDEX idx_interaction_snapshots_user_expires
    ON auth.interaction_snapshots (user_id, expires_at_ms DESC);

CREATE OR REPLACE FUNCTION auth.func_load_interaction_events_range(
    p_user_id   bigint,
    p_after_rev bigint,
    p_to_rev    bigint,
    p_limit     integer DEFAULT 500
) RETURNS TABLE(rev bigint, op smallint, post_id bigint, occurred_at_ms bigint, client_mutation_id text)
LANGUAGE sql
STABLE
AS $$
    SELECT l.rev, l.op, l.post_id, l.occurred_at_ms, COALESCE(l.client_mutation_id, '')
    FROM auth.interaction_change_log l
    WHERE l.user_id = p_user_id
      AND l.rev > p_after_rev
      AND (p_to_rev <= 0 OR l.rev <= p_to_rev)
    ORDER BY l.rev ASC
    LIMIT GREATEST(p_limit, 1);
$$;

CREATE OR REPLACE FUNCTION auth.func_upsert_device_sync_cursor(
    p_user_id        bigint,
    p_device_id      text,
    p_last_acked_rev bigint,
    p_now_ms         bigint
) RETURNS TABLE(last_acked_rev bigint, invalidated boolean)
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO auth.device_sync_cursors (user_id, device_id, last_acked_rev, last_seen_at_ms, invalidated)
    VALUES (p_user_id, p_device_id, GREATEST(p_last_acked_rev, 0), p_now_ms, false)
    ON CONFLICT (user_id, device_id) DO UPDATE
    SET last_acked_rev = GREATEST(auth.device_sync_cursors.last_acked_rev, EXCLUDED.last_acked_rev),
        last_seen_at_ms = GREATEST(auth.device_sync_cursors.last_seen_at_ms, EXCLUDED.last_seen_at_ms),
        invalidated = CASE
            WHEN EXCLUDED.last_acked_rev > auth.device_sync_cursors.last_acked_rev THEN false
            ELSE auth.device_sync_cursors.invalidated
        END;

    RETURN QUERY
    SELECT d.last_acked_rev, d.invalidated
    FROM auth.device_sync_cursors d
    WHERE d.user_id = p_user_id AND d.device_id = p_device_id;
END;
$$;

CREATE OR REPLACE FUNCTION auth.func_invalidate_device_sync_cursor(
    p_user_id   bigint,
    p_device_id text,
    p_now_ms    bigint
) RETURNS boolean
LANGUAGE plpgsql
AS $$
DECLARE
    v_rows integer;
BEGIN
    INSERT INTO auth.device_sync_cursors (user_id, device_id, last_acked_rev, last_seen_at_ms, invalidated)
    VALUES (p_user_id, p_device_id, 0, p_now_ms, true)
    ON CONFLICT (user_id, device_id) DO UPDATE
    SET invalidated = true,
        last_seen_at_ms = GREATEST(auth.device_sync_cursors.last_seen_at_ms, p_now_ms);
    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows > 0;
END;
$$;

CREATE OR REPLACE FUNCTION auth.func_get_device_sync_cursor(
    p_user_id   bigint,
    p_device_id text
) RETURNS TABLE(last_acked_rev bigint, last_seen_at_ms bigint, invalidated boolean)
LANGUAGE sql
STABLE
AS $$
    SELECT d.last_acked_rev, d.last_seen_at_ms, d.invalidated
    FROM auth.device_sync_cursors d
    WHERE d.user_id = p_user_id AND d.device_id = p_device_id;
$$;

CREATE OR REPLACE FUNCTION auth.func_expire_inactive_devices(
    p_cutoff_ms bigint,
    p_limit     integer DEFAULT 1000
) RETURNS integer
LANGUAGE plpgsql
AS $$
DECLARE
    v_count integer;
BEGIN
    WITH expired AS (
        SELECT user_id, device_id
        FROM auth.device_sync_cursors
        WHERE invalidated = false
          AND last_seen_at_ms < p_cutoff_ms
        LIMIT GREATEST(p_limit, 1)
    )
    UPDATE auth.device_sync_cursors d
    SET invalidated = true
    FROM expired e
    WHERE d.user_id = e.user_id AND d.device_id = e.device_id;

    GET DIAGNOSTICS v_count = ROW_COUNT;
    RETURN v_count;
END;
$$;

CREATE OR REPLACE FUNCTION auth.func_purge_interaction_change_log_before(
    p_cutoff_ms bigint,
    p_limit     integer DEFAULT 5000
) RETURNS integer
LANGUAGE plpgsql
AS $$
DECLARE
    v_deleted integer;
BEGIN
    WITH doomed AS (
        SELECT l.user_id, l.rev
        FROM auth.interaction_change_log l
        WHERE l.occurred_at_ms < p_cutoff_ms
        ORDER BY l.occurred_at_ms ASC
        LIMIT GREATEST(p_limit, 1)
    ),
    max_purged AS (
        SELECT user_id, MAX(rev) AS max_rev
        FROM doomed
        GROUP BY user_id
    ),
    bumped AS (
        UPDATE auth.user_domain_revisions r
        SET min_retained_interactions_rev = GREATEST(r.min_retained_interactions_rev, mp.max_rev)
        FROM max_purged mp
        WHERE r.user_id = mp.user_id
    )
    DELETE FROM auth.interaction_change_log l
    USING doomed d
    WHERE l.user_id = d.user_id AND l.rev = d.rev;

    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;

/* =============================================================================
   END OF SCHEMA
   ============================================================================= */
