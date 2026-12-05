ALTER TABLE code_review_pr_state
    ADD COLUMN size_limits_overridden boolean NOT NULL DEFAULT false,
    ADD COLUMN size_limit_override_version bigint NOT NULL DEFAULT 0;
