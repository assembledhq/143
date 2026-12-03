package github

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"

	"github.com/assembledhq/143/internal/services/github/ratelimit"
	githubtelemetry "github.com/assembledhq/143/internal/services/github/telemetry"
)

type Service struct {
	logger       zerolog.Logger
	appID        int64
	privateKey   *rsa.PrivateKey
	httpClient   *http.Client
	apiBaseURL   string
	cache        map[int64]*cachedToken
	sandboxCache map[sandboxTokenCacheKey]*cachedToken
	mu           sync.RWMutex
	tokenGroup   singleflight.Group
	// Tests can isolate credential correlation without replacing shared state.
	credentialRegistry *githubtelemetry.CredentialRegistry
}

// SetRateLimitController wires the shared installation controller into all
// GitHub App service requests without changing their existing deadlines.
func (s *Service) SetRateLimitController(controller *ratelimit.Controller, logger zerolog.Logger) {
	if s == nil {
		return
	}
	s.logger = logger
	s.httpClient = githubtelemetry.NewControlledHTTPClient(10*time.Second, logger, controller, "github_service")
}

const sharedTokenRequestTimeout = 15 * time.Second

type sandboxTokenCacheKey struct {
	InstallationID int64
	RepositoryID   int64
	Action         string
}

type installationTokenRequest struct {
	RepositoryIDs []int64           `json:"repository_ids"`
	Permissions   map[string]string `json:"permissions"`
}

type InstallationPermissions struct {
	Members      string `json:"members"`
	Issues       string `json:"issues"`
	PullRequests string `json:"pull_requests"`
	Statuses     string `json:"statuses"`
}

