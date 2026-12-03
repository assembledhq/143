package codereview

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ReconcileAssessmentPublication is read-only. It is used when an uncertain
// write can no longer be retried because the PR inputs changed. Both a summary
// update and the separate formal-approval marker must be found before approval
// is recorded as confirmed.
func (s *GitHubSubmitter) ReconcileAssessmentPublication(ctx context.Context, req SubmitReviewRequest) (SubmitReviewResult, bool, error) {
	return s.reconcilePublication(ctx, req, false)
}

// ReconcileLegacyPublication can restore the previous rolling summary if the
// approval was only written into its body. Call with the PR publication lock
// held after permission to publish the staged decision has been revoked.
func (s *GitHubSubmitter) ReconcileLegacyPublication(ctx context.Context, req SubmitReviewRequest) (SubmitReviewResult, bool, error) {
	return s.reconcilePublication(ctx, req, true)
}

func (s *GitHubSubmitter) reconcilePublication(ctx context.Context, req SubmitReviewRequest, restoreSummary bool) (SubmitReviewResult, bool, error) {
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
	result, found, err := s.findExistingReview(ctx, token, owner, repo, req.PullNumber, req.OutputKey)
	if err != nil {
		return result, false, err
	}
	if !found {
		if restoreSummary && req.ExistingReviewID != 0 && req.Decision == SubmitReviewDecisionApproved && req.PreviousOutputKey != "" {
			// A completed corrective PUT can lose its response. Confirm the
			// exact previous body and ensure the approval marker is absent.
			approval, approvalFound, err := s.findExistingReview(ctx, token, owner, repo, req.PullNumber, req.OutputKey+":formal-approval")
			if err != nil || approvalFound && approval.SubmittedCommitSHA == req.HeadSHA && approval.ReviewState == "APPROVED" {
				return result, false, err
			}
			current, err := s.readLegacyPublicationSummary(ctx, token, owner, repo, req)
			if err != nil {
				return result, false, err
			}
			result.SummaryRestored = current.ID == req.ExistingReviewID && strings.TrimSpace(current.Body) == legacyPublicationSummaryRestoreBody(req)
		}
		return result, false, nil
	}
	if restoreSummary && req.ExistingReviewID != 0 && result.ID != req.ExistingReviewID {
		return SubmitReviewResult{}, false, errors.New("publication marker belongs to an unexpected GitHub review")
	}
	if req.Decision == SubmitReviewDecisionApproved {
		if req.ExistingReviewID == 0 {
			if result.SubmittedCommitSHA != req.HeadSHA || result.ReviewState != "APPROVED" {
				return result, false, nil
			}
			result.FormalApprovalID = &result.ID
			result.FormalApprovalURL = &result.URL
		} else {
			approval, found, err := s.findExistingReview(ctx, token, owner, repo, req.PullNumber, req.OutputKey+":formal-approval")
			if err != nil {
				return result, false, err
			}
			if !found || approval.SubmittedCommitSHA != req.HeadSHA || approval.ReviewState != "APPROVED" {
				if restoreSummary {
					result.SummaryRestored, err = s.restoreLegacyPublicationSummary(ctx, token, owner, repo, req)
				}
				return result, false, err
			}
			result.FormalApprovalID = &approval.ID
			result.FormalApprovalURL = &approval.URL
		}
	}
	result.Body = req.Body
	if req.ExistingReviewID != 0 {
		result.Body = withCodeReviewHistory(strings.TrimSpace(req.Body), req.PreviousBody, req.PreviousDecision, req.PreviousDecidedAt)
	}
	if len(req.Comments) > 0 {
		dedupeKeys := make(map[string]string)
		for _, comment := range req.Comments {
			dedupeKeys[codeReviewMarkerDigest(codeReviewFindingMarkerKey(req.OutputKey, comment.DedupeKey))] = comment.DedupeKey
			if req.ExistingReviewID != 0 {
				for _, output := range []string{req.PreviousOutputKey, ""} {
					dedupeKeys[codeReviewMarkerDigest(codeReviewFindingMarkerKey(output, comment.DedupeKey))] = comment.DedupeKey
				}
			}
		}
		if req.ExistingReviewID != 0 {
			comments, err := s.listPullRequestReviewComments(ctx, token, owner, repo, req.PullNumber)
			if err != nil {
				return result, false, err
			}
			result.Comments = result.Comments[:0]
			for _, comment := range comments {
				result.Comments = append(result.Comments, SubmitReviewPostedComment{ID: comment.ID, Path: comment.Path, Line: comment.Line, Body: comment.Body})
			}
		}
		annotatePostedCommentsWithDedupeKeys(result.Comments, dedupeKeys)
	}
	return result, true, nil
}

// Restore only a body that still carries this attempt's marker. Restoring the
// previous marker makes an ambiguous successful PUT harmless on retry.
func (s *GitHubSubmitter) restoreLegacyPublicationSummary(ctx context.Context, token, owner, repo string, req SubmitReviewRequest) (bool, error) {
	current, err := s.readLegacyPublicationSummary(ctx, token, owner, repo, req)
	if err != nil {
		return false, err
	}
	if current.ID != req.ExistingReviewID || !strings.Contains(current.Body, codeReviewOutputMarker(req.OutputKey)) {
		return false, nil
	}
	_, err = s.updateReviewSummary(ctx, token, owner, repo, req.PullNumber, req.ExistingReviewID, legacyPublicationSummaryRestoreBody(req))
	return err == nil, err
}

func (s *GitHubSubmitter) readLegacyPublicationSummary(ctx context.Context, token, owner, repo string, req SubmitReviewRequest) (githubReviewListItem, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d", url.PathEscape(owner), url.PathEscape(repo), req.PullNumber, req.ExistingReviewID)
	var current githubReviewListItem
	if _, err := s.getGitHubJSONPage(ctx, token, path, &current); err != nil {
		return current, fmt.Errorf("read legacy GitHub review summary: %w", err)
	}
	return current, nil
}

func legacyPublicationSummaryRestoreBody(req SubmitReviewRequest) string {
	body := strings.TrimSpace(req.PreviousBody)
	if body == "" {
		body = "143 Code Reviewer did not publish an approval for this reassessment."
	}
	if req.PreviousOutputKey != "" {
		body = withCodeReviewOutputMarker(body, req.PreviousOutputKey)
	}
	return body
}
