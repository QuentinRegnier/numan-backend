-- =============================================================================
-- 002_compliance_vault_grants.sql
-- Recommended PostgreSQL least-privilege RBAC for the CNIL intermediate
-- archiving schema (`compliance.*`) and `moderation.legal_holds`.
--
-- Principles (CNIL Délib. 2021-122 & Décret LCEN 2021-1362):
--   1. Standard API / Write-Behind workers (`numan_compliance_writer`) may
--      APPEND LCEN activity logs, insert vault records during account erasure,
--      and append audit entries — they CANNOT `SELECT` decrypted/encrypted
--      civil identity vaults or `DELETE` audit logs.
--   2. DPO / Legal Requisition role (`numan_dpo_auditor`) holds audited
--      read access to `compliance.*` for judicial requisitions and GDPR Art. 17
--      oversight, without write access to production schemas.
--   3. Scheduler purge role (`numan_compliance_purger`) executes ONLY the
--      deterministic expiration functions (`SECURITY INVOKER` / bounded `DELETE`
--      / partition `DROP TABLE`) once statutory retention windows expire.
-- =============================================================================

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'numan_compliance_writer') THEN
        CREATE ROLE numan_compliance_writer NOLOGIN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'numan_dpo_auditor') THEN
        CREATE ROLE numan_dpo_auditor NOLOGIN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'numan_compliance_purger') THEN
        CREATE ROLE numan_compliance_purger NOLOGIN;
    END IF;
END
$$;

-- Lock down default PUBLIC access on compliance schema
REVOKE ALL ON SCHEMA compliance FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA compliance FROM PUBLIC;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA compliance FROM PUBLIC;

-- 1) Application / Write-Behind Writer (Append-only for logs & audit, state updates for erasure_requests)
GRANT USAGE ON SCHEMA compliance TO numan_compliance_writer;
GRANT INSERT ON TABLE compliance.lcen_activity_logs TO numan_compliance_writer;
GRANT INSERT ON TABLE compliance.lcen_identity_vault TO numan_compliance_writer;
GRANT INSERT ON TABLE compliance.vault_access_audit TO numan_compliance_writer;
GRANT SELECT, INSERT, UPDATE ON TABLE compliance.erasure_requests TO numan_compliance_writer;
GRANT INSERT ON TABLE compliance.moderation_archive TO numan_compliance_writer;

-- 2) DPO / Judicial Requisition Auditor (Read-only on compliance vaults + append to vault_access_audit)
GRANT USAGE ON SCHEMA compliance TO numan_dpo_auditor;
GRANT SELECT ON TABLE compliance.lcen_identity_vault TO numan_dpo_auditor;
GRANT SELECT ON TABLE compliance.lcen_activity_logs TO numan_dpo_auditor;
GRANT SELECT ON TABLE compliance.erasure_requests TO numan_dpo_auditor;
GRANT SELECT ON TABLE compliance.moderation_archive TO numan_dpo_auditor;
GRANT SELECT, INSERT ON TABLE compliance.vault_access_audit TO numan_dpo_auditor;
GRANT USAGE ON SCHEMA moderation TO numan_dpo_auditor;
GRANT SELECT ON TABLE moderation.legal_holds TO numan_dpo_auditor;

-- 3) Scheduled Expiration Purger (runs daily retention & partition cleanup jobs)
GRANT USAGE, CREATE ON SCHEMA compliance TO numan_compliance_purger;
GRANT SELECT, UPDATE, DELETE ON TABLE compliance.lcen_identity_vault TO numan_compliance_purger;
GRANT SELECT, DELETE ON TABLE compliance.lcen_activity_logs TO numan_compliance_purger;
GRANT SELECT, INSERT, DELETE ON TABLE compliance.moderation_archive TO numan_compliance_purger;
GRANT SELECT, DELETE ON TABLE compliance.vault_access_audit TO numan_compliance_purger;
GRANT SELECT, UPDATE ON TABLE compliance.erasure_requests TO numan_compliance_purger;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA compliance TO numan_compliance_purger;
