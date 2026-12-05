package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CodeReviewPublicationReconciliationWindow is measured from creation, not the last retry. An
// unresolved external send keeps its publication fence after automatic work
// stops; only an independently verified receipt can complete it.
const CodeReviewPublicationReconciliationWindow = 2 * time.Hour

const CodeReviewPublicationOperatorRequired = "operator_reconciliation_required: automatic reconciliation stopped after the assessment exceeded two hours; verify the original GitHub publication key and commit before resolving this reservation"

// CodeReviewPublicationLegacyReceiptAttempted fences repeated sweep attempts;
// the original controller retains its ordinary bounded retry budget.
const CodeReviewPublicationLegacyReceiptAttempted = "operator_reconciliation_required: legacy receipt lookup attempted; no verified receipt recorded"

// PauseExpiredPublication changes only the operational detail, never the
// immutable outcome, publication receipt, or active assessment reservation.
func (s *CodeReviewAssessmentStore) PauseExpiredPublication(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments SET failure_detail=$5
	 WHERE org_id=$1 AND id=$2 AND generation=$3 AND input_digest=$4
	 AND status='publishing' AND publication_state='uncertain' AND result_origin IS NOT NULL
	 AND created_at <= now()-make_interval(secs => $6)
	 AND COALESCE(failure_detail,'') <> $7 AND NOT starts_with(COALESCE(failure_detail,''), $8) AND COALESCE(failure_detail,'') NOT LIKE 'operator_reconciliation_required:%'`, orgID, id, generation, inputDigest, CodeReviewPublicationOperatorRequired, CodeReviewPublicationReconciliationWindow.Seconds(), CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalRepairPendingPrefix)
	return tag.RowsAffected() == 1, err
}

// CodeReviewPublicationFormalApprovalNotAttempted is durable evidence that a
// rolling summary may have changed, but no formal approval POST was attempted.
const CodeReviewPublicationFormalApprovalNotAttempted = "rolling_summary_pending: formal approval send not attempted"

const CodeReviewPublicationFormalApprovalFinalRepair = "operator_reconciliation_required: final rolling summary verification claimed; formal approval send not attempted"

// CodeReviewPublicationFinalRepairPreflightWindow bounds retries before the
// final provider repair. The deadline survives supervisor replacement.
const CodeReviewPublicationFinalRepairPreflightWindow = 15 * time.Minute
const CodeReviewPublicationFormalApprovalRepairPendingPrefix = "rolling_summary_pending: final verification deadline "
const CodeReviewPublicationFormalApprovalRepairExpired = "operator_reconciliation_required: rolling summary verification could not start before its deadline; formal approval send not attempted"

// Strictly parse only system-generated Unix seconds. Malformed state expires
// rather than blocking other rows in a periodic sweep.
func codeReviewFinalRepairDeadlineSQL(detail, prefix string) string {
	suffix := "substring(" + detail + " FROM length(" + prefix + "::text)+1)"
	return "CASE WHEN " + suffix + " ~ '^[0-9]{10,11}$' THEN " + suffix + "::bigint ELSE 0 END"
}

// PrepareFinalApprovalRepair keeps the bounded local preflight open without
// claiming the once-only provider repair.
func (s *CodeReviewAssessmentStore) PrepareFinalApprovalRepair(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest string) (bool, error) {
	var detail string
	err := s.db.QueryRow(ctx, `UPDATE code_review_revision_assessments SET failure_detail=CASE
	  WHEN failure_detail=$5 THEN $7::text||extract(epoch FROM clock_timestamp()+make_interval(secs => $8))::bigint
	  WHEN `+codeReviewFinalRepairDeadlineSQL("failure_detail", "$7")+` <= extract(epoch FROM clock_timestamp()) THEN $6
	  ELSE failure_detail END
	 WHERE org_id=$1 AND id=$2 AND generation=$3 AND input_digest=$4 AND status='publishing'
	 AND publication_state='uncertain' AND (failure_detail=$5 OR starts_with(failure_detail, $7::text))
	 AND decision='approved' AND publication_receipt IS NULL AND github_review_id IS NULL
	 RETURNING failure_detail`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalRepairExpired,
		CodeReviewPublicationFormalApprovalRepairPendingPrefix, CodeReviewPublicationFinalRepairPreflightWindow.Seconds()).Scan(&detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return detail != CodeReviewPublicationFormalApprovalRepairExpired && err == nil, err
}

// ClaimFinalApprovalRepair spends the single final automatic verification
// attempt without erasing the proof that the formal approval POST never ran.
func (s *CodeReviewAssessmentStore) ClaimFinalApprovalRepair(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments SET failure_detail=$5
	 WHERE org_id=$1 AND id=$2 AND generation=$3 AND input_digest=$4 AND status='publishing'
	 AND publication_state='uncertain' AND starts_with(failure_detail, $6::text)
	 AND `+codeReviewFinalRepairDeadlineSQL("failure_detail", "$6")+` > extract(epoch FROM clock_timestamp())
	 AND decision='approved' AND publication_receipt IS NULL AND github_review_id IS NULL`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalFinalRepair,
		CodeReviewPublicationFormalApprovalRepairPendingPrefix)
	return tag.RowsAffected() == 1, err
}

