package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Fleet admission and the Codex credential budget must count the same
// in-flight reviews, or one could admit work the other considers running.
func TestCodeReviewAdmissionSharesCommitments(t *testing.T) {
	t.Parallel()
	require.True(t, strings.Contains(codeReviewSandboxAdmissionSQL, "commitments AS ("+codeReviewCommitmentsSQL+"), cold AS ("),
		"fleet admission should embed the shared commitment definition verbatim")
}
