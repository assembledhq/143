ALTER TABLE code_review_pr_state
    DROP COLUMN size_limits_overridden,
    DROP COLUMN size_limit_override_version;
