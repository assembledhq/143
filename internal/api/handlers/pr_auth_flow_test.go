package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/models"
)

func TestParsePRAuthorMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		raw       string
		expected  prAuthorMode
		expectErr bool
	}{
		{name: "empty defaults to auto", raw: "", expected: prAuthorModeAuto},
		{name: "user", raw: "user", expected: prAuthorModeUser},
		{name: "app", raw: " app ", expected: prAuthorModeApp},
		{name: "invalid", raw: "bogus", expectErr: true},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parsePRAuthorMode(tt.raw)
			if tt.expectErr {
				require.Error(t, err, "parsePRAuthorMode should reject invalid values")
				return
			}
			require.NoError(t, err, "parsePRAuthorMode should accept valid values")
			require.Equal(t, tt.expected, got, "parsePRAuthorMode should normalize the expected mode")
		})
	}
}

func TestShouldPromptForPRAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mode     prAuthorMode
		policy   models.PRAuthorship
		expected bool
	}{
		{name: "app mode never prompts", mode: prAuthorModeApp, policy: models.PRAuthorshipUserRequired, expected: false},
		{name: "app only policy never prompts", mode: prAuthorModeAuto, policy: models.PRAuthorshipAppOnly, expected: false},
		{name: "explicit user prompts when org allows user auth", mode: prAuthorModeUser, policy: models.PRAuthorshipUserRequired, expected: true},
		{name: "auto prompts for preferred", mode: prAuthorModeAuto, policy: models.PRAuthorshipUserPreferred, expected: true},
		{name: "auto prompts for required", mode: prAuthorModeAuto, policy: models.PRAuthorshipUserRequired, expected: true},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, shouldPromptForPRAuth(tt.mode, tt.policy), "shouldPromptForPRAuth should respect author mode and org policy")
		})
	}
}

func TestPRAuthResumeTokenRoundTripAndFailures(t *testing.T) {
	t.Parallel()

	now := time.Now()
	claims := prAuthResumeClaims{
		SessionID:  uuid.New(),
		UserID:     uuid.New(),
		OrgID:      uuid.New(),
		AuthorMode: string(prAuthorModeUser),
		ExpiresAt:  now.Add(time.Minute).Unix(),
	}

	token, err := signPRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), claims)
	require.NoError(t, err, "signPRAuthResumeToken should sign valid claims")

	parsed, err := parsePRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), token, now)
	require.NoError(t, err, "parsePRAuthResumeToken should accept a valid token")
	require.Equal(t, claims.SessionID, parsed.SessionID, "parsed token should preserve the session id")
	require.Nil(t, parsed.ChangesetID, "a token without a changeset claim should parse without a binding")

	changesetID := uuid.New()
	claims.ChangesetID = &changesetID
	boundToken, err := signPRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), claims)
	require.NoError(t, err, "signPRAuthResumeToken should sign claims bound to a changeset")
	parsed, err = parsePRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), boundToken, now)
	require.NoError(t, err, "parsePRAuthResumeToken should accept a changeset-bound token")
	require.Equal(t, &changesetID, parsed.ChangesetID, "parsed token should preserve the changeset claim")

	_, err = signPRAuthResumeToken(nil, claims)
	require.Error(t, err, "signPRAuthResumeToken should reject missing signing keys")

	_, err = parsePRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), "invalid", now)
	require.Error(t, err, "parsePRAuthResumeToken should reject malformed tokens")

	_, err = parsePRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), token+"x", now)
	require.Error(t, err, "parsePRAuthResumeToken should reject bad signatures")

	expiredToken, err := signPRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), prAuthResumeClaims{
		SessionID:  uuid.New(),
		UserID:     uuid.New(),
		OrgID:      uuid.New(),
		AuthorMode: string(prAuthorModeUser),
		ExpiresAt:  now.Add(-time.Hour).Unix(),
	})
	require.NoError(t, err, "signPRAuthResumeToken should sign expired claims for parse-time validation")

	_, err = parsePRAuthResumeToken([]byte("test-signing-key-32bytes-minimum-length"), expiredToken, now)
	require.Error(t, err, "parsePRAuthResumeToken should reject expired tokens")
}

