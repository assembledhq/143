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
func (s *CodeReviewAssessmentStore) RestoreRepairedApprovalPublication(ctx context.Context, orgID, id uuid.UUID, generation int64, inputDigest string) error {
	tag, err := s.db.Exec(ctx, `UPDATE code_review_revision_assessments
	 SET publication_state='reserved',failure_detail=NULL
	 WHERE org_id=$1 AND id=$2 AND generation=$3 AND input_digest=$4 AND status='publishing'
	 AND publication_state='uncertain' AND failure_detail IN ($5,$6) AND decision='approved'
	 AND result_origin IS NOT NULL AND previous_published_assessment_id IS NOT NULL
	 AND submitted_commit_sha=head_sha AND publication_receipt IS NULL AND github_review_id IS NULL`,
		orgID, id, generation, inputDigest, CodeReviewPublicationFormalApprovalNotAttempted, CodeReviewPublicationFormalApprovalFinalRepair)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return nil
}
