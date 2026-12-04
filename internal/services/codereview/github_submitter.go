package codereview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/assembledhq/143/internal/services/github/ratelimit"
	githubtelemetry "github.com/assembledhq/143/internal/services/github/telemetry"
)

type InstallationTokenProvider interface {
	GetInstallationToken(ctx context.Context, installationID int64) (string, error)
}

type githubAppIDProvider interface {
	GitHubAppID() int64
}

type GitHubSubmitter struct {
	tokens  InstallationTokenProvider
	client  *http.Client
	baseURL string
	appID   int64
	appSlug string

	reviewAppIdentities reviewAppIdentityCache
}

type GitHubSubmitterOption func(*GitHubSubmitter)

func WithGitHubSubmitterBaseURL(baseURL string) GitHubSubmitterOption {
	return func(s *GitHubSubmitter) {
		s.baseURL = strings.TrimRight(baseURL, "/")
	}
}

func WithGitHubSubmitterAppSlug(slug string) GitHubSubmitterOption {
	return func(s *GitHubSubmitter) { s.appSlug = strings.TrimSpace(slug) }
}

func WithGitHubSubmitterHTTPClient(client *http.Client) GitHubSubmitterOption {
	return func(s *GitHubSubmitter) {
		if client != nil {
			s.client = client
		}
	}
}

func NewGitHubSubmitter(tokens InstallationTokenProvider, opts ...GitHubSubmitterOption) *GitHubSubmitter {
	s := &GitHubSubmitter{
		tokens:  tokens,
		client:  &http.Client{Timeout: 15 * time.Second},
		baseURL: "https://api.github.com",
	}
	for _, opt := range opts {
		opt(s)
	}
	if provider, ok := tokens.(githubAppIDProvider); ok {
		s.appID = provider.GitHubAppID()
	}
	return s
}

func withGitHubInstallationTelemetry(ctx context.Context, installationID int64) context.Context {
	return githubtelemetry.WithInstallationRequestMetadata(ctx, installationID, "code_review")
}

type SubmitReviewDecision string

const (
	SubmitReviewDecisionApproved         SubmitReviewDecision = "approved"
	SubmitReviewDecisionCommentOnly      SubmitReviewDecision = "comment_only"
	SubmitReviewDecisionNeedsHumanReview SubmitReviewDecision = "needs_human_review"
	SubmitReviewDecisionBlocked          SubmitReviewDecision = "blocked"
)

type SubmitReviewRequest struct {
	RequirePublicationReceipt bool
	InstallationID            int64
	Repository                string
	PullNumber                int
	HeadSHA                   string
	OutputKey                 string
	PreviousOutputKey         string
	ExistingReviewID          int64
	ExpectedReviewID          int64 `json:",omitempty"` // Stored receipt ID, including standalone publications.
	HistoricalOutcome         bool  `json:"-"`          // Read-only receipt probe with no staged local verdict.
	ExistingReviewURL         string
	Decision                  SubmitReviewDecision
	PreviousDecision          SubmitReviewDecision
	PreviousDecidedAt         time.Time
	PreviousBody              string
	PreviousPublishedBody     string `json:"-"` // Previous visible summary, including provider-rendered history, for rollback.
	Body                      string
	Comments                  []SubmitReviewComment
}

type SubmitReviewComment struct {
	Path      string
	Line      int
	Body      string
	DedupeKey string
}

type SubmitReviewResult struct {
	InlineCommentsPending   bool    `json:"-"` // Review receipt is verified; inline links could not be read.
	Dismissed               bool    `json:"-"` // Historical receipt only; never an active approval.
	ProviderBody            string  `json:"-"` // Exact body of an existing review read from GitHub.
	SummaryRestored         bool    `json:"-"`
	SubmittedCommitSHA      string  `json:"submitted_commit_sha,omitempty"`
	ReviewState             string  `json:"review_state,omitempty"`
	FormalApprovalID        *int64  `json:"formal_approval_id,omitempty"`
	FormalApprovalURL       *string `json:"formal_approval_url,omitempty"`
	FormalApprovalCommitSHA string  `json:"-"`
	ID                      int64
	URL                     string
	Body                    string
	Comments                []SubmitReviewPostedComment
}

type SubmitReviewPostedComment struct {
	ID        int64
	Path      string
	Line      int
	Body      string
	DedupeKey string
}

type UpsertReviewStatusCommentRequest struct {
	InstallationID    int64
	Repository        string
	PullNumber        int
	Body              string
	ExistingCommentID *int64
}

type SyncReviewSummaryRequest struct {
	InstallationID        int64
	Repository            string
	PullNumber            int
	ReviewID              int64
	OutputKey             string
	Body                  string
	RemoveProgressComment bool
}

type PullRequestFilesRequest struct {
	InstallationID int64
	Repository     string
	PullNumber     int
}

