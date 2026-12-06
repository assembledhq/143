-- Keep the schedule row shape compatible with running workers during rollout.
CREATE TABLE code_review_pr_size_limit_overrides (
    org_id uuid NOT NULL REFERENCES organizations(id),
    pull_request_id uuid NOT NULL,
    size_limits_overridden boolean NOT NULL,
    size_limit_override_version bigint NOT NULL CHECK (size_limit_override_version > 0),
    PRIMARY KEY (org_id, pull_request_id),
    FOREIGN KEY (org_id, pull_request_id)
        REFERENCES code_review_pr_state(org_id, pull_request_id) ON DELETE CASCADE
);

CREATE TABLE code_review_uncaptured_publications (
    org_id uuid NOT NULL REFERENCES organizations(id),
    session_id uuid NOT NULL,
    request jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, session_id),
    FOREIGN KEY (org_id, session_id) REFERENCES sessions(org_id, id) ON DELETE CASCADE
);

CREATE TABLE code_review_separate_publications (
    org_id uuid NOT NULL REFERENCES organizations(id),
    session_id uuid NOT NULL,
    publication_key text NOT NULL,
    PRIMARY KEY (org_id, session_id, publication_key),
    FOREIGN KEY (org_id, session_id) REFERENCES sessions(org_id, id) ON DELETE CASCADE
);