// ReleaseUnstartedFinalApprovalRepair restores only the original preflight
// deadline when the caller knows it never invoked GitHub's repair operation.
func (s *CodeReviewAssessmentStore) ReleaseUnstartedFinalApprovalRepair(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest, pendingDetail string) error {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments SET failure_detail=$6
	 WHERE org_id=$1 AND id=$2 AND generation=$3 AND input_digest=$4 AND status='publishing'
	 AND publication_state='uncertain' AND failure_detail=$5
	 AND starts_with($6::text,$7::text) AND publication_receipt IS NULL AND github_review_id IS NULL`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalFinalRepair, pendingDetail, CodeReviewPublicationFormalApprovalRepairPendingPrefix)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return nil
}

// CheckFinalApprovalRepairLease verifies the live lease immediately before
// claiming a provider repair. Use the transaction already holding the job row.
func (s *CodeReviewAssessmentStore) CheckFinalApprovalRepairLease(ctx context.Context, orgID, jobID, token uuid.UUID) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `SELECT id FROM jobs WHERE org_id=$1 AND id=$2 AND lock_token=$3
	 AND status='running' AND lease_expires_at > clock_timestamp()`, orgID, jobID, token).Scan(&id)
}

// RestoreRepairedApprovalPublication clears uncertainty only when a provider
// confirmed the previous rolling summary and durable proof excludes an earlier
// ambiguous formal approval. The caller must hold the PR publication lock.
func (s *CodeReviewAssessmentStore) RestoreRepairedApprovalPublication(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest, previousOutputKey string, previousReviewID int64, previousBody string) error {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments a
	 SET publication_state='reserved',failure_detail=NULL
	 WHERE a.org_id=$1 AND a.id=$2 AND a.generation=$3 AND a.input_digest=$4 AND a.status='publishing'
	 AND a.publication_state='uncertain' AND (a.failure_detail IN ($5,$6) OR starts_with(a.failure_detail, $10)) AND a.decision='approved'
	 AND a.result_origin IS NOT NULL AND a.submitted_commit_sha=a.head_sha
	 AND a.publication_receipt IS NULL AND a.github_review_id IS NULL
	 AND (a.previous_published_assessment_id IS NOT NULL OR (a.review_scope='full' AND EXISTS (
	     SELECT 1 FROM code_review_session_metadata prior
	     WHERE prior.org_id=a.org_id AND prior.repository_id=a.repository_id AND prior.pull_request_id=a.pull_request_id
	       AND prior.session_id<>a.session_id AND prior.status='completed' AND prior.review_output_key=$7
	       AND prior.github_review_id=$8 AND prior.final_review_body=$9 AND btrim(prior.final_review_body)<>''
	 )))`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalFinalRepair,
		previousOutputKey, previousReviewID, previousBody, CodeReviewPublicationFormalApprovalRepairPendingPrefix)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return nil
}
