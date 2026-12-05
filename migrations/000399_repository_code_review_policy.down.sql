-- History guards must see commits that finish while lock acquisition retries,
-- including when the caller's connection defaults to repeatable read.
BEGIN ISOLATION LEVEL READ COMMITTED;
-- Live transactions reach these tables in different orders. Acquire the
-- entire lock set without waiting, rolling back any partial set before retry.
DO $acquire_review_policy_locks$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            -- Dropping the foreign key needs ACCESS EXCLUSIVE on its parent.
            LOCK TABLE repositories IN ACCESS EXCLUSIVE MODE NOWAIT;
            LOCK TABLE code_review_session_metadata, code_review_policies IN ACCESS EXCLUSIVE MODE NOWAIT;
            RETURN;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
        END;
        PERFORM pg_sleep(0.05);
    END LOOP;
END
$acquire_review_policy_locks$;
-- Metadata initially has no verified approvals. Bound the history scan while
-- the downgrade holds exclusive locks without adding an upgrade-time scan.
SELECT set_config('code_review.migration_399_previous_timeout', current_setting('statement_timeout'), true);
SELECT set_config('statement_timeout', '30s', true)
WHERE (SELECT setting::bigint FROM pg_settings WHERE name = 'statement_timeout') NOT BETWEEN 1 AND 30000;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM code_review_policies WHERE repository_overrides IS NOT NULL) THEN
        RAISE EXCEPTION 'repository code review revisions are durable; roll back the application with the expanded schema';
    END IF;
    IF EXISTS (SELECT 1 FROM code_review_session_metadata WHERE provider_approval_verified) THEN
        RAISE EXCEPTION 'verified historical code review approvals are durable; roll back the application with the expanded schema';
    END IF;
END $$;
SELECT set_config('statement_timeout', current_setting('code_review.migration_399_previous_timeout'), true);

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
