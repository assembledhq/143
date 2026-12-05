package models

import (
	"fmt"

	"github.com/google/uuid"
)

type CodeReviewDecisionPolicyScope string

const (
	CodeReviewDecisionPolicyOrganization CodeReviewDecisionPolicyScope = "organization"
	CodeReviewDecisionPolicyRepository   CodeReviewDecisionPolicyScope = "repository"
)

func (s CodeReviewDecisionPolicyScope) Validate() error {
	switch s {
	case CodeReviewDecisionPolicyOrganization, CodeReviewDecisionPolicyRepository:
		return nil
	default:
		return fmt.Errorf("invalid code review decision policy scope %q", s)
	}
}

// CodeReviewDecisionPolicySnapshot describes retained evidence for a particular
// review decision.
type CodeReviewDecisionPolicySnapshot struct {
	Available bool                          `json:"available"`
	PolicyID  uuid.UUID                     `json:"policy_id"`
	Version   int                           `json:"version,omitempty"`
	Scope     CodeReviewDecisionPolicyScope `json:"scope,omitempty"`
	Config    *CodeReviewPolicyConfig       `json:"config,omitempty"`
}
