BEGIN;
-- Live transactions reach these tables in different orders. Acquire the
-- entire lock set without waiting, rolling back any partial set before retry.
DO $acquire_review_policy_locks$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE repositories IN SHARE ROW EXCLUSIVE MODE NOWAIT;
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

ALTER TABLE code_review_policies
    ADD COLUMN repository_overrides jsonb,
    ADD COLUMN base_org_policy_id uuid,
    ADD COLUMN repository_change_kind text,
    ADD CONSTRAINT fk_code_review_policies_repository_org
        FOREIGN KEY (org_id, repository_id) REFERENCES repositories(org_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT fk_code_review_policies_base_org_policy
        FOREIGN KEY (org_id, base_org_policy_id) REFERENCES code_review_policies(org_id, id)
        ON DELETE RESTRICT,
    ADD CONSTRAINT chk_code_review_policies_repository_shape CHECK (
        (repository_overrides IS NULL AND base_org_policy_id IS NULL AND repository_change_kind IS NULL)
        OR (
            repository_id IS NOT NULL AND repository_overrides IS NOT NULL
            AND jsonb_typeof(repository_overrides) = 'object'
            AND base_org_policy_id IS NOT NULL AND repository_change_kind IS NOT NULL
            AND (
                (repository_change_kind = 'reset' AND repository_overrides = '{}'::jsonb AND NOT active)
                OR (repository_change_kind IN ('edit', 'restore', 'organization_update')
                    AND repository_overrides <> '{}'::jsonb)
            )
        )
    ),
    DROP CONSTRAINT chk_code_review_policies_active_org_scope,
    ADD CONSTRAINT chk_code_review_policies_active_repository_overrides CHECK (
        NOT active OR repository_id IS NULL OR repository_overrides IS NOT NULL
    );

CREATE UNIQUE INDEX idx_code_review_policies_repo_active
    ON code_review_policies (org_id, repository_id) WHERE active AND repository_id IS NOT NULL;

CREATE INDEX idx_code_review_policies_repo_modern_version
    ON code_review_policies (org_id, repository_id, version DESC) WHERE repository_overrides IS NOT NULL;

-- Existing rows receive the constant false default and already satisfy the
-- constraint. Enforce it on new writes without scanning historical metadata.
ALTER TABLE code_review_session_metadata
    ADD COLUMN provider_approval_verified boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT chk_code_review_metadata_verified_provider_approval CHECK (
        NOT provider_approval_verified OR
        (status = 'completed' AND github_review_id IS NOT NULL AND github_review_id > 0 AND decision IS NULL AND acceptable IS NULL)
    ) NOT VALID;
COMMIT;
