package db

import (
	"context"
	"regexp"
	"testing"

	"github.com/google/uuid"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/stretchr/testify/require"
)

func TestSizeLimitOverrideAllowedForPublicationHoldsPolicyLock(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewConn()
	require.NoError(t, err)
	defer func() { _ = mock.Close(context.Background()) }()
	orgID := uuid.New()

	// The shared lock must use the key policy saves take exclusively, so a save
	// waits for a waiver-dependent send and a send waits for a committed save.
	mock.ExpectExec(regexp.QuoteMeta(`SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`)).
		WithArgs(codeReviewPolicyLockKey(orgID)).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery(`FROM code_review_policies`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}))

	allowed, err := NewCodeReviewStore(mock).SizeLimitOverrideAllowedForPublication(context.Background(), orgID)
	require.NoError(t, err, "an org without a policy uses the default")
	require.False(t, allowed, "the default policy doesn't allow size limit overrides")
	require.NoError(t, mock.ExpectationsWereMet(), "the policy must be read after the shared lock is held")
	require.Equal(t, "code_review_policy:"+orgID.String(), codeReviewPolicyLockKey(orgID), "the key must stay compatible with running workers")
}