type InstallationDetails struct {
	ID      int64  `json:"id"`
	AppID   int64  `json:"app_id"`
	AppSlug string `json:"app_slug"`
	Account struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"account"`
	Permissions InstallationPermissions `json:"permissions"`
}

type OrgMember struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

type cachedToken struct {
	Token     string
	ExpiresAt time.Time
}

func (s *Service) installationIDForToken(token string) (int64, bool) {
	if s == nil || token == "" {
		return 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for installationID, cached := range s.cache {
		if cached != nil && cached.Token == token {
			return installationID, true
		}
	}
	for key, cached := range s.sandboxCache {
		if cached != nil && cached.Token == token {
			return key.InstallationID, true
		}
	}
	return 0, false
}

func NewService(appID int64, privateKeyPEM string, loggers ...zerolog.Logger) (*Service, error) {
	// Env vars often encode newlines as literal "\n"; convert to real newlines
	// so PEM parsing succeeds.
	privateKeyPEM = strings.ReplaceAll(privateKeyPEM, `\n`, "\n")
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	logger := zerolog.Nop()
	if len(loggers) > 0 {
		logger = loggers[0]
	}
	return &Service{
		logger:       logger,
		appID:        appID,
		privateKey:   key,
		httpClient:   githubtelemetry.NewHTTPClient(10*time.Second, logger),
		apiBaseURL:   "https://api.github.com",
		cache:        make(map[int64]*cachedToken),
		sandboxCache: make(map[sandboxTokenCacheKey]*cachedToken),
	}, nil
}

// SetBaseURL overrides the GitHub API base URL (for testing).
func (s *Service) SetBaseURL(url string) {
	s.apiBaseURL = url
}

// GitHubAppID identifies comments and other outputs authored by this app.
func (s *Service) GitHubAppID() int64 {
	if s == nil {
		return 0
	}
	return s.appID
}

func (s *Service) GetInstallationToken(ctx context.Context, installationID int64) (string, error) {
	if token, ok := s.cachedInstallationToken(installationID); ok {
		s.recordTokenCacheHit(ctx, installationID, "installation_token")
		return token, nil
	}

	result := s.tokenGroup.DoChan(fmt.Sprintf("installation:%d", installationID), func() (any, error) {
		if token, ok := s.cachedInstallationToken(installationID); ok {
			s.recordTokenCacheHit(ctx, installationID, "installation_token")
			return token, nil
		}

		requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedTokenRequestTimeout)
		defer cancel()
		jwtToken, err := s.generateJWT()
		if err != nil {
			return "", err
		}

		token, expiresAt, err := s.exchangeForInstallationToken(requestCtx, jwtToken, installationID)
		if err != nil {
			return "", err
		}

		s.mu.Lock()
		s.cache[installationID] = &cachedToken{Token: token, ExpiresAt: expiresAt}
		s.mu.Unlock()

		return token, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case completed := <-result:
		if completed.Err != nil {
			return "", completed.Err
		}
		return completed.Val.(string), nil
	}
}

func (s *Service) cachedInstallationToken(installationID int64) (string, bool) {
	s.mu.RLock()
	cached, ok := s.cache[installationID]
	s.mu.RUnlock()
	if ok && time.Now().Add(5*time.Minute).Before(cached.ExpiresAt) {
		return cached.Token, true
	}
	return "", false
}

// GetSandboxInstallationToken returns a repository-bound installation token
// with only the permissions required for the requested sandbox operation.
// In particular, neither profile grants pull_requests:write, so agents cannot
// bypass the server-owned publication workflow by opening a PR directly.
func (s *Service) GetSandboxInstallationToken(ctx context.Context, installationID, repositoryID int64, action string) (string, error) {
	if installationID <= 0 {
		return "", errors.New("sandbox installation ID must be positive")
	}
	if repositoryID <= 0 {
		return "", errors.New("sandbox repository ID must be positive")
	}

	permissions := map[string]string{}
	switch action {
	case "push":
		permissions["contents"] = "write"
		// GitHub requires this separate permission when a pushed commit adds
		// or modifies files under .github/workflows. The App already requests
		// it during installation; include it in the narrowed token without
		// granting any pull-request write authority.
		permissions["workflows"] = "write"
	case "api":
		permissions["contents"] = "read"
		permissions["pull_requests"] = "read"
	default:
		return "", fmt.Errorf("unsupported sandbox GitHub action %q", action)
	}

	key := sandboxTokenCacheKey{InstallationID: installationID, RepositoryID: repositoryID, Action: action}
	if token, ok := s.cachedSandboxInstallationToken(key); ok {
		s.recordTokenCacheHit(ctx, installationID, "sandbox_token")
		return token, nil
	}

	result := s.tokenGroup.DoChan(fmt.Sprintf("sandbox:%d:%d:%s", installationID, repositoryID, action), func() (any, error) {
		if token, ok := s.cachedSandboxInstallationToken(key); ok {
			s.recordTokenCacheHit(ctx, installationID, "sandbox_token")
			return token, nil
		}

		requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedTokenRequestTimeout)
		defer cancel()
		jwtToken, err := s.generateJWT()
		if err != nil {
			return "", err
		}
		token, expiresAt, err := s.exchangeForScopedInstallationToken(requestCtx, jwtToken, installationID, installationTokenRequest{
			RepositoryIDs: []int64{repositoryID},
			Permissions:   permissions,
		})
		if err != nil {
			return "", err
		}

		s.mu.Lock()
		if s.sandboxCache == nil {
			s.sandboxCache = make(map[sandboxTokenCacheKey]*cachedToken)
		}
		s.sandboxCache[key] = &cachedToken{Token: token, ExpiresAt: expiresAt}
		s.mu.Unlock()
		return token, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case completed := <-result:
		if completed.Err != nil {
			return "", completed.Err
		}
		return completed.Val.(string), nil
	}
}

func (s *Service) cachedSandboxInstallationToken(key sandboxTokenCacheKey) (string, bool) {
	s.mu.RLock()
	cached, ok := s.sandboxCache[key]
	s.mu.RUnlock()
	if ok && time.Now().Add(5*time.Minute).Before(cached.ExpiresAt) {
		return cached.Token, true
	}
	return "", false
}

func (s *Service) generateJWT() (string, error) {
	now := time.Now()
	claims := jwt.MapClaims{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(10 * time.Minute).Unix(),
		"iss": s.appID,
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	return token.SignedString(s.privateKey)
}

func (s *Service) exchangeForInstallationToken(ctx context.Context, jwtToken string, installationID int64) (string, time.Time, error) {
	return s.exchangeForInstallationTokenRequest(ctx, jwtToken, installationID, nil)
}

func (s *Service) exchangeForScopedInstallationToken(ctx context.Context, jwtToken string, installationID int64, tokenRequest installationTokenRequest) (string, time.Time, error) {
	return s.exchangeForInstallationTokenRequest(ctx, jwtToken, installationID, &tokenRequest)
}

func (s *Service) exchangeForInstallationTokenRequest(ctx context.Context, jwtToken string, installationID int64, tokenRequest *installationTokenRequest) (string, time.Time, error) {
	metadata, _ := githubtelemetry.RequestMetadataFromContext(ctx)
	metadata.Kind = githubtelemetry.RequestKindAPI
	metadata.AuthType = githubtelemetry.AuthTypeAppJWT
	metadata.InstallationID = installationID
	ctx = githubtelemetry.WithRequestMetadata(ctx, metadata)
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installationID)
	url := s.apiURL(path)
	var body io.Reader
	if tokenRequest != nil {
		encoded, err := json.Marshal(tokenRequest)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("encode installation token request: %w", err)
		}
		body = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodPost, url, body)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	if tokenRequest != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.httpClient.Do(req) // #nosec G704 -- URL is GitHub API endpoint from config
	if err != nil {
		return "", time.Time{}, fmt.Errorf("request installation token: %w", NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return "", time.Time{}, newGitHubAPIResponseError(req.Context(), http.MethodPost, path, resp)
	}

	var result struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := decodeGitHubJSONResponse(req.Context(), http.MethodPost, path, resp, &result); err != nil {
		return "", time.Time{}, fmt.Errorf("decode response: %w", err)
	}
	s.recordIssuedCredential(req.Context(), installationID, tokenRequest, result.Token, result.ExpiresAt)

	return result.Token, result.ExpiresAt, nil
}

func (s *Service) recordIssuedCredential(ctx context.Context, installationID int64, tokenRequest *installationTokenRequest, token string, expiresAt time.Time) {
	profile := githubtelemetry.CredentialProfileInstallation
	repository := ""
	if tokenRequest != nil {
		profile = githubtelemetry.CredentialProfileSandboxAPI
		if tokenRequest.Permissions["contents"] == "write" {
			profile = githubtelemetry.CredentialProfileSandboxPush
		}
		metadata, _ := githubtelemetry.RequestMetadataFromContext(ctx)
		repository = metadata.Repository
	}
	registry := s.credentialRegistry
	if registry == nil {
		registry = githubtelemetry.DefaultCredentialRegistry()
	}
	credential, known := registry.Register(token, githubtelemetry.CredentialRegistration{
		Profile: profile, AppID: s.appID, InstallationID: installationID,
		Repository: repository, IssuedAt: time.Now().UTC(), ExpiresAt: expiresAt,
	})
	event := s.logger.Info().
		Int64("github_token_app_id", s.appID).
		Int64("github_token_installation_id", installationID).
		Str("github_token_profile", string(profile)).
		Bool("github_token_generation_known", known)
	if known {
		event = event.Str("github_token_generation_id", credential.GenerationID).
			Str("github_token_issued_at", credential.IssuedAt.UTC().Format(time.RFC3339Nano)).
			Str("github_token_expires_at", credential.ExpiresAt.UTC().Format(time.RFC3339Nano))
		if credential.Repository != "" {
			event = event.Str("github_token_repository", credential.Repository)
		}
	}
	event.Msg("github installation token issued")
}

func (s *Service) GetInstallationDetails(ctx context.Context, installationID int64) (InstallationDetails, error) {
	metadata, _ := githubtelemetry.RequestMetadataFromContext(ctx)
	metadata.Kind = githubtelemetry.RequestKindAPI
	metadata.AuthType = githubtelemetry.AuthTypeAppJWT
	metadata.InstallationID = installationID
	ctx = githubtelemetry.WithRequestMetadata(ctx, metadata)
	jwtToken, err := s.generateJWT()
	if err != nil {
		return InstallationDetails{}, err
	}
	path := fmt.Sprintf("/app/installations/%d", installationID)
	req, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, s.apiURL(path), nil)
	if err != nil {
		return InstallationDetails{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := s.httpClient.Do(req) // #nosec G704 -- URL is GitHub API endpoint from config
	if err != nil {
		return InstallationDetails{}, fmt.Errorf("request installation details: %w", NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return InstallationDetails{}, newGitHubAPIResponseError(req.Context(), http.MethodGet, path, resp)
	}
	var result InstallationDetails
	if err := decodeGitHubJSONResponse(req.Context(), http.MethodGet, path, resp, &result); err != nil {
		return InstallationDetails{}, fmt.Errorf("decode installation details: %w", err)
	}
	return result, nil
}

func (s *Service) ListOrgMembers(ctx context.Context, installationID int64, orgLogin string) ([]OrgMember, error) {
	ctx = githubtelemetry.WithInstallationRequestMetadata(ctx, installationID, "org_members")
	token, err := s.GetInstallationToken(ctx, installationID)
	if err != nil {
		return nil, err
	}
	var members []OrgMember
	nextPath := fmt.Sprintf("/orgs/%s/members?per_page=100", urlPathEscape(orgLogin))
	for nextPath != "" {
		req, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, s.apiURL(nextPath), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := s.httpClient.Do(req) // #nosec G704 -- URL is GitHub API endpoint from config
		if err != nil {
			return nil, fmt.Errorf("request org members: %w", NewGitHubRequestError(ctx, err))
		}
		body, readErr := io.ReadAll(resp.Body)
		var page []OrgMember
		var decodeErr error
		if readErr != nil {
			githubtelemetry.ObserveJSONResponse(req.Context(), readErr)
		} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			decodeErr = githubtelemetry.ValidateJSONResponse(req.Context(), body, &page)
		} else {
			decodeErr = githubtelemetry.ValidateJSONResponse(req.Context(), body, nil)
		}
		closeErr := resp.Body.Close()
		if readErr != nil {
			responseReadErr := error(NewGitHubResponseReadError(ctx, http.MethodGet, nextPath, resp, body, readErr))
			if closeErr != nil {
				responseReadErr = errors.Join(responseReadErr, fmt.Errorf("close org members response: %w", closeErr))
			}
			return nil, fmt.Errorf("read org members response: %w", responseReadErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close org members response: %w", closeErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &GitHubAPIError{Method: http.MethodGet, Path: nextPath, StatusCode: resp.StatusCode, Body: body, Header: resp.Header.Clone()}
		}
		if decodeErr != nil {
			return nil, fmt.Errorf("decode org members: %w", decodeErr)
		}
		members = append(members, page...)
		nextPath = parseNextGitHubPath(resp.Header.Get("Link"))
	}
	return members, nil
}

func (s *Service) IsActiveOrgMember(ctx context.Context, installationID int64, orgLogin, username string) (bool, error) {
	ctx = githubtelemetry.WithInstallationRequestMetadata(ctx, installationID, "org_membership")
	token, err := s.GetInstallationToken(ctx, installationID)
	if err != nil {
		return false, err
	}
	path := fmt.Sprintf("/orgs/%s/memberships/%s", urlPathEscape(orgLogin), urlPathEscape(username))
	req, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, s.apiURL(path), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.httpClient.Do(req) // #nosec G704 -- URL is GitHub API endpoint from config
	if err != nil {
		return false, fmt.Errorf("request org membership: %w", NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, newGitHubAPIResponseError(req.Context(), http.MethodGet, path, resp)
	}
	var result struct {
		State string `json:"state"`
	}
	if err := decodeGitHubJSONResponse(req.Context(), http.MethodGet, path, resp, &result); err != nil {
		return false, fmt.Errorf("decode org membership: %w", err)
	}
	return result.State == "active", nil
}

// IsActiveTeamMember reports whether username is an active member of the
// named GitHub organization team. A missing team or membership is a normal
// negative result; authorization and provider failures are returned so
// approval callers can fail closed and retry.
func (s *Service) IsActiveTeamMember(ctx context.Context, installationID int64, orgLogin, teamSlug, username string) (bool, error) {
	ctx = githubtelemetry.WithInstallationRequestMetadata(ctx, installationID, "team_membership")
	token, err := s.GetInstallationToken(ctx, installationID)
	if err != nil {
		return false, err
	}
	path := fmt.Sprintf("/orgs/%s/teams/%s/memberships/%s", urlPathEscape(orgLogin), urlPathEscape(teamSlug), urlPathEscape(username))
	req, err := http.NewRequestWithContext(githubtelemetry.WithJSONResponseObservation(ctx), http.MethodGet, s.apiURL(path), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.httpClient.Do(req) // #nosec G704 -- URL is GitHub API endpoint from config
	if err != nil {
		return false, fmt.Errorf("request team membership: %w", NewGitHubRequestError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, newGitHubAPIResponseError(req.Context(), http.MethodGet, path, resp)
	}
	var result struct {
		State string `json:"state"`
	}
	if err := decodeGitHubJSONResponse(req.Context(), http.MethodGet, path, resp, &result); err != nil {
		return false, fmt.Errorf("decode team membership: %w", err)
	}
	return result.State == "active", nil
}

func newGitHubAPIResponseError(ctx context.Context, method, path string, resp *http.Response) error {
	body, readErr := io.ReadAll(resp.Body)
	var decodeErr error
	if readErr != nil {
		githubtelemetry.ObserveJSONResponse(ctx, readErr)
	} else {
		decodeErr = githubtelemetry.ValidateJSONResponse(ctx, body, nil)
	}
	apiErr := &GitHubAPIError{
		Method:     method,
		Path:       path,
		StatusCode: resp.StatusCode,
		Body:       body,
		Header:     resp.Header.Clone(),
	}
	if readErr != nil {
		return errors.Join(apiErr, NewGitHubResponseReadError(ctx, method, path, resp, body, readErr))
	}
	return errors.Join(apiErr, decodeErr)
}

func decodeGitHubJSONResponse(ctx context.Context, method, path string, resp *http.Response, target any) error {
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		githubtelemetry.ObserveJSONResponse(ctx, readErr)
		return NewGitHubResponseReadError(ctx, method, path, resp, body, readErr)
	}
	return githubtelemetry.ValidateJSONResponse(ctx, body, target)
}

func (s *Service) apiURL(path string) string {
	base := strings.TrimRight(s.apiBaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	return base + path
}

func urlPathEscape(value string) string {
	return url.PathEscape(value)
}

// parseNextGitHubPath extracts only the path+query portion of the "next" Link
// header URL. We strip the scheme and host so callers can prefix the
// configurable apiBaseURL rather than using the literal github.com URL.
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
		if idx := strings.Index(raw, "://"); idx >= 0 {
			afterScheme := raw[idx+3:]
			if slash := strings.Index(afterScheme, "/"); slash >= 0 {
				return afterScheme[slash:]
			}
		}
		if strings.HasPrefix(raw, "/") {
			return raw
		}
	}
	return ""
}

func (s *Service) recordTokenCacheHit(ctx context.Context, installationID int64, caller string) {
	ctx = githubtelemetry.WithInstallationRequestMetadata(ctx, installationID, caller)
	githubtelemetry.RecordLocalActivity(ctx, s.logger, "cache_hit", "/app/installations/:installation_id/access_tokens")
}
