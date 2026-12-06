-- An accepted size limit override applies to every later review of the pull request.
CREATE TABLE code_review_size_limit_overrides (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES organizations(id),
    pull_request_id uuid NOT NULL REFERENCES pull_requests(id),
    requested_by uuid REFERENCES users(id) ON DELETE SET NULL,
    head_sha text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, pull_request_id)
);
