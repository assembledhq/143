BEGIN;
LOCK TABLE repositories IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE code_review_session_metadata, code_review_policies IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM code_review_policies WHERE repository_overrides IS NOT NULL) THEN
        RAISE EXCEPTION 'repository code review revisions are durable; roll back the application with the expanded schema';
    END IF;
    IF EXISTS (SELECT 1 FROM code_review_session_metadata WHERE provider_approval_verified) THEN
        RAISE EXCEPTION 'verified historical code review approvals are durable; roll back the application with the expanded schema';
    END IF;
END $$;

DROP INDEX idx_code_review_policies_repo_active, idx_code_review_policies_repo_modern_version;
ALTER TABLE code_review_policies
    DROP CONSTRAINT chk_code_review_policies_active_repository_overrides,
    DROP CONSTRAINT chk_code_review_policies_repository_shape,
    DROP CONSTRAINT fk_code_review_policies_base_org_policy,
    DROP CONSTRAINT fk_code_review_policies_repository_org,
    DROP COLUMN repository_change_kind,
    DROP COLUMN base_org_policy_id,
    DROP COLUMN repository_overrides,
    ADD CONSTRAINT chk_code_review_policies_active_org_scope
        CHECK (NOT active OR repository_id IS NULL);
ALTER TABLE code_review_session_metadata
    DROP CONSTRAINT chk_code_review_metadata_verified_provider_approval,
    DROP COLUMN provider_approval_verified;
COMMIT;