type PullRequestFile struct {
	Filename  string `json:"filename"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Status    string `json:"status"`
	Patch     string `json:"patch"`
}

type ReviewContextRequest struct {
	InstallationID int64
	Repository     string
	PullNumber     int
	BotLogins      []string
}

type ReviewContext struct {
	UnresolvedHumanThreads int
	BlockingHumanReviews   int
}

type RequestedReviewersRequest struct {
	InstallationID int64
	Repository     string
	PullNumber     int
	Reviewers      []string
	TeamReviewers  []string
}

const codeReviewStatusCommentMarker = "<!-- 143-code-review-status -->"

// UpsertReviewStatusComment maintains one marker-backed issue comment on the
// pull request. Looking up the marker lets later review sessions recover the
// same comment without coupling its lifetime to any one session row.
func (s *GitHubSubmitter) UpsertReviewStatusComment(ctx context.Context, req UpsertReviewStatusCommentRequest) (int64, error) {
	if s == nil || s.tokens == nil {
		return 0, fmt.Errorf("github submitter is not configured")
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return 0, fmt.Errorf("repository must be owner/name")
	}
	if req.PullNumber <= 0 {
		return 0, fmt.Errorf("pull number is required")
	}
	if req.InstallationID == 0 {
		return 0, fmt.Errorf("installation id is required")
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return 0, fmt.Errorf("status comment body is required")
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return 0, fmt.Errorf("get installation token: %w", err)
	}
	markedBody := codeReviewStatusCommentMarker + "\n\n" + body
	if req.ExistingCommentID != nil && *req.ExistingCommentID > 0 {
		if err := s.updateIssueComment(ctx, token, owner, repo, *req.ExistingCommentID, markedBody); err == nil {
			return *req.ExistingCommentID, nil
		} else if !githubStatusCode(err, http.StatusNotFound) {
			return 0, err
		}
	}
	existing, found, err := s.findReviewStatusComment(ctx, token, owner, repo, req.PullNumber)
	if err != nil {
		return 0, err
	}
	if found {
		if strings.TrimSpace(existing.Body) == strings.TrimSpace(markedBody) {
			return existing.ID, nil
		}
		if err := s.updateIssueComment(ctx, token, owner, repo, existing.ID, markedBody); err != nil {
			return 0, err
		}
		return existing.ID, nil
	}
	return s.createIssueComment(ctx, token, owner, repo, req.PullNumber, markedBody)
}

// SyncReviewSummary keeps the full result on the formal review. Terminal
// synchronization also removes its app-authored progress comment, after the
// full body is confirmed. Retrying either step is safe.
func (s *GitHubSubmitter) SyncReviewSummary(ctx context.Context, req SyncReviewSummaryRequest) error {
	if s == nil || s.tokens == nil {
		return fmt.Errorf("github submitter is not configured")
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return fmt.Errorf("repository must be owner/name")
	}
	if req.PullNumber <= 0 {
		return fmt.Errorf("pull number is required")
	}
	if req.InstallationID <= 0 {
		return fmt.Errorf("installation id is required")
	}
	if req.ReviewID <= 0 {
		return fmt.Errorf("review id is required")
	}
	if strings.TrimSpace(req.OutputKey) == "" {
		return fmt.Errorf("output key is required")
	}
	if s.appID <= 0 {
		return fmt.Errorf("GitHub app identity is required to finalize the review summary")
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return fmt.Errorf("review body is required")
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return fmt.Errorf("get installation token: %w", err)
	}
	existing, err := s.readOwnedReview(ctx, token, owner, repo, req.InstallationID, req.PullNumber, req.ReviewID)
	if err != nil {
		return err
	}
	// While the next review is running, another result may already own the body.
	if !req.RemoveProgressComment && !hasCodeReviewOutputMarker(existing.Body, codeReviewOutputMarker(req.OutputKey)) {
		return nil
	}
	_, err = s.updateReviewSummary(
		ctx,
		token,
		owner,
		repo,
		req.PullNumber,
		req.ReviewID,
		withCodeReviewOutputMarker(body, req.OutputKey),
	)
	if err != nil {
		return fmt.Errorf("finalize GitHub review summary: %w", err)
	}
	if !req.RemoveProgressComment {
		return nil
	}
	comment, found, err := s.findReviewStatusComment(ctx, token, owner, repo, req.PullNumber)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	return s.deleteIssueComment(ctx, token, owner, repo, comment.ID)
}

type reviewPublicationWriteCheckKey struct{}

type reviewPublicationWriteCheck struct {
	check     func() error
	attempted bool
}

// WithReviewPublicationWriteCheck installs a live lease check immediately before
// each GitHub review write, after any read-only provider preparation.
func WithReviewPublicationWriteCheck(ctx context.Context, check func() error) context.Context {
	return context.WithValue(ctx, reviewPublicationWriteCheckKey{}, &reviewPublicationWriteCheck{check: check})
}

func checkReviewPublicationWrite(ctx context.Context) error {
	state, ok := ctx.Value(reviewPublicationWriteCheckKey{}).(*reviewPublicationWriteCheck)
	if !ok {
		return nil
	}
	if err := state.check(); err != nil {
		if !state.attempted {
			return reviewPublicationNotAttempted(err)
		}
		return err
	}
	state.attempted = true
	return nil
}

func (s *GitHubSubmitter) SubmitReview(ctx context.Context, req SubmitReviewRequest) (SubmitReviewResult, error) {
	if s == nil || s.tokens == nil {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("github submitter is not configured"))
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("repository must be owner/name"))
	}
	if req.PullNumber <= 0 {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("pull number is required"))
	}
	if req.InstallationID <= 0 {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("installation id is required"))
	}
	if strings.TrimSpace(req.HeadSHA) == "" {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("head SHA is required"))
	}
	if strings.TrimSpace(req.OutputKey) == "" {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("output key is required"))
	}
	if err := req.Decision.validate(); err != nil {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(err)
	}
	if req.ExpectedReviewID != 0 && req.ExistingReviewID != 0 && req.ExpectedReviewID != req.ExistingReviewID {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(errors.New("stored GitHub receipt differs from the rolling review ID"))
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(fmt.Errorf("get installation token: %w", err))
	}
	visibleReviewBody := req.VisibleBody()
	if req.ExistingReviewID > 0 {
		reviewBody := withCodeReviewOutputMarker(visibleReviewBody, req.OutputKey)
		result, err := s.updateExistingReview(ctx, token, owner, repo, req, reviewBody)
		result.Body = visibleReviewBody
		return result, err
	}
	// The formal review carries the final result. The status-comment job
	// confirms that body before removing the temporary progress comment.
	reviewBody := withCodeReviewOutputMarker(visibleReviewBody, req.OutputKey)
	existing, found, err := s.findExistingReview(ctx, token, owner, repo, req, req.OutputKey, req.ExpectedReviewID)
	if err != nil {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(err)
	}
	if found {
		if !strings.EqualFold(existing.SubmittedCommitSHA, req.HeadSHA) || (req.Decision == SubmitReviewDecisionApproved && !strings.EqualFold(existing.ReviewState, "APPROVED")) {
			return SubmitReviewResult{}, errors.New("existing review does not confirm the assessment commit and decision")
		}
		if req.RequirePublicationReceipt && req.Decision == SubmitReviewDecisionApproved {
			existing.FormalApprovalID, existing.FormalApprovalURL = &existing.ID, &existing.URL
		}
		existing.Body = visibleReviewBody
		s.attachExistingReviewComments(ctx, token, owner, repo, req, &existing)
		return existing, nil
	}
	if req.ExpectedReviewID != 0 {
		return SubmitReviewResult{}, errors.New("GitHub has not confirmed the recorded review")
	}
	payload := map[string]any{
		"commit_id": req.HeadSHA,
		"body":      reviewBody,
		"event":     githubReviewEvent(req.Decision),
	}
	knownPostedComments := make([]SubmitReviewPostedComment, 0)
	dedupeKeysByMarker := make(map[string]string, len(req.Comments))
	if len(req.Comments) > 0 {
		existingComments, err := s.findReviewCommentsByMarker(ctx, token, owner, repo, req, req.OutputKey)
		if err != nil {
			return SubmitReviewResult{}, reviewPublicationNotAttempted(err)
		}
		existingByMarker := codeReviewCommentsByMarker(existingComments)
		comments := make([]map[string]any, 0, len(req.Comments))
		for _, comment := range req.Comments {
			if strings.TrimSpace(comment.Path) == "" || comment.Line <= 0 || strings.TrimSpace(comment.Body) == "" {
				continue
			}
			markerDigest := ""
			if strings.TrimSpace(comment.DedupeKey) != "" {
				markerKey := codeReviewFindingMarkerKey(req.OutputKey, comment.DedupeKey)
				markerDigest = codeReviewMarkerDigest(markerKey)
				dedupeKeysByMarker[markerDigest] = comment.DedupeKey
			}
			body := withCodeReviewFindingMarker(comment.Body, codeReviewFindingMarkerKey(req.OutputKey, comment.DedupeKey))
			if markerDigest != "" {
				if existing, ok := existingByMarker[markerDigest]; ok {
					if strings.TrimSpace(existing.Body) != strings.TrimSpace(body) {
						if err := s.updateReviewComment(ctx, token, owner, repo, existing.ID, body); err != nil {
							return SubmitReviewResult{}, err
						}
						existing.Body = body
					}
					knownPostedComments = append(knownPostedComments, SubmitReviewPostedComment{
						ID:        existing.ID,
						Path:      existing.Path,
						Line:      existing.Line,
						Body:      body,
						DedupeKey: comment.DedupeKey,
					})
					continue
				}
			}
			comments = append(comments, map[string]any{
				"path": comment.Path,
				"line": comment.Line,
				"side": "RIGHT",
				"body": body,
			})
		}
		if len(comments) > 0 {
			payload["comments"] = comments
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("marshal review payload: %w", err)
	}
	reviewURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), req.PullNumber)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPost, reviewURL, bytes.NewReader(body))
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("create review request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if err := checkReviewPublicationWrite(ctx); err != nil {
		return SubmitReviewResult{}, err
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("submit GitHub review: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SubmitReviewResult{}, reviewPublicationRejection(fmt.Errorf("submit GitHub review: %w", readGitHubAPIResponseError(httpReq, resp)))
	}
	var decoded struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &decoded); err != nil {
		return SubmitReviewResult{}, fmt.Errorf("decode GitHub review response: %w", err)
	}
	if req.RequirePublicationReceipt && decoded.ID == 0 {
		return SubmitReviewResult{}, errors.New("review receipt has no GitHub ID")
	}
	result := SubmitReviewResult{ID: decoded.ID, URL: decoded.HTMLURL, Body: visibleReviewBody}
	if req.RequirePublicationReceipt && req.Decision == SubmitReviewDecisionApproved {
		result.FormalApprovalID, result.FormalApprovalURL = &result.ID, &result.URL
		result.SubmittedCommitSHA, result.ReviewState = req.HeadSHA, "APPROVED"
	}
	result.Comments = append(result.Comments, knownPostedComments...)
	if decoded.ID != 0 && len(req.Comments) > 0 {
		if comments, commentsErr := s.listReviewComments(ctx, token, owner, repo, req.InstallationID, req.PullNumber, decoded.ID); commentsErr == nil {
			annotatePostedCommentsWithDedupeKeys(comments, dedupeKeysByMarker)
			result.Comments = append(result.Comments, comments...)
		} else {
			noteCodeReviewInlineLookupFailure(ctx, &result, commentsErr)
		}
	}
	return result, nil
}

func (s *GitHubSubmitter) updateExistingReview(ctx context.Context, token, owner, repo string, req SubmitReviewRequest, reviewBody string) (SubmitReviewResult, error) {
	current, err := s.readOwnedReview(ctx, token, owner, repo, req.InstallationID, req.PullNumber, req.ExistingReviewID)
	if err != nil {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(err)
	}
	if req.Decision == SubmitReviewDecisionApproved && hasCodeReviewOutputMarker(current.Body, codeReviewOutputMarker(req.OutputKey)) {
		// An existing terminal marker makes this a retry. Check for dismissal
		// before touching any of the published material.
		approval, found, err := s.findExistingReview(ctx, token, owner, repo, req, req.OutputKey+":formal-approval", 0)
		if err != nil {
			return SubmitReviewResult{}, reviewPublicationNotAttempted(err)
		}
		if found && approval.ID != req.ExistingReviewID && strings.EqualFold(approval.SubmittedCommitSHA, req.HeadSHA) && strings.EqualFold(approval.ReviewState, "DISMISSED") {
			return SubmitReviewResult{}, errors.New("the existing formal approval was dismissed")
		}
	}
	existingComments, err := s.findReviewCommentsByMarker(ctx, token, owner, repo, req, "", req.OutputKey, req.PreviousOutputKey)
	if err != nil {
		return SubmitReviewResult{}, reviewPublicationNotAttempted(reviewPublicationRejection(err))
	}
	existingByMarker := codeReviewCommentsByMarker(existingComments)
	posted := make([]SubmitReviewPostedComment, 0, len(req.Comments))
	for _, comment := range req.Comments {
		if strings.TrimSpace(comment.Path) == "" || comment.Line <= 0 || strings.TrimSpace(comment.Body) == "" {
			continue
		}
		// Once a PR has a persistent review summary, inline findings use a
		// review-independent marker. This lets a later assessment revive and
		// update the same thread even if an intermediate assessment did not
		// select that finding.
		markerKey := codeReviewFindingMarkerKey("", comment.DedupeKey)
		body := withCodeReviewFindingMarker(comment.Body, markerKey)
		var existing githubReviewCommentItem
		found := false
		for _, outputKey := range []string{"", req.OutputKey, req.PreviousOutputKey} {
			candidateKey := codeReviewFindingMarkerKey(outputKey, comment.DedupeKey)
			if strings.TrimSpace(candidateKey) == "" {
				continue
			}
			candidate, ok := existingByMarker[codeReviewMarkerDigest(candidateKey)]
			if ok {
				existing = candidate
				found = true
				break
			}
		}
		if found {
			if strings.TrimSpace(existing.Body) != strings.TrimSpace(body) {
				if err := s.updateReviewComment(ctx, token, owner, repo, existing.ID, body); err != nil {
					return SubmitReviewResult{}, reviewPublicationRejection(err)
				}
			}
			posted = append(posted, SubmitReviewPostedComment{
				ID: existing.ID, Path: existing.Path, Line: existing.Line, Body: body, DedupeKey: comment.DedupeKey,
			})
			continue
		}
		created, err := s.createReviewComment(ctx, token, owner, repo, req.PullNumber, req.HeadSHA, comment, body)
		if err != nil {
			return SubmitReviewResult{}, reviewPublicationRejection(err)
		}
		posted = append(posted, created)
	}

	result, err := s.updateReviewSummary(ctx, token, owner, repo, req.PullNumber, req.ExistingReviewID, reviewBody)
	if err != nil {
		err = reviewPublicationRejection(err)
		if req.Decision == SubmitReviewDecisionApproved {
			// An ambiguous summary PUT may have landed, but it cannot have
			// triggered the separate formal approval in this attempt.
			err = fmt.Errorf("%w: %w", ErrReviewFormalApprovalNotAttempted, err)
		}
		return SubmitReviewResult{}, err
	}
	if req.Decision == SubmitReviewDecisionApproved {
		approval, approvalErr := s.ensureFormalApprovalReceipt(ctx, token, owner, repo, req)
		if approvalErr != nil {
			return SubmitReviewResult{}, approvalErr
		}
		if approval.ID > 0 {
			result.FormalApprovalID = &approval.ID
			result.FormalApprovalURL = &approval.URL
		}
	}
	if strings.TrimSpace(result.URL) == "" {
		result.URL = strings.TrimSpace(req.ExistingReviewURL)
	}
	result.Comments = posted
	return result, nil
}

func (s *GitHubSubmitter) ensureFormalApproval(ctx context.Context, token, owner, repo string, req SubmitReviewRequest) error {
	_, err := s.ensureFormalApprovalReceipt(ctx, token, owner, repo, req)
	return err
}

func (s *GitHubSubmitter) ensureFormalApprovalReceipt(ctx context.Context, token, owner, repo string, req SubmitReviewRequest) (SubmitReviewResult, error) {
	approvalOutputKey := strings.TrimSpace(req.OutputKey) + ":formal-approval"
	if strings.TrimSpace(req.OutputKey) != "" {
		existing, found, err := s.findExistingReview(ctx, token, owner, repo, req, approvalOutputKey, 0)
		if err != nil {
			return SubmitReviewResult{}, fmt.Errorf("%w: %w", ErrReviewFormalApprovalNotAttempted, err)
		}
		if found {
			if !strings.EqualFold(existing.SubmittedCommitSHA, req.HeadSHA) || !strings.EqualFold(existing.ReviewState, "APPROVED") {
				return SubmitReviewResult{}, errors.New("existing formal approval does not confirm the assessment commit")
			}
			return existing, nil
		}
	}
	payload, err := json.Marshal(map[string]any{
		"commit_id": req.HeadSHA,
		"body":      withCodeReviewOutputMarker("", approvalOutputKey),
		"event":     githubReviewEvent(SubmitReviewDecisionApproved),
	})
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("%w: marshal formal approval payload: %w", ErrReviewFormalApprovalNotAttempted, err)
	}
	reviewURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), req.PullNumber)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPost, reviewURL, bytes.NewReader(payload))
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("%w: create formal approval request: %w", ErrReviewFormalApprovalNotAttempted, err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if err := checkReviewPublicationWrite(ctx); err != nil {
		return SubmitReviewResult{}, fmt.Errorf("%w: %w", ErrReviewFormalApprovalNotAttempted, err)
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("submit formal GitHub approval: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SubmitReviewResult{}, fmt.Errorf("submit formal GitHub approval: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	if !req.RequirePublicationReceipt {
		s.observeMutationResponse(ctx, httpReq, resp)
		return SubmitReviewResult{}, nil
	}
	var decoded struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &decoded); err != nil {
		return SubmitReviewResult{}, fmt.Errorf("decode formal approval receipt: %w", err)
	}
	if decoded.ID == 0 {
		return SubmitReviewResult{}, errors.New("formal approval receipt has no GitHub ID")
	}
	return SubmitReviewResult{ID: decoded.ID, URL: decoded.HTMLURL}, nil
}

func (s *GitHubSubmitter) updateReviewSummary(ctx context.Context, token, owner, repo string, pullNumber int, reviewID int64, body string) (SubmitReviewResult, error) {
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("marshal review summary update: %w", err)
	}
	reviewURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews/%d", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), pullNumber, reviewID)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPut, reviewURL, bytes.NewReader(payload))
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("create review summary update request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if err := checkReviewPublicationWrite(ctx); err != nil {
		return SubmitReviewResult{}, err
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return SubmitReviewResult{}, fmt.Errorf("update GitHub review summary: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SubmitReviewResult{}, fmt.Errorf("update GitHub review summary: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	var decoded struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &decoded); err != nil {
		return SubmitReviewResult{}, fmt.Errorf("decode GitHub review summary update: %w", err)
	}
	if decoded.ID != reviewID {
		return SubmitReviewResult{}, errors.New("GitHub updated a different review than the requested summary")
	}
	return SubmitReviewResult{ID: decoded.ID, URL: decoded.HTMLURL}, nil
}

func (s *GitHubSubmitter) createReviewComment(ctx context.Context, token, owner, repo string, pullNumber int, headSHA string, comment SubmitReviewComment, body string) (SubmitReviewPostedComment, error) {
	payload, err := json.Marshal(map[string]any{
		"body": body, "commit_id": headSHA, "path": comment.Path, "line": comment.Line, "side": "RIGHT",
	})
	if err != nil {
		return SubmitReviewPostedComment{}, fmt.Errorf("marshal review comment create: %w", err)
	}
	commentURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), pullNumber)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPost, commentURL, bytes.NewReader(payload))
	if err != nil {
		return SubmitReviewPostedComment{}, fmt.Errorf("create review comment request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if err := checkReviewPublicationWrite(ctx); err != nil {
		return SubmitReviewPostedComment{}, err
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return SubmitReviewPostedComment{}, fmt.Errorf("create GitHub review comment: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SubmitReviewPostedComment{}, fmt.Errorf("create GitHub review comment: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	var decoded githubReviewCommentItem
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &decoded); err != nil {
		return SubmitReviewPostedComment{}, fmt.Errorf("decode GitHub review comment response: %w", err)
	}
	return SubmitReviewPostedComment{
		ID: decoded.ID, Path: decoded.Path, Line: decoded.Line, Body: body, DedupeKey: comment.DedupeKey,
	}, nil
}

func annotatePostedCommentsWithDedupeKeys(comments []SubmitReviewPostedComment, dedupeKeysByMarker map[string]string) {
	if len(comments) == 0 || len(dedupeKeysByMarker) == 0 {
		return
	}
	for idx := range comments {
		marker := extractCodeReviewFindingMarker(comments[idx].Body)
		if marker == "" {
			continue
		}
		if key := dedupeKeysByMarker[marker]; key != "" {
			comments[idx].DedupeKey = key
		}
	}
}

func (s *GitHubSubmitter) listReviewComments(ctx context.Context, token, owner, repo string, installationID int64, pullNumber int, reviewID int64) ([]SubmitReviewPostedComment, error) {
	commentsURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews/%d/comments", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), pullNumber, reviewID)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, commentsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create review comments request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("list GitHub review comments: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("list GitHub review comments: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	var decoded []githubReviewCommentItem
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &decoded); err != nil {
		return nil, fmt.Errorf("decode GitHub review comments response: %w", err)
	}
	comments := make([]SubmitReviewPostedComment, 0, len(decoded))
	owned, err := s.ownedReviewComments(ctx, installationID, decoded)
	if err != nil {
		return nil, err
	}
	for _, comment := range owned {
		comments = append(comments, SubmitReviewPostedComment{
			ID:   comment.ID,
			Path: comment.Path,
			Line: comment.Line,
			Body: comment.Body,
		})
	}
	return comments, nil
}

type githubReviewAuthor struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type githubReviewListItem struct {
	User     githubReviewAuthor `json:"user"`
	App      githubAppIdentity  `json:"performed_via_github_app"`
	CommitID string             `json:"commit_id"`
	State    string             `json:"state"`
	ID       int64              `json:"id"`
	HTMLURL  string             `json:"html_url"`
	Body     string             `json:"body"`
}

// GitHub review responses always identify the user. Some responses also
// identify the App. A review made by a human using an App token is still human.
func (s *GitHubSubmitter) ownsReview(ctx context.Context, installationID int64, review githubReviewListItem) (bool, error) {
	return s.ownsReviewAuthor(ctx, installationID, review.User, review.App)
}

func (s *GitHubSubmitter) ownsReviewAuthor(ctx context.Context, installationID int64, user githubReviewAuthor, app githubAppIdentity) (bool, error) {
	if !strings.EqualFold(user.Type, "Bot") {
		return false, nil
	}
	slug := s.appSlug
	if app.ID == 0 && slug == "" {
		verified, err := s.verifiedReviewAppSlug(ctx, installationID)
		if err != nil {
			return false, err
		}
		slug = verified
	}
	return models.IsAutomationReviewFromApp(s.appID, slug, app.ID, user.Login, user.Type), nil
}

func (s *GitHubSubmitter) readOwnedReview(ctx context.Context, token, owner, repo string, installationID int64, pullNumber int, reviewID int64) (githubReviewListItem, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d", url.PathEscape(owner), url.PathEscape(repo), pullNumber, reviewID)
	var review githubReviewListItem
	if _, err := s.getGitHubJSONPage(ctx, token, path, &review); err != nil {
		return review, fmt.Errorf("read GitHub review summary: %w", err)
	}
	owned, err := s.ownsReview(ctx, installationID, review)
	if err != nil {
		return review, err
	}
	if review.ID != reviewID || !owned {
		return review, errors.New("GitHub review summary does not match its recorded ID and App")
	}
	return review, nil
}

type githubReviewCommentItem struct {
	ID   int64              `json:"id"`
	Path string             `json:"path"`
	Line int                `json:"line"`
	Body string             `json:"body"`
	User githubReviewAuthor `json:"user"`
	App  githubAppIdentity  `json:"performed_via_github_app"`
}

func (s *GitHubSubmitter) ownedReviewComments(ctx context.Context, installationID int64, comments []githubReviewCommentItem) ([]githubReviewCommentItem, error) {
	owned := make([]githubReviewCommentItem, 0, len(comments))
	for _, comment := range comments {
		if comment.ID <= 0 {
			continue
		}
		matches, err := s.ownsReviewAuthor(ctx, installationID, comment.User, comment.App)
		if err != nil {
			return nil, err
		}
		if matches {
			owned = append(owned, comment)
		}
	}
	return owned, nil
}

type githubIssueCommentItem struct {
	ID                    int64              `json:"id"`
	Body                  string             `json:"body"`
	PerformedViaGitHubApp *githubAppIdentity `json:"performed_via_github_app"`
}

type githubAppIdentity struct {
	ID int64 `json:"id"`
}

func (s *GitHubSubmitter) findReviewStatusComment(ctx context.Context, token, owner, repo string, pullNumber int) (githubIssueCommentItem, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100", url.PathEscape(owner), url.PathEscape(repo), pullNumber)
	for path != "" {
		var comments []githubIssueCommentItem
		nextPath, err := s.getGitHubJSONPage(ctx, token, path, &comments)
		if err != nil {
			return githubIssueCommentItem{}, false, fmt.Errorf("list GitHub pull request issue comments: %w", err)
		}
		for _, comment := range comments {
			if comment.ID != 0 &&
				comment.PerformedViaGitHubApp != nil &&
				comment.PerformedViaGitHubApp.ID == s.appID &&
				strings.Contains(comment.Body, codeReviewStatusCommentMarker) {
				return comment, true, nil
			}
		}
		path = nextPath
	}
	return githubIssueCommentItem{}, false, nil
}

func (s *GitHubSubmitter) deleteIssueComment(ctx context.Context, token, owner, repo string, commentID int64) error {
	commentURL := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), commentID)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodDelete, commentURL, nil)
	if err != nil {
		return fmt.Errorf("create progress comment deletion request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("delete GitHub progress comment: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("delete GitHub progress comment: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	s.observeMutationResponse(ctx, httpReq, resp)
	return nil
}

func (s *GitHubSubmitter) createIssueComment(ctx context.Context, token, owner, repo string, pullNumber int, body string) (int64, error) {
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return 0, fmt.Errorf("marshal review status comment: %w", err)
	}
	commentURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), pullNumber)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPost, commentURL, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("create review status comment request: %w", err)
	}
	setGitHubJSONHeaders(httpReq, token)
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return 0, fmt.Errorf("create GitHub review status comment: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("create GitHub review status comment: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	var comment githubIssueCommentItem
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &comment); err != nil {
		return 0, fmt.Errorf("decode GitHub review status comment: %w", err)
	}
	if comment.ID == 0 {
		return 0, fmt.Errorf("create GitHub review status comment: response is missing comment id")
	}
	return comment.ID, nil
}

func (s *GitHubSubmitter) updateIssueComment(ctx context.Context, token, owner, repo string, commentID int64, body string) error {
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return fmt.Errorf("marshal review status comment update: %w", err)
	}
	commentURL := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), commentID)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPatch, commentURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create review status comment update request: %w", err)
	}
	setGitHubJSONHeaders(httpReq, token)
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("update GitHub review status comment: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("update GitHub review status comment: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	s.observeMutationResponse(ctx, httpReq, resp)
	return nil
}

func setGitHubJSONHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
}

func githubStatusCode(err error, statusCode int) bool {
	var apiErr *ghservice.GitHubAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == statusCode
}

func (s *GitHubSubmitter) findExistingReview(ctx context.Context, token, owner, repo string, req SubmitReviewRequest, outputKey string, expectedID int64) (SubmitReviewResult, bool, error) {
	marker := codeReviewOutputMarker(outputKey)
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100", url.PathEscape(owner), url.PathEscape(repo), req.PullNumber)
	for path != "" {
		var reviews []githubReviewListItem
		nextPath, err := s.getGitHubJSONPage(ctx, token, path, &reviews)
		if err != nil {
			return SubmitReviewResult{}, false, fmt.Errorf("list GitHub pull request reviews: %w", err)
		}
		for _, review := range reviews {
			if review.ID <= 0 || expectedID != 0 && review.ID != expectedID || !hasCodeReviewOutputMarker(review.Body, marker) {
				continue
			}
			owned, err := s.ownsReview(ctx, req.InstallationID, review)
			if err != nil {
				return SubmitReviewResult{}, false, err
			}
			if !owned {
				continue
			}
			result := SubmitReviewResult{ID: review.ID, URL: review.HTMLURL, SubmittedCommitSHA: review.CommitID, ReviewState: review.State, ProviderBody: review.Body}
			return result, true, nil
		}
		path = nextPath
	}
	return SubmitReviewResult{}, false, nil
}

func (s *GitHubSubmitter) findReviewCommentsByMarker(ctx context.Context, token, owner, repo string, req SubmitReviewRequest, preferredOutput string, aliasOutputs ...string) ([]githubReviewCommentItem, error) {
	wanted := make(map[string]string)
	unresolved := make(map[string]bool)
	aliases := make(map[string][]string)
	var findingOrder []string
	for _, comment := range req.Comments {
		if strings.TrimSpace(comment.Path) == "" || comment.Line <= 0 || strings.TrimSpace(comment.Body) == "" {
			continue
		}
		key := codeReviewFindingMarkerKey(preferredOutput, comment.DedupeKey)
		if key == "" {
			continue
		}
		preferred := codeReviewMarkerDigest(key)
		if unresolved[preferred] {
			continue
		}
		findingOrder = append(findingOrder, preferred)
		unresolved[preferred], wanted[preferred] = true, preferred
		for _, outputKey := range aliasOutputs {
			alias := codeReviewMarkerDigest(codeReviewFindingMarkerKey(outputKey, comment.DedupeKey))
			if _, duplicate := wanted[alias]; !duplicate {
				wanted[alias] = preferred
				aliases[preferred] = append(aliases[preferred], alias)
			}
		}
	}
	if len(unresolved) == 0 {
		return nil, nil
	}

	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=100", url.PathEscape(owner), url.PathEscape(repo), req.PullNumber)
	matches := make([]githubReviewCommentItem, 0, len(unresolved))
	fallback := make(map[string][]githubReviewCommentItem)
	for path != "" && len(unresolved) > 0 {
		var page []githubReviewCommentItem
		nextPath, err := s.getGitHubJSONPage(ctx, token, path, &page)
		if err != nil {
			return nil, fmt.Errorf("list GitHub pull request review comments: %w", err)
		}
		for _, comment := range page {
			marker := extractCodeReviewFindingMarker(comment.Body)
			preferred, requested := wanted[marker]
			if !requested || !unresolved[preferred] || comment.ID <= 0 {
				continue
			}
			if marker != preferred {
				fallback[marker] = append(fallback[marker], comment)
				continue
			}
			owned, err := s.ownsReviewAuthor(ctx, req.InstallationID, comment.User, comment.App)
			if err != nil {
				return nil, err
			}
			if owned {
				matches = append(matches, comment)
				delete(unresolved, preferred)
			}
		}
		path = nextPath
	}
	// Only findings without their preferred marker can use a legacy alias.
nextFinding:
	for _, preferred := range findingOrder {
		if !unresolved[preferred] {
			continue
		}
		for _, alias := range aliases[preferred] {
			for _, comment := range fallback[alias] {
				owned, err := s.ownsReviewAuthor(ctx, req.InstallationID, comment.User, comment.App)
				if err != nil {
					return nil, err
				}
				if owned {
					matches = append(matches, comment)
					continue nextFinding
				}
			}
		}
	}
	return matches, nil
}

func (s *GitHubSubmitter) updateReviewComment(ctx context.Context, token, owner, repo string, commentID int64, body string) error {
	payload, err := json.Marshal(map[string]any{"body": body})
	if err != nil {
		return fmt.Errorf("marshal review comment update: %w", err)
	}
	commentURL := fmt.Sprintf("%s/repos/%s/%s/pulls/comments/%d", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), commentID)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPatch, commentURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create review comment update request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if err := checkReviewPublicationWrite(ctx); err != nil {
		return err
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("update GitHub review comment: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("update GitHub review comment: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	s.observeMutationResponse(ctx, httpReq, resp)
	return nil
}

func (s *GitHubSubmitter) getGitHubJSONPage(ctx context.Context, token, path string, target any) (string, error) {
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		return "", fmt.Errorf("create GitHub request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("GitHub request failed: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GitHub request failed: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, target); err != nil {
		return "", fmt.Errorf("decode GitHub response: %w", err)
	}
	return parseNextGitHubPath(resp.Header.Get("Link")), nil
}

func (s *GitHubSubmitter) doGitHubGraphQL(ctx context.Context, token, query string, variables map[string]any) ([]byte, error) {
	ctx = githubtelemetry.WithGraphQLResponseObservation(ctx)
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return nil, fmt.Errorf("marshal GitHub GraphQL request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/graphql", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create GitHub GraphQL request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("GitHub GraphQL request failed: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		githubtelemetry.ObserveGraphQLResponse(ctx, nil, err)
		return nil, fmt.Errorf("read GitHub GraphQL response: %w", ghservice.NewGitHubResponseReadError(ctx, http.MethodPost, "/graphql", resp, body, err))
	}
	graphQLErrors, decodeErr := ratelimit.DecodeGraphQLErrors(body)
	githubtelemetry.ObserveGraphQLResponse(ctx, graphQLErrors, decodeErr)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GitHub GraphQL request failed: %w", newGitHubAPIResponseError(httpReq, resp, body))
	}
	if decodeErr == nil && len(graphQLErrors) > 0 {
		return nil, fmt.Errorf("GitHub GraphQL request failed: %w", &ghservice.GitHubGraphQLError{
			Errors: graphQLErrors,
			Header: resp.Header.Clone(),
		})
	}
	return body, nil
}

type reviewContextGraphQLPage struct {
	Context             ReviewContext
	ReviewThreadsCursor string
	ReviewThreadsMore   bool
	ReviewsCursor       string
	ReviewsMore         bool
}

func parseReviewContextGraphQLPage(body []byte, botLogins []string) (reviewContextGraphQLPage, error) {
	var decoded struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							IsResolved bool `json:"isResolved"`
							Comments   struct {
								Nodes []struct {
									Author *struct {
										Login string `json:"login"`
									} `json:"author"`
									PullRequestReview *struct {
										State  string `json:"state"`
										Author *struct {
											Login string `json:"login"`
										} `json:"author"`
									} `json:"pullRequestReview"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"reviewThreads"`
					Reviews struct {
						Nodes []struct {
							State  string `json:"state"`
							Author *struct {
								Login string `json:"login"`
							} `json:"author"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"reviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return reviewContextGraphQLPage{}, fmt.Errorf("decode GitHub review context: %w", err)
	}
	if len(decoded.Errors) > 0 {
		messages := make([]string, 0, len(decoded.Errors))
		for _, item := range decoded.Errors {
			messages = append(messages, strings.TrimSpace(item.Message))
		}
		return reviewContextGraphQLPage{}, fmt.Errorf("GitHub review context GraphQL errors: %s", strings.Join(compactStrings(messages), "; "))
	}
	bots := normalizedLoginSet(botLogins)
	var ctx ReviewContext
	for _, review := range decoded.Data.Repository.PullRequest.Reviews.Nodes {
		login := ""
		if review.Author != nil {
			login = review.Author.Login
		}
		if strings.EqualFold(review.State, "CHANGES_REQUESTED") && !loginInSet(login, bots) {
			ctx.BlockingHumanReviews++
		}
	}
	for _, thread := range decoded.Data.Repository.PullRequest.ReviewThreads.Nodes {
		if thread.IsResolved {
			continue
		}
		humanOwned := len(thread.Comments.Nodes) == 0
		for _, comment := range thread.Comments.Nodes {
			login := ""
			if comment.Author != nil {
				login = comment.Author.Login
			}
			if login == "" && comment.PullRequestReview != nil && comment.PullRequestReview.Author != nil {
				login = comment.PullRequestReview.Author.Login
			}
			if !loginInSet(login, bots) {
				humanOwned = true
				break
			}
		}
		if humanOwned {
			ctx.UnresolvedHumanThreads++
		}
	}
	return reviewContextGraphQLPage{
		Context:             ctx,
		ReviewThreadsCursor: decoded.Data.Repository.PullRequest.ReviewThreads.PageInfo.EndCursor,
		ReviewThreadsMore:   decoded.Data.Repository.PullRequest.ReviewThreads.PageInfo.HasNextPage,
		ReviewsCursor:       decoded.Data.Repository.PullRequest.Reviews.PageInfo.EndCursor,
		ReviewsMore:         decoded.Data.Repository.PullRequest.Reviews.PageInfo.HasNextPage,
	}, nil
}

func normalizedLoginSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		out[value] = struct{}{}
	}
	return out
}

func loginInSet(login string, set map[string]struct{}) bool {
	_, ok := set[strings.ToLower(strings.TrimSpace(login))]
	return ok
}

func (s *GitHubSubmitter) RemoveRequestedReviewers(ctx context.Context, req RequestedReviewersRequest) error {
	if s == nil || s.tokens == nil {
		return fmt.Errorf("github submitter is not configured")
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return fmt.Errorf("repository must be owner/name")
	}
	if req.InstallationID <= 0 {
		return fmt.Errorf("installation id is required")
	}
	if req.PullNumber <= 0 {
		return fmt.Errorf("pull number is required")
	}
	reviewers := compactStrings(req.Reviewers)
	teams := compactStrings(req.TeamReviewers)
	if len(reviewers) == 0 && len(teams) == 0 {
		return nil
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return fmt.Errorf("get installation token: %w", err)
	}
	payload := map[string]any{
		"reviewers": reviewers,
	}
	if len(teams) > 0 {
		payload["team_reviewers"] = teams
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal requested reviewers payload: %w", err)
	}
	requestedURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/requested_reviewers", s.baseURL, url.PathEscape(owner), url.PathEscape(repo), req.PullNumber)
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodDelete, requestedURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create requested reviewers request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("remove GitHub requested reviewers: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("remove GitHub requested reviewers: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	s.observeMutationResponse(ctx, httpReq, resp)
	return nil
}

func (s *GitHubSubmitter) ListPullRequestFiles(ctx context.Context, req PullRequestFilesRequest) ([]PullRequestFile, error) {
	if s == nil || s.tokens == nil {
		return nil, fmt.Errorf("github submitter is not configured")
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	if req.PullNumber <= 0 {
		return nil, fmt.Errorf("pull number is required")
	}
	if req.InstallationID <= 0 {
		return nil, fmt.Errorf("installation id is required")
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return nil, fmt.Errorf("get installation token: %w", err)
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/files?per_page=100", url.PathEscape(owner), url.PathEscape(repo), req.PullNumber)
	files := make([]PullRequestFile, 0)
	for path != "" {
		page, nextPath, err := s.getPullRequestFilesPage(ctx, token, path)
		if err != nil {
			return nil, err
		}
		files = append(files, page...)
		path = nextPath
	}
	return files, nil
}

func (s *GitHubSubmitter) ListReviewContext(ctx context.Context, req ReviewContextRequest) (ReviewContext, error) {
	if s == nil || s.tokens == nil {
		return ReviewContext{}, fmt.Errorf("github submitter is not configured")
	}
	owner, repo, ok := strings.Cut(req.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return ReviewContext{}, fmt.Errorf("repository must be owner/name")
	}
	if req.PullNumber <= 0 {
		return ReviewContext{}, fmt.Errorf("pull number is required")
	}
	if req.InstallationID <= 0 {
		return ReviewContext{}, fmt.Errorf("installation id is required")
	}
	ctx = withGitHubInstallationTelemetry(ctx, req.InstallationID)
	token, err := s.tokens.GetInstallationToken(ctx, req.InstallationID)
	if err != nil {
		return ReviewContext{}, fmt.Errorf("get installation token: %w", err)
	}
	query := `
query($owner: String!, $repo: String!, $number: Int!, $threadCursor: String, $reviewCursor: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $threadCursor) {
        nodes {
          isResolved
          comments(first: 20) {
            nodes {
              author { login }
              pullRequestReview {
                state
                author { login }
              }
            }
          }
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
      reviews(first: 100, after: $reviewCursor) {
        nodes {
          state
          author { login }
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
		  }
		}
	}`
	var out ReviewContext
	var threadCursor *string
	var reviewCursor *string
	for {
		body, err := s.doGitHubGraphQL(ctx, token, query, map[string]any{
			"owner":        owner,
			"repo":         repo,
			"number":       req.PullNumber,
			"threadCursor": threadCursor,
			"reviewCursor": reviewCursor,
		})
		if err != nil {
			return ReviewContext{}, err
		}
		page, err := parseReviewContextGraphQLPage(body, req.BotLogins)
		if err != nil {
			return ReviewContext{}, err
		}
		out.UnresolvedHumanThreads += page.Context.UnresolvedHumanThreads
		out.BlockingHumanReviews += page.Context.BlockingHumanReviews
		if !page.ReviewThreadsMore && !page.ReviewsMore {
			return out, nil
		}
		if page.ReviewThreadsMore && strings.TrimSpace(page.ReviewThreadsCursor) == "" {
			return ReviewContext{}, fmt.Errorf("GitHub review context pagination missing reviewThreads cursor")
		}
		if page.ReviewsMore && strings.TrimSpace(page.ReviewsCursor) == "" {
			return ReviewContext{}, fmt.Errorf("GitHub review context pagination missing reviews cursor")
		}
		if cursor := strings.TrimSpace(page.ReviewThreadsCursor); cursor != "" {
			threadCursor = &cursor
		}
		if cursor := strings.TrimSpace(page.ReviewsCursor); cursor != "" {
			reviewCursor = &cursor
		}
	}
}

func (s *GitHubSubmitter) getPullRequestFilesPage(ctx context.Context, token, path string) ([]PullRequestFile, string, error) {
	httpReq, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		return nil, "", fmt.Errorf("create pull request files request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, "", fmt.Errorf("list GitHub pull request files: %w", ghservice.NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("list GitHub pull request files: %w", readGitHubAPIResponseError(httpReq, resp))
	}
	var files []PullRequestFile
	if err := decodeGitHubJSONResponse(ctx, httpReq, resp, &files); err != nil {
		return nil, "", fmt.Errorf("decode GitHub pull request files: %w", err)
	}
	return files, parseNextGitHubPath(resp.Header.Get("Link")), nil
}

func readGitHubAPIResponseError(req *http.Request, resp *http.Response) error {
	errorBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// Close finishes the transport's bounded error-envelope observation before
	// copying retry metadata. A limited prefix alone cannot prove recovery.
	readErr = errors.Join(readErr, resp.Body.Close())
	apiErr := newGitHubAPIResponseError(req, resp, errorBody)
	if readErr != nil {
		ctx := context.Background()
		method, path := "", ""
		if req != nil {
			ctx = req.Context()
			method = req.Method
			if req.URL != nil {
				path = req.URL.Path
			}
		}
		return errors.Join(apiErr, ghservice.NewGitHubResponseReadError(ctx, method, path, resp, errorBody, readErr))
	}
	return apiErr
}

func (s *GitHubSubmitter) observeMutationResponse(ctx context.Context, req *http.Request, resp *http.Response) {
	if err := decodeGitHubJSONResponse(ctx, req, resp, nil); err != nil {
		// The successful status already confirms this mutation. Do not replay it
		// because an unused response body cannot establish cooldown recovery.
		zerolog.Ctx(ctx).Warn().Err(err).Msg("GitHub mutation response could not prove recovery")
	}
}

func decodeGitHubJSONResponse(ctx context.Context, req *http.Request, resp *http.Response, target any) error {
	observationCtx := ctx
	if req != nil {
		observationCtx = req.Context()
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		githubtelemetry.ObserveJSONResponse(observationCtx, readErr)
		method, path := "", ""
		if req != nil {
			method = req.Method
			if req.URL != nil {
				path = req.URL.Path
			}
		}
		return ghservice.NewGitHubResponseReadError(ctx, method, path, resp, body, readErr)
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified || req != nil && req.Method == http.MethodHead {
		githubtelemetry.ObserveJSONResponse(observationCtx, observationCtx.Err())
		return observationCtx.Err()
	}
	return githubtelemetry.ValidateJSONResponse(observationCtx, body, target)
}

func newGitHubAPIResponseError(req *http.Request, resp *http.Response, body []byte) *ghservice.GitHubAPIError {
	method := ""
	path := ""
	if req != nil {
		method = req.Method
		if req.URL != nil {
			path = req.URL.RequestURI()
		}
	}
	return &ghservice.GitHubAPIError{
		Method:     method,
		Path:       path,
		StatusCode: resp.StatusCode,
		Body:       body,
		Header:     resp.Header.Clone(),
	}
}

func withCodeReviewOutputMarker(body, outputKey string) string {
	outputKey = strings.TrimSpace(outputKey)
	if outputKey == "" {
		return strings.TrimSpace(body)
	}
	marker := codeReviewOutputMarker(outputKey)
	body = strings.TrimSpace(body)
	if hasCodeReviewOutputMarker(body, marker) {
		return body
	}
	if body == "" {
		return marker
	}
	return body + "\n\n" + marker
}

// The publisher puts the marker on the final line. A quoted marker elsewhere
// in a different App-authored review is ordinary review content.
func hasCodeReviewOutputMarker(body, marker string) bool {
	body = strings.TrimSpace(body)
	return body == marker || strings.HasSuffix(body, "\n"+marker)
}

func withCodeReviewFindingMarker(body, markerKey string) string {
	markerKey = strings.TrimSpace(markerKey)
	body = strings.TrimSpace(body)
	if markerKey == "" {
		return body
	}
	marker := codeReviewFindingMarker(markerKey)
	if strings.Contains(body, marker) {
		return body
	}
	if body == "" {
		return marker
	}
	return body + "\n\n" + marker
}

const (
	codeReviewHistoryStartMarker = "<!-- 143-code-review-history:start -->"
	codeReviewHistoryEndMarker   = "<!-- 143-code-review-history:end -->"
)

func withCodeReviewHistory(body, previousBody string, decision SubmitReviewDecision, decidedAt time.Time) string {
	body = stripCodeReviewHistory(body)
	entries := codeReviewHistoryEntries(previousBody)
	if entry := codeReviewHistoryEntry(decision, decidedAt); entry != "" && !containsString(entries, entry) {
		entries = append(entries, entry)
	}
	return withCodeReviewHistoryEntries(body, entries)
}

// WithCodeReviewReassessmentHistory adds the active reassessment to the same
// marker-backed history that records completed review decisions.
func WithCodeReviewReassessmentHistory(body, headSHA string, startedAt time.Time, sessionURL string) string {
	entries := codeReviewHistoryEntries(body)
	if entry := codeReviewReassessmentHistoryEntry(headSHA, startedAt, sessionURL); entry != "" && !containsString(entries, entry) {
		entries = append(entries, entry)
	}
	return withCodeReviewHistoryEntries(body, entries)
}

func withCodeReviewHistoryEntries(body string, entries []string) string {
	body, footer := models.SplitCodeReviewCommentFooter(body, "")
	body = stripCodeReviewHistory(body)
	if len(entries) == 0 {
		return models.WithCodeReviewCommentFooter(body, footer)
	}
	history := codeReviewHistoryStartMarker + "\n<details>\n<summary>Review history</summary>\n\n" + strings.Join(entries, "\n") + "\n\n</details>\n" + codeReviewHistoryEndMarker
	if body == "" {
		return models.WithCodeReviewCommentFooter(history, footer)
	}
	return models.WithCodeReviewCommentFooter(body+"\n\n"+history, footer)
}

func codeReviewHistoryEntries(body string) []string {
	start := strings.Index(body, codeReviewHistoryStartMarker)
	if start < 0 {
		return nil
	}
	rest := body[start+len(codeReviewHistoryStartMarker):]
	end := strings.Index(rest, codeReviewHistoryEndMarker)
	if end < 0 {
		return nil
	}
	lines := strings.Split(rest[:end], "\n")
	entries := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- ") {
			entries = append(entries, normalizeCodeReviewHistoryEntry(line))
		}
	}
	return entries
}

func normalizeCodeReviewHistoryEntry(entry string) string {
	const relativeTimePrefix = `- <relative-time datetime="`
	if rest, ok := strings.CutPrefix(entry, relativeTimePrefix); ok {
		timestamp, rest, ok := strings.Cut(rest, `">`)
		if !ok {
			return entry
		}
		_, suffix, ok := strings.Cut(rest, "</relative-time>")
		if !ok {
			return entry
		}
		parsed, err := time.Parse(time.RFC3339, timestamp)
		if err != nil {
			return entry
		}
		return "- " + codeReviewHistoryTime(parsed) + suffix
	}

	const timestampPrefix = "- `"
	if !strings.HasPrefix(entry, timestampPrefix) {
		return entry
	}
	timestampEnd := strings.Index(entry[len(timestampPrefix):], "`")
	if timestampEnd < 0 {
		return entry
	}
	timestampEnd += len(timestampPrefix)
	parsed, err := time.Parse(time.RFC3339, entry[len(timestampPrefix):timestampEnd])
	if err != nil {
		return entry
	}
	return "- " + codeReviewHistoryTime(parsed) + entry[timestampEnd+1:]
}

func stripCodeReviewHistory(body string) string {
	start := strings.Index(body, codeReviewHistoryStartMarker)
	if start < 0 {
		return strings.TrimSpace(body)
	}
	rest := body[start+len(codeReviewHistoryStartMarker):]
	end := strings.Index(rest, codeReviewHistoryEndMarker)
	if end < 0 {
		return strings.TrimSpace(body)
	}
	before := strings.TrimSpace(body[:start])
	after := strings.TrimSpace(rest[end+len(codeReviewHistoryEndMarker):])
	if before == "" {
		return after
	}
	if after == "" {
		return before
	}
	return before + "\n\n" + after
}

func codeReviewHistoryEntry(decision SubmitReviewDecision, decidedAt time.Time) string {
	if decidedAt.IsZero() || decision.validate() != nil {
		return ""
	}
	return fmt.Sprintf("- %s — **%s**", codeReviewHistoryTime(decidedAt), codeReviewDecisionLabel(decision))
}

func codeReviewReassessmentHistoryEntry(headSHA string, startedAt time.Time, sessionURL string) string {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" || startedAt.IsZero() {
		return ""
	}
	if len(headSHA) > 7 {
		headSHA = headSHA[:7]
	}
	entry := fmt.Sprintf("- %s — **Reassessment started** for `%s`", codeReviewHistoryTime(startedAt), headSHA)
	if sessionURL != "" {
		entry += " — [Follow the review session](" + sessionURL + ")"
	}
	return entry
}

func codeReviewHistoryTime(value time.Time) string {
	return models.CodeReviewCommentTime(value)
}

func codeReviewDecisionLabel(decision SubmitReviewDecision) string {
	switch decision {
	case SubmitReviewDecisionApproved:
		return "Approved"
	case SubmitReviewDecisionCommentOnly:
		return "Not approved"
	case SubmitReviewDecisionNeedsHumanReview:
		return "Not approved — needs human review"
	case SubmitReviewDecisionBlocked:
		return "Not approved — blocked"
	default:
		return string(decision)
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func codeReviewOutputMarker(outputKey string) string {
	return "<!-- 143-code-review-output:" + codeReviewMarkerDigest(outputKey) + " -->"
}

func codeReviewFindingMarkerKey(outputKey, dedupeKey string) string {
	dedupeKey = strings.TrimSpace(dedupeKey)
	if dedupeKey == "" {
		return ""
	}
	outputKey = strings.TrimSpace(outputKey)
	if outputKey == "" {
		return dedupeKey
	}
	return outputKey + "\n" + dedupeKey
}

func codeReviewFindingMarker(markerKey string) string {
	return "<!-- 143-code-review-finding:" + codeReviewMarkerDigest(markerKey) + " -->"
}

func codeReviewMarkerDigest(value string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(value)))
	return fmt.Sprintf("%x", sum[:])
}

func codeReviewCommentsByMarker(comments []githubReviewCommentItem) map[string]githubReviewCommentItem {
	out := make(map[string]githubReviewCommentItem, len(comments))
	for _, comment := range comments {
		out[extractCodeReviewFindingMarker(comment.Body)] = comment
	}
	return out
}

func extractCodeReviewFindingMarker(body string) string {
	const prefix = "<!-- 143-code-review-finding:"
	start := strings.Index(body, prefix)
	if start < 0 {
		return ""
	}
	rest := body[start+len(prefix):]
	end := strings.Index(rest, " -->")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

// IsCodeReviewAuthoredBody identifies hidden markers written by this
// submitter. Webhook handlers use it to avoid reassessment loops from 143's own
// review and inline-comment writes.
func IsCodeReviewAuthoredBody(body string) bool {
	return strings.Contains(body, "<!-- 143-code-review-output:") ||
		strings.Contains(body, "<!-- 143-code-review-finding:") ||
		strings.Contains(body, codeReviewStatusCommentMarker)
}

func githubReviewEvent(decision SubmitReviewDecision) string {
	if decision == SubmitReviewDecisionApproved {
		return "APPROVE"
	}
	return "COMMENT"
}

func (d SubmitReviewDecision) validate() error {
	switch d {
	case SubmitReviewDecisionApproved, SubmitReviewDecisionCommentOnly,
		SubmitReviewDecisionNeedsHumanReview, SubmitReviewDecisionBlocked:
		return nil
	default:
		return fmt.Errorf("invalid submit review decision: %q", d)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func compactStrings(values []string) []string {
	compacted := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		compacted = append(compacted, value)
	}
	return compacted
}

func parseNextGitHubPath(link string) string {
	for _, part := range strings.Split(link, ",") {
		sections := strings.Split(part, ";")
		if len(sections) < 2 || !strings.Contains(sections[1], `rel="next"`) {
			continue
		}
		raw := strings.Trim(strings.TrimSpace(sections[0]), "<>")
		if raw == "" {
			continue
		}
		parsed, err := url.Parse(raw)
		if err == nil && parsed.Path != "" {
			if parsed.RawQuery != "" {
				return parsed.Path + "?" + parsed.RawQuery
			}
			return parsed.Path
		}
		if strings.HasPrefix(raw, "/") {
			return raw
		}
	}
	return ""
}
