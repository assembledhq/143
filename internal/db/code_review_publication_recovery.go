package db

import (
	"context"
	"time"

	"github.com/google/uuid"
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
	 AND COALESCE(failure_detail,'') NOT IN ($7,$8)`, orgID, id, generation, inputDigest, CodeReviewPublicationOperatorRequired, CodeReviewPublicationReconciliationWindow.Seconds(), CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalFinalRepair)
	return tag.RowsAffected() == 1, err
}

// CodeReviewPublicationFormalApprovalNotAttempted is durable evidence that a
// rolling summary may have changed, but no formal approval POST was attempted.
const CodeReviewPublicationFormalApprovalNotAttempted = "rolling_summary_pending: formal approval send not attempted"

const CodeReviewPublicationFormalApprovalFinalRepair = "operator_reconciliation_required: final rolling summary verification claimed; formal approval send not attempted"

// ClaimFinalApprovalRepair spends the single final automatic verification
// attempt without erasing the proof that the formal approval POST never ran.
func (s *CodeReviewAssessmentStore) ClaimFinalApprovalRepair(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments SET failure_detail=$6
	 WHERE org_id=$1 AND id=$2 AND generation=$3 AND input_digest=$4 AND status='publishing'
	 AND publication_state='uncertain' AND failure_detail=$5 AND decision='approved'
	 AND publication_receipt IS NULL AND github_review_id IS NULL`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalFinalRepair)
	return tag.RowsAffected() == 1, err
}

// RestoreRepairedApprovalPublication clears uncertainty only when a provider
// confirmed the previous rolling summary and durable proof excludes an earlier
// ambiguous formal approval. The caller must hold the PR publication lock.
func (s *CodeReviewAssessmentStore) RestoreRepairedApprovalPublication(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest, previousOutputKey string, previousReviewID int64, previousBody string) error {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments a
	 SET publication_state='reserved',failure_detail=NULL
	 WHERE a.org_id=$1 AND a.id=$2 AND a.generation=$3 AND a.input_digest=$4 AND a.status='publishing'
	 AND a.publication_state='uncertain' AND a.failure_detail IN ($5,$6) AND a.decision='approved'
	 AND a.result_origin IS NOT NULL AND a.submitted_commit_sha=a.head_sha
	 AND a.publication_receipt IS NULL AND a.github_review_id IS NULL
	 AND (a.previous_published_assessment_id IS NOT NULL OR (a.review_scope='full' AND EXISTS (
	     SELECT 1 FROM code_review_session_metadata prior
	     WHERE prior.org_id=a.org_id AND prior.repository_id=a.repository_id AND prior.pull_request_id=a.pull_request_id
	       AND prior.session_id<>a.session_id AND prior.status='completed' AND prior.review_output_key=$7
	       AND prior.github_review_id=$8 AND prior.final_review_body=$9 AND btrim(prior.final_review_body)<>''
	 )))`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalFinalRepair,
		previousOutputKey, previousReviewID, previousBody)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return nil
}