func TestClearCookieAndIsSecureRequest(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "https://app.143.dev/callback", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rr := httptest.NewRecorder()

	clearCookie(rr, req, "github_pr_resume_state")

	result := rr.Result()
	require.True(t, isSecureRequest(req), "isSecureRequest should treat https and forwarded https requests as secure")
	require.Len(t, result.Cookies(), 1, "clearCookie should emit one clearing cookie")
	require.Equal(t, -1, result.Cookies()[0].MaxAge, "clearCookie should expire the cookie immediately")
	require.True(t, result.Cookies()[0].Secure, "clearCookie should preserve secure semantics for secure requests")

	require.False(t, isSecureRequest(nil), "isSecureRequest should treat nil requests as insecure")
}

func TestResumeChangesetMatches(t *testing.T) {
	t.Parallel()

	split := models.SessionChangeset{ID: uuid.New()}
	otherSplit := models.SessionChangeset{ID: uuid.New()}
	primary := models.SessionChangeset{ID: uuid.New(), IsPrimary: true}
	promotedPrimary := models.SessionChangeset{ID: uuid.New(), IsPrimary: true}

	tests := []struct {
		name    string
		claimed *uuid.UUID
		target  *models.SessionChangeset
		want    bool
	}{
		{name: "unbound token on an action without a changeset", claimed: nil, target: nil, want: true},
		{name: "unbound legacy token on the primary", claimed: nil, target: &primary, want: false},
		{name: "unbound legacy token on a split", claimed: nil, target: &split, want: false},
		{name: "primary token on the same primary", claimed: &primary.ID, target: &primary, want: true},
		{name: "primary token after another changeset was promoted", claimed: &primary.ID, target: &promotedPrimary, want: false},
		{name: "split token on the same split", claimed: &split.ID, target: &split, want: true},
		{name: "split token on another split", claimed: &split.ID, target: &otherSplit, want: false},
		{name: "split token on the primary", claimed: &split.ID, target: &primary, want: false},
		{name: "split token on an action without a changeset", claimed: &split.ID, target: nil, want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, resumeChangesetMatches(tt.claimed, tt.target), "resumeChangesetMatches should only accept a replay on the pull request the token is bound to")
		})
	}
}

