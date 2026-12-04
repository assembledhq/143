package handlers

import (
	"errors"
	"net/http"

	"github.com/assembledhq/143/internal/db"
	"github.com/google/uuid"
)

func writePolicyWriteBusy(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, db.ErrCodeReviewPolicyWriteBusy) {
		return false
	}
	w.Header().Set("Retry-After", "2")
	writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_POLICY_WRITE_UNAVAILABLE",
		"A review publication or another policy change is using these settings. Retry your draft in a moment.", err)
	return true
}

func writePolicyInheritanceConflict(w http.ResponseWriter, r *http.Request, err error, readableRepository *uuid.UUID) bool {
	var conflict *db.CodeReviewPolicyInheritanceConflict
	if !errors.As(err, &conflict) {
		return false
	}
	issues := conflict.Repositories
	if readableRepository != nil {
		issues = make([]db.CodeReviewPolicyInheritanceIssue, 0)
		for _, issue := range conflict.Repositories {
			if issue.RepositoryID == *readableRepository {
				issues = append(issues, issue)
			}
		}
	}
	writeErrorWithDetails(w, r, http.StatusConflict, "CODE_REVIEW_POLICY_INHERITANCE_CONFLICT",
		"the organization policy would invalidate repository policies", map[string]any{"repositories": issues}, err)
	return true
}
