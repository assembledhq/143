package codereview

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	ghservice "github.com/assembledhq/143/internal/services/github"
	"golang.org/x/sync/singleflight"
)

const (
	reviewAppIdentityTTL           = time.Minute
	reviewAppIdentityCapacity      = 256
	reviewAppIdentityLookupTimeout = 15 * time.Second
)

type reviewAppIdentity struct {
	slug      string
	expiresAt time.Time
}

// A submitter is bound to one configured App and token provider. Installation
// IDs keep independent installations separate even when their App is shared.
type reviewAppIdentityCache struct {
	mu      sync.Mutex
	entries map[int64]reviewAppIdentity
	loads   singleflight.Group
}

func (s *GitHubSubmitter) verifiedReviewAppSlug(ctx context.Context, installationID int64) (string, error) {
	provider, ok := s.tokens.(interface {
		GetInstallationDetails(context.Context, int64) (ghservice.InstallationDetails, error)
	})
	if !ok || s.appID <= 0 || installationID <= 0 {
		return "", errors.New("GitHub App identity unavailable for review ownership")
	}
	cache := &s.reviewAppIdentities
	if slug := cache.get(installationID); slug != "" {
		return slug, nil
	}

	pending := cache.loads.DoChan(strconv.FormatInt(installationID, 10), func() (any, error) {
		if slug := cache.get(installationID); slug != "" {
			return slug, nil
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewAppIdentityLookupTimeout)
		defer cancel()
		installation, err := provider.GetInstallationDetails(lookupCtx, installationID)
		if err != nil {
			return "", fmt.Errorf("read GitHub App identity for review ownership: %w", err)
		}
		if err := lookupCtx.Err(); err != nil {
			return "", fmt.Errorf("read GitHub App identity for review ownership: %w", err)
		}
		slug := strings.TrimSpace(installation.AppSlug)
		if installation.ID != installationID || installation.AppID != s.appID || slug == "" {
			return "", errors.New("GitHub installation does not confirm the review App identity")
		}
		cache.store(installationID, slug)
		return slug, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-pending:
		if result.Err != nil {
			return "", result.Err
		}
		return result.Val.(string), nil
	}
}

func (c *reviewAppIdentityCache) get(installationID int64) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[installationID]
	if !ok {
		return ""
	}
	if !time.Now().Before(entry.expiresAt) {
		delete(c.entries, installationID)
		return ""
	}
	return entry.slug
}

func (c *reviewAppIdentityCache) store(installationID int64, slug string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[int64]reviewAppIdentity)
	}
	if len(c.entries) >= reviewAppIdentityCapacity {
		var oldestID int64
		var oldestExpiry time.Time
		for id, entry := range c.entries {
			if oldestExpiry.IsZero() || entry.expiresAt.Before(oldestExpiry) {
				oldestID, oldestExpiry = id, entry.expiresAt
			}
		}
		delete(c.entries, oldestID)
	}
	c.entries[installationID] = reviewAppIdentity{slug: slug, expiresAt: time.Now().Add(reviewAppIdentityTTL)}
}
