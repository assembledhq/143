package codereview

import (
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog"
)

var ErrHistoricalRollingApprovalUnverified = errors.New("historical rolling approval has no verified formal receipt")

// HistoricalRollingReviewRequiresFormalApproval recognizes only the
// renderer's fixed non-approval headings. The remainder may quote policies,
// findings, or prior review decisions. Any other heading is handled as an
// ambiguous rolling summary until independent formal-approval proof exists.
func HistoricalRollingReviewRequiresFormalApproval(body string) bool {
	heading, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	switch strings.TrimSpace(heading) {
	case "❌ **143 Code Reviewer completed its review without approving this PR**",
		"❌ **143 Code Reviewer needs human review**":
		return false
	default:
		return true
	}
}

// ReconcileAssessmentPublication is read-only. It is used when an uncertain
// write can no longer be retried because the PR inputs changed. Both a summary
// update and the separate formal-approval marker must be found before approval
// is recorded as confirmed.
func (s *GitHubSubmitter) ReconcileAssessmentPublication(ctx context.Context, req SubmitReviewRequest) (SubmitReviewResult, bool, error) {
	return s.reconcilePublication(ctx, req, false, false, nil)
}

// ReconcileLegacyPublicationReceipt is read-only and can link an App-owned
// dismissed review as historical publication. It never confirms that approval.
func (s *GitHubSubmitter) ReconcileLegacyPublicationReceipt(ctx context.Context, req SubmitReviewRequest) (SubmitReviewResult, bool, error) {
	return s.reconcilePublication(ctx, req, false, true, nil)
}

// ReconcileLegacyPublication can restore the previous rolling summary if the
// approval was only written into its body. Call with the PR publication lock
// held after permission to publish the staged decision has been revoked.
func (s *GitHubSubmitter) ReconcileLegacyPublication(ctx context.Context, req SubmitReviewRequest) (SubmitReviewResult, bool, error) {
	return s.reconcilePublication(ctx, req, true, true, nil)
}

// RepairIncompleteApprovalPublication verifies the original receipt and,
// when it can establish and own the partial rolling update, restores the exact
// previous body. The caller owns the PR publication lock and must establish
// that this repair is authorized. A non-nil beforeWrite runs after receipt and
// ownership verification, just before restoring the body. This never approves.
func (s *GitHubSubmitter) RepairIncompleteApprovalPublication(ctx context.Context, req SubmitReviewRequest, beforeWrite func() error) (SubmitReviewResult, bool, error) {
	return s.reconcilePublication(ctx, req, true, false, beforeWrite)
}

func (s *GitHubSubmitter) reconcilePublication(ctx context.Context, req SubmitReviewRequest, restoreSummary, allowDismissed bool, beforeWrite func() error) (SubmitReviewResult, bool, error) {
	if s == nil || s.tokens == nil || req.InstallationID <= 0 || req.PullNumber <= 0 || req.OutputKey == "" || req.HeadSHA == "" {
		return SubmitReviewResult{}, false, errors.New("incomplete assessment publication identity")
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return SubmitReviewResult{}, false, errors.New("invalid repository")
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return SubmitReviewResult{}, false, err
	}
	expectedID := req.ExistingReviewID
	if req.ExpectedReviewID != 0 {
		if expectedID != 0 && req.ExpectedReviewID != expectedID {
			return SubmitReviewResult{}, false, errors.New("stored GitHub receipt differs from the rolling review ID")
		}
		expectedID = req.ExpectedReviewID
	}
	result, found, err := s.findExistingReview(ctx, token, owner, repo, req, req.OutputKey, expectedID)
	if err != nil {
		return result, false, err
	}
	if !found {
		if restoreSummary && req.ExistingReviewID != 0 && req.Decision == SubmitReviewDecisionApproved && req.PreviousOutputKey != "" {
			// The original or corrective PUT may have lost its response. The
			// previous terminal marker on the recorded App-owned review proves
			// that the superseded assessment is no longer visible.
			approval, approvalFound, err := s.findExistingReview(ctx, token, owner, repo, req, req.OutputKey+":formal-approval", 0)
			if err != nil || approvalFound && strings.EqualFold(approval.SubmittedCommitSHA, req.HeadSHA) &&
				(strings.EqualFold(approval.ReviewState, "APPROVED") || strings.EqualFold(approval.ReviewState, "DISMISSED")) {
				return result, false, err
			}
			current, err := s.readOwnedReview(ctx, token, owner, repo, req.InstallationID, req.PullNumber, req.ExistingReviewID)
			if err != nil {
				return result, false, err
			}
			result.SummaryRestored = hasCodeReviewOutputMarker(current.Body, codeReviewOutputMarker(req.PreviousOutputKey))
		}
		return result, false, nil
	}
	if req.ExistingReviewID == 0 && !strings.EqualFold(result.SubmittedCommitSHA, req.HeadSHA) {
		return result, false, nil
	}
	historicalApprovalRequired := req.HistoricalOutcome && req.ExistingReviewID != 0 && HistoricalRollingReviewRequiresFormalApproval(result.ProviderBody)
	if req.ExistingReviewID == 0 && allowDismissed && strings.EqualFold(result.ReviewState, "DISMISSED") {
		result.Dismissed = true
	} else if req.Decision == SubmitReviewDecisionApproved || historicalApprovalRequired {
		if req.ExistingReviewID == 0 {
			if !strings.EqualFold(result.ReviewState, "APPROVED") {
				return result, false, nil
			}
			result.FormalApprovalID = &result.ID
			result.FormalApprovalURL = &result.URL
		} else {
			approval, found, err := s.findExistingReview(ctx, token, owner, repo, req, req.OutputKey+":formal-approval", 0)
			if err != nil {
				return result, false, err
			}
			matching := found && approval.ID != result.ID && strings.EqualFold(approval.SubmittedCommitSHA, req.HeadSHA)
			switch {
			case matching && strings.EqualFold(approval.ReviewState, "APPROVED"):
				result.FormalApprovalID = &approval.ID
				result.FormalApprovalURL = &approval.URL
				if historicalApprovalRequired {
					result.FormalApprovalCommitSHA = approval.SubmittedCommitSHA
				}
			case matching && strings.EqualFold(approval.ReviewState, "DISMISSED"):
				if !allowDismissed {
					if historicalApprovalRequired {
						return result, false, ErrHistoricalRollingApprovalUnverified
					}
					return result, false, nil
				}
				result.Dismissed = true
			default:
				if historicalApprovalRequired {
					return result, false, ErrHistoricalRollingApprovalUnverified
				}
				if restoreSummary {
					result.SummaryRestored, err = s.restoreLegacyPublicationSummary(ctx, token, owner, repo, req, beforeWrite)
				}
				return result, false, err
			}
		}
	}

	result.Body = req.VisibleBody()
	s.attachExistingReviewComments(ctx, token, owner, repo, req, &result)
	return result, true, nil
}

