package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCodeReviewPolicyWriteErrors(t *testing.T) {
	t.Parallel()
	visible := db.CodeReviewPolicyInheritanceIssue{RepositoryID: uuid.New(), Field: "risk_policy"}
	hidden := db.CodeReviewPolicyInheritanceIssue{RepositoryID: uuid.New(), Field: "scheduling_policy"}
	conflict := &db.CodeReviewPolicyInheritanceConflict{Repositories: []db.CodeReviewPolicyInheritanceIssue{visible, hidden}}
	tests := []struct {
		name       string
		err        error
		scope      *uuid.UUID
		status     int
		code       string
		retryAfter string
		issues     []db.CodeReviewPolicyInheritanceIssue
	}{
		{name: "busy while a review is publishing", err: db.ErrCodeReviewPolicyWriteBusy, status: http.StatusServiceUnavailable, code: "CODE_REVIEW_POLICY_WRITE_UNAVAILABLE", retryAfter: "2"},
		{name: "organization administrator sees all affected repositories", err: conflict, status: http.StatusConflict, code: "CODE_REVIEW_POLICY_INHERITANCE_CONFLICT", issues: conflict.Repositories},
		{name: "internal agent sees only its repository", err: conflict, scope: &visible.RepositoryID, status: http.StatusConflict, code: "CODE_REVIEW_POLICY_INHERITANCE_CONFLICT", issues: []db.CodeReviewPolicyInheritanceIssue{visible}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPut, "/policy", nil)
			err := fmt.Errorf("save policy: %w", tt.err)
			require.True(t, writePolicyWriteBusy(w, r, err) || writePolicyInheritanceConflict(w, r, err, tt.scope),
				"policy writer errors must reach their shared HTTP response mapping")
			require.Equal(t, tt.status, w.Code, "return the appropriate conflict or retryable status")
			require.Equal(t, tt.retryAfter, w.Header().Get("Retry-After"), "only retryable contention returns a retry delay")
			var body struct {
				Error struct {
					Code    string
					Details struct {
						Repositories []db.CodeReviewPolicyInheritanceIssue
					}
				}
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "decode the policy error")
			require.Equal(t, tt.code, body.Error.Code, "return the stable policy error code")
			require.Equal(t, tt.issues, body.Error.Details.Repositories, "return affected repositories and fields visible to the caller")
		})
	}
}