func TestSessionHandler_RequirePRAuthOrIntercept_BindsResumeToChangeset(t *testing.T) {
	t.Parallel()

	const signingKey = "test-signing-key-32bytes-minimum-length"
	orgID := uuid.New()
	userID := uuid.New()
	sessionID := uuid.New()
	split := models.SessionChangeset{ID: uuid.New(), SessionID: sessionID}
	otherSplit := models.SessionChangeset{ID: uuid.New(), SessionID: sessionID}
	primary := models.SessionChangeset{ID: uuid.New(), SessionID: sessionID, IsPrimary: true}
	promotedPrimary := models.SessionChangeset{ID: uuid.New(), SessionID: sessionID, IsPrimary: true}

	signResume := func(t *testing.T, changesetID *uuid.UUID) string {
		t.Helper()
		token, err := signPRAuthResumeToken([]byte(signingKey), prAuthResumeClaims{
			SessionID:   sessionID,
			UserID:      userID,
			OrgID:       orgID,
			AuthorMode:  string(prAuthorModeUser),
			Action:      string(prAuthActionPushChanges),
			ChangesetID: changesetID,
			ExpiresAt:   time.Now().Add(time.Minute).Unix(),
		})
		require.NoError(t, err, "resume token should sign")
		return token
	}

	tests := []struct {
		name          string
		hasCredential bool
		resumeBinding *uuid.UUID
		resume        bool
		target        *models.SessionChangeset
		wantProceed   bool
		wantCode      string
		wantClaim     *uuid.UUID
	}{
		{name: "split-bound replay on the same split proceeds", hasCredential: true, resume: true, resumeBinding: &split.ID, target: &split, wantProceed: true},
		{name: "split-bound replay on the primary is rejected", hasCredential: true, resume: true, resumeBinding: &split.ID, target: &primary, wantCode: "PR_RESUME_EXPIRED"},
		{name: "split-bound replay on another split is rejected", hasCredential: true, resume: true, resumeBinding: &split.ID, target: &otherSplit, wantCode: "PR_RESUME_EXPIRED"},
		{name: "primary-bound replay on the same primary proceeds", hasCredential: true, resume: true, resumeBinding: &primary.ID, target: &primary, wantProceed: true},
		{name: "primary-bound replay after another changeset was promoted is rejected", hasCredential: true, resume: true, resumeBinding: &primary.ID, target: &promotedPrimary, wantCode: "PR_RESUME_EXPIRED"},
		{name: "unbound legacy replay on the primary is rejected", hasCredential: true, resume: true, target: &primary, wantCode: "PR_RESUME_EXPIRED"},
		{name: "unbound legacy replay on a split is rejected", hasCredential: true, resume: true, target: &split, wantCode: "PR_RESUME_EXPIRED"},
		{name: "unbound replay on an action without a changeset proceeds", hasCredential: true, resume: true, wantProceed: true},
		{name: "intercept for a split signs its changeset", target: &split, wantCode: "GITHUB_PR_AUTHORSHIP_REQUIRED", wantClaim: &split.ID},
		{name: "intercept for the primary signs its changeset", target: &primary, wantCode: "GITHUB_PR_AUTHORSHIP_REQUIRED", wantClaim: &primary.ID},
		{name: "intercept for an action without a changeset signs none", wantCode: "GITHUB_PR_AUTHORSHIP_REQUIRED"},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := &SessionHandler{
				prAuthSigningKey: []byte(signingKey),
				prAuthChecker: &stubSessionPRAuthCredentialChecker{
					hasValidCredentialFunc: func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
						return tt.hasCredential, nil
					},
				},
			}
			resumeToken := ""
			if tt.resume {
				resumeToken = signResume(t, tt.resumeBinding)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID.String()+"/pr/push", nil)
			req = req.WithContext(middleware.WithUser(req.Context(), &models.User{ID: userID, OrgID: orgID}))
			rr := httptest.NewRecorder()

			proceed := handler.requirePRAuthOrIntercept(rr, req, prAuthInterceptParams{
				SessionID:            sessionID,
				OrgID:                orgID,
				Session:              &models.Session{ID: sessionID, OrgID: orgID, TriggeredByUserID: &userID},
				OrgSettings:          models.OrgSettings{PRAuthorship: models.PRAuthorshipUserPreferred},
				AuthorMode:           prAuthorModeUser,
				ResumeToken:          resumeToken,
				Action:               prAuthActionPushChanges,
				ActionDescription:    "push these changes",
				ResumeExpiredMessage: "resume expired",
				Changeset:            tt.target,
			})

			require.Equal(t, tt.wantProceed, proceed, "requirePRAuthOrIntercept should only let a replay through on the pull request its token is bound to")
			if tt.wantProceed {
				return
			}
			require.Equal(t, http.StatusConflict, rr.Code, "a rejected replay or an auth intercept should return 409")
			var resp models.ErrorResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), "error response should decode")
			require.Equal(t, tt.wantCode, resp.Error.Code, "error code should say whether the replay was rejected or auth is needed")
			if tt.wantCode != "GITHUB_PR_AUTHORSHIP_REQUIRED" {
				return
			}
			details, ok := resp.Error.Details.(map[string]any)
			require.True(t, ok, "auth intercept should include details")
			token, ok := details["resume_token"].(string)
			require.True(t, ok, "auth intercept should include a resume token")
			claims, err := parsePRAuthResumeToken([]byte(signingKey), token, time.Now())
			require.NoError(t, err, "issued resume token should parse")
			require.Equal(t, tt.wantClaim, claims.ChangesetID, "issued resume token should bind the target changeset, primary included")
		})
	}
}
