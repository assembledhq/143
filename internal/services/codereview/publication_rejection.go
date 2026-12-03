package codereview

import (
	"errors"
	"fmt"
	"net/http"

	ghservice "github.com/assembledhq/143/internal/services/github"
)

// ErrReviewPublicationRejected means GitHub rejected this attempt before the
// assessment's summary or approval was published. Earlier inline comments may
// exist and retain their dedupe markers. This says nothing about prior attempts.
var ErrReviewPublicationRejected = errors.New("review publication rejected before summary")

// ErrReviewPublicationNotAttempted identifies a failure before this call made
// any GitHub mutation. A later attempt cannot dismiss a previous ambiguous send.
var ErrReviewPublicationNotAttempted = errors.New("review publication failed before any GitHub write")

// ErrReviewFormalApprovalNotAttempted proves the separate formal approval POST
// was not reached. The rolling review summary may already have been written.
var ErrReviewFormalApprovalNotAttempted = errors.New("rolling review stopped before formal approval could be sent")

func reviewPublicationNotAttempted(err error) error {
	return fmt.Errorf("%w: %w", ErrReviewPublicationNotAttempted, err)
}

func reviewPublicationRejection(err error) error {
	var apiErr *ghservice.GitHubAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: %w", ErrReviewPublicationRejected, err)
	}
	return err
}
