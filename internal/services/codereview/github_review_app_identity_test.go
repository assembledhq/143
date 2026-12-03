package codereview

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/stretchr/testify/require"
)

type reviewIdentityTokenFixture struct {
	tokenStub
	lookup func(context.Context, int64) (ghservice.InstallationDetails, error)
}

func (f *reviewIdentityTokenFixture) GetInstallationDetails(ctx context.Context, installationID int64) (ghservice.InstallationDetails, error) {
	return f.lookup(ctx, installationID)
}

func reviewIdentityFixture(login string, appID int64) githubReviewListItem {
	return githubReviewListItem{
		User: githubReviewAuthor{Type: "Bot", Login: login},
		App:  githubAppIdentity{ID: appID},
	}
}

func TestReviewAppIdentityCacheScopesVerifiedInstallation(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	submitter := NewGitHubSubmitter(&reviewIdentityTokenFixture{
		lookup: func(_ context.Context, id int64) (ghservice.InstallationDetails, error) {
			calls.Add(1)
			slug := "reviewer"
			if id == 20 {
				slug = "other-installation"
			}
			return ghservice.InstallationDetails{ID: id, AppID: 143, AppSlug: slug}, nil
		},
	})

	tests := []struct {
		installID int64
		login     string
		appID     int64
		owned     bool
		count     int32
	}{
		{installID: 10, login: "reviewer[bot]", owned: true, count: 1},
		{installID: 10, login: "reviewer[bot]", owned: true, count: 1},
		{installID: 10, login: "unrelated[bot]", count: 1},
		{installID: 10, login: "reviewer[bot]", appID: 999, count: 1},
		{installID: 20, login: "reviewer[bot]", count: 2},
		{installID: 20, login: "other-installation[bot]", owned: true, count: 2},
		{installID: 30, login: "reviewer[bot]", appID: 143, owned: true, count: 2},
	}
	for _, tt := range tests {
		owned, err := submitter.ownsReview(t.Context(), tt.installID, reviewIdentityFixture(tt.login, tt.appID))
		require.NoError(t, err, "a verified identity lookup should succeed")
		require.Equal(t, tt.owned, owned, "the cached identity must stay installation scoped and never replace an explicit App ID")
		require.Equal(t, tt.count, calls.Load(), "remote lookups should occur only for previously unverified installations")
	}

	configured := NewGitHubSubmitter(&reviewIdentityTokenFixture{lookup: func(_ context.Context, _ int64) (ghservice.InstallationDetails, error) {
		return ghservice.InstallationDetails{}, errors.New("unexpected lookup with configured slug")
	}}, WithGitHubSubmitterAppSlug("configured"))
	owned, err := configured.ownsReview(t.Context(), 10, reviewIdentityFixture("configured[bot]", 0))
	require.NoError(t, err, "the configured slug should bypass the installation cache")
	require.True(t, owned, "the known bot login still proves ownership")
}

func TestReviewAppIdentityCacheNeverRetainsLookupFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		details ghservice.InstallationDetails
		err     error
	}{
		{name: "provider error", err: errors.New("temporary provider error")},
		{name: "wrong installation", details: ghservice.InstallationDetails{ID: 20, AppID: 143, AppSlug: "reviewer"}},
		{name: "wrong app", details: ghservice.InstallationDetails{ID: 10, AppID: 999, AppSlug: "reviewer"}},
		{name: "blank slug", details: ghservice.InstallationDetails{ID: 10, AppID: 143, AppSlug: "  "}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			submitter := NewGitHubSubmitter(&reviewIdentityTokenFixture{
				lookup: func(_ context.Context, id int64) (ghservice.InstallationDetails, error) {
					if calls.Add(1) == 1 {
						return tt.details, tt.err
					}
					return ghservice.InstallationDetails{ID: id, AppID: 143, AppSlug: "reviewer"}, nil
				},
			})
			review := reviewIdentityFixture("reviewer[bot]", 0)
			owned, err := submitter.ownsReview(t.Context(), 10, review)
			require.Error(t, err, "unverified installation details must fail closed")
			require.False(t, owned, "ownership may not follow an error or mismatched installation identity")
			owned, err = submitter.ownsReview(t.Context(), 10, review)
			require.NoError(t, err, "retry should fetch corrected identity rather than caching the failure")
			require.True(t, owned, "independently verified identity should authorize the bot")
			require.Equal(t, int32(2), calls.Load(), "only successful identity proofs should be cached")
		})
	}
}