func (s *GitHubSubmitter) attachExistingReviewComments(ctx context.Context, token, owner, repo string, req SubmitReviewRequest, result *SubmitReviewResult) {
	if len(req.Comments) == 0 {
		return
	}
	if req.ExistingReviewID == 0 {
		comments, err := s.listReviewComments(ctx, token, owner, repo, req.InstallationID, req.PullNumber, result.ID)
		if err != nil {
			noteCodeReviewInlineLookupFailure(ctx, result, err)
			return
		}
		result.Comments = comments
	} else {
		comments, err := s.findReviewCommentsByMarker(ctx, token, owner, repo, req, "", req.OutputKey, req.PreviousOutputKey)
		if err != nil {
			noteCodeReviewInlineLookupFailure(ctx, result, err)
			return
		}
		for _, comment := range comments {
			result.Comments = append(result.Comments, SubmitReviewPostedComment{ID: comment.ID, Path: comment.Path, Line: comment.Line, Body: comment.Body})
		}
	}
	dedupeKeys := make(map[string]string)
	for _, comment := range req.Comments {
		dedupeKeys[codeReviewMarkerDigest(codeReviewFindingMarkerKey(req.OutputKey, comment.DedupeKey))] = comment.DedupeKey
		if req.ExistingReviewID != 0 {
			for _, output := range []string{req.PreviousOutputKey, ""} {
				dedupeKeys[codeReviewMarkerDigest(codeReviewFindingMarkerKey(output, comment.DedupeKey))] = comment.DedupeKey
			}
		}
	}
	annotatePostedCommentsWithDedupeKeys(result.Comments, dedupeKeys)
}

func noteCodeReviewInlineLookupFailure(ctx context.Context, result *SubmitReviewResult, err error) {
	result.InlineCommentsPending = true
	zerolog.Ctx(ctx).Warn().Err(err).Int64("github_review_id", result.ID).Msg("verified code review receipt without its inline links")
}

// Restore only a body that still carries this attempt's marker. Restoring the
// previous marker makes an ambiguous successful PUT harmless on retry.
func (s *GitHubSubmitter) restoreLegacyPublicationSummary(ctx context.Context, token, owner, repo string, req SubmitReviewRequest, beforeWrite func() error) (bool, error) {
	current, err := s.readOwnedReview(ctx, token, owner, repo, req.InstallationID, req.PullNumber, req.ExistingReviewID)
	if err != nil {
		return false, err
	}
	if !hasCodeReviewOutputMarker(current.Body, codeReviewOutputMarker(req.OutputKey)) {
		return req.PreviousOutputKey != "" && hasCodeReviewOutputMarker(current.Body, codeReviewOutputMarker(req.PreviousOutputKey)), nil
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return false, err
		}
	}
	_, err = s.updateReviewSummary(ctx, token, owner, repo, req.PullNumber, req.ExistingReviewID, legacyPublicationSummaryRestoreBody(req))
	return err == nil, err
}

func legacyPublicationSummaryRestoreBody(req SubmitReviewRequest) string {
	body := strings.TrimSpace(req.PreviousPublishedBody)
	if body == "" {
		body = strings.TrimSpace(req.PreviousBody)
	}
	if body == "" {
		body = "143 Code Reviewer did not publish an approval for this reassessment."
	}
	if req.PreviousOutputKey != "" {
		body = withCodeReviewOutputMarker(body, req.PreviousOutputKey)
	}
	return body
}

// VisibleBody renders the text saved to GitHub before its terminal receipt marker.
func (req SubmitReviewRequest) VisibleBody() string {
	if req.ExistingReviewID > 0 {
		return withCodeReviewHistory(req.Body, req.PreviousBody, req.PreviousDecision, req.PreviousDecidedAt)
	}
	return strings.TrimSpace(req.Body)
}
