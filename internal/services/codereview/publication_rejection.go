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

// ErrReviewPublicationNotStarted wraps a failure before any review mutation
// was attempted. It says nothing about a prior invocation.
var ErrReviewPublicationNotStarted = errors.New("review publication did not reach a provider write")

func reviewPublicationNotStarted(err error) error {
	return fmt.Errorf("%w: %w", ErrReviewPublicationNotStarted, err)
}

func reviewPublicationRejection(err error) error {
	var apiErr *ghservice.GitHubAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: %w", ErrReviewPublicationRejected, err)
	}
	return err
}
