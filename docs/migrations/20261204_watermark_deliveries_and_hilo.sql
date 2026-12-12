-- =============================================================================
-- Migration: 20261204_watermark_deliveries_and_hilo.sql
-- Purpose:   Introduce authoritative 61-bit canonical watermark deliveries and
--            durable PostgreSQL-backed HiLo lease allocation tables/functions.
-- Safety:    Idempotent (IF NOT EXISTS / CREATE OR REPLACE / DO block).
--            Zero downtime: additive only, no locks on existing content tables.
-- =============================================================================

BEGIN;

CREATE TABLE IF NOT EXISTS content.watermark_id_allocator (
    allocator_key  smallint PRIMARY KEY CHECK (allocator_key = 1),
    next_id        bigint   NOT NULL DEFAULT 1 CHECK (next_id >= 1 AND next_id <= 2305843009213693951),
    updated_at     bigint   NOT NULL DEFAULT util.now_ms()
);

INSERT INTO content.watermark_id_allocator (allocator_key, next_id, updated_at)
VALUES (1, 1, util.now_ms())
ON CONFLICT (allocator_key) DO NOTHING;

CREATE TABLE IF NOT EXISTS content.watermark_id_leases (
    lease_id       uuid    PRIMARY KEY,
    datacenter_id  text    NOT NULL,
    start_id       bigint  NOT NULL CHECK (start_id > 0 AND start_id < 2305843009213693952),
    end_id         bigint  NOT NULL CHECK (end_id >= start_id AND end_id < 2305843009213693952),
    issued_by_pod  text    NOT NULL DEFAULT '',
    issued_at      bigint  NOT NULL DEFAULT util.now_ms(),
    expires_at     bigint  NOT NULL,
    created_at     bigint  NOT NULL DEFAULT util.now_ms()
);

CREATE INDEX IF NOT EXISTS idx_watermark_id_leases_dc_created
    ON content.watermark_id_leases (datacenter_id, created_at DESC);

CREATE TABLE IF NOT EXISTS content.watermark_deliveries (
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

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conname = 'watermark_deliveries_canonical_scope_uq'
          AND conrelid = 'content.watermark_deliveries'::regclass
    ) THEN
        ALTER TABLE ONLY content.watermark_deliveries
            ADD CONSTRAINT watermark_deliveries_canonical_scope_uq
            UNIQUE (media_id, media_version_or_etag, recipient_id, context_type, context_id);
    END IF;
END
$$;

CREATE INDEX IF NOT EXISTS idx_watermark_deliveries_media
    ON content.watermark_deliveries (media_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_watermark_deliveries_recipient
    ON content.watermark_deliveries (recipient_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_watermark_deliveries_dc_status
    ON content.watermark_deliveries (datacenter_id, status, updated_at DESC);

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
    v_max_id    CONSTANT bigint := 2305843009213693951;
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
    v_max_id CONSTANT bigint := 2305843009213693951;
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

COMMIT;