func TestReviewAppIdentityCacheExpiresAndBoundsStorage(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var appID atomic.Int64
	appID.Store(143)
	submitter := NewGitHubSubmitter(&reviewIdentityTokenFixture{
		lookup: func(_ context.Context, id int64) (ghservice.InstallationDetails, error) {
			calls.Add(1)
			return ghservice.InstallationDetails{ID: id, AppID: appID.Load(), AppSlug: "reviewer"}, nil
		},
	})
	review := reviewIdentityFixture("reviewer[bot]", 0)
	for id := int64(1); id <= reviewAppIdentityCapacity; id++ {
		owned, err := submitter.ownsReview(t.Context(), id, review)
		require.NoError(t, err, "verify independent installations")
		require.True(t, owned, "the verified bot owns the review")
	}
	cache := &submitter.reviewAppIdentities
	cache.mu.Lock()
	cache.entries[1] = reviewAppIdentity{slug: "reviewer", expiresAt: time.Now().Add(10 * time.Second)}
	cache.mu.Unlock()
	owned, err := submitter.ownsReview(t.Context(), reviewAppIdentityCapacity+1, review)
	require.NoError(t, err, "verify one more installation")
	require.True(t, owned, "new installations remain eligible after reaching the cache limit")
	cache.mu.Lock()
	length, evicted := len(cache.entries), cache.entries[1].slug == ""
	cache.entries[2] = reviewAppIdentity{slug: "reviewer", expiresAt: time.Now().Add(-time.Second)}
	cache.mu.Unlock()
	require.Equal(t, reviewAppIdentityCapacity, length, "cache must keep memory bounded")
	require.True(t, evicted, "make room by evicting the oldest verified installation")
	appID.Store(999)
	owned, err = submitter.ownsReview(t.Context(), 2, review)
	require.Error(t, err, "expired identity must be reverified following a changed App binding")
	require.False(t, owned, "expired identity cannot authorize the old bot")
	require.Equal(t, int32(reviewAppIdentityCapacity+2), calls.Load(), "the expired entry must require another remote lookup")
}

func TestReviewAppIdentityCacheSharesMissAcrossCanceledCaller(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	first := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	submitter := NewGitHubSubmitter(&reviewIdentityTokenFixture{
		lookup: func(ctx context.Context, id int64) (ghservice.InstallationDetails, error) {
			if calls.Add(1) == 1 {
				close(first)
			}
			select {
			case <-release:
				return ghservice.InstallationDetails{ID: id, AppID: 143, AppSlug: "reviewer"}, nil
			case <-ctx.Done():
				return ghservice.InstallationDetails{}, ctx.Err()
			}
		},
	})
	review := reviewIdentityFixture("reviewer[bot]", 0)
	lookupContext, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	leaderContext, cancelLeader := context.WithCancel(lookupContext)
	defer cancelLeader()
	leader := make(chan error, 1)
	go func() {
		_, err := submitter.ownsReview(leaderContext, 10, review)
		leader <- err
	}()
	select {
	case <-first:
	case <-lookupContext.Done():
		t.Fatal("the shared installation lookup must start")
	}
	cancelLeader()
	select {
	case err := <-leader:
		require.ErrorIs(t, err, context.Canceled, "the initiating caller can cancel without waiting for the remote lookup")
	case <-lookupContext.Done():
		t.Fatal("the canceled caller must not block on the shared lookup")
	}
	releaseOnce.Do(func() { close(release) })
	owned, err := submitter.ownsReview(lookupContext, 10, review)
	require.NoError(t, err, "a subsequent caller should join the in-flight lookup or read its cached result")
	require.True(t, owned, "cancellation must not poison valid shared identity")
	require.Equal(t, int32(1), calls.Load(), "only one installation request should be sent")
}
