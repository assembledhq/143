package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"

	"github.com/assembledhq/143/internal/auth"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/internalapi"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/metrics"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/observability"
	"github.com/assembledhq/143/internal/prompts"
	"github.com/assembledhq/143/internal/repoconfig"
	"github.com/assembledhq/143/internal/sandboxdeps"
	"github.com/assembledhq/143/internal/services/github/identity"
	"github.com/assembledhq/143/internal/services/linear"
	"github.com/assembledhq/143/internal/services/publicationintent"
	"github.com/assembledhq/143/internal/services/reviewbundle"
	"github.com/assembledhq/143/internal/services/sandbox"
	"github.com/assembledhq/143/internal/services/sandboxauth"
	"github.com/assembledhq/143/internal/services/storage"
	"github.com/assembledhq/143/internal/services/workspace"
)

const (
	// defaultMaxConcurrent is the per-org concurrent-run fallback used only when
	// the org's max_concurrent_runs setting cannot be read (nil org store, DB
	// error, malformed settings row). The org setting is authoritative; see
	// resolveMaxConcurrent.
	defaultMaxConcurrent = 10
	// mentionIndexWarmTimeout bounds the proactive mention-index build at
	// turn-complete. The build walks the whole workspace through a Docker
	// exec and takes several seconds on large repos; the warm always runs
	// off the request path (async goroutine or post-terminal cleanup), so a
	// generous budget costs nothing and an undersized one silently produces
	// a cold cache for the composer's @-mention picker.
	mentionIndexWarmTimeout = 60 * time.Second
	planModePrefix          = "[PLAN_MODE]\n"

	// FollowUpIntentPreamble frames user messages on continuation turns.
	// Resume-by-id turns deliver the user message verbatim as the entire
	// prompt (no system prompt is re-sent), on top of a conversation history
	// framed as a coding task to complete — without this, agents tend to
	// treat analytical questions as requests for more code changes.
	FollowUpIntentPreamble = "The user sent a new message in this ongoing session. Determine what this message is asking for — an answer, an assessment, a plan, or code changes — and deliver exactly that. If it asks a question, answer it directly in your final message rather than assuming more code changes are wanted.\n\nUser's message:\n\n"

	// AnswerOnlyResumeReminder restates the answer-only constraint on
	// continuation turns. The answer-only system preamble is only sent on
	// the first turn; resume paths bypass PreparePrompt, so the constraint
	// must ride along with the message itself.
	AnswerOnlyResumeReminder = "Reminder: this session is answer-only. Do not modify files or repository state; answer using read-only inspection only.\n\n"

	// Claude Code access tokens are short-lived. A sandbox credential with an
	// expiration far beyond this bound is more likely corrupted or synthetic
	// than a valid CLI refresh result.
	maxClaudeCodeHarvestedTokenLifetime = 24 * time.Hour
)

// ErrConcurrencyLimit is returned when an org has reached its maximum
// number of concurrent agent runs. Callers can check for this with
// errors.Is to handle it as a transient/retryable condition.
var ErrConcurrencyLimit = fmt.Errorf("concurrency limit reached")

// ErrSessionTimedOut is returned from RunAgent / ContinueSession when the
// per-session wall-clock deadline fires. Callers can errors.Is against this
// to distinguish timeout failures from user cancellations and other errors
// without resorting to error-string matching.
var ErrSessionTimedOut = errors.New("session timed out")

// ErrSessionCancelled is returned from RunAgent / ContinueSession when the
// agent turn stopped because the user explicitly cancelled the session.
// Callers use this to avoid generic failure cleanup that would overwrite
// cancelled terminal state.
var ErrSessionCancelled = errors.New("session cancelled")

// ErrSessionCancelledBeforeFallback is the ErrSessionCancelled ContinueSession
// returns when the rate-limit fallback gate observed a cancel before its
// normal delivery. The turn is already settled as cancelled, so the worker
// must treat the job as finished rather than retry it.
var ErrSessionCancelledBeforeFallback = fmt.Errorf("%w before a rate-limit fallback", ErrSessionCancelled)

// ErrSessionInterrupted is returned when a session turn stopped because the
// platform interrupted execution (for example worker drain or parent context
// cancellation) without explicit user cancellation. Workers should retry or
// recover these turns instead of terminally marking the session cancelled.
var ErrSessionInterrupted = errors.New("session interrupted")

// ErrRecoveryAttemptsExhausted is returned from RecoverSession when repeated
// worker-loss recovery attempts have already restarted a session without any
// durable checkpoint. The worker treats this as terminal because another retry
// would restart the same turn from scratch again.
var ErrRecoveryAttemptsExhausted = errors.New("session recovery attempts exhausted")

// ErrSnapshotPending is returned from ContinueSession when the session has a
// non-empty pending_snapshot_key — i.e. a post-PR snapshot upload is still
// in flight. Hydrating from the previous SnapshotKey would restore the stale
// pre-PR state (uncommitted edits at the original BaseCommitSHA), so we
// prefer to wait. The worker handler wraps this in a RetryableError so the
// job is requeued without consuming an attempt.
var ErrSnapshotPending = errors.New("snapshot upload pending")

// ErrStalePullRequestHead is returned by PR repair reconstruction when the
// fetched pull-request ref does not match the health snapshot's expected head.
// The worker uses it to refresh GitHub state instead of running the agent
// against the wrong checkout.
var ErrStalePullRequestHead = errors.New("stale pull request head")

// ErrSandboxRaceLoser is returned from RunAgent / ContinueSession when
// AcquireTurnHold's COALESCE reveals that another holder published a
// container_id first AND that container is alive — i.e. a duplicate
// run_agent / continue_session job is concurrently running the same turn.
// The "winner" owns the session row and will update its result; the loser
// must NOT call failRun (that would race the winner's terminal write and
// corrupt the row) and must NOT have its job retried (every retry would
// lose the same race). Worker handlers recognize this error and convert it
// to a FatalError so the duplicate job dead-letters silently without
// surfacing a user-visible failure.
var ErrSandboxRaceLoser = errors.New("sandbox race: another holder attached first")

// ErrStaleSandboxIDCleared is returned from RunAgent / ContinueSession when
// AcquireTurnHold reports a different container_id but an IsAlive probe
// reveals that the "winner" container is dead — a stale orphan from a
// crashed worker that the startup reconciler hasn't reaped yet. The loser
// CAS-clears container_id via ClearContainerID and signals retry: the next
// attempt will see a clean row and create a fresh sandbox. Worker handlers
// convert this to a RetryableError with a short backoff so the retry happens
// without consuming an attempt counter.
var ErrStaleSandboxIDCleared = errors.New("sandbox race: cleared stale orphan container_id, retry")

// ErrSandboxPreviewRace is returned from RunAgent / ContinueSession when
// AcquireTurnHold reports a different live container_id, but holder-state
// inspection shows the live container belongs to a preview hydrate rather
// than another agent turn. There is no "winning" agent job to publish the
// user's turn result, so the worker must retry instead of silently
// dead-lettering as a duplicate.
var ErrSandboxPreviewRace = errors.New("sandbox race: preview holder attached first, retry")

// ErrSandboxSiblingRace is returned from thread-scoped ContinueSession when
// another tab published the shared sandbox container first. Unlike a duplicate
// job, the losing sibling still has distinct work to run; the worker should
// retry so the next attempt re-fetches the session row and attaches to the
// winning container.
var ErrSandboxSiblingRace = errors.New("sandbox race: sibling thread attached first, retry")

// ErrSandboxWorkspaceNotReady is returned when a thread reuses a sibling's
// published code-review container before that sibling has finished cloning
// and checking out the authoritative pull request head. The worker retries
// the thread against the same node instead of starting an agent in a partial
// or default-branch workspace.
var ErrSandboxWorkspaceNotReady = errors.New("sandbox workspace is not ready, retry")

// ErrThreadCancelledBeforeWorkspaceReady is returned when a durable thread
// cancellation lands while a sibling is waiting for the shared code-review
// checkout. The worker must stop this job without resetting the already-
// cancelled thread to idle or retrying it.
var ErrThreadCancelledBeforeWorkspaceReady = errors.New("thread cancelled before sandbox workspace became ready")

// ErrCodeReviewThreadFailed marks a code-review agent failure whose durable
// thread result has already been recorded without terminalizing the shared
// parent session. The run_code_review controller owns that parent lifecycle;
// workers must dead-letter this individual turn instead of retrying it or
// resetting the failed thread to idle.
var ErrCodeReviewThreadFailed = errors.New("code review agent thread failed")

// ErrSandboxOnDifferentNode is returned from ContinueSession's reuse path
// when the session's recorded worker_node_id points at a different worker
// than the one running this job. Container ids are local to a docker
// daemon, so we cannot exec into a sandbox owned by a sibling node — and
// an IsAlive probe on the wrong daemon false-reports "not alive", which
// would CAS-clear the row and orphan the live container on its real host.
//
// Worker handlers convert this to a RetryableError so the job is released
// back to the queue with a short delay, giving the correctly-pinned
// worker a chance to claim it. Once node-affinity routing is rolled out
// (target_node_id on the jobs table) this branch becomes a defense-in-
// depth safety net for any job enqueued before pinning landed.
var ErrSandboxOnDifferentNode = errors.New("sandbox race: session sandbox lives on a different worker node, retry")

// recordedRunFailureError marks an error whose terminal session/thread failure
// has already been persisted with structured, user-facing metadata. Callers
// that add context may wrap it normally; terminal error handlers use
// errors.As to avoid replacing the categorized failure with a generic one.
type recordedRunFailureError struct {
	err error
}

func (e *recordedRunFailureError) Error() string {
	return e.err.Error()
}

func (e *recordedRunFailureError) Unwrap() error {
	return e.err
}

func markRunFailureRecorded(err error) error {
	if err == nil {
		return nil
	}
	return &recordedRunFailureError{err: err}
}

func isRunFailureRecorded(err error) bool {
	var recorded *recordedRunFailureError
	return errors.As(err, &recorded)
}

// canonicalTimeoutLogMessage is the single log phrase emitted whenever a
// session hits its configured deadline. Kept deliberately narrow so
// Grafana alerts can key off one string across RunAgent and ContinueSession.
const canonicalTimeoutLogMessage = "session exceeded configured timeout"

const maxNoCheckpointRecoveryAttempts = 3

// sandboxRaceProbeTimeout bounds the IsAlive probe at the AcquireTurnHold
// race-loss diagnosis site. Short enough that a docker-daemon hiccup can't
// stall the loser's cleanup, long enough that a healthy IsAlive (typically
// sub-100ms) succeeds with margin.
const sandboxRaceProbeTimeout = 3 * time.Second

const (
	reusedCodeReviewWorkspaceReadyTimeout        = 2 * time.Minute
	reusedCodeReviewWorkspaceReadyInitialBackoff = 100 * time.Millisecond
	reusedCodeReviewWorkspaceReadyMaxBackoff     = 2 * time.Second
)

func logAgentRunFinished(log zerolog.Logger, run *models.Session, outcome string, runStartedAt time.Time, addFields func(*zerolog.Event)) {
	event := log.Info().
		Str("agent_type", string(run.AgentType)).
		Str("outcome", outcome).
		Float64("duration_ms", observability.DurationMillis(time.Since(runStartedAt)))
	if addFields != nil {
		addFields(event)
	}
	event.Msg("agent run finished")
}

func logAgentRunFailed(log zerolog.Logger, run *models.Session, err error, outcome string, runStartedAt time.Time, addFields func(*zerolog.Event)) {
	event := log.Error().Err(err).
		Str("agent_type", string(run.AgentType)).
		Str("outcome", outcome).
		Float64("duration_ms", observability.DurationMillis(time.Since(runStartedAt)))
	if addFields != nil {
		addFields(event)
	}
	event.Msg("agent run failed")
}

func isUserCancelContext(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrUserCancelCause)
}

func interruptedStopReason(ctx context.Context, stopReason StopReason) StopReason {
	if stopReason != StopReasonNone {
		return stopReason
	}
	if errors.Is(context.Cause(ctx), ErrWorkerDrainCause) {
		return StopReasonWorkerDrain
	}
	if errors.Is(context.Cause(ctx), ErrDeployBudgetExpiredCause) {
		return StopReasonDeployBudgetExpired
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return StopReasonWorkerDrain
	}
	return StopReasonNone
}

// diagnoseAcquireHoldRaceLoss decides whether a lost AcquireTurnHold is a
// genuine duplicate run (winner is alive) or a stale orphan from a crashed
// prior worker (winner is dead, never released). It probes IsAlive on
// actualContainerID and, if dead, CAS-clears the row so the caller's retry
// re-enters against a clean session row. Returns ErrSandboxRaceLoser for
// genuine duplicates (worker dead-letters silently) or ErrStaleSandboxIDCleared
// for stale orphans (worker requeues without consuming an attempt). Probe
// or clear errors are intentionally conservative — they fall back to
// ErrSandboxRaceLoser to avoid clobbering a real active turn on a transient
// docker / DB hiccup; the startup reconciler remains the safety net.
func (o *Orchestrator) diagnoseAcquireHoldRaceLoss(
	ctx context.Context,
	orgID, sessionID uuid.UUID,
	actualContainerID string,
	log zerolog.Logger,
) error {
	aliveCtx, cancel := context.WithTimeout(ctx, sandboxRaceProbeTimeout)
	defer cancel()
	alive, aliveErr := o.provider.IsAlive(aliveCtx, &Sandbox{ID: actualContainerID, Provider: "docker"})
	if aliveErr != nil {
		log.Warn().Err(aliveErr).
			Str("winning_container_id", actualContainerID).
			Msg("IsAlive probe failed during sandbox race-loss diagnosis; assuming alive winner and dead-lettering this duplicate")
		return ErrSandboxRaceLoser
	}
	if alive {
		turnHolds, previewHolds, stateErr := o.sessions.ContainerHoldState(ctx, orgID, sessionID, actualContainerID)
		if stateErr != nil {
			log.Warn().Err(stateErr).
				Str("winning_container_id", actualContainerID).
				Msg("holder-state probe failed during sandbox race-loss diagnosis; assuming alive turn winner and dead-lettering this duplicate")
			return ErrSandboxRaceLoser
		}
		if turnHolds {
			return ErrSandboxRaceLoser
		}
		if previewHolds {
			return ErrSandboxPreviewRace
		}
		log.Warn().
			Str("winning_container_id", actualContainerID).
			Msg("live container has no recorded turn or preview holder during race-loss diagnosis; assuming alive winner and dead-lettering this duplicate")
		return ErrSandboxRaceLoser
	}
	cleared, clearErr := o.sessions.ClearContainerID(ctx, orgID, sessionID, actualContainerID)
	if clearErr != nil {
		log.Warn().Err(clearErr).
			Str("winning_container_id", actualContainerID).
			Msg("ClearContainerID failed during sandbox race-loss diagnosis; falling back to silent dead-letter so a transient DB error doesn't trigger a tight retry loop")
		return ErrSandboxRaceLoser
	}
	if !cleared {
		log.Info().
			Str("winning_container_id", actualContainerID).
			Msg("ClearContainerID CAS lost during race-loss diagnosis (a new holder acquired between IsAlive and Clear); dead-lettering this duplicate")
		return ErrSandboxRaceLoser
	}
	log.Warn().
		Str("stale_container_id", actualContainerID).
		Msg("cleared stale orphan container_id from a crashed prior turn; signaling retry to re-enter against the clean row")
	return ErrStaleSandboxIDCleared
}

// waitForSandboxWorkspaceReady blocks a reused code-review thread until the
// shared checkout has the exact commit and working-branch ref prepared
// by the winning sibling. Reviewers may subsequently detach at that commit;
// the prepared branch must still point at it to prove checkout ownership.
// A live container alone is not sufficient: the
// winner publishes container_id before CloneRepo and pull/<n>/head checkout
// finish, so an immediate reuse can otherwise start in an empty repository.
func waitForSandboxWorkspaceReady(
	ctx context.Context,
	provider SandboxProvider,
	sandbox *Sandbox,
	expectedBranch, expectedHead string,
	timeout, initialBackoff, maxBackoff time.Duration,
	checkCancellation func(context.Context) error,
	additionalReadiness ...func(context.Context) (bool, error),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if initialBackoff <= 0 {
		initialBackoff = 100 * time.Millisecond
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}

	quotedWorkDir := "'" + shellEscapeSingleQuote(sandbox.WorkDir) + "'"
	probeCommand := fmt.Sprintf(
		"git -C %s rev-parse --verify HEAD && branch=$(git -C %s branch --show-current) && printf '%%s\\n' \"$branch\"",
		quotedWorkDir,
		quotedWorkDir,
	)
	if expectedBranch != "" {
		// The native review prompt permits checkout --detach at the pinned
		// review head. Checking the prepared branch ref keeps that legal state
		// distinct from a detached clone whose authoritative checkout never ran.
		branchRef := "'" + shellEscapeSingleQuote("refs/heads/"+expectedBranch+"^{commit}") + "'"
		probeCommand += fmt.Sprintf(" && git -C %s rev-parse --verify %s", quotedWorkDir, branchRef)
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, timeout)
	defer cancelWait()

	lastObserved := "workspace probe has not completed"
	backoff := initialBackoff
	for {
		if err := sandboxWorkspaceWaitContextError(ctx, waitCtx, expectedBranch, expectedHead, lastObserved); err != nil {
			return err
		}
		inputsReady := true
		if checkCancellation != nil {
			if err := checkCancellation(waitCtx); err != nil {
				if errors.Is(err, ErrThreadCancelledBeforeWorkspaceReady) {
					return err
				}
				if waitErr := sandboxWorkspaceWaitContextError(ctx, waitCtx, expectedBranch, expectedHead, lastObserved); waitErr != nil {
					return waitErr
				}
				if !errors.Is(err, ErrSandboxWorkspaceNotReady) {
					return err
				}
				inputsReady = false
				lastObserved = err.Error()
			}
		}

		for _, check := range additionalReadiness {
			ready, err := check(waitCtx)
			if err != nil {
				if waitErr := sandboxWorkspaceWaitContextError(ctx, waitCtx, expectedBranch, expectedHead, lastObserved); waitErr != nil {
					return waitErr
				}
				if !errors.Is(err, ErrSandboxWorkspaceNotReady) {
					return err
				}
				lastObserved = err.Error()
				ready = false
			}
			inputsReady = inputsReady && ready
		}
		var stdout, stderr bytes.Buffer
		exitCode, execErr := provider.Exec(waitCtx, sandbox, probeCommand, &stdout, &stderr)
		if errors.Is(execErr, ErrCodeReviewPreparationCleanup) {
			return NewCodeReviewWorkspacePreparationError(CodeReviewPreparationStageReadiness, execErr)
		}
		if execErr == nil && exitCode == 0 {
			// Preserve the empty branch line produced by a detached HEAD.
			fields := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
			if len(fields) >= 2 && (expectedBranch == "" || len(fields) >= 3) {
				actualHead, actualBranch := strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1])
				headMatches := actualHead != "" && (expectedHead == "" || strings.EqualFold(actualHead, expectedHead))
				branchMatches := expectedBranch == "" || actualBranch == expectedBranch || actualBranch == ""
				preparedBranchMatches := expectedBranch == "" || strings.EqualFold(strings.TrimSpace(fields[2]), actualHead)
				if headMatches && branchMatches && preparedBranchMatches && inputsReady {
					// Close the race between the last unsuccessful probe and a
					// cancellation that arrived while this successful probe ran.
					if checkCancellation != nil {
						if err := checkCancellation(waitCtx); err != nil {
							if errors.Is(err, ErrThreadCancelledBeforeWorkspaceReady) {
								return err
							}
							if waitErr := sandboxWorkspaceWaitContextError(ctx, waitCtx, expectedBranch, expectedHead, lastObserved); waitErr != nil {
								return waitErr
							}
							if !errors.Is(err, ErrSandboxWorkspaceNotReady) {
								return err
							}
							inputsReady = false
						}
					}
					if inputsReady {
						return nil
					}
				}
				lastObserved = fmt.Sprintf("branch=%q head=%q", actualBranch, actualHead)
			} else {
				lastObserved = fmt.Sprintf("incomplete git probe output %q", strings.TrimSpace(stdout.String()))
			}
		} else {
			lastObserved = fmt.Sprintf("exit=%d exec_error=%v stderr=%q", exitCode, execErr, strings.TrimSpace(stderr.String()))
		}

		if err := sandboxWorkspaceWaitContextError(ctx, waitCtx, expectedBranch, expectedHead, lastObserved); err != nil {
			return err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-waitCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return sandboxWorkspaceWaitContextError(ctx, waitCtx, expectedBranch, expectedHead, lastObserved)
		case <-timer.C:
		}
		backoff = nextSandboxWorkspaceReadyBackoff(backoff, maxBackoff)
	}
}

func sandboxWorkspaceWaitContextError(parentCtx, waitCtx context.Context, expectedBranch, expectedHead, lastObserved string) error {
	if parentErr := parentCtx.Err(); parentErr != nil {
		return parentErr
	}
	if waitCtx.Err() == nil {
		return nil
	}
	return fmt.Errorf(
		"%w: expected branch=%q head=%q; last observed %s",
		ErrSandboxWorkspaceNotReady,
		expectedBranch,
		expectedHead,
		lastObserved,
	)
}

func nextSandboxWorkspaceReadyBackoff(current, maximum time.Duration) time.Duration {
	if current >= maximum || current > maximum/2 {
		return maximum
	}
	return current * 2
}

func (o *Orchestrator) stopWorkspaceWaitIfThreadCancelled(ctx context.Context, orgID, threadID uuid.UUID) error {
	if o.sessionThreads == nil {
		return nil
	}
	thread, err := o.sessionThreads.GetByID(ctx, orgID, threadID)
	if err != nil {
		return codeReviewInputAvailabilityError(ctx, "check thread cancellation while waiting for workspace", err)
	}
	if thread.CancelRequestedAt == nil && thread.Status != models.ThreadStatusCancelled {
		return nil
	}
	if thread.Status != models.ThreadStatusCancelled {
		updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := o.sessionThreads.UpdateStatus(updateCtx, orgID, threadID, models.ThreadStatusCancelled); err != nil {
			return fmt.Errorf("mark workspace-waiting thread cancelled: %w", err)
		}
	}
	return fmt.Errorf("%w: thread %s", ErrThreadCancelledBeforeWorkspaceReady, threadID)
}

// A retained review workspace may be reclaimed by GC while a sibling waits
// for its checkout. Re-read the durable container identity on each probe so
// that a stale in-memory session cannot spend the full readiness timeout
// polling a container that has already been destroyed.
func (o *Orchestrator) stopWorkspaceWaitIfContainerChanged(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID string) error {
	currentContainerID, err := o.sessions.PeekContainerID(ctx, orgID, sessionID)
	if err != nil {
		return codeReviewInputAvailabilityError(ctx, "check reused workspace ownership while waiting", err)
	}
	if currentContainerID != expectedContainerID {
		return fmt.Errorf("%w: reused workspace %s is no longer current", ErrStaleSandboxIDCleared, expectedContainerID)
	}
	return nil
}

// GitHubTokenProvider abstracts retrieving a GitHub App installation token.
type GitHubTokenProvider interface {
	GetInstallationToken(ctx context.Context, installationID int64) (string, error)
}

// CodexAuthProvider abstracts retrieving valid ChatGPT OAuth tokens for Codex.
type CodexAuthProvider interface {
	GetValidToken(ctx context.Context, orgID uuid.UUID) (*models.OpenAISubscriptionConfig, error)
}

// ClaudeCodeAuthProvider abstracts Claude Code subscription OAuth: the
// existence check drives the resolveAgentEnv branch (so we know whether to
// set ANTHROPIC_API_KEY or leave it empty for the file path to win), while
// GetValidToken drives the sandbox file injection.
type ClaudeCodeAuthProvider interface {
	HasActiveSubscription(ctx context.Context, orgID uuid.UUID) (bool, error)
	GetValidToken(ctx context.Context, orgID uuid.UUID) (*models.AnthropicSubscription, *uuid.UUID, error)
}

// ClaudeCodeAuthRefresher rotates an expired Claude subscription token by
// credential id. The scope must match the credential's owner: personal
// subscriptions live in coding_credentials with user_id set, and the
// underlying lookup filters on (org_id, user_id) — passing org scope for a
// personal credential would mis-route the lookup and surface as
// "credential not found", silently dropping personal subscriptions back
// to the org fallback after their first 8h of token life.
type ClaudeCodeAuthRefresher interface {
	RefreshTokenByID(ctx context.Context, scope models.Scope, credID uuid.UUID) (*models.AnthropicSubscription, error)
}

// ClaudeCodeAuthTokenStore persists Claude Code OAuth tokens that were
// refreshed by the Claude Code CLI inside the sandbox.
type ClaudeCodeAuthTokenStore interface {
	StoreTokenByID(ctx context.Context, scope models.Scope, credID uuid.UUID, sub models.AnthropicSubscription) (bool, error)
}

// ClaudeCodeInvalidSubscriptionProber reports whether a scope holds a Claude
// subscription row that has been marked invalid (e.g. after Anthropic
// rejected its token refresh). Optionally implemented by the auth provider;
// the orchestrator uses it to fail a run with "your subscription was
// invalidated — reconnect it" instead of the misleading "no credentials are
// configured" when credential rows exist but none is usable.
type ClaudeCodeInvalidSubscriptionProber interface {
	HasInvalidSubscription(ctx context.Context, scope models.Scope) (bool, error)
}

// CredentialProvider abstracts retrieving org-scoped provider credentials.
type CredentialProvider interface {
	Get(ctx context.Context, orgID uuid.UUID, provider models.ProviderName) (*models.DecryptedCredential, error)
	ListByProvider(ctx context.Context, orgID uuid.UUID, provider models.ProviderName) ([]models.DecryptedCredential, error)
}

// CodingCredentialProvider abstracts the unified coding-credentials resolver.
// Returns the ordered (personal-then-org, priority-within-scope) list of
// runnable credentials for a (orgID, userID, provider) triple. The unified
// store is the source of truth post-migration; AgentEnv.resolveProviderConfig
// prefers this when wired, falling back to the legacy 3-step cascade only if
// nothing comes back.
type CodingCredentialProvider interface {
	ListResolvable(ctx context.Context, orgID uuid.UUID, userID *uuid.UUID, provider models.ProviderName) ([]models.DecryptedCodingCredential, error)
}

// UserLookup fetches a user record. Used by the orchestrator to materialize
// the triggering user for the Co-authored-by trailer when the resolver
// returns the App-token fallback. Defined as an interface so the
// orchestrator stays a step removed from db package import constraints.
type UserLookup interface {
	GetByID(ctx context.Context, orgID, userID uuid.UUID) (models.User, error)
}

type UserSettingsLookup interface {
	GetByIDWithSettings(ctx context.Context, orgID, userID uuid.UUID) (models.UserWithSettings, error)
}

type PublicationIntentLookup interface {
	HasSessionPublicationIntent(ctx context.Context, orgID, sessionID uuid.UUID) (bool, error)
}

// SandboxAuthServer is the host-side socket server that issues fresh GitHub
// credentials to the in-sandbox 143-tools helper. Defined as an interface
// so tests can stub it without spinning real Unix sockets.
//
// Listen returns just the socket path; teardown goes through Close(sessionID).
// Listen and Close are paired by sessionID so the Server stays the single
// owner of "what's currently bound" — callers don't keep per-call closers.
type SandboxAuthServer interface {
	Listen(ctx context.Context, sessionID uuid.UUID, run *models.Session, repo *models.Repository, orgSettings models.OrgSettings) (socketPath string, err error)
	Close(sessionID uuid.UUID)
}

// SessionStore defines the agent run DB operations needed by the orchestrator.
type SessionStore interface {
	UpdateStatus(ctx context.Context, orgID, runID uuid.UUID, status models.SessionStatus) error
	UpdateResult(ctx context.Context, orgID, runID uuid.UUID, status models.SessionStatus, result *models.SessionResult) error
	CountRunningByOrg(ctx context.Context, orgID uuid.UUID) (int, error)
	// CountExecutingByOrg counts sessions executing a turn (running with
	// BeginRuntime's deadlines installed), leaving excludeSessionID out of
	// the count. The org's max_concurrent_runs quota is enforced against this
	// count so claimed-but-queued continuations are not held by each other.
	CountExecutingByOrg(ctx context.Context, orgID, excludeSessionID uuid.UUID) (int, error)
	UpdateTurnComplete(ctx context.Context, orgID, sessionID uuid.UUID, turn int, result *models.SessionResult, agentSessionID, snapshotKey string) error
	UpdateSnapshotInfo(ctx context.Context, orgID, sessionID uuid.UUID, agentSessionID, snapshotKey string) error
	BeginRuntime(ctx context.Context, orgID, sessionID uuid.UUID, capability models.CheckpointCapability, softDeadline, hardDeadline, observedAt time.Time) error
	RequestCancel(ctx context.Context, orgID, sessionID uuid.UUID) error
	ConsumeCancelRequest(ctx context.Context, orgID, sessionID uuid.UUID) (bool, error)
	RecordRuntimeProgress(ctx context.Context, orgID, sessionID uuid.UUID, progressType models.RuntimeProgressType, strength models.RuntimeProgressStrength, observedAt time.Time) error
	MarkRuntimeStopRequested(ctx context.Context, orgID, sessionID uuid.UUID, reason models.RuntimeStopReason, stopAfter time.Time) error
	GrantRuntimeExtension(ctx context.Context, orgID, sessionID uuid.UUID, lockToken uuid.UUID, expectedSoftDeadline, newSoftDeadline, hardDeadline time.Time, extensionSeconds int) (bool, error)
	PublishCheckpoint(ctx context.Context, orgID, sessionID uuid.UUID, lockToken uuid.UUID, agentSessionID, snapshotKey string, kind models.CheckpointKind, capability models.CheckpointCapability, sizeBytes int64, checkpointedAt time.Time, checkpointErr *string, stopReason models.RuntimeStopReason) (bool, error)
	UpdateRecoveryState(ctx context.Context, orgID, sessionID uuid.UUID, state models.RecoveryState, queuedAt, startedAt *time.Time, incrementAttempt bool) error
	UpdateSandboxState(ctx context.Context, orgID, sessionID uuid.UUID, state models.SandboxState) error
	// MarkRunningWithSandboxState writes status=running and sandbox_state in
	// a single statement so the row cannot be left half-updated by a partial
	// write. Used by the sibling-runtime keepalive path to keep the parent
	// session and its sandbox state coherent.
	MarkRunningWithSandboxState(ctx context.Context, orgID, sessionID uuid.UUID, sandboxState models.SandboxState) error
	UpdateWorkingBranch(ctx context.Context, orgID, sessionID uuid.UUID, branch string) error
	UpdateBaseCommitSHA(ctx context.Context, orgID, sessionID uuid.UUID, baseCommitSHA string) error
	// SetGitIdentity records which credential authority issued the session's
	// git pushes (user OAuth vs App installation token). Persisted for audit.
	SetGitIdentity(ctx context.Context, orgID, sessionID uuid.UUID, source string, userID *uuid.UUID) error
	UpdateFailure(ctx context.Context, orgID, runID uuid.UUID, explanation, category string, nextSteps []string, retryAdvised bool) error
	UpdateTitle(ctx context.Context, orgID, sessionID uuid.UUID, title string) error
	// UpdateRevisionContext rewrites sessions.revision_context.
	UpdateRevisionContext(ctx context.Context, orgID, sessionID uuid.UUID, revisionContext []byte) error
	GetByID(ctx context.Context, orgID, sessionID uuid.UUID) (models.Session, error)
	// AcquireTurnHold flips turn_holding_container=TRUE and publishes the
	// turn's proposed container_id via COALESCE. The returned
	// actualContainerID is the container_id now stored on the row: equal to
	// proposedContainerID when the caller won the race, different when a
	// concurrent preview-hydrate published first. In the latter case the
	// caller must destroy its just-created sandbox and attach to the
	// actualContainerID instead.
	AcquireTurnHold(ctx context.Context, orgID, sessionID uuid.UUID, proposedContainerID string) (actualContainerID string, err error)
	// Reuse must only attach to the exact container read before setup. If GC
	// cleared that row, retry from a fresh session read rather than republish it.
	AcquireExistingTurnHold(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID string) (bool, error)
	ResetAfterLostReuse(ctx context.Context, orgID, sessionID uuid.UUID) (bool, error)
	PeekContainerID(ctx context.Context, orgID, sessionID uuid.UUID) (string, error)
	// SetWorkerNodeIDForContainer records which worker currently owns the live
	// container referenced by container_id.
	SetWorkerNodeIDForContainer(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID, workerNodeID string) error
	// ReleaseTurnHold flips turn_holding_container=FALSE and reports whether
	// the caller should destroy the container. destroyNow is true only when no
	// preview is holding the container; otherwise the preview keeps it alive
	// for the "iterate between turns" flow.
	ReleaseTurnHold(ctx context.Context, orgID, sessionID uuid.UUID) (destroyNow bool, containerID string, err error)
	// FinalizeContainerDestroy is the TOCTOU-safe companion to
	// ReleaseTurnHold: it atomically clears container_id and marks
	// sandbox_state='snapshotted' only when no holder has come back and the
	// container_id still matches expectedContainerID. Returns true when the
	// caller owns the destroy, false when a new holder acquired in the gap
	// (caller must leave the container alone).
	FinalizeContainerDestroy(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID string) (cleared bool, err error)
	// ClearContainerID is the CAS-safe orphan reset: it nulls container_id
	// and clears the stuck turn_holding_container flag, but only when the
	// expected ID still matches AND no preview hold has appeared. Used by
	// the AcquireTurnHold race-loss path to recover from a stale orphan
	// container_id (worker crashed mid-turn, never released): the loser
	// probes IsAlive on actualContainerID, and if dead, calls ClearContainerID
	// so the retry can re-enter against a clean row.
	ClearContainerID(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID string) (cleared bool, err error)
	// ContainerHoldState returns whether the expected live container is held
	// by an agent turn, by a preview, or both. Used after an AcquireTurnHold
	// COALESCE loss so an alive preview hydrate is retried rather than
	// misclassified as a duplicate agent job.
	ContainerHoldState(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID string) (turnHolds bool, previewHolds bool, err error)
	// GetPrimaryChangesetID resolves the session's primary changeset, the
	// changeset-scoped target for automatic PR creation.
	GetPrimaryChangesetID(ctx context.Context, orgID, sessionID uuid.UUID) (uuid.UUID, error)
	// UpdatePRCreationState records the session's PR-creation state so the
	// automatic-PR enqueue path can surface a failure when the job cannot be
	// queued.
	UpdatePRCreationState(ctx context.Context, orgID, sessionID uuid.UUID, state models.PRCreationState, errMsg string) error
}

// SessionLogStore defines the log persistence operations.
type SessionLogStore interface {
	Create(ctx context.Context, log *models.SessionLog) error
}

// SessionQuestionStore defines the question persistence operations.
type SessionQuestionStore interface {
	Create(ctx context.Context, q *models.SessionQuestion) error
	AnswerLatestPendingBySessionAndQuestion(ctx context.Context, orgID, sessionID uuid.UUID, questionText, answerText string, answeredBy uuid.UUID) (models.SessionQuestion, error)
}

type SessionHumanInputRequestStore interface {
	Create(ctx context.Context, req *models.HumanInputRequest) error
	GetByID(ctx context.Context, orgID, sessionID, id uuid.UUID) (models.HumanInputRequest, error)
	AnswerLatestPendingFreeTextBySession(ctx context.Context, orgID, sessionID uuid.UUID, answerText string, answeredBy uuid.UUID) (models.HumanInputRequest, error)
	AnswerLatestPendingFreeTextByThread(ctx context.Context, orgID, sessionID, threadID uuid.UUID, answerText string, answeredBy uuid.UUID) (models.HumanInputRequest, error)
}

// SessionMessageStore defines the message persistence operations for multi-turn sessions.
type SessionMessageStore interface {
	Create(ctx context.Context, msg *models.SessionMessage) error
	ListBySession(ctx context.Context, orgID, sessionID uuid.UUID) ([]models.SessionMessage, error)
}

type SessionThreadStore interface {
	GetByID(ctx context.Context, orgID, threadID uuid.UUID) (models.SessionThread, error)
	UpdateStatus(ctx context.Context, orgID, threadID uuid.UUID, status models.ThreadStatus) error
	CompleteTurn(ctx context.Context, orgID, threadID uuid.UUID, turnNumber int, agentSessionID string) error
	UpdateResult(ctx context.Context, orgID, threadID uuid.UUID, status models.ThreadStatus, result *models.SessionResult) error
	// ClearPendingMessages resets the queued-message counter once the
	// orchestrator has re-enqueued a continue_session to drain the queue.
	// Called from drainQueuedMessages after the in-flight turn completes.
	ClearPendingMessages(ctx context.Context, orgID, threadID uuid.UUID) error
	ClaimNextQueuedForSession(ctx context.Context, orgID, sessionID uuid.UUID, maxRunning int) (models.SessionThread, error)
}

// CodeReviewRoleResolver verifies platform-owned reviewer/synthesis threads
// against the active review's persisted agent-result identity.
type CodeReviewRoleResolver interface {
	ResolveAgentRoleForThread(ctx context.Context, orgID, sessionID, threadID uuid.UUID) (models.CodeReviewAgentRole, bool, error)
}

type codeReviewWorkspaceHolderAcquirer interface {
	AcquireCodeReview(ctx context.Context, orgID uuid.UUID, params db.AcquireCodeReviewSandboxHolderParams) (models.SessionSandboxHolder, bool, error)
}

type codeReviewWorkspaceHolderSynthesisReleaser interface {
	ReleaseAfterSuccessfulSynthesis(ctx context.Context, orgID uuid.UUID, params db.AcquireCodeReviewSandboxHolderParams) (bool, error)
}

type sessionThreadDrainLister interface {
	ListBySessionWithOptions(ctx context.Context, orgID, sessionID uuid.UUID, includeArchived bool) ([]models.SessionThread, error)
}

type sessionThreadRecoveryMetadataStore interface {
	RecordRecoveryMetadata(ctx context.Context, orgID, threadID uuid.UUID, reason models.RuntimeStopReason, stopAfter time.Time, recoveryState, recoveryReason string) error
}

type SessionIssueLinkStore interface {
	ListBySession(ctx context.Context, orgID, sessionID uuid.UUID) ([]models.SessionIssueLink, error)
}

type SessionIssueSnapshotStore interface {
	Create(ctx context.Context, snapshot *models.SessionTurnIssueSnapshot) error
	GetByTurn(ctx context.Context, orgID, sessionID uuid.UUID, turnNumber int) (models.SessionTurnIssueSnapshot, error)
}

// OrgStore defines the organization read operations needed for org-level config.
type OrgStore interface {
	GetByID(ctx context.Context, orgID uuid.UUID) (models.Organization, error)
}

// IssueStore defines the issue read operations.
type IssueStore interface {
	GetByID(ctx context.Context, orgID, issueID uuid.UUID) (models.Issue, error)
	UpdateStatus(ctx context.Context, orgID, issueID uuid.UUID, status models.IssueStatus) error
}

// RepositoryStore defines the repository read operations.
type RepositoryStore interface {
	GetByID(ctx context.Context, orgID, repoID uuid.UUID) (models.Repository, error)
}

// JobStore defines the job enqueue operations. EnqueueWithTarget is the
// node-affinity variant: when targetNodeID is non-nil, only the matching
// worker (or workers picking up jobs released by a dead node) can claim
// the row. Used for sandbox-bound jobs where the work must run on the
// same docker daemon as the session's recorded container_id. The plain
// Enqueue maps to NULL target — any worker can claim — which is correct
// for unbound jobs (linear_milestone, sync_*, post-PR housekeeping).
type JobStore interface {
	Enqueue(ctx context.Context, orgID uuid.UUID, queue, jobType string, payload any, priority int, dedupeKey *string) (uuid.UUID, error)
	EnqueueWithTarget(ctx context.Context, orgID uuid.UUID, queue, jobType string, payload any, priority int, dedupeKey *string, targetNodeID *string) (uuid.UUID, error)
	OldestPendingSessionJobAge(ctx context.Context) (time.Duration, bool, error)
	// QueueChangesetPRCreation atomically reserves a changeset's PR slot and
	// enqueues its open_pr job. queued is false when another caller already
	// owns the slot or PR creation has completed; that is not an error.
	QueueChangesetPRCreation(ctx context.Context, orgID, sessionID, changesetID uuid.UUID, queue string, payload any, priority int) (uuid.UUID, bool, error)
}

// UsageRecorder tracks container lifecycle events for billing.
type UsageRecorder interface {
	ContainerStarted(ctx context.Context, orgID, sessionID uuid.UUID, sandbox *Sandbox, cfg SandboxConfig, startedAt time.Time) uuid.UUID
	ContainerStopped(ctx context.Context, orgID, sessionID uuid.UUID, eventID uuid.UUID, containerID string, startedAt time.Time, exitReason string)
}

// MemoryService provides scored memory context for agent prompts.
type MemoryService interface {
	GetContextMemories(ctx context.Context, req MemoryContextRequest) (*MemoryContextResult, error)
}

// MemoryContextRequest describes the context for memory selection.
// Mirrors memory.ContextRequest but avoids a circular import.
type MemoryContextRequest struct {
	OrgID     uuid.UUID
	Repo      string
	FilePaths []string
}

// MemoryContextResult contains the selected memory context.
type MemoryContextResult struct {
	Formatted string
	MemoryIDs []uuid.UUID
}

// ProjectTaskUpdater is called after an agent run completes to update
// the associated project task, if any.
type ProjectTaskUpdater interface {
	OnSessionComplete(ctx context.Context, run *models.Session, status models.SessionStatus) error
}

// AutomationRunUpdater is called after an agent run completes to bubble the
// session's terminal status back to the owning automation_runs row. Mirrors
// ProjectTaskUpdater: one hook per owning-entity kind, invoked at both the
// success and failure paths so the run's completed_at + result_summary stay
// consistent with whatever the orchestrator persisted to the session.
type AutomationRunUpdater interface {
	OnSessionComplete(ctx context.Context, run *models.Session, status models.SessionStatus) error
	AutomaticPublishPolicy(ctx context.Context, orgID, runID uuid.UUID) (models.AutomationPublishPolicy, error)
}

type AutomationGoalImprovementUpdater interface {
	OnSessionComplete(ctx context.Context, run *models.Session, status models.SessionStatus) error
}

type PagerDutySessionWritebacker interface {
	OnSessionComplete(ctx context.Context, session models.Session, status models.SessionStatus, summary string) error
}

type EvalBootstrapLookup interface {
	GetBySessionThread(ctx context.Context, orgID, sessionID, threadID uuid.UUID) (models.EvalBootstrapRun, error)
}

// SuccessfulTurnVerification describes the adapter-independent output of a
// completed coding turn. Preview verification is deliberately attached here,
// rather than to individual adapters, so credential retries and resume
// fallbacks cannot bypass it.
type SuccessfulTurnVerification struct {
	Session           *models.Session
	Sandbox           *Sandbox
	Result            *AgentResult
	WorkspaceRevision int64
	Diff              string
}

// SuccessfulTurnVerifier runs bounded, evidence-producing verification after
// a successful turn has been durably persisted.
type SuccessfulTurnVerifier interface {
	VerifySuccessfulTurn(ctx context.Context, input SuccessfulTurnVerification) error
}

// Orchestrator coordinates end-to-end agent execution: sandbox lifecycle,
// agent invocation, log streaming, result handling, and follow-up job enqueuing.
type Orchestrator struct {
	provider                   SandboxProvider
	adapters                   map[models.AgentType]AgentAdapter
	sessions                   SessionStore
	agentRunLogs               SessionLogStore
	agentRunQuestions          SessionQuestionStore
	humanInputRequests         SessionHumanInputRequestStore
	sessionMessages            SessionMessageStore
	sessionThreads             SessionThreadStore
	codeReviewRoles            CodeReviewRoleResolver
	packageCredentials         PackageRegistryCredentialResolver
	packageSetupTrust          PackageSetupPullRequestTrust
	sessionIssueLinks          SessionIssueLinkStore
	issueSnapshots             SessionIssueSnapshotStore
	projectTasks               ProjectTaskUpdater               // can be nil
	automationRuns             AutomationRunUpdater             // can be nil
	automationGoalImprovements AutomationGoalImprovementUpdater // can be nil
	automationTurns            AutomationTurnStore              // optional — per-target automation turns (design doc 125)
	codeReviewTurns            CodeReviewTurnStore              // optional — fenced evidence-only recheck turns
	codeReviewInputsStrict     bool                             // require fingerprinted external prompt context for reusable reviews
	pagerDutyWritebacker       PagerDutySessionWritebacker      // can be nil
	issues                     IssueStore
	repositories               RepositoryStore
	orgs                       OrgStore
	jobs                       JobStore
	github                     GitHubTokenProvider
	claudeCodeAuth             ClaudeCodeAuthProvider // can be nil
	credentials                CredentialProvider     // can be nil — disables integration-skills doc generation
	memory                     MemoryService          // can be nil
	snapshots                  storage.SnapshotStore  // can be nil — multi-turn disabled if nil
	uploads                    storage.UploadStore    // can be nil — uploaded attachments remain warnings if nil
	fileReader                 sandbox.FileReader     // can be nil — disables proactive mention-index warmup
	mentionIndexes             *workspace.MentionIndexCache
	usageTracker               UsageRecorder        // can be nil — billing tracking disabled if nil
	sandboxCapacity            *SandboxCapacityGate // can be nil — live local sandbox admission disabled
	staticEgress               StaticEgressRuntimeConfig
	threadRuntimes             ThreadRuntimeStore // can be nil — disables live thread-runtime routing
	threadInbox                ThreadInboxStore   // can be nil — disables live inbox delivery
	activityPhases             *ActivityPhaseService
	sandboxHolders             SessionSandboxHolderStore
	reviewInputsGroup          singleflight.Group
	threadDeliveryLocks        sync.Map
	threadDeliveryLocksMu      sync.Mutex
	confirmedThreadInput       sync.Map
	activeActivityPhases       sync.Map
	env                        *AgentEnv          // owns env resolution, auth pre-flight, Codex auth injection
	identityResolver           *identity.Resolver // can be nil — falls back to legacy GITHUB_TOKEN env injection
	sandboxAuth                SandboxAuthServer  // can be nil — paired with identityResolver
	users                      UserLookup         // can be nil — needed for App-token Co-authored-by trailer
	evalBootstraps             EvalBootstrapLookup
	successfulTurnVerifier     SuccessfulTurnVerifier
	internalAPIURL             string
	internalAPISecret          string
	logger                     zerolog.Logger
	maxConcurrent              int
	cancels                    *CancelRegistry
	threadCancels              *ThreadCancelRegistry // optional — enables per-tab SIGINT
	nodeID                     string
	isDraining                 func() bool
	agentPRPromptEnabled       bool
	agentPRPublicationEnabled  bool
	prePRReviewEnabled         bool
	publicationIntents         publicationintent.PublicationIntentCoordinator
}

type ChangesetMaterializationResult struct {
	WorkingBranch string
	WorktreePath  string
	BaseHeadSHA   string
	HeadSHA       string
	Diff          string
}

type ChangesetDiffResult struct {
	HeadSHA string
	Diff    string
}

type ChangesetRestackResult struct {
	BaseHeadSHA string
	HeadSHA     string
	Diff        string
	Conflict    bool
	Message     string
}

func (o *Orchestrator) applyPrimaryChangesetWorkDir(ctx context.Context, session *models.Session, cfg *SandboxConfig) error {
	lookup, ok := o.sessions.(interface {
		GetPrimaryChangesetWorktreePath(context.Context, uuid.UUID, uuid.UUID) (*string, error)
	})
	if !ok || session == nil || cfg == nil {
		return nil
	}
	worktreePath, err := lookup.GetPrimaryChangesetWorktreePath(ctx, session.OrgID, session.ID)
	if err != nil {
		return err
	}
	if worktreePath != nil && strings.TrimSpace(*worktreePath) != "" {
		cfg.WorkDir = *worktreePath
	}
	return nil
}

func (o *Orchestrator) applyTargetChangesetWorkDir(ctx context.Context, session *models.Session, changesetID *uuid.UUID, cfg *SandboxConfig) error {
	if changesetID == nil {
		return o.applyPrimaryChangesetWorkDir(ctx, session, cfg)
	}
	lookup, ok := o.sessions.(interface {
		GetChangesetWorktreePath(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (*string, error)
	})
	if !ok || session == nil || cfg == nil {
		return nil
	}
	worktreePath, err := lookup.GetChangesetWorktreePath(ctx, session.OrgID, session.ID, *changesetID)
	if err != nil {
		return err
	}
	if worktreePath == nil || strings.TrimSpace(*worktreePath) == "" {
		return errors.New("target changeset is not materialized")
	}
	cfg.WorkDir = *worktreePath
	return nil
}

func (o *Orchestrator) CaptureChangesetDiff(ctx context.Context, session *models.Session, changeset models.SessionChangeset) (ChangesetDiffResult, error) {
	if session == nil || session.ContainerID == nil || strings.TrimSpace(*session.ContainerID) == "" {
		return ChangesetDiffResult{}, ErrChangesetSandboxUnavailable
	}
	if changeset.WorktreePath == nil || changeset.BaseHeadSHA == nil {
		return ChangesetDiffResult{}, errors.New("changeset is not materialized")
	}
	sandbox := &Sandbox{ID: *session.ContainerID, Provider: o.provider.Name(), WorkDir: *changeset.WorktreePath, HomeDir: DefaultSandboxConfig().HomeDir}
	cmd := fmt.Sprintf("git -C '%s' rev-parse HEAD && git -C '%s' diff --binary '%s' -- .", shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(*changeset.BaseHeadSHA))
	var stdout, stderr bytes.Buffer
	code, err := o.provider.Exec(ctx, sandbox, cmd, &stdout, &stderr)
	if err != nil || code != 0 {
		return ChangesetDiffResult{}, fmt.Errorf("capture changeset diff: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	output := stdout.String()
	newline := strings.IndexByte(output, '\n')
	if newline < 0 {
		return ChangesetDiffResult{}, errors.New("capture changeset diff: git returned no head line")
	}
	return ChangesetDiffResult{HeadSHA: strings.TrimSpace(output[:newline]), Diff: output[newline+1:]}, nil
}

var ErrChangesetSandboxUnavailable = errors.New("changeset materialization requires a live session sandbox")
var ErrChangesetDiskBudget = errors.New("insufficient sandbox disk for another changeset worktree")

// MaterializeChangeset creates a worktree from the changeset's direct base in
// the session's live sandbox. Independent changesets fetch the target branch;
// stacked changesets use the already-materialized parent branch. Dependency installation remains
// lazy: the worktree shares Git objects immediately and bootstrap/install work
// runs only when the branch is first used by an agent or preview.
func (o *Orchestrator) MaterializeChangeset(ctx context.Context, session *models.Session, changeset models.SessionChangeset, patch string) (ChangesetMaterializationResult, error) {
	if session == nil || session.ContainerID == nil || strings.TrimSpace(*session.ContainerID) == "" {
		return ChangesetMaterializationResult{}, ErrChangesetSandboxUnavailable
	}
	workDir := DefaultSandboxConfig().WorkDir
	if session.RepositoryID != nil {
		repo, err := o.repositories.GetByID(ctx, session.OrgID, *session.RepositoryID)
		if err != nil {
			return ChangesetMaterializationResult{}, fmt.Errorf("resolve changeset repository: %w", err)
		}
		if slug := SlugForRepo(repo.FullName); slug != "" {
			workDir = DefaultSandboxConfig().HomeDir + "/" + slug
		}
	}
	sandbox := &Sandbox{ID: *session.ContainerID, Provider: o.provider.Name(), WorkDir: workDir, HomeDir: DefaultSandboxConfig().HomeDir}
	var diskOut, diskErr bytes.Buffer
	code, err := o.provider.Exec(ctx, sandbox, "df -Pk '"+shellEscapeSingleQuote(workDir)+"' | awk 'NR==2 {print $4}'", &diskOut, &diskErr)
	if err != nil || code != 0 {
		return ChangesetMaterializationResult{}, fmt.Errorf("inspect sandbox disk budget: %w: %s", err, strings.TrimSpace(diskErr.String()))
	}
	availableKB, err := strconv.ParseInt(strings.TrimSpace(diskOut.String()), 10, 64)
	if err != nil {
		return ChangesetMaterializationResult{}, fmt.Errorf("parse sandbox disk budget: %w", err)
	}
	const minimumWorktreeAvailableKB = 512 * 1024
	if availableKB < minimumWorktreeAvailableKB {
		return ChangesetMaterializationResult{}, fmt.Errorf("%w: %d KiB available, %d KiB required", ErrChangesetDiskBudget, availableKB, minimumWorktreeAvailableKB)
	}
	branchSlug := strings.Trim(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return '-'
	}, changeset.Title), "-")
	if branchSlug == "" {
		branchSlug = "pull-request"
	}
	if len(branchSlug) > 36 {
		branchSlug = strings.TrimRight(branchSlug[:36], "-")
	}
	workingBranch := fmt.Sprintf("143/%s/%d-%s", session.ID.String()[:8], changeset.OrderIndex+1, branchSlug)
	worktreePath := fmt.Sprintf("%s/.143/changesets/%s", DefaultSandboxConfig().HomeDir, changeset.ID.String())
	baseRef := "FETCH_HEAD"
	prepareBase := fmt.Sprintf("git -C '%s' fetch --quiet origin '%s'", shellEscapeSingleQuote(workDir), shellEscapeSingleQuote(changeset.TargetBranch))
	if changeset.StackedOnChangesetID != nil {
		baseRef = changeset.BaseBranch
		prepareBase = fmt.Sprintf("git -C '%s' show-ref --verify --quiet 'refs/heads/%s'", shellEscapeSingleQuote(workDir), shellEscapeSingleQuote(baseRef))
	}
	cmd := fmt.Sprintf("%s && mkdir -p '%s/.143/changesets' && git -C '%s' worktree add -b '%s' '%s' '%s' && git -C '%s' rev-parse HEAD",
		prepareBase, shellEscapeSingleQuote(DefaultSandboxConfig().HomeDir), shellEscapeSingleQuote(workDir),
		shellEscapeSingleQuote(workingBranch), shellEscapeSingleQuote(worktreePath), shellEscapeSingleQuote(baseRef), shellEscapeSingleQuote(worktreePath))
	var stdout, stderr bytes.Buffer
	code, err = o.provider.Exec(ctx, sandbox, cmd, &stdout, &stderr)
	if err != nil || code != 0 {
		return ChangesetMaterializationResult{}, fmt.Errorf("create changeset worktree: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	headSHA := strings.TrimSpace(stdout.String())
	if headSHA == "" {
		return ChangesetMaterializationResult{}, errors.New("create changeset worktree: git returned an empty head SHA")
	}
	cleanup := func() {
		cleanupCmd := fmt.Sprintf("git -C '%s' worktree remove --force '%s' && git -C '%s' branch -D '%s'", shellEscapeSingleQuote(workDir), shellEscapeSingleQuote(worktreePath), shellEscapeSingleQuote(workDir), shellEscapeSingleQuote(workingBranch))
		var cleanupErr bytes.Buffer
		if code, err := o.provider.Exec(context.WithoutCancel(ctx), sandbox, cleanupCmd, io.Discard, &cleanupErr); err != nil || code != 0 {
			o.logger.Warn().Err(err).Str("changeset_id", changeset.ID.String()).Str("stderr", strings.TrimSpace(cleanupErr.String())).Msg("failed to clean up partial changeset worktree")
		}
	}
	if strings.TrimSpace(patch) != "" {
		patchPath := worktreePath + "/.143-split.patch"
		if err := o.provider.WriteFile(ctx, sandbox, patchPath, []byte(patch)); err != nil {
			cleanup()
			return ChangesetMaterializationResult{}, fmt.Errorf("write changeset split patch: %w", err)
		}
		applyCmd := fmt.Sprintf("git -C '%s' apply --whitespace=nowarn '%s' && rm -f '%s'", shellEscapeSingleQuote(worktreePath), shellEscapeSingleQuote(patchPath), shellEscapeSingleQuote(patchPath))
		var applyErr bytes.Buffer
		if code, err := o.provider.Exec(ctx, sandbox, applyCmd, io.Discard, &applyErr); err != nil || code != 0 {
			cleanup()
			return ChangesetMaterializationResult{}, fmt.Errorf("apply changeset split patch: %w: %s", err, strings.TrimSpace(applyErr.String()))
		}
		checkpointCmd := fmt.Sprintf("git -C '%s' add -A && git -C '%s' -c user.name='143 Changeset' -c user.email='noreply@143.dev' commit -m 'Materialize %s' --quiet",
			shellEscapeSingleQuote(worktreePath), shellEscapeSingleQuote(worktreePath), shellEscapeSingleQuote(changeset.Title))
		var checkpointErr bytes.Buffer
		if code, err := o.provider.Exec(ctx, sandbox, checkpointCmd, io.Discard, &checkpointErr); err != nil || code != 0 {
			cleanup()
			return ChangesetMaterializationResult{}, fmt.Errorf("checkpoint changeset split patch: %w: %s", err, strings.TrimSpace(checkpointErr.String()))
		}
	}
	captured, err := o.CaptureChangesetDiff(ctx, session, models.SessionChangeset{WorktreePath: &worktreePath, BaseHeadSHA: &headSHA})
	if err != nil {
		cleanup()
		return ChangesetMaterializationResult{}, err
	}
	return ChangesetMaterializationResult{WorkingBranch: workingBranch, WorktreePath: worktreePath, BaseHeadSHA: headSHA, HeadSHA: captured.HeadSHA, Diff: captured.Diff}, nil
}

func (o *Orchestrator) CheckpointChangeset(ctx context.Context, session *models.Session, changeset models.SessionChangeset, message string) (ChangesetDiffResult, error) {
	if session == nil || session.ContainerID == nil || changeset.WorktreePath == nil {
		return ChangesetDiffResult{}, ErrChangesetSandboxUnavailable
	}
	sandbox := &Sandbox{ID: *session.ContainerID, Provider: o.provider.Name(), WorkDir: *changeset.WorktreePath, HomeDir: DefaultSandboxConfig().HomeDir}
	if strings.TrimSpace(message) == "" {
		message = "Update " + changeset.Title
	}
	cmd := fmt.Sprintf("if ! git -C '%s' diff --quiet -- . || ! git -C '%s' diff --cached --quiet -- .; then git -C '%s' add -A && git -C '%s' -c user.name='143 Changeset' -c user.email='noreply@143.dev' commit -m '%s' --quiet; fi",
		shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(message))
	var stderr bytes.Buffer
	if code, err := o.provider.Exec(ctx, sandbox, cmd, io.Discard, &stderr); err != nil || code != 0 {
		return ChangesetDiffResult{}, fmt.Errorf("checkpoint changeset: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return o.CaptureChangesetDiff(ctx, session, changeset)
}

func (o *Orchestrator) RestackChangeset(ctx context.Context, session *models.Session, changeset models.SessionChangeset, baseRef string) (ChangesetRestackResult, error) {
	if session == nil || session.ContainerID == nil || changeset.WorktreePath == nil || changeset.BaseHeadSHA == nil {
		return ChangesetRestackResult{}, ErrChangesetSandboxUnavailable
	}
	sandbox := &Sandbox{ID: *session.ContainerID, Provider: o.provider.Name(), WorkDir: *changeset.WorktreePath, HomeDir: DefaultSandboxConfig().HomeDir}
	prepare := "true"
	if baseRef == "" {
		baseRef = "origin/" + changeset.BaseBranch
		prepare = fmt.Sprintf("git -C '%s' fetch --quiet origin '%s'", shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(changeset.BaseBranch))
	}
	cmd := fmt.Sprintf("%s && base=$(git -C '%s' rev-parse '%s') && if git -C '%s' rebase --onto \"$base\" '%s'; then printf '__143_BASE_SHA=%%s\\n' \"$base\"; else git -C '%s' rebase --abort >/dev/null 2>&1 || true; exit 79; fi",
		prepare, shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(baseRef), shellEscapeSingleQuote(*changeset.WorktreePath), shellEscapeSingleQuote(*changeset.BaseHeadSHA), shellEscapeSingleQuote(*changeset.WorktreePath))
	var stdout, stderr bytes.Buffer
	code, err := o.provider.Exec(ctx, sandbox, cmd, &stdout, &stderr)
	if err != nil {
		return ChangesetRestackResult{}, fmt.Errorf("restack changeset: %w", err)
	}
	if code == 79 {
		return ChangesetRestackResult{Conflict: true, Message: strings.TrimSpace(stderr.String())}, nil
	}
	if code != 0 {
		return ChangesetRestackResult{}, fmt.Errorf("restack changeset failed (exit %d): %s", code, strings.TrimSpace(stderr.String()))
	}
	baseHead := ""
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.HasPrefix(line, "__143_BASE_SHA=") {
			baseHead = strings.TrimPrefix(line, "__143_BASE_SHA=")
		}
	}
	if baseHead == "" {
		return ChangesetRestackResult{}, errors.New("restack changeset returned no base head")
	}
	captured, err := o.CaptureChangesetDiff(ctx, session, models.SessionChangeset{WorktreePath: changeset.WorktreePath, BaseHeadSHA: &baseHead})
	if err != nil {
		return ChangesetRestackResult{}, err
	}
	return ChangesetRestackResult{BaseHeadSHA: baseHead, HeadSHA: captured.HeadSHA, Diff: captured.Diff}, nil
}

// CancelThreadByID asks the thread-scoped cancel registry to SIGINT the
// in-flight agent for the given thread. Returns false when no live entry
// exists (the run already finished). Safe to call without a registry; just
// returns false.
func (o *Orchestrator) CancelThreadByID(threadID uuid.UUID) bool {
	if o.threadCancels == nil {
		return false
	}
	return o.threadCancels.CancelThread(threadID)
}

// CancelThreadTurnByID delivers a delayed interrupt only to its original turn.
func (o *Orchestrator) CancelThreadTurnByID(threadID uuid.UUID, expectedTurn int) bool {
	return o.threadCancels != nil && o.threadCancels.CancelThreadTurn(threadID, expectedTurn)
}

// CancelSessionByID asks the session-scoped cancel registry to interrupt the
// in-flight agent for the given session. It is used by worker-targeted cancel
// jobs when the public API process is not the worker that owns the live handle.
func (o *Orchestrator) CancelSessionByID(sessionID uuid.UUID) bool {
	if o.cancels == nil {
		return false
	}
	return o.cancels.CancelSession(sessionID)
}

// RequestSessionStopByID asks the session-scoped cancel registry to interrupt
// a live agent with a typed non-default stop reason. Worker drain uses this so
// platform interruption does not masquerade as user cancellation.
func (o *Orchestrator) RequestSessionStopByID(sessionID uuid.UUID, reason StopReason) bool {
	if o.cancels == nil {
		return false
	}
	return o.cancels.RequestStop(sessionID, reason, 30*time.Second)
}

// honorPendingCancelRequest consumes a durable session cancel request and
// delivers it to the local cancel registry. It reports whether a request was
// pending.
func (o *Orchestrator) honorPendingCancelRequest(ctx context.Context, orgID, sessionID uuid.UUID, log zerolog.Logger) bool {
	if o.cancels == nil || o.sessions == nil {
		return false
	}
	pending, err := o.sessions.ConsumeCancelRequest(ctx, orgID, sessionID)
	if err != nil {
		log.Warn().Err(err).Msg("failed to consume pending session cancel request")
		return false
	}
	if !pending {
		return false
	}
	if !o.cancels.CancelSession(sessionID) {
		log.Warn().Msg("pending session cancel request found no local cancel registry entry")
	}
	return true
}

type workspaceSnapshotUpdater interface {
	UpdateWorkspaceSnapshot(ctx context.Context, orgID, sessionID uuid.UUID, snapshotKey string, result *models.SessionResult) error
}

// RevertThread applies a thread's stored diff in reverse against the latest
// durable session snapshot, then snapshots the resulting workspace and updates
// the session diff metadata so the UI reflects the reverted state.
func (o *Orchestrator) RevertThread(ctx context.Context, session *models.Session, thread *models.SessionThread) error {
	if session == nil {
		return fmt.Errorf("revert thread: session is nil")
	}
	if thread == nil {
		return fmt.Errorf("revert thread: thread is nil")
	}
	if thread.Diff == nil || strings.TrimSpace(*thread.Diff) == "" {
		return fmt.Errorf("revert thread: thread diff is empty")
	}
	if session.SnapshotKey == nil || *session.SnapshotKey == "" {
		return fmt.Errorf("revert thread: session snapshot is unavailable")
	}
	if o.snapshots == nil {
		return fmt.Errorf("revert thread: snapshot store is unavailable")
	}

	updater, ok := o.sessions.(workspaceSnapshotUpdater)
	if !ok {
		return fmt.Errorf("revert thread: session store does not support workspace snapshot updates")
	}

	sandboxCfg := DefaultSandboxConfig()
	sandboxCfg.OrgID = session.OrgID.String()
	sandboxCfg.SessionID = session.ID.String()
	if slug, err := o.sessionRepoSlug(ctx, session); err != nil {
		return fmt.Errorf("revert thread: resolve workdir: %w", err)
	} else if slug != "" {
		sandboxCfg.WorkDir = sandboxCfg.HomeDir + "/" + slug
	}
	if err := o.applyPrimaryChangesetWorkDir(ctx, session, &sandboxCfg); err != nil {
		return fmt.Errorf("revert thread: resolve primary changeset worktree: %w", err)
	}
	if err := ApplyOrgSandboxNetworkSettings(ctx, o.orgs, session.OrgID, o.staticEgress, &sandboxCfg); err != nil {
		return fmt.Errorf("revert thread: resolve sandbox network: %w", err)
	}

	sandbox, err := HydrateSandboxFromSnapshot(ctx, o.provider, o.snapshots, *session.SnapshotKey, sandboxCfg)
	if err != nil {
		return fmt.Errorf("revert thread: hydrate sandbox: %w", err)
	}
	defer func() {
		if destroyErr := o.provider.Destroy(context.Background(), sandbox); destroyErr != nil {
			o.logger.Warn().Err(destroyErr).Str("session_id", session.ID.String()).Msg("failed to destroy revert sandbox")
		}
	}()

	patchPath := path.Join(sandbox.HomeDir, ".143-thread-revert.patch")
	if err := o.provider.WriteFile(ctx, sandbox, patchPath, []byte(*thread.Diff)); err != nil {
		return fmt.Errorf("revert thread: write patch: %w", err)
	}

	var stdout, stderr bytes.Buffer
	applyCmd := fmt.Sprintf("git apply -R '%s'", shellEscapeSingleQuote(patchPath))
	exitCode, err := o.provider.Exec(ctx, sandbox, applyCmd, &stdout, &stderr)
	if err != nil {
		return fmt.Errorf("revert thread: apply reverse patch: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("revert thread: apply reverse patch exited with code %d: %s", exitCode, strings.TrimSpace(stderr.String()))
	}

	targetBranch := ""
	if session.TargetBranch != nil {
		targetBranch = *session.TargetBranch
	}
	diff, diffErr := o.collectWorkspaceDiff(ctx, sandbox, derefString(session.BaseCommitSHA), targetBranch)
	if diffErr != nil && !errors.Is(diffErr, errNoBaseCommitSHA) {
		return fmt.Errorf("revert thread: collect session diff: %w", diffErr)
	}

	newSnapshotKey, _, err := o.snapshotSession(ctx, session, sandbox, nil)
	if err != nil {
		return fmt.Errorf("revert thread: snapshot updated workspace: %w", err)
	}
	if newSnapshotKey == "" && session.SnapshotKey != nil {
		newSnapshotKey = *session.SnapshotKey
	}

	result := &models.SessionResult{
		DiffBaseCommitSHA: session.BaseCommitSHA,
		DiffCollectedAt:   timePtr(time.Now().UTC()),
	}
	if diff != "" {
		result.Diff = &diff
	}
	if err := updater.UpdateWorkspaceSnapshot(ctx, session.OrgID, session.ID, newSnapshotKey, result); err != nil {
		return fmt.Errorf("revert thread: persist workspace snapshot: %w", err)
	}
	return nil
}

// DurableCheckpoint is the latest fully committed resume boundary for a
// session. Recovery may resume from this checkpoint, but never from newer
// in-memory state that was not durably persisted.
type DurableCheckpoint struct {
	Turn           int
	SnapshotKey    string
	AgentSessionID string
}

// ContinueSessionOptions carries execution-scoped overrides for a follow-up
// turn. Threaded sessions use this to run a tab with its selected agent/model
// while keeping the parent session row as the shared sandbox/session identity.
type ContinueSessionOptions struct {
	ExecutionPurpose     models.SessionExecutionPurpose
	RecoveryRuntimeID    *uuid.UUID
	RecoveryMessageIDs   []int64
	AgentType            models.AgentType
	ModelOverride        *string
	ReasoningEffort      *models.ReasoningEffort
	ThreadAgentSessionID *string
	ResultAgentSessionID *string
	PRRepair             *PRRepairContinueOptions
	PRFeedback           *PRFeedbackContinueOptions
	AutomationTurn       *AutomationTurnContinueOptions
	CodeReviewTurn       *CodeReviewTurnContinueOptions
	HumanInputRequestID  *uuid.UUID
	QueuedMessageID      *int64
	ChangesetID          *uuid.UUID

	// ThreadID, when set, identifies the agent tab this turn belongs to.
	// The orchestrator passes it to the thread cancel registry so a
	// per-tab Cancel can SIGINT only the matching agent process. nil
	// disables thread-scoped cancel and falls back to the legacy
	// session-level CancelRegistry behavior.
	ThreadID *uuid.UUID

	// OnTurnComplete fires after a successful turn with the agent's full
	// result. The thread continuation handler uses this both to emit file-
	// attribution events (from result.Diff) and to persist per-tab turn
	// metadata (result.Summary and result.Diff) onto
	// the thread row so revert and the summary panel have data. Errors are
	// swallowed by the orchestrator: per-tab bookkeeping is operational,
	// not critical to the turn itself.
	OnTurnComplete func(result *AgentResult)
}

type PRRepairContinueOptions struct {
	PullRequestID     uuid.UUID
	RepairRunID       uuid.UUID
	PullRequestNumber int
	CommandType       models.PullRequestRepairActionType
	HealthVersion     int64
	HeadSHA           string
	WorkspaceMode     models.PullRequestRepairWorkspaceMode
}

// AutomationTurnContinueOptions identifies a per-target automation turn
// (design doc 125): one run of a per_target automation continuing the
// pull request's owned session. The structured prompt is the turn's user
// message; the visible copy was inserted by the ownership transaction.
// Workspace preparation at the head SHA, the delta, and the result marker
// land with the orchestrator turn path.
type AutomationTurnContinueOptions struct {
	RunID             uuid.UUID
	TargetGeneration  int
	TurnNumber        int
	PullRequestNumber int
	HeadSHA           string
	ContinuationMode  models.AutomationRunContinuationMode
	StructuredPrompt  string
}

// PRFeedbackContinueOptions identifies an automatic feedback-follow-through
// turn. It is deliberately distinct from repair commands so feedback jobs
// cannot accidentally inherit repair command semantics or user-message input.
type PRFeedbackContinueOptions struct {
	BatchID           uuid.UUID
	PullRequestID     uuid.UUID
	PullRequestNumber int
	HeadSHA           string
	WorkspaceMode     models.PRFeedbackWorkspaceMode
	StructuredPrompt  string
}

// OrchestratorConfig holds the dependencies for creating an Orchestrator.
type OrchestratorConfig struct {
	Provider                   SandboxProvider
	Adapters                   map[models.AgentType]AgentAdapter
	Sessions                   SessionStore
	SessionLogs                SessionLogStore
	SessionQuestions           SessionQuestionStore
	HumanInputRequests         SessionHumanInputRequestStore
	SessionMessages            SessionMessageStore
	SessionThreads             SessionThreadStore
	PackageCredentials         PackageRegistryCredentialResolver
	CodeReviewRoles            CodeReviewRoleResolver // optional — nil retains full repository preparation
	SessionIssueLinks          SessionIssueLinkStore
	IssueSnapshots             SessionIssueSnapshotStore
	ProjectTasks               ProjectTaskUpdater               // optional — updates project tasks on run completion
	AutomationRuns             AutomationRunUpdater             // optional — updates automation_runs on session completion
	AutomationGoalImprovements AutomationGoalImprovementUpdater // optional — updates goal-improvement proposals on analysis session completion
	PagerDutyWritebacker       PagerDutySessionWritebacker      // optional — writes terminal PagerDuty session status updates
	Issues                     IssueStore
	Repositories               RepositoryStore
	Orgs                       OrgStore
	Jobs                       JobStore
	GitHub                     GitHubTokenProvider
	CodexAuth                  CodexAuthProvider      // optional — enables ChatGPT OAuth for Codex agent
	ClaudeCodeAuth             ClaudeCodeAuthProvider // optional — enables Claude subscription OAuth for Claude Code agent
	Credentials                CredentialProvider
	Memory                     MemoryService            // optional — injects learned memories into agent prompts
	CodingCredentials          CodingCredentialProvider // optional — preferred unified resolver; consulted before the legacy cascade
	Snapshots                  storage.SnapshotStore    // optional — enables multi-turn snapshot/restore
	Uploads                    storage.UploadStore      // optional — resolves session uploads into sandbox files
	FileReader                 sandbox.FileReader       // optional — enables proactive mention-index warmup
	MentionIndexes             *workspace.MentionIndexCache
	UsageTracker               UsageRecorder        // optional — enables billing observability
	SandboxCapacity            *SandboxCapacityGate // optional — gates new local sandbox creation
	StaticEgress               StaticEgressRuntimeConfig
	ThreadRuntimes             ThreadRuntimeStore    // optional — records per-thread live runtime ownership
	ThreadInbox                ThreadInboxStore      // optional — durable per-thread input delivery log
	ActivityPhases             *ActivityPhaseService // optional — records authoritative execution phases
	SandboxHolders             SessionSandboxHolderStore
	Cancels                    *CancelRegistry       // optional — enables session cancellation from API
	ThreadCancels              *ThreadCancelRegistry // optional — enables per-tab cancellation from API
	OrgSettingsCache           *OrgSettingsCache     // optional — caches Amp/Pi agent_config lookups across session starts
	// Env owns env resolution + auth pre-flight + Codex auth injection,
	// shared with the PM service. Optional: when nil, NewOrchestrator
	// constructs an AgentEnv from the other OrchestratorConfig fields so
	// existing call sites (notably tests) don't have to change.
	Env *AgentEnv
	// IdentityResolver picks a fresh GitHub token for each session (user
	// OAuth → App installation token fallback). Optional — when nil, the
	// orchestrator falls back to the legacy GITHUB_TOKEN env-var injection
	// path with no credential-helper. Pair with SandboxAuth and Users.
	IdentityResolver *identity.Resolver
	// SandboxAuth is the host-side socket server that the in-sandbox
	// 143-tools helper dials for fresh credentials. Required when
	// IdentityResolver is set.
	SandboxAuth SandboxAuthServer
	// Users looks up the triggering user record for the App-token
	// Co-authored-by trailer. Required when IdentityResolver is set and
	// the org has any user-triggered sessions.
	Users                     UserLookup
	EvalBootstraps            EvalBootstrapLookup
	SuccessfulTurnVerifier    SuccessfulTurnVerifier // optional — automatic preview verification
	InternalAPIURL            string
	InternalAPISecret         string
	NodeID                    string
	IsDraining                func() bool
	AgentPRPromptEnabled      bool
	AgentPRPublicationEnabled bool
	PrePRReviewEnabled        bool
	PublicationIntents        publicationintent.PublicationIntentCoordinator
	Logger                    zerolog.Logger
	MaxConcurrent             int
}

type sandboxGitHubAuthState struct {
	source string
	userID *uuid.UUID
}

// NewOrchestrator creates an Orchestrator with the given dependencies.
func NewOrchestrator(cfg OrchestratorConfig) *Orchestrator {
	maxConcurrent := cfg.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrent
	}

	// Fall back to constructing an AgentEnv from the inlined config fields when
	// the caller didn't pass one. main.go passes Env explicitly so PM can share
	// it; tests leave it nil and get a functionally equivalent AgentEnv for free.
	env := cfg.Env
	if env == nil {
		env = NewAgentEnv(AgentEnvDeps{
			Credentials:       cfg.Credentials,
			CodingCredentials: cfg.CodingCredentials,
			Orgs:              cfg.Orgs,
			OrgSettingsCache:  cfg.OrgSettingsCache,
			CodexAuth:         cfg.CodexAuth,
			ClaudeCodeAuth:    cfg.ClaudeCodeAuth,
			Provider:          cfg.Provider,
			Logger:            cfg.Logger,
		})
	}

	return &Orchestrator{
		provider:                   cfg.Provider,
		adapters:                   cfg.Adapters,
		sessions:                   cfg.Sessions,
		agentRunLogs:               cfg.SessionLogs,
		agentRunQuestions:          cfg.SessionQuestions,
		humanInputRequests:         cfg.HumanInputRequests,
		sessionMessages:            cfg.SessionMessages,
		sessionThreads:             cfg.SessionThreads,
		codeReviewRoles:            cfg.CodeReviewRoles,
		packageCredentials:         cfg.PackageCredentials,
		sessionIssueLinks:          cfg.SessionIssueLinks,
		issueSnapshots:             cfg.IssueSnapshots,
		projectTasks:               cfg.ProjectTasks,
		automationRuns:             cfg.AutomationRuns,
		automationGoalImprovements: cfg.AutomationGoalImprovements,
		pagerDutyWritebacker:       cfg.PagerDutyWritebacker,
		issues:                     cfg.Issues,
		repositories:               cfg.Repositories,
		orgs:                       cfg.Orgs,
		jobs:                       cfg.Jobs,
		github:                     cfg.GitHub,
		claudeCodeAuth:             cfg.ClaudeCodeAuth,
		credentials:                cfg.Credentials,
		memory:                     cfg.Memory,
		snapshots:                  cfg.Snapshots,
		uploads:                    cfg.Uploads,
		fileReader:                 cfg.FileReader,
		mentionIndexes:             cfg.MentionIndexes,
		usageTracker:               cfg.UsageTracker,
		sandboxCapacity:            cfg.SandboxCapacity,
		staticEgress:               cfg.StaticEgress,
		threadRuntimes:             cfg.ThreadRuntimes,
		threadInbox:                cfg.ThreadInbox,
		activityPhases:             cfg.ActivityPhases,
		sandboxHolders:             cfg.SandboxHolders,
		env:                        env,
		identityResolver:           cfg.IdentityResolver,
		sandboxAuth:                cfg.SandboxAuth,
		users:                      cfg.Users,
		evalBootstraps:             cfg.EvalBootstraps,
		successfulTurnVerifier:     cfg.SuccessfulTurnVerifier,
		internalAPIURL:             cfg.InternalAPIURL,
		internalAPISecret:          cfg.InternalAPISecret,
		cancels:                    cfg.Cancels,
		threadCancels:              cfg.ThreadCancels,
		logger:                     cfg.Logger,
		maxConcurrent:              maxConcurrent,
		nodeID:                     cfg.NodeID,
		isDraining:                 cfg.IsDraining,
		agentPRPromptEnabled:       cfg.AgentPRPromptEnabled,
		agentPRPublicationEnabled:  cfg.AgentPRPublicationEnabled,
		prePRReviewEnabled:         cfg.PrePRReviewEnabled,
		publicationIntents:         cfg.PublicationIntents,
	}
}

// SetPublicationIntentCoordinator supports late binding in worker processes,
// where the shared coordinator is assembled after the orchestrator.
func (o *Orchestrator) SetPublicationIntentCoordinator(coordinator publicationintent.PublicationIntentCoordinator) {
	o.publicationIntents = coordinator
}

// SetSuccessfulTurnVerifier supports late binding on worker processes, where
// the preview manager is constructed after the core agent services.
func (o *Orchestrator) SetSuccessfulTurnVerifier(verifier SuccessfulTurnVerifier) {
	o.successfulTurnVerifier = verifier
}

func (o *Orchestrator) verifySuccessfulTurn(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult, log zerolog.Logger) {
	if o.successfulTurnVerifier == nil || session == nil || result == nil {
		return
	}
	diff := strings.TrimSpace(result.Diff)
	revision := session.WorkspaceRevision
	if diff != "" {
		revision++
	}
	if err := o.successfulTurnVerifier.VerifySuccessfulTurn(ctx, SuccessfulTurnVerification{
		Session: session, Sandbox: sandbox, Result: result, WorkspaceRevision: revision, Diff: diff,
	}); err != nil {
		// Automatic preview verification is advisory: it records durable
		// evidence and surfaces results in the session preview UI, but must not
		// fail an otherwise-successful coding turn. Adapter fix-and-resume is not
		// yet wired (see design doc Phase 3), so a verification failure has no
		// in-turn remediation path and gating it would drop the completed turn's
		// output and mark the session failed with no way to recover.
		log.Warn().Err(err).Int64("workspace_revision", revision).Msg("automatic preview verification did not complete")
	}
}

func (o *Orchestrator) SetPagerDutyWritebacker(writebacker PagerDutySessionWritebacker) {
	if o == nil {
		return
	}
	o.pagerDutyWritebacker = writebacker
}

func (o *Orchestrator) warmMentionIndexFromSandbox(ctx context.Context, session *models.Session, liveSandbox *Sandbox, snapshotKey string, log zerolog.Logger) {
	if o == nil || o.mentionIndexes == nil || o.fileReader == nil || session == nil || liveSandbox == nil || snapshotKey == "" {
		return
	}

	cacheSession := *session
	cacheSession.SnapshotKey = &snapshotKey
	reader := workspace.NewLiveContainerReader(o.fileReader, liveSandbox.ID, liveSandbox.WorkDir)
	index, err := workspace.BuildMentionIndex(ctx, reader)
	if err != nil {
		log.Warn().Err(err).Str("snapshot_key", snapshotKey).Msg("failed to build proactive mention index from live sandbox")
		return
	}
	if err := o.mentionIndexes.Warm(ctx, workspace.SessionMentionIndexCacheKey(&cacheSession), index); err != nil {
		log.Warn().Err(err).Str("snapshot_key", snapshotKey).Msg("failed to warm proactive mention index")
	}
	// Also warm the cross-turn stale alias. The exact key above is
	// snapshot-flavored and the composer handler looks up a live-flavored
	// key while the container is still running, so without the alias this
	// warm never reaches the @-mention picker's cache lookups.
	if err := o.mentionIndexes.Warm(ctx, workspace.SessionMentionIndexStaleCacheKey(&cacheSession), index); err != nil {
		log.Warn().Err(err).Str("snapshot_key", snapshotKey).Msg("failed to warm proactive mention index alias")
	}
}

func (o *Orchestrator) warmMentionIndexFromSandboxAsync(ctx context.Context, session *models.Session, liveSandbox *Sandbox, snapshotKey string, log zerolog.Logger) {
	if o == nil || o.mentionIndexes == nil || o.fileReader == nil || session == nil || liveSandbox == nil || snapshotKey == "" {
		return
	}

	sessionCopy := *session
	sandboxCopy := *liveSandbox
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Warn().Interface("panic", r).Str("snapshot_key", snapshotKey).Msg("panic warming proactive mention index")
			}
		}()

		baseCtx := context.Background()
		if ctx != nil {
			baseCtx = context.WithoutCancel(ctx)
		}
		warmCtx, cancel := context.WithTimeout(baseCtx, mentionIndexWarmTimeout)
		defer cancel()
		o.warmMentionIndexFromSandbox(warmCtx, &sessionCopy, &sandboxCopy, snapshotKey, log)
	}()
}

func defaultSandboxPATH() string {
	return DefaultSandboxPATH
}

func prependSandboxBinDir(env map[string]string, homeDir string) {
	if env == nil || homeDir == "" {
		return
	}
	// Use path (not path/filepath) intentionally: this builds an in-container
	// Linux path, and the orchestrator may run on a darwin host where
	// path/filepath would emit OS-native separators.
	binDir := path.Join(homeDir, ".local", "bin")
	current := env["PATH"]
	if current == "" {
		env["PATH"] = binDir + ":" + defaultSandboxPATH()
		return
	}
	for _, segment := range strings.Split(current, ":") {
		if segment == binDir {
			return
		}
	}
	env["PATH"] = binDir + ":" + current
}

// sandboxAuthOrgSettings loads the org's PR-authorship policy for the
// resolver. We surface lookup/parse errors rather than silently defaulting
// to UserPreferred: an org configured for app_only or user_required would
// otherwise issue a token under the wrong policy on a transient DB blip,
// which can leak the wrong identity onto a commit. With no orgs store
// wired (a few test paths) we still default — there's no source of truth
// to consult.
func (o *Orchestrator) sandboxAuthOrgSettings(ctx context.Context, orgID uuid.UUID) (models.OrgSettings, error) {
	settings := models.OrgSettings{PRAuthorship: models.PRAuthorshipUserPreferred}
	if o.orgs == nil {
		return settings, nil
	}
	org, err := o.orgs.GetByID(ctx, orgID)
	if err != nil {
		return settings, fmt.Errorf("load org settings for sandbox auth: %w", err)
	}
	parsed, err := models.ParseOrgSettings(org.Settings)
	if err != nil {
		return settings, fmt.Errorf("parse org settings for sandbox auth: %w", err)
	}
	return parsed, nil
}

func (o *Orchestrator) prepareSandboxGitHubAuth(
	ctx context.Context,
	run *models.Session,
	repo *models.Repository,
	fallbackToken string,
	sandboxCfg *SandboxConfig,
	log zerolog.Logger,
) (*sandboxGitHubAuthState, error) {
	if repo == nil || sandboxCfg == nil {
		return nil, nil
	}
	if run.Origin == models.SessionOriginCodeReview {
		delete(sandboxCfg.Env, "GITHUB_TOKEN")
		delete(sandboxCfg.Env, "GH_TOKEN")
	}
	if repo.FullName != "" {
		parts := strings.SplitN(repo.FullName, "/", 2)
		if len(parts) == 2 {
			sandboxCfg.Env["GITHUB_REPO_OWNER"] = parts[0]
			sandboxCfg.Env["GITHUB_REPO_NAME"] = parts[1]
		}
	}
	if o.identityResolver == nil || o.sandboxAuth == nil {
		log.Warn().
			Bool("identity_resolver_nil", o.identityResolver == nil).
			Bool("sandbox_auth_nil", o.sandboxAuth == nil).
			Bool("fallback_token_present", fallbackToken != "").
			Str("session_id", run.ID.String()).
			Msg("sandbox auth socket bridge unavailable")
		if fallbackToken != "" && run.Origin != models.SessionOriginCodeReview {
			sandboxCfg.Env["GITHUB_TOKEN"] = fallbackToken
		}
		name, email := identity.CommitIdentity(nil)
		sandboxCfg.Env[sandboxauth.GitNameEnvVar] = name
		sandboxCfg.Env[sandboxauth.GitEmailEnvVar] = email
		prependSandboxBinDir(sandboxCfg.Env, sandboxCfg.HomeDir)
		if run.TriggeredByUserID != nil && o.users != nil {
			if user, userErr := o.users.GetByID(ctx, run.OrgID, *run.TriggeredByUserID); userErr == nil {
				if trailer := identity.CoAuthorTrailer(&user); trailer != "" {
					sandboxCfg.Env[sandboxauth.CoAuthorEnvVar] = trailer
				}
			} else {
				log.Warn().Err(userErr).Str("user_id", run.TriggeredByUserID.String()).Msg("failed to load triggering user for legacy co-author trailer")
			}
		}
		return nil, nil
	}

	// We Resolve once here to capture the bootstrap-time commit identity
	// (used to populate user.name/user.email and the Co-authored-by env)
	// and to stamp the audit row with which authority issued the *initial*
	// token. The host socket re-runs Resolve on every credential request,
	// so the per-push token may legitimately differ from this snapshot if
	// the user's OAuth grant or repo access changes mid-turn — that's
	// fine for security (each push gets fresh state) but means git author
	// metadata committed inside the sandbox can lag a mid-turn identity
	// flip until the next bootstrap.
	orgSettings, err := o.sandboxAuthOrgSettings(ctx, run.OrgID)
	if err != nil {
		return nil, err
	}
	resolveCtx, resolveCancel := context.WithTimeout(ctx, 30*time.Second)
	res, err := o.identityResolver.Resolve(resolveCtx, run, repo, orgSettings, "")
	resolveCancel()
	if err != nil {
		return nil, fmt.Errorf("resolve github identity: %w", err)
	}
	// The orchestrator's deferred cleanup goes through Server.Close(sessionID),
	// which mirrors how the listener is keyed inside the Server. Listen
	// no longer returns a per-call closer — the single-owner model means
	// every error path here just runs closeSandboxAuth(run.ID, ...) and
	// the Server figures out which entry is current.
	socketPath, err := o.sandboxAuth.Listen(ctx, run.ID, run, repo, orgSettings)
	if err != nil {
		log.Error().
			Err(err).
			Str("session_id", run.ID.String()).
			Msg("sandbox auth: failed to open per-session credential socket; sandbox push will fail with ECONNREFUSED until next turn or restart")
		return nil, fmt.Errorf("open sandbox auth socket: %w", err)
	}
	log.Info().
		Str("session_id", run.ID.String()).
		Str("socket_path", socketPath).
		Str("identity_source", string(res.AuthoredBy())).
		Bool("user_token", res.IsUserToken()).
		Msg("sandbox auth: per-session credential socket wired into sandbox")
	sandboxCfg.AuthSocketPath = socketPath
	name, email := identity.CommitIdentity(res)
	sandboxCfg.Env[sandboxauth.SocketEnvVar] = sandboxauth.SandboxSocketPath
	sandboxCfg.Env[sandboxauth.GitNameEnvVar] = name
	sandboxCfg.Env[sandboxauth.GitEmailEnvVar] = email
	prependSandboxBinDir(sandboxCfg.Env, sandboxCfg.HomeDir)
	if !res.IsUserToken() && run.TriggeredByUserID != nil && o.users != nil {
		if user, userErr := o.users.GetByID(ctx, run.OrgID, *run.TriggeredByUserID); userErr == nil {
			if trailer := identity.CoAuthorTrailer(&user); trailer != "" {
				sandboxCfg.Env[sandboxauth.CoAuthorEnvVar] = trailer
			}
		} else {
			log.Warn().Err(userErr).Str("user_id", run.TriggeredByUserID.String()).Msg("failed to load triggering user for co-author trailer")
		}
	}
	authState := &sandboxGitHubAuthState{source: res.AuthoredBy()}
	if res.IsUserToken() && run.TriggeredByUserID != nil {
		authState.userID = run.TriggeredByUserID
	}
	return authState, nil
}

func (o *Orchestrator) injectInternalAPIEnv(ctx context.Context, session *models.Session, repoID *uuid.UUID, threadID *uuid.UUID, sandboxCfg *SandboxConfig, runtimeCfg runtimeConfig, log zerolog.Logger) {
	if o.internalAPIURL == "" || o.internalAPISecret == "" || session == nil || repoID == nil || sandboxCfg == nil {
		return
	}
	if sandboxCfg.Env == nil {
		sandboxCfg.Env = make(map[string]string)
	}
	// Runtime control can extend a turn beyond its soft budget. Keep the
	// token valid through the resolved hard ceiling and finalization margin,
	// even when the sandbox still carries its shorter default timeout.
	tokenTTL := max(sandboxCfg.Timeout, runtimeCfg.AbsoluteRuntimeCeiling) + 5*time.Minute
	scopes := []string{"preview:read", "preview:interact", "preview:manage"}
	turnState := automationTurnStateFromContext(ctx)
	perTargetTurn := turnState != nil
	if perTargetTurn {
		// A per-target automation turn's token carries the positive tool
		// allowlist and no preview, eval, or goal-improvement scope, so the
		// internal API refuses everything outside the list (design doc 125).
		scopes = models.PerTargetToolScopes(turnState.run.CapabilitySnapshot...)
	}
	sessionOrigin := string(session.Origin)
	var evalBootstrapRunID *uuid.UUID
	if session.Origin == models.SessionOriginEvalBootstrap && !perTargetTurn {
		if o.evalBootstraps != nil && threadID != nil && *threadID != uuid.Nil {
			if run, err := o.evalBootstraps.GetBySessionThread(ctx, session.OrgID, session.ID, *threadID); err == nil {
				evalBootstrapRunID = &run.ID
				scopes = append(scopes, "eval:add")
			} else {
				log.Warn().Err(err).Str("session_id", session.ID.String()).Str("thread_id", threadID.String()).Msg("failed to resolve eval bootstrap run for internal token claim; eval:add tool will be unavailable")
			}
		}
	}
	if session.Origin == models.SessionOriginAutomationGoalImprovement && !perTargetTurn {
		scopes = append(scopes, "automation-goal-improvement:complete")
	}
	var internalToken string
	var err error
	actionSnapshot := session.CapabilitySnapshot
	actionRunID := session.AutomationRunID
	if perTargetTurn {
		actionSnapshot = turnState.run.CapabilitySnapshot
		actionRunID = &turnState.run.ID
	}
	managementWrite := slices.ContainsFunc(actionSnapshot, func(grant models.AgentCapabilitySnapshotItem) bool {
		return grant.ID == models.AgentCapabilityAutomationManagement && models.AgentCapabilityAccessWrite.AtMost(grant.AccessLevel)
	})
	hasActions := models.HasAutomationActions(actionSnapshot)
	if actionRunID != nil && (hasActions || managementWrite) {
		// A warm sandbox receives a token for this job attempt, including per-run continuations.
		delete(sandboxCfg.Env, "INTERNAL_API_TOKEN")
		var thread uuid.UUID
		if threadID != nil && *threadID != uuid.Nil {
			thread = *threadID
		} else if perTargetTurn && turnState.run.ThreadID != nil {
			thread = *turnState.run.ThreadID
		} else if session.PrimaryThreadID != nil {
			// Checkpoint recovery continues the primary thread without options.
			// The action store still verifies this thread against the run and job.
			thread = *session.PrimaryThreadID
		}
		jobID, _ := jobctx.JobIDFromContext(ctx)
		attempt, _ := jobctx.LockTokenFromContext(ctx)
		if perTargetTurn {
			attempt = turnState.lockToken
		}
		if !perTargetTurn && hasActions {
			scopes = append(scopes, models.ToolScope("automation:execute-action"), models.ToolScope("automation:action-status"))
		}
		internalToken, err = auth.GenerateAutomationActionToken(o.internalAPISecret, models.AutomationActionActor{OrgID: session.OrgID, RepositoryID: *repoID, SessionID: session.ID, ThreadID: thread, RunID: *actionRunID, JobID: jobID, AttemptToken: attempt}, scopes, sessionOrigin, tokenTTL)
	} else {
		internalToken, err = auth.GenerateSessionThreadTokenWithClaims(o.internalAPISecret, session.OrgID, *repoID, session.ID, threadID, scopes, sessionOrigin, evalBootstrapRunID, tokenTTL)
	}
	if err != nil {
		log.Warn().Err(err).Str("session_id", session.ID.String()).Msg("failed to generate internal API token")
		return
	}
	sandboxCfg.Env["INTERNAL_API_TOKEN"] = internalToken
	sandboxCfg.Env["INTERNAL_API_URL"] = o.internalAPIURL
	sandboxCfg.Env[internalapi.CodingSessionIDEnvVar] = session.ID.String()
	if perTargetTurn {
		sandboxCfg.Env[models.ToolAllowlistEnvVar] = models.ToolAllowlistEnvValue(turnState.run.CapabilitySnapshot...)
	}
	if evalBootstrapRunID != nil {
		sandboxCfg.Env["EVAL_BOOTSTRAP_TOOLS_ENABLED"] = "true"
		sandboxCfg.Env["EVAL_BOOTSTRAP_RUN_ID"] = evalBootstrapRunID.String()
	}
	if session.Origin == models.SessionOriginAutomationGoalImprovement {
		sandboxCfg.Env["AUTOMATION_GOAL_IMPROVEMENT_TOOLS_ENABLED"] = "true"
	}
}

func (o *Orchestrator) closeSandboxAuth(sessionID uuid.UUID, log zerolog.Logger) {
	if o.sandboxAuth == nil {
		return
	}
	o.sandboxAuth.Close(sessionID)
	log.Debug().Msg("closed sandbox auth socket")
}

func (o *Orchestrator) runSandboxGitBootstrap(ctx context.Context, sandbox *Sandbox, workDir string, log zerolog.Logger) {
	if sandbox == nil || workDir == "" {
		return
	}
	bootstrapCmd := fmt.Sprintf("143-tools git-bootstrap --workdir=%s", shellEscapeSingleQuote(workDir))
	var bootOut, bootErr bytes.Buffer
	if code, err := o.provider.Exec(ctx, sandbox, bootstrapCmd, &bootOut, &bootErr); err != nil || code != 0 {
		log.Warn().
			Err(err).
			Int("exit_code", code).
			Str("stderr", bootErr.String()).
			Msg("git-bootstrap failed; agent will lack github push credentials")
	}
}

// PrepareSandboxRepository reads .143/config.json from the sandbox workspace,
// installs supported platform-managed tools, then runs repo-declared bootstrap
// commands before lint/test-style commands or agent work starts. Missing or
// malformed config stays best-effort for compatibility. Explicit bootstrap
// command failures are returned because the workspace is not ready for normal
// sandbox work.
func PrepareSandboxRepository(ctx context.Context, provider SandboxProvider, sandbox *Sandbox, workDir string, log zerolog.Logger) error {
	_, err := prepareSandboxRepository(ctx, provider, sandbox, workDir, log, false)
	return err
}

type repositoryPreparationMode string

const (
	repositoryPreparationFull          repositoryPreparationMode = "full"
	repositoryPreparationMinimalReview repositoryPreparationMode = "minimal_code_review"
)

// reviewRepositoryPreparationMode derives review eligibility from persisted
// review ownership, never from a message, thread label, or caller-supplied flag.
// An unknown role, missing revision context, or resolver failure keeps the
// existing full setup path.
func (o *Orchestrator) reviewRepositoryPreparationMode(ctx context.Context, session *models.Session, threadID *uuid.UUID, log zerolog.Logger) (repositoryPreparationMode, models.CodeReviewAgentRole) {
	if session == nil || session.Origin != models.SessionOriginCodeReview || threadID == nil || *threadID == uuid.Nil || o.codeReviewRoles == nil {
		return repositoryPreparationFull, ""
	}
	if _, _, _, err := codeReviewCheckoutContextFromSession(session); err != nil {
		log.Warn().Err(err).Msg("code review revision context unavailable; retaining full repository setup")
		return repositoryPreparationFull, ""
	}
	role, found, err := o.codeReviewRoles.ResolveAgentRoleForThread(ctx, session.OrgID, session.ID, *threadID)
	if err != nil {
		log.Warn().Err(err).Str("thread_id", threadID.String()).Msg("code review role lookup failed; retaining full repository setup")
		return repositoryPreparationFull, ""
	}
	if !found || role.Validate() != nil {
		return repositoryPreparationFull, ""
	}
	return repositoryPreparationMinimalReview, role
}

// A role belongs to the thread, but minimal setup is authorized for the
// platform's review input only. Mixed queued input keeps full preparation.
func reviewTurnPreparationMode(mode repositoryPreparationMode, pending []models.SessionMessage) repositoryPreparationMode {
	if mode != repositoryPreparationMinimalReview || len(pending) == 0 {
		return repositoryPreparationFull
	}
	for _, message := range pending {
		if message.Source != models.SessionMessageSourceCodeReview && message.Source != models.SessionMessageSourceCodeReviewRecheck {
			return repositoryPreparationFull
		}
	}
	return mode
}

// maintainCodeReviewWorkspaceAfterTurn runs before ReleaseTurnHold. The active
// turn protects the container while a reviewer acquires durable retention or
// a completed synthesis releases it for immediate destruction.
func (o *Orchestrator) maintainCodeReviewWorkspaceAfterTurn(ctx context.Context, session *models.Session, threadID *uuid.UUID, sandbox *Sandbox, pending []models.SessionMessage, successful bool, log zerolog.Logger) bool {
	if o == nil || !successful || ctx.Err() != nil || session == nil || sandbox == nil ||
		session.Origin != models.SessionOriginCodeReview || threadID == nil || *threadID == uuid.Nil ||
		reviewTurnPreparationMode(repositoryPreparationMinimalReview, pending) != repositoryPreparationMinimalReview || o.nodeID == "" {
		return false
	}
	holdCtx, holdCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer holdCancel()
	params := db.AcquireCodeReviewSandboxHolderParams{
		SessionID: session.ID, ThreadID: *threadID, ContainerID: sandbox.ID,
		OwnerNodeID: o.nodeID, LeaseToken: uuid.New(), LeaseDuration: time.Minute,
	}
	if releaser, ok := o.sandboxHolders.(codeReviewWorkspaceHolderSynthesisReleaser); ok {
		released, err := releaser.ReleaseAfterSuccessfulSynthesis(holdCtx, session.OrgID, params)
		if err != nil {
			log.Warn().Err(err).Msg("failed to release code review workspace after synthesis")
		} else if released {
			log.Info().Msg("released code review workspace after synthesis")
			return true
		}
	}
	acquirer, ok := o.sandboxHolders.(codeReviewWorkspaceHolderAcquirer)
	if !ok {
		return false
	}
	holder, acquired, err := acquirer.AcquireCodeReview(holdCtx, session.OrgID, params)
	if err != nil {
		log.Warn().Err(err).Msg("failed to retain code review workspace; using snapshot recovery")
		return false
	}
	if acquired {
		log.Info().Str("review_id", holder.HolderID.String()).Time("holder_expires_at", holder.ExpiresAt).Msg("retained code review workspace for synthesis handoff")
	}
	return acquired
}

func (o *Orchestrator) releaseTurnHoldAfterReview(ctx, releaseCtx context.Context, session *models.Session, threadID, requestedThreadID *uuid.UUID, sandbox *Sandbox, pending []models.SessionMessage, successful bool, log zerolog.Logger) (bool, string, error) {
	if threadID != nil && (requestedThreadID == nil || *requestedThreadID == *threadID) {
		o.maintainCodeReviewWorkspaceAfterTurn(ctx, session, threadID, sandbox, pending, successful, log)
	}
	return o.sessions.ReleaseTurnHold(releaseCtx, session.OrgID, session.ID)
}

// Synthesis enqueues its turn before its agent-result row is persisted. Retry
// the trusted role lookup at the point preparation is needed so fast executor
// dispatch does not unnecessarily run a full repository bootstrap. A missing
// row still falls back to full setup; M2/M3 must preserve that safety rule.
func (o *Orchestrator) refreshReviewPreparationMode(ctx context.Context, session *models.Session, threadID *uuid.UUID, pending []models.SessionMessage, mode repositoryPreparationMode, log zerolog.Logger) (repositoryPreparationMode, models.CodeReviewAgentRole) {
	if mode != repositoryPreparationFull || reviewTurnPreparationMode(repositoryPreparationMinimalReview, pending) != repositoryPreparationMinimalReview {
		return mode, ""
	}
	return o.reviewRepositoryPreparationMode(ctx, session, threadID, log)
}

func prepareSandboxRepositoryForSession(ctx context.Context, provider SandboxProvider, session *models.Session, sandbox *Sandbox, workDir string, mode repositoryPreparationMode, log zerolog.Logger) error {
	stageLog := log.With().Str("preparation_mode", string(mode)).Logger()
	stage := observability.BeginStage(session != nil && session.Origin == models.SessionOriginCodeReview, stageLog, "repository_preparation")
	if mode == repositoryPreparationMinimalReview {
		stageLog.Info().Msg("skipping repository dependencies and bootstrap for built-in code review")
		stage.End("skipped")
		return nil
	}
	_, err := prepareSandboxRepositoryWithTiming(ctx, provider, sandbox, workDir, stageLog, false, session != nil && session.Origin == models.SessionOriginCodeReview)
	stage.End(observability.StageOutcome(ctx, err))
	return err
}

// readSandboxRepoConfig reads and parses the repo config at the checkout.
// A missing, empty, or malformed config is reported as an empty config.
func readSandboxRepoConfig(ctx context.Context, provider SandboxProvider, sandbox *Sandbox, workDir string, log zerolog.Logger) repoconfig.Config {
	cfgPath := path.Join(workDir, repoconfig.ConfigPath)
	raw, err := provider.ReadFile(ctx, sandbox, cfgPath)
	if err != nil {
		if !isSandboxFileMissing(err) {
			log.Warn().Err(err).Str("path", cfgPath).Msg("could not read repo config; skipping sandbox dependency install")
		}
		return repoconfig.Config{}
	}
	if len(raw) == 0 {
		return repoconfig.Config{}
	}
	cfg, err := repoconfig.Parse(raw)
	if err != nil {
		log.Warn().Err(err).Str("path", cfgPath).Msg("repo config failed to parse; skipping sandbox dependency install")
		return repoconfig.Config{}
	}
	return cfg
}

// prepareSandboxRepository applies the repo config's sandbox dependencies
// (unless skipDependencies, when a per-target turn's fingerprint proves the
// checkpoint's bootstrap still applies) and runs its bootstrap commands. It
// returns the declared dependencies.
func prepareSandboxRepository(ctx context.Context, provider SandboxProvider, sandbox *Sandbox, workDir string, log zerolog.Logger, skipDependencies bool) (map[string]string, error) {
	return prepareSandboxRepositoryWithTiming(ctx, provider, sandbox, workDir, log, skipDependencies, false)
}

func prepareSandboxRepositoryWithTiming(ctx context.Context, provider SandboxProvider, sandbox *Sandbox, workDir string, log zerolog.Logger, skipDependencies, reviewTiming bool) (map[string]string, error) {
	if provider == nil || sandbox == nil || workDir == "" {
		return nil, nil
	}
	cfg := readSandboxRepoConfig(ctx, provider, sandbox, workDir, log)
	if len(cfg.Dependencies) > 0 && !skipDependencies {
		exec := func(execCtx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
			return provider.Exec(execCtx, sandbox, cmd, stdout, stderr)
		}
		dependencyStage := observability.BeginStage(reviewTiming, log, "repository_dependency_apply")
		sandboxdeps.Apply(ctx, log, exec, cfg.Dependencies)
		dependencyStage.End("attempted") // Apply is best-effort and does not report individual failures.
	}
	bootstrapStage := observability.BeginStage(reviewTiming && len(cfg.Bootstrap.Commands) > 0, log, "repository_bootstrap")
	err := runSandboxBootstrapCommands(ctx, provider, sandbox, workDir, cfg.Bootstrap.Commands, log)
	bootstrapStage.End(observability.StageOutcome(ctx, err))
	return cfg.Dependencies, err
}

func runSandboxBootstrapCommands(ctx context.Context, provider SandboxProvider, sandbox *Sandbox, workDir string, commands []string, log zerolog.Logger) error {
	for _, command := range commands {
		shellCmd := fmt.Sprintf("cd '%s' && %s", shellEscapeSingleQuote(workDir), command)
		var stderr bytes.Buffer
		exitCode, execErr := provider.Exec(ctx, sandbox, shellCmd, io.Discard, &stderr)
		stderrText := strings.TrimSpace(stderr.String())
		if execErr != nil || exitCode != 0 {
			log.Warn().
				Err(execErr).
				Int("exit_code", exitCode).
				Str("command", command).
				Str("stderr", stderrText).
				Msg("repo bootstrap command failed")
			if execErr != nil {
				return fmt.Errorf("repo bootstrap command %q failed: exit=%d err=%w stderr=%s", command, exitCode, execErr, stderrText)
			}
			return fmt.Errorf("repo bootstrap command %q exited with code %d: %s", command, exitCode, stderrText)
		}
		log.Info().Str("command", command).Msg("repo bootstrap command completed")
	}
	return nil
}

// RecoverSession resumes an interrupted session from its latest committed
// checkpoint when one exists. If the session has no durable checkpoint yet,
// it restarts the run from scratch.
func (o *Orchestrator) RecoverSession(ctx context.Context, session *models.Session) error {
	return o.RecoverSessionWithOptions(ctx, session, nil)
}

// RecoverSessionWithOptions preserves the exact durable input/runtime lineage
// of an owned checkpoint continuation. Initial/no-checkpoint recovery retains
// the existing bounded scratch restart behavior.
func (o *Orchestrator) RecoverSessionWithOptions(ctx context.Context, session *models.Session, recoveryOpts *ContinueSessionOptions) error {
	if recoveryOpts != nil {
		if recoveryOpts.ExecutionPurpose != models.SessionExecutionPurposeCheckpointRecovery {
			return fmt.Errorf("owned session recovery requires checkpoint recovery purpose")
		}
		if err := validateContinuationPurpose(session, recoveryOpts); err != nil {
			return err
		}
	}
	log := o.logger.With().
		Str("session_id", session.ID.String()).
		Str("org_id", session.OrgID.String()).
		Logger()
	checkpoint, ok := latestDurableCheckpoint(session)
	if !ok {
		if err := o.blockNoCheckpointRecoveryWhenThreadRuntimeActive(ctx, session, log); err != nil {
			return err
		}
	}
	if !ok && session.RecoveryAttemptCount >= maxNoCheckpointRecoveryAttempts {
		errMsg := "Session recovery stopped after repeated worker interruptions before any durable checkpoint was available."
		explanation := "The platform tried to recover this session multiple times, but each recovery would have restarted the first turn from scratch because no checkpoint had been saved yet. The session was stopped to avoid repeating the same work indefinitely."
		nextSteps := []string{
			"Retry the session when worker capacity is stable",
			"Split the task into a smaller first turn so a checkpoint can be saved sooner",
			"Check worker deploy and sandbox-capacity logs if this affects multiple sessions",
		}
		log.Warn().
			Int("recovery_attempt_count", session.RecoveryAttemptCount).
			Int("max_recovery_attempts", maxNoCheckpointRecoveryAttempts).
			Bool("checkpoint_available", false).
			Bool("restart_from_scratch", true).
			Int("checkpoint_turn", session.CurrentTurn).
			Str("checkpoint_capability", string(session.CheckpointCapability)).
			Msg("no-checkpoint recovery exhausted; failing session")
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if failErr := o.failRunWithCategory(cleanupCtx, session, errMsg, FailureCategoryRecovery, explanation, nextSteps); failErr != nil {
			return fmt.Errorf("persist exhausted recovery failure: %w", failErr)
		}
		// failRun (via failRunWithCategory) terminalizes the primary thread.
		if err := o.sessions.UpdateRecoveryState(cleanupCtx, session.OrgID, session.ID, models.RecoveryStateNone, nil, nil, false); err != nil {
			log.Warn().Err(err).Msg("failed to clear recovery state after exhausting no-checkpoint recovery")
		}
		return fmt.Errorf("%w: no durable checkpoint after %d attempts", ErrRecoveryAttemptsExhausted, session.RecoveryAttemptCount)
	}

	startedAt := time.Now().UTC()
	if err := o.sessions.UpdateRecoveryState(ctx, session.OrgID, session.ID, models.RecoveryStateRecovering, nil, &startedAt, true); err != nil {
		log.Warn().Err(err).Msg("failed to mark session recovery as in progress")
	}
	defer func() {
		if err := o.sessions.UpdateRecoveryState(context.Background(), session.OrgID, session.ID, models.RecoveryStateNone, nil, nil, false); err != nil {
			log.Warn().Err(err).Msg("failed to clear session recovery state")
		}
	}()

	if !ok {
		log.Info().
			Bool("checkpoint_available", false).
			Bool("restart_from_scratch", true).
			Int("recovery_attempt_count", session.RecoveryAttemptCount).
			Int("checkpoint_turn", session.CurrentTurn).
			Str("checkpoint_capability", string(session.CheckpointCapability)).
			Msg("recovery requested with no durable checkpoint; restarting session from scratch")
		return o.RunAgent(ctx, session)
	}

	event := log.Info().
		Bool("checkpoint_available", true).
		Bool("restart_from_scratch", false).
		Int("checkpoint_turn", checkpoint.Turn).
		Str("checkpoint_capability", string(session.CheckpointCapability))
	if checkpoint.SnapshotKey != "" {
		event = event.Str("snapshot_key", checkpoint.SnapshotKey)
	}
	if checkpoint.AgentSessionID != "" {
		event = event.Str("agent_session_id", checkpoint.AgentSessionID)
	}
	event.Msg("recovering session from latest durable checkpoint")

	if recoveryOpts != nil {
		return o.ContinueSession(ctx, session, recoveryOpts)
	}
	return o.ContinueSession(ctx, session, &ContinueSessionOptions{ExecutionPurpose: models.SessionExecutionPurposeCheckpointRetry, ThreadID: session.PrimaryThreadID})
}

func (o *Orchestrator) blockNoCheckpointRecoveryWhenThreadRuntimeActive(ctx context.Context, session *models.Session, log zerolog.Logger) error {
	if o.threadRuntimes == nil || session == nil || session.PrimaryThreadID == nil || *session.PrimaryThreadID == uuid.Nil {
		return nil
	}
	runtime, err := o.threadRuntimes.GetActiveByThread(ctx, session.OrgID, *session.PrimaryThreadID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("check active thread runtime before no-checkpoint recovery: %w", err)
	}
	if runtime.SessionID != session.ID {
		return fmt.Errorf("active thread runtime session mismatch before no-checkpoint recovery: runtime session %s != session %s", runtime.SessionID, session.ID)
	}
	log.Info().
		Str("thread_id", session.PrimaryThreadID.String()).
		Str("runtime_id", runtime.ID.String()).
		Str("owner_node_id", runtime.OwnerNodeID).
		Msg("no-checkpoint recovery deferred because thread runtime is still active")
	return fmt.Errorf("%w: active thread runtime %s still owns thread %s", ErrThreadRuntimeAlreadyActive, runtime.ID, *session.PrimaryThreadID)
}

func (o *Orchestrator) beginRuntimeControl(ctx context.Context, controller *runtimeController, orgID, sessionID uuid.UUID, fallbackStatus models.SessionStatus, capability models.CheckpointCapability, startedAt time.Time, log zerolog.Logger) error {
	if err := controller.Begin(ctx, startedAt, capability); err != nil {
		if rollbackErr := o.sessions.UpdateStatus(ctx, orgID, sessionID, fallbackStatus); rollbackErr != nil {
			log.Warn().Err(rollbackErr).Str("fallback_status", string(fallbackStatus)).Msg("failed to roll back session status after runtime initialization error")
		}
		return fmt.Errorf("begin runtime control: %w", err)
	}
	go controller.Run(ctx)
	return nil
}

func latestDurableCheckpoint(session *models.Session) (DurableCheckpoint, bool) {
	checkpoint := DurableCheckpoint{Turn: session.CurrentTurn}
	if session.SnapshotKey != nil {
		checkpoint.SnapshotKey = *session.SnapshotKey
	}
	if session.AgentSessionID != nil {
		checkpoint.AgentSessionID = *session.AgentSessionID
	}
	if checkpoint.Turn <= 0 && checkpoint.SnapshotKey == "" && checkpoint.AgentSessionID == "" {
		return DurableCheckpoint{}, false
	}
	return checkpoint, true
}

const retryableSnapshotSaveMaxAttempts = 3

var retryableSnapshotSaveBackoff = 50 * time.Millisecond

const (
	uploadFilesURLPrefix           = "/api/v1/uploads/files/"
	maxMaterializedAttachmentBytes = 10 << 20
)

func latestUserMessage(messages []models.SessionMessage) *models.SessionMessage {
	latest := -1
	for i := range messages {
		if messages[i].Role != models.MessageRoleUser {
			continue
		}
		if latest == -1 || messageRowIsNewer(messages[i], messages[latest]) {
			latest = i
		}
	}
	if latest == -1 {
		return nil
	}
	return &messages[latest]
}

func queuedUserMessageInScope(messages []models.SessionMessage, queuedMessageID int64, threadID *uuid.UUID) (*models.SessionMessage, error) {
	for i := range messages {
		m := messages[i]
		if m.ID != queuedMessageID {
			continue
		}
		if m.Role != models.MessageRoleUser {
			return nil, fmt.Errorf("queued message %d has role %s, not user", queuedMessageID, m.Role)
		}
		if !messageMatchesThreadScope(m, threadID) {
			return nil, fmt.Errorf("queued message %d is outside the requested thread scope", queuedMessageID)
		}
		return &messages[i], nil
	}
	return nil, fmt.Errorf("queued user message %d not found", queuedMessageID)
}

func messageRowIsNewer(candidate, current models.SessionMessage) bool {
	if candidate.ID != 0 || current.ID != 0 {
		if candidate.ID != current.ID {
			return candidate.ID > current.ID
		}
	}
	if !candidate.CreatedAt.IsZero() || !current.CreatedAt.IsZero() {
		if !candidate.CreatedAt.Equal(current.CreatedAt) {
			return candidate.CreatedAt.After(current.CreatedAt)
		}
	}
	return true
}

func messageMatchesThreadScope(message models.SessionMessage, threadID *uuid.UUID) bool {
	if threadID == nil {
		return message.ThreadID == nil
	}
	return message.ThreadID != nil && *message.ThreadID == *threadID
}

func derefMessage(msg *models.SessionMessage) models.SessionMessage {
	if msg == nil {
		return models.SessionMessage{}
	}
	return *msg
}

func (o *Orchestrator) materializeAttachmentsForMessages(ctx context.Context, orgID uuid.UUID, sandbox *Sandbox, turnNumber int, messages []models.SessionMessage, log zerolog.Logger) []AgentAttachment {
	var attachments []AgentAttachment
	attachmentNumber := 0
	for messageIndex, msg := range messages {
		for _, rawURL := range msg.Attachments {
			rawURL = strings.TrimSpace(rawURL)
			if rawURL == "" {
				continue
			}
			attachmentNumber++
			attachment := AgentAttachment{
				OriginalURL:  rawURL,
				MessageIndex: messageIndex + 1,
			}
			key, firstParty, err := uploadKeyFromAttachmentURL(rawURL, orgID)
			if err != nil {
				attachment.Error = err.Error()
				attachments = append(attachments, attachment)
				continue
			}
			if !firstParty {
				attachment.Error = "external attachments are not fetched in v1"
				attachments = append(attachments, attachment)
				continue
			}
			if o.uploads == nil {
				attachment.Error = "upload storage is not configured for worker-side attachment reads"
				attachments = append(attachments, attachment)
				continue
			}
			reader, contentType, err := o.uploads.Open(ctx, key)
			if err != nil {
				attachment.Error = fmt.Sprintf("failed to read uploaded attachment: %s", err)
				attachments = append(attachments, attachment)
				continue
			}
			data, readErr := io.ReadAll(io.LimitReader(reader, maxMaterializedAttachmentBytes+1))
			closeErr := reader.Close()
			if readErr != nil {
				attachment.Error = fmt.Sprintf("failed to read uploaded attachment: %s", readErr)
				attachments = append(attachments, attachment)
				continue
			}
			if closeErr != nil {
				attachment.Error = fmt.Sprintf("failed to close uploaded attachment: %s", closeErr)
				attachments = append(attachments, attachment)
				continue
			}
			if len(data) > maxMaterializedAttachmentBytes {
				attachment.Error = "uploaded attachment exceeds 10MB limit"
				attachments = append(attachments, attachment)
				continue
			}
			localPath := materializedAttachmentPath(sandbox, turnNumber, attachmentNumber, key)
			if err := o.provider.WriteFile(ctx, sandbox, localPath, data); err != nil {
				attachment.Error = fmt.Sprintf("failed to copy uploaded attachment into sandbox: %s", err)
				attachments = append(attachments, attachment)
				continue
			}
			attachment.LocalPath = localPath
			attachment.ContentType = contentType
			attachments = append(attachments, attachment)
			log.Debug().
				Str("attachment_url", rawURL).
				Str("local_path", localPath).
				Int("bytes", len(data)).
				Msg("materialized session attachment into sandbox")
		}
	}
	return attachments
}

func uploadKeyFromAttachmentURL(raw string, orgID uuid.UUID) (string, bool, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", false, fmt.Errorf("invalid attachment URL")
	}
	attachmentPath := raw
	if parsed.Scheme != "" || parsed.Host != "" {
		return "", false, nil
	}
	if !strings.HasPrefix(attachmentPath, uploadFilesURLPrefix) {
		return "", false, nil
	}
	key := strings.TrimPrefix(attachmentPath, uploadFilesURLPrefix)
	if key == "" {
		return "", true, fmt.Errorf("uploaded attachment URL is missing a file key")
	}
	pathOrg, _, ok := strings.Cut(key, "/")
	if !ok {
		return "", true, fmt.Errorf("uploaded attachment URL has an invalid file key")
	}
	parsedOrgID, err := uuid.Parse(pathOrg)
	if err != nil {
		return "", true, fmt.Errorf("uploaded attachment URL has an invalid org id")
	}
	if parsedOrgID != orgID {
		return "", true, fmt.Errorf("uploaded attachment belongs to a different organization")
	}
	return key, true, nil
}

func materializedAttachmentPath(sandbox *Sandbox, turnNumber, attachmentNumber int, key string) string {
	homeDir := "/home/sandbox"
	if sandbox != nil && sandbox.HomeDir != "" {
		homeDir = sandbox.HomeDir
	}
	fileName := sanitizeAttachmentFileName(path.Base(key), attachmentNumber)
	return path.Join(homeDir, ".143", "attachments", fmt.Sprintf("turn-%d", turnNumber), fmt.Sprintf("attachment-%d-%s", attachmentNumber, fileName))
}

func sanitizeAttachmentFileName(name string, attachmentNumber int) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	cleaned := strings.Trim(b.String(), "._-")
	if cleaned == "" {
		return fmt.Sprintf("file-%d", attachmentNumber)
	}
	return cleaned
}

func shouldRetryResumeFromSnapshot(session *models.Session, prompt *AgentPrompt, result *AgentResult) bool {
	if session == nil {
		return false
	}
	if prompt == nil || !prompt.Continuation || prompt.ResumeSessionID == "" {
		return false
	}
	if result == nil {
		return false
	}
	if result.ExitCode != 1 {
		return false
	}
	if strings.TrimSpace(result.Summary) != "" {
		return false
	}
	if result.AgentSessionID != "" {
		return false
	}
	switch session.AgentType {
	case models.AgentTypeClaudeCode:
		return true
	case models.AgentTypeCodex:
		return isCodexMissingRolloutError(result.Error)
	case models.AgentTypeOpenCode:
		return isOpenCodeMissingSessionError(result.Error)
	default:
		return false
	}
}

func isCodexMissingRolloutError(message string) bool {
	return strings.Contains(message, "thread/resume failed") &&
		strings.Contains(message, "no rollout found for thread id")
}

func isOpenCodeMissingSessionError(message string) bool {
	return strings.Contains(strings.ToLower(message), "session not found")
}

func isRetryableSnapshotSaveError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, ".git/objects/pack/") &&
		strings.Contains(msg, "File removed before we read it")
}

func waitForRetryableSnapshotSave(ctx context.Context, attempt int) error {
	backoff := time.Duration(attempt) * retryableSnapshotSaveBackoff
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// latestUserMessageInScope returns the most recent user message bound to the
// requested scope. When threadID is nil the scope is the session-level
// conversation (messages with no thread); when threadID is non-nil the scope
// is that specific thread.
//
// The scoped form exists because session_messages.ListBySession orders rows by
// (turn_number, id) — and per-thread turn counters are independent. Some repair
// paths also write thread-bound messages with the session turn number.
// The row id is therefore the chronological authority for "latest" inside the
// requested scope.
func latestUserMessageInScope(messages []models.SessionMessage, threadID *uuid.UUID) *models.SessionMessage {
	latest := -1
	for i := range messages {
		m := messages[i]
		if m.Role != models.MessageRoleUser {
			continue
		}
		if !messageMatchesThreadScope(m, threadID) {
			continue
		}
		if latest == -1 || messageRowIsNewer(m, messages[latest]) {
			latest = i
		}
	}
	if latest == -1 {
		return nil
	}
	return &messages[latest]
}

// unprocessedUserMessages returns the consecutive trailing user messages for
// a given thread scope — i.e. all user messages after the most recent
// in-scope assistant message. When threadID is nil the scope is the
// session-level conversation (messages with no thread); when threadID is
// non-nil the scope is that specific thread.
//
// Used by ContinueSession to bundle rapid-fire mid-turn user sends into a
// single agent invocation. Without this, the orchestrator processes only
// the very latest user message and silently drops earlier queued ones.
// Returned messages are in oldest-first order.
func unprocessedUserMessages(messages []models.SessionMessage, threadID *uuid.UUID) []models.SessionMessage {
	return unprocessedUserMessagesThrough(messages, threadID, 1<<63-1)
}

// unprocessedUserMessagesThrough is the boundary-aware form used when a later
// assistant message may already exist in the timeline. Mid-turn queued user
// rows are inserted before the in-flight turn's assistant row; when the drain
// job starts, that assistant must not hide the queued users.
func unprocessedUserMessagesThrough(messages []models.SessionMessage, threadID *uuid.UUID, latestUserMessageID int64) []models.SessionMessage {
	hasMessageIDs := false
	for _, m := range messages {
		if messageMatchesThreadScope(m, threadID) && m.ID != 0 {
			hasMessageIDs = true
			break
		}
	}
	if hasMessageIDs {
		var latestAssistantID int64
		for _, m := range messages {
			if !messageMatchesThreadScope(m, threadID) || m.ID > latestUserMessageID {
				continue
			}
			if m.Role == models.MessageRoleAssistant && m.ID > latestAssistantID {
				latestAssistantID = m.ID
			}
		}
		var pending []models.SessionMessage
		for _, m := range messages {
			if !messageMatchesThreadScope(m, threadID) || m.ID > latestUserMessageID || m.ID <= latestAssistantID {
				continue
			}
			if m.Role == models.MessageRoleUser {
				pending = append(pending, m)
			}
		}
		sort.Slice(pending, func(i, j int) bool {
			return pending[i].ID < pending[j].ID
		})
		return pending
	}

	var pending []models.SessionMessage
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.ID > latestUserMessageID {
			continue
		}
		if !messageMatchesThreadScope(m, threadID) {
			continue
		}
		if m.Role == models.MessageRoleAssistant {
			break
		}
		if m.Role == models.MessageRoleUser {
			pending = append(pending, m)
		}
	}
	for i, j := 0, len(pending)-1; i < j; i, j = i+1, j-1 {
		pending[i], pending[j] = pending[j], pending[i]
	}
	return pending
}

func canonicalReferences(message *models.SessionMessage) []models.SessionInputReference {
	if message == nil || len(message.References) == 0 {
		return nil
	}
	references := make([]models.SessionInputReference, 0, len(message.References))
	for _, reference := range message.References {
		if err := reference.Validate(); err != nil {
			continue
		}
		references = append(references, reference)
	}
	return references
}

func isLegacySyntheticManualSession(session *models.Session, issue *models.Issue) bool {
	if session == nil || issue == nil || issue.Source != models.IssueSourceManual {
		return false
	}
	if session.ProjectTaskID != nil || session.AutomationRunID != nil || session.ParentSessionID != nil {
		return false
	}
	return session.Origin == "" || session.Origin == models.SessionOriginIssueTrigger
}

// canonicalCommands filters a message's commands[] to those that pass
// validation and that target the session's agent. Commands targeting another
// agent are silently dropped here: the API layer rejects them at submit time,
// so the only way they reach this code path is a stale row in storage where
// the user later switched the session's agent — surfacing the orphan to the
// adapter would only confuse the prompt.
func canonicalCommands(message *models.SessionMessage, agentType models.AgentType) []models.SessionInputCommand {
	if message == nil || len(message.Commands) == 0 {
		return nil
	}
	commands := make([]models.SessionInputCommand, 0, len(message.Commands))
	for _, command := range message.Commands {
		if err := command.Validate(); err != nil {
			continue
		}
		if agentType != "" && command.AgentType != agentType {
			continue
		}
		commands = append(commands, command)
	}
	return commands
}

func hydrateSessionPolicyForExecution(session *models.Session, issue *models.Issue) {
	if session == nil {
		return
	}
	legacyManual := isLegacySyntheticManualSession(session, issue)
	if legacyManual {
		session.Origin = models.SessionOriginManual
	}
	if session.Origin == "" {
		switch {
		case issue != nil && issue.Source == models.IssueSourceManual:
			session.Origin = models.SessionOriginManual
		case session.TriggeredByUserID != nil:
			session.Origin = models.SessionOriginManual
		case session.ProjectTaskID != nil:
			session.Origin = models.SessionOriginProject
		case session.AutomationRunID != nil:
			session.Origin = models.SessionOriginAutomation
		case session.ParentSessionID != nil:
			session.Origin = models.SessionOriginRevision
		default:
			session.Origin = models.SessionOriginIssueTrigger
		}
	}
	if legacyManual && (session.InteractionMode == "" || session.InteractionMode == models.SessionInteractionModeSingleRun) {
		session.InteractionMode = models.SessionInteractionModeInteractive
	} else if session.InteractionMode == "" {
		if session.Origin == models.SessionOriginManual {
			session.InteractionMode = models.SessionInteractionModeInteractive
		} else {
			session.InteractionMode = models.SessionInteractionModeSingleRun
		}
	}
	if legacyManual && (session.ValidationPolicy == "" || session.ValidationPolicy == models.SessionValidationPolicyOnTurnComplete) {
		session.ValidationPolicy = models.SessionValidationPolicyOnSessionEnd
	} else if session.ValidationPolicy == "" {
		if session.Origin == models.SessionOriginManual {
			session.ValidationPolicy = models.SessionValidationPolicyOnSessionEnd
		} else {
			session.ValidationPolicy = models.SessionValidationPolicyOnTurnComplete
		}
	}
}

func sessionPromptStyle(session *models.Session) PromptStyle {
	if session == nil {
		return PromptStyleIssueContext
	}
	if session.Origin == models.SessionOriginManual || session.Origin == models.SessionOriginCodeReview || session.AutomationRunID != nil {
		return PromptStyleRawTask
	}
	if session.Origin == models.SessionOriginSlack {
		if mode, ok := slackRoutingModeFromSessionInputManifest(session.InputManifest); ok && mode == models.SlackRoutingModeAnswerOnly {
			return PromptStyleAnswerOnly
		}
	}
	return PromptStyleIssueContext
}

// agentPRHandoffEligible reports whether this kind of turn may hand its own
// work off for publication. It is the single source of truth for two decisions
// that must stay in lockstep: whether the system prompt advertises
// `143-tools pr create`, and whether shouldQueueAutomaticPR may stand down in
// favour of the agent calling it. If the two ever disagree, a turn either
// publishes twice or — far worse, because it is silent — strands its diff with
// nothing left to open a PR.
//
// It covers only the structural shape of the turn. Whether a pull request
// already exists is deliberately NOT part of it: that fact means "advertise
// nothing" to the prompt but "queue nothing" to the completion gate, and the
// two callers invert this predicate differently, so folding it in here would
// make one of them do the opposite of what it reads as.
func agentPRHandoffEligible(session *models.Session) bool {
	if session == nil {
		return false
	}
	return session.RepositoryID != nil &&
		session.AutomationRunID == nil &&
		session.Origin != models.SessionOriginCodeReview &&
		session.Origin != models.SessionOriginRevision &&
		sessionPromptStyle(session) != PromptStyleAnswerOnly &&
		len(session.RevisionContext) == 0
}

func slackRoutingModeFromSessionInputManifest(raw json.RawMessage) (models.SlackRoutingMode, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var manifest struct {
		Slack struct {
			RoutingMode models.SlackRoutingMode `json:"routing_mode"`
		} `json:"slack"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", false
	}
	if manifest.Slack.RoutingMode == "" {
		return "", false
	}
	return manifest.Slack.RoutingMode, true
}

func primaryLinkedIssue(links []models.SessionIssueLink) *models.SessionIssueLink {
	for i := range links {
		if links[i].Role == models.SessionIssueLinkRolePrimary {
			return &links[i]
		}
	}
	return nil
}

func snapshotEntriesFromLinks(links []models.SessionIssueLink) ([]models.SessionIssueSnapshotEntry, error) {
	entries := make([]models.SessionIssueSnapshotEntry, 0, len(links))
	for _, link := range links {
		entry := models.SessionIssueSnapshotEntry{
			IssueID:      link.IssueID,
			Role:         link.Role,
			Position:     link.Position,
			Source:       models.IssueSourceAgent,
			RepositoryID: link.RepositoryID,
		}
		if link.IssueTitle != nil {
			entry.Title = *link.IssueTitle
		}
		if link.ExternalID != nil {
			entry.ExternalID = *link.ExternalID
		}
		if link.Description != nil {
			entry.Description = *link.Description
		}
		if link.IssueStatus != nil {
			entry.Status = *link.IssueStatus
		}
		if link.IssueSource != nil {
			entry.Source = *link.IssueSource
		}
		if err := applyLinearPrimarySnapshot(&entry, link.RawLinearPrimarySnapshot); err != nil {
			return nil, fmt.Errorf("decode linear primary snapshot for link %s: %w", link.ID, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func applyLinearPrimarySnapshot(entry *models.SessionIssueSnapshotEntry, raw json.RawMessage) error {
	if entry == nil || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var snapshot linear.LinearTurnContext
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return err
	}
	if snapshot.Identifier != "" {
		entry.ExternalID = snapshot.Identifier
	}
	if snapshot.Title != "" {
		entry.Title = snapshot.Title
	}
	if snapshot.Description != "" {
		entry.Description = snapshot.Description
	}
	entry.StateName = snapshot.StateName
	entry.StateType = snapshot.StateType
	entry.Priority = snapshot.Priority
	entry.AssigneeName = snapshot.AssigneeName
	entry.TeamKey = snapshot.TeamKey
	entry.TeamName = snapshot.TeamName
	entry.URL = snapshot.URL
	if len(snapshot.Attachments) > 0 {
		entry.Attachments = make([]models.SessionIssueSnapshotAttachment, 0, len(snapshot.Attachments))
		for _, attachment := range snapshot.Attachments {
			entry.Attachments = append(entry.Attachments, models.SessionIssueSnapshotAttachment{
				Title:  attachment.Title,
				URL:    attachment.URL,
				Source: attachment.Source,
			})
		}
	}
	if len(snapshot.Comments) > 0 {
		entry.Comments = make([]models.SessionIssueSnapshotComment, 0, len(snapshot.Comments))
		for _, comment := range snapshot.Comments {
			entry.Comments = append(entry.Comments, models.SessionIssueSnapshotComment{
				Author:    comment.Author,
				Body:      comment.Body,
				CreatedAt: comment.CreatedAt,
			})
		}
	}
	return nil
}

func (o *Orchestrator) createIssueSnapshotForTurn(ctx context.Context, session *models.Session, turnNumber int) (*models.SessionTurnIssueSnapshot, error) {
	if o.issueSnapshots == nil || o.sessionIssueLinks == nil {
		return nil, nil
	}
	links, err := o.sessionIssueLinks.ListBySession(ctx, session.OrgID, session.ID)
	if err != nil {
		return nil, fmt.Errorf("list session issue links: %w", err)
	}
	if len(links) > 0 && primaryLinkedIssue(links) == nil {
		return nil, fmt.Errorf("execution requires exactly one primary issue when links are present")
	}
	linkedIssues, err := snapshotEntriesFromLinks(links)
	if err != nil {
		return nil, err
	}
	snapshot := &models.SessionTurnIssueSnapshot{
		OrgID:        session.OrgID,
		SessionID:    session.ID,
		TurnNumber:   turnNumber,
		LinkedIssues: linkedIssues,
	}
	if err := o.issueSnapshots.Create(ctx, snapshot); err != nil {
		return nil, fmt.Errorf("create issue snapshot: %w", err)
	}
	return snapshot, nil
}

func issueFromSnapshotEntry(entry *models.SessionIssueSnapshotEntry) *models.Issue {
	if entry == nil {
		return nil
	}
	issue := &models.Issue{
		ID:           entry.IssueID,
		Source:       entry.Source,
		RepositoryID: entry.RepositoryID,
		Title:        entry.Title,
	}
	if entry.ExternalID != "" {
		issue.ExternalID = entry.ExternalID
	}
	if entry.Description != "" {
		description := entry.Description
		issue.Description = &description
	}
	if entry.Status != "" {
		issue.Status = entry.Status
	}
	return issue
}

func (o *Orchestrator) promptSeedForSession(session *models.Session, latestMessage *models.SessionMessage, snapshot *models.SessionTurnIssueSnapshot) (*models.Issue, []models.SessionIssueSnapshotEntry) {
	var linkedIssues []models.SessionIssueSnapshotEntry
	if snapshot != nil {
		linkedIssues = snapshot.LinkedIssues
	}
	var primary *models.SessionIssueSnapshotEntry
	for i := range linkedIssues {
		if linkedIssues[i].Role == models.SessionIssueLinkRolePrimary {
			primary = &linkedIssues[i]
			break
		}
	}
	if primary != nil {
		return issueFromSnapshotEntry(primary), linkedIssues
	}
	if session.Origin == models.SessionOriginManual {
		message := ""
		if latestMessage != nil {
			message = latestMessage.Content
		}
		title := "Manual Session"
		if session.Title != nil && strings.TrimSpace(*session.Title) != "" {
			title = *session.Title
		}
		issue := &models.Issue{
			Source: models.IssueSourceManual,
			Title:  title,
		}
		if strings.TrimSpace(message) != "" {
			issue.Description = &message
		}
		return issue, linkedIssues
	}

	title := syntheticIssueTitleForSession(session, latestMessage)
	var descriptionParts []string
	if session.ExecutionBrief != nil && strings.TrimSpace(*session.ExecutionBrief) != "" {
		descriptionParts = append(descriptionParts, *session.ExecutionBrief)
	}
	if session.PlanningReasoning != nil && strings.TrimSpace(*session.PlanningReasoning) != "" {
		descriptionParts = append(descriptionParts, *session.PlanningReasoning)
	}
	issue := &models.Issue{
		Source:       models.IssueSourceAgent,
		RepositoryID: session.RepositoryID,
		Title:        title,
	}
	if len(descriptionParts) > 0 {
		description := strings.Join(descriptionParts, "\n\n")
		issue.Description = &description
	}
	return issue, linkedIssues
}

func syntheticIssueTitleForSession(session *models.Session, latestMessage *models.SessionMessage) string {
	if session.Title != nil && strings.TrimSpace(*session.Title) != "" {
		return strings.TrimSpace(*session.Title)
	}
	if latestMessage != nil {
		if title := syntheticIssueTitleFragment(latestMessage.Content); title != "" {
			return title
		}
	}
	if session.ExecutionBrief != nil {
		if title := syntheticIssueTitleFragment(*session.ExecutionBrief); title != "" {
			return title
		}
	}
	if session.PlanningReasoning != nil {
		if title := syntheticIssueTitleFragment(*session.PlanningReasoning); title != "" {
			return title
		}
	}
	return "Session"
}

func syntheticIssueTitleFragment(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if idx := strings.Index(trimmed, "\n"); idx >= 0 {
		trimmed = strings.TrimSpace(trimmed[:idx])
	}
	if len(trimmed) <= 120 {
		return trimmed
	}
	return strings.TrimSpace(trimmed[:120]) + "..."
}

func issueSnapshotEntriesFromIssue(issue *models.Issue) []models.SessionIssueSnapshotEntry {
	if issue == nil {
		return nil
	}
	entry := models.SessionIssueSnapshotEntry{
		IssueID:      issue.ID,
		Role:         models.SessionIssueLinkRolePrimary,
		Position:     0,
		Source:       issue.Source,
		RepositoryID: issue.RepositoryID,
		Title:        issue.Title,
		ExternalID:   issue.ExternalID,
		Status:       issue.Status,
	}
	if issue.Description != nil {
		entry.Description = *issue.Description
	}
	return []models.SessionIssueSnapshotEntry{entry}
}

// resolvePromptSeed resolves the *models.Issue used to seed prompt construction.
//
// Priority:
//  1. A snapshot- or synthetic-derived seed produced by promptSeedForSession.
//     For a session with a primary linked issue, this comes straight from the
//     per-turn snapshot. For a manual session, it is an in-memory placeholder
//     carrying the session title/message — not a persisted issue row.
//  2. If the synthetic seed carries no identifying context and the session has
//     a primary issue, fetch that issue from the DB as a defensive fallback for
//     edge cases where snapshot hydration returned a placeholder.
//
// The returned []SessionIssueSnapshotEntry is the linked-issue context that
// should flow into the agent prompt (primary first, then related).
func (o *Orchestrator) resolvePromptSeed(ctx context.Context, session *models.Session, latestMessage *models.SessionMessage, snapshot *models.SessionTurnIssueSnapshot) (*models.Issue, []models.SessionIssueSnapshotEntry, error) {
	issue, linkedIssues := o.promptSeedForSession(session, latestMessage, snapshot)
	if issue != nil && (issue.ID != uuid.Nil || session.Origin == models.SessionOriginManual) {
		hydrateSessionPolicyForExecution(session, issue)
		return issue, linkedIssues, nil
	}

	if session.PrimaryIssueID == nil || o.issues == nil {
		hydrateSessionPolicyForExecution(session, issue)
		return issue, linkedIssues, nil
	}

	// Defensive fallback: after phase 2 of the session/issue decoupling,
	// createIssueSnapshotForTurn should have populated a snapshot with the
	// primary issue hydrated from session_issue_links. If we get here, the
	// snapshot was empty or missing — log so ops can detect silent snapshot
	// regressions rather than having them masked by a live join-table read.
	o.logger.Warn().
		Str("session_id", session.ID.String()).
		Str("org_id", session.OrgID.String()).
		Str("primary_issue_id", session.PrimaryIssueID.String()).
		Msg("resolvePromptSeed falling back to live issue lookup; expected per-turn snapshot")
	fallbackIssue, err := o.issues.GetByID(ctx, session.OrgID, *session.PrimaryIssueID)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch primary issue: %w", err)
	}
	hydrateSessionPolicyForExecution(session, &fallbackIssue)
	return &fallbackIssue, issueSnapshotEntriesFromIssue(&fallbackIssue), nil
}

// RunAgent is the main entry point. It executes an agent run end-to-end:
// concurrency check → sandbox creation → repo clone → agent execution →
// result handling → follow-up job enqueuing → sandbox cleanup.
// completesInteractiveTurn reports whether a successful run ends as a
// completed interactive turn (session idle, turn counter advanced, native
// agent session id recorded) rather than a terminal completed session. A
// user's interactive session needs a checkpoint to be worth continuing, so
// a failed snapshot ends it. An automation-owned session (design doc 125)
// completes its turn bookkeeping regardless: the next turn decides for
// itself whether the checkpoint is usable, and a turn that was counted
// once must never be numbered again.
func completesInteractiveTurn(run *models.Session, snapshotKey string) bool {
	if run == nil || !run.IsInteractive() {
		return false
	}
	return snapshotKey != "" || run.AutomationRunID != nil
}

func (o *Orchestrator) RunAgent(ctx context.Context, run *models.Session) (returnErr error) {
	// Create a cancellable context. The cancel registry is populated later
	// once the sandbox is available, so CancelSession can send SIGINT.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	log := o.logger.With().
		Str("session_id", run.ID.String()).
		Str("org_id", run.OrgID.String()).
		Logger()

	// A fresh per-target automation turn (design doc 125) carries its run
	// on the context; validate the attempt before anything is written.
	var automationTurn *automationTurnState
	if turnOpts := AutomationTurnFromContext(ctx); turnOpts != nil {
		turnCtx, state, err := o.beginAutomationTurn(ctx, run, turnOpts)
		if err != nil {
			if state != nil && errors.Is(err, ErrAutomationTargetClosed) {
				return o.endClosedTargetTurn(turnCtx, state, run, log)
			}
			return fmt.Errorf("begin automation turn: %w", err)
		}
		ctx = turnCtx
		automationTurn = state
		defer func() {
			if err := o.runPendingPreflight(ctx, automationTurn, run, log); err != nil && returnErr == nil {
				returnErr = err
			}
		}()
	}

	// 1. Concurrency check against the org's max_concurrent_runs quota. A
	// session re-entering RunAgent for recovery already holds its slot when
	// its previous attempt reached BeginRuntime, and is otherwise excluded
	// from the count; see checkConcurrency.
	maxConcurrent, concurrencyErr := o.checkConcurrency(ctx, run)
	if concurrencyErr != nil {
		log.Info().Err(concurrencyErr).Msg("concurrency limit reached, run stays pending")
		return concurrencyErr
	}

	var capacityReservation *SandboxCapacityReservation
	if o.sandboxCapacity != nil {
		var capErr error
		capacityReservation, capErr = o.sandboxCapacity.Acquire(ctx, SandboxCapacityRequest{
			Purpose:   "agent_run",
			SessionID: run.ID.String(),
			OrgID:     run.OrgID.String(),
		})
		if capErr != nil {
			log.Info().Err(capErr).Msg("sandbox capacity reached, run stays pending")
			return capErr
		}
		defer capacityReservation.Release()
	}

	var primaryThreadID *uuid.UUID

	// 2. Atomically mark the session running and initialize runtime control.
	// runStartedAt is captured immediately before the atomic runtime start, so
	// the elapsed reported on timeout includes everything after runtime
	// control begins (sandbox create, credential inject, agent execute,
	// snapshot).
	runStartedAt := time.Now()
	runtimeCfg := o.resolveRuntimeConfig(ctx, run.OrgID)
	runtimeTracker := newRuntimeProgressTracker(runStartedAt)
	runtimeController := newRuntimeController(runtimeCfg, o.sessions, o.jobs, o.cancels, log, run.OrgID, run.ID, maxConcurrent, o.isDraining, runtimeTracker)
	runtimeController.SetStopFallback(cancel)
	if err := o.beginRuntimeControl(ctx, runtimeController, run.OrgID, run.ID, models.SessionStatusPending, checkpointCapabilityForAgent(run.AgentType), runStartedAt, log); err != nil {
		return err
	}
	if run.PrimaryThreadID != nil && *run.PrimaryThreadID != uuid.Nil {
		threadID := *run.PrimaryThreadID
		primaryThreadID = &threadID
		if o.sessionThreads != nil {
			if err := o.sessionThreads.UpdateStatus(ctx, run.OrgID, threadID, models.ThreadStatusRunning); err != nil {
				log.Warn().Err(err).Str("thread_id", threadID.String()).Msg("failed to mark primary thread running")
			}
		}
	}
	if run.PrimaryIssueID != nil && o.issues != nil {
		if err := o.issues.UpdateStatus(ctx, run.OrgID, *run.PrimaryIssueID, models.IssueStatusInProgress); err != nil {
			log.Warn().Err(err).Str("issue_id", run.PrimaryIssueID.String()).Msg("failed to update primary issue status to in_progress")
		}
	}
	// Fire the Linear state-transition signal exactly once per session, when
	// the session actually starts running. Linking alone (paste a `ACS-1234`
	// into the textarea) no longer moves the issue — the issue only flips to
	// "in progress" once the orchestrator picks the session up and runs it.
	// The fire-once unique constraint on (session_id, issue_id, "started")
	// makes a re-entry from a resumed/retried run a no-op, so this call is
	// safe on every RunAgent invocation.
	o.enqueueLinearMilestone(ctx, run, string(linear.MilestoneStarted))

	turnNumber := run.CurrentTurn + 1
	issueSnapshot, err := o.createIssueSnapshotForTurn(ctx, run, turnNumber)
	if err != nil {
		o.failRun(ctx, run, fmt.Sprintf("resolve issue context: %s", err))
		return fmt.Errorf("resolve issue context: %w", err)
	}
	drainInitialQueuedMessages := false
	initialProcessedMessageID := int64(0)
	var messages []models.SessionMessage
	if o.sessionMessages != nil {
		messages, err = o.sessionMessages.ListBySession(ctx, run.OrgID, run.ID)
		if err != nil {
			o.failRun(ctx, run, fmt.Sprintf("fetch session messages: %s", err))
			return fmt.Errorf("fetch session messages: %w", err)
		}
	}
	latestMsg := latestUserMessageInScope(executionScopeMessages(messages, primaryThreadID, primaryThreadID), primaryThreadID)
	var initialSeedMessages []models.SessionMessage
	if latestMsg != nil {
		initialSeedMessages = []models.SessionMessage{*latestMsg}
	}
	initialSeedMessages, _, err = o.unappliedThreadMessages(ctx, run, primaryThreadID, initialSeedMessages)
	if err != nil {
		return fmt.Errorf("resolve initial seed admission: %w", err)
	}
	if latestMsg != nil {
		initialProcessedMessageID = latestMsg.ID
	}
	issue, linkedIssues, err := o.resolvePromptSeed(ctx, run, latestMsg, issueSnapshot)
	if err != nil {
		o.failRun(ctx, run, fmt.Sprintf("resolve prompt seed: %s", err))
		return fmt.Errorf("resolve prompt seed: %w", err)
	}
	if issue != nil && issue.ID != uuid.Nil {
		run.PrimaryIssueID = &issue.ID
	}
	hydrateSessionPolicyForExecution(run, issue)

	// 4. Resolve which repository to clone. sessions.repository_id is the
	// canonical source of truth — session creation copies issue.repository_id
	// into it up front, so execution never needs to re-derive repo from the
	// primary issue.
	var resolvedRepoID *uuid.UUID
	if run.RepositoryID != nil {
		resolvedRepoID = run.RepositoryID
	} else if issue != nil && issue.RepositoryID != nil {
		resolvedRepoID = issue.RepositoryID
	}

	var (
		repoURL, branch, token, repoFullName string
		authRepo                             *models.Repository
	)
	var designatedWorkingBranch string
	if resolvedRepoID != nil {
		repo, err := o.repositories.GetByID(ctx, run.OrgID, *resolvedRepoID)
		if err != nil {
			if automationTurn != nil {
				return o.failAutomationTurnRunSetup(ctx, run, nil, automationTurn, fmt.Errorf("%w: fetch repository: %v", errAutomationRepositoryUnavailable, err), log)
			}
			o.failRun(ctx, run, fmt.Sprintf("fetch repository: %s", err))
			return fmt.Errorf("fetch repository: %w", err)
		}
		repoURL = repo.CloneURL
		branch = repo.DefaultBranch
		repoFullName = repo.FullName

		// Override with session-specific branch if set.
		if run.TargetBranch != nil && *run.TargetBranch != "" {
			branch = *run.TargetBranch
		}

		// Get GitHub installation token for cloning.
		ghToken, err := o.github.GetInstallationToken(ctx, repo.InstallationID)
		if err != nil {
			if automationTurn != nil {
				return o.failAutomationTurnRunSetup(ctx, run, nil, automationTurn, fmt.Errorf("%w: installation token: %v", errAutomationRepositoryUnavailable, err), log)
			}
			o.failRun(ctx, run, fmt.Sprintf("get installation token: %s", err))
			return fmt.Errorf("get installation token: %w", err)
		}
		token = ghToken
		repoCopy := repo
		authRepo = &repoCopy
		designatedWorkingBranch = sessionWorkingBranch(run, issue)
	}

	// 5. Get the adapter for this agent type.
	adapter, ok := o.adapters[run.AgentType]
	if !ok {
		o.failRun(ctx, run, fmt.Sprintf("unknown agent type: %s", run.AgentType))
		return fmt.Errorf("unknown agent type: %s", run.AgentType)
	}

	// 5b. Resolve org-specific context limits for adaptive token budgets.
	var contextLimits *models.ContextLimits
	var automaticFollowThrough models.AutomaticFollowThroughOrgSettings
	if o.orgs != nil {
		if org, orgErr := o.orgs.GetByID(ctx, run.OrgID); orgErr == nil {
			if orgSettings, parseErr := models.ParseOrgSettings(org.Settings); parseErr == nil {
				contextLimits = &orgSettings.ContextLimits
				automaticFollowThrough = orgSettings.SessionAutomation.AutomaticFollowThrough
			}
		}
	}

	// 6. Prepare the prompt.
	input := &AgentInput{
		Issue:        issue,
		LinkedIssues: linkedIssues,
		Manual:       run.Origin == models.SessionOriginManual,
		PromptStyle:  sessionPromptStyle(run),
		UserMessage: func() string {
			if latestMsg != nil {
				return latestMsg.Content
			}
			if run.AutomationRunID != nil && run.ExecutionBrief != nil {
				return strings.TrimSpace(*run.ExecutionBrief)
			}
			return ""
		}(),
		RepoURL:    repoURL,
		RepoBranch: branch,
		References: func() []models.SessionInputReference {
			refs := canonicalReferences(latestMsg)
			if len(refs) > 0 {
				return refs
			}
			return manualSessionReferences(issue)
		}(),
		Commands: canonicalCommands(latestMsg, run.AgentType),
		ReasoningEffort: func() models.ReasoningEffort {
			if run.ReasoningEffort == nil {
				return ""
			}
			return *run.ReasoningEffort
		}(),
		TokenMode:     run.TokenMode,
		ContextLimits: contextLimits,
	}
	if o.agentPRPromptEnabled && agentPRHandoffEligible(run) &&
		run.PRCreationState != models.PRCreationStateSucceeded {
		var personal *models.AutomaticPRFollowThroughSettings
		if run.TriggeredByUserID != nil {
			if settingsLookup, ok := o.users.(UserSettingsLookup); ok {
				if user, userErr := settingsLookup.GetByIDWithSettings(ctx, run.OrgID, *run.TriggeredByUserID); userErr == nil {
					personal = user.Settings.AutomaticPRFollowThrough
				} else if userErr != nil {
					log.Warn().Err(userErr).Msg("failed to resolve session initiator publication policy for prompt")
				}
			}
		}
		policy := publicationintent.ResolvePolicy(automaticFollowThrough, personal)
		input.PRHandoffPolicy = &PRHandoffPolicy{
			AutomaticHandoff: policy.CreatePRWhenAgentReady,
			// Only advertise the pre-PR review when the cycle can actually
			// run; promising a review that no code performs would change how
			// the model sequences its work for nothing.
			ReviewBeforePR:  policy.ReviewBeforePR && o.prePRReviewEnabled,
			ReviewMaxPasses: policy.ReviewMaxPasses,
		}
	}
	if run.ComplexityTier != nil {
		input.ComplexityEstimate = &ComplexityEstimate{
			Tier: *run.ComplexityTier,
		}
	}
	// Inject learned memories into agent context.
	if o.memory != nil && repoFullName != "" {
		memResult, memErr := o.memory.GetContextMemories(ctx, MemoryContextRequest{
			OrgID: run.OrgID,
			Repo:  repoFullName,
		})
		if memErr != nil {
			log.Warn().Err(memErr).Str("repo", repoFullName).Msg("failed to retrieve memories for agent context")
		} else if memResult != nil && memResult.Formatted != "" {
			input.ContextDocs = append(input.ContextDocs, memResult.Formatted)
		}
	}

	if run.AutomationRunID == nil && sessionPromptStyle(run) != PromptStyleAnswerOnly && (run.ExecutionBrief != nil || run.PlanningReasoning != nil) {
		executionContext := &ExecutionContext{}
		if run.ExecutionBrief != nil {
			executionContext.ExecutionBrief = *run.ExecutionBrief
		}
		if run.PlanningReasoning != nil {
			executionContext.PlanningReasoning = *run.PlanningReasoning
		}
		input.ExecutionContext = executionContext
	}

	// 6b. Generate integration skills doc from org credentials.
	// This tells the agent what CLI tools are available in the sandbox.
	if run.Origin == models.SessionOriginCodeReview {
		var skillsErr error
		input.IntegrationSkills, skillsErr = o.codeReviewIntegrationSkills(ctx, run.OrgID)
		if skillsErr != nil {
			return fmt.Errorf("resolve code review integration prompt: %w", skillsErr)
		}
	} else {
		input.IntegrationSkills = o.BuildIntegrationSkills(ctx, run.OrgID)
	}
	if models.HasAutomationActions(run.CapabilitySnapshot) {
		input.IntegrationSkills += "\n" + prompts.AutomationActionInstructions()
	}
	if err := o.appendAutomationPublicationIntentPrompt(ctx, input, run); err != nil {
		o.failRun(ctx, run, err.Error())
		return err
	}
	if revisionContext, revErr := ParseRevisionContext(run.RevisionContext); revErr != nil {
		log.Warn().Err(revErr).Msg("failed to parse session revision context")
	} else {
		input.RevisionContext = revisionContext
	}

	// 7. Create sandbox with agent-specific env vars (API keys).
	// Start with server-level defaults, then overlay org-level overrides.
	if run.Origin == models.SessionOriginCodeReview {
		ctx = withCodeReviewPreparationBudget(ctx)
	}
	sandboxCfg := DefaultSandboxConfig()
	sandboxCfg.SessionID = run.ID.String()
	sandboxCfg.OrgID = run.OrgID.String()
	sandboxCfg.Purpose = "agent_run"
	credentialResolution := o.env.ResolveForModelWithCredential(ctx, run.OrgID, run.AgentType, run.TriggeredByUserID, stringPtrValue(run.ModelOverride))
	if lookupErr := o.executionCredentialLookupError(ctx, run, primaryThreadID, turnNumber, credentialResolution); lookupErr != nil {
		return lookupErr
	}
	sandboxCfg.Env = credentialResolution.Env
	if sandboxCfg.Env == nil {
		sandboxCfg.Env = make(map[string]string)
	}
	// Apply per-run model override before the auth pre-flight so the sandbox
	// sees the effective model/mode selection rather than only the org default.
	applyDirectModelOverrideEnv(run.AgentType, run.ModelOverride, sandboxCfg.Env)
	if designatedWorkingBranch != "" {
		sandboxCfg.Env[sandboxauth.WorkingBranchEnvVar] = designatedWorkingBranch
	}
	o.injectInternalAPIEnv(ctx, run, resolvedRepoID, primaryThreadID, &sandboxCfg, runtimeCfg, log)
	if err := o.env.CheckAuth(run.AgentType, sandboxCfg.Env); err != nil {
		o.failRun(ctx, run, err.Error())
		return err
	}
	// Route the sandbox workdir into a repo-named subdir of HomeDir so the
	// agent's cwd reads like `/home/sandbox/<repo>` — matching what a human
	// would see after `git clone && cd <repo>`. Falls back to the default
	// (/workspace) when no repo is attached.
	if slug := SlugForRepo(repoFullName); slug != "" {
		sandboxCfg.WorkDir = sandboxCfg.HomeDir + "/" + slug
	}
	if err := o.applyPrimaryChangesetWorkDir(ctx, run, &sandboxCfg); err != nil {
		o.failRun(ctx, run, fmt.Sprintf("resolve primary changeset worktree: %s", err))
		return err
	}
	if err := ApplyOrgSandboxNetworkSettings(ctx, o.orgs, run.OrgID, o.staticEgress, &sandboxCfg); err != nil {
		o.failRun(ctx, run, err.Error())
		return err
	}
	authState, authErr := o.prepareSandboxGitHubAuth(ctx, run, authRepo, token, &sandboxCfg, log)
	if authErr != nil {
		o.failRun(ctx, run, authErr.Error())
		return authErr
	}
	if _, ok := sandboxCfg.Env["HOME"]; !ok {
		sandboxCfg.Env["HOME"] = sandboxCfg.HomeDir
	}
	sandbox, err := o.provider.Create(ctx, sandboxCfg)
	if capacityReservation != nil {
		capacityReservation.Release()
	}
	if err != nil {
		if sandboxCfg.AuthSocketPath != "" {
			o.closeSandboxAuth(run.ID, log)
		}
		o.failRun(ctx, run, fmt.Sprintf("create sandbox: %s", err))
		return fmt.Errorf("create sandbox: %w", err)
	}
	sandbox = sandboxWithCredentialResolution(sandbox, credentialResolution, sandboxCfg.Env)
	// Record the turn hold so a concurrent StartPreview can attach to this
	// container (same ID, same filesystem) instead of hydrating a duplicate.
	// AcquireTurnHold uses COALESCE to publish only if no one has raced ahead;
	// if a concurrent preview hydrate won, actualID will differ from our
	// sandbox.ID and we must drop the local container we just created.
	// On DB error we destroy the local container and fail the run — if we
	// left it alive the reconciler couldn't find it (no container_id row
	// reference) and it would leak until server restart.
	var actualContainerID string
	holdErr := o.markCodeReviewInputsPreparing(ctx, run, sandbox)
	if holdErr == nil {
		actualContainerID, holdErr = o.sessions.AcquireTurnHold(ctx, run.OrgID, run.ID, sandbox.ID)
	}
	if holdErr != nil {
		destroyCtx := context.Background()
		if destroyErr := o.provider.Destroy(destroyCtx, sandbox); destroyErr != nil {
			log.Error().Err(destroyErr).Str("container_id", sandbox.ID).Msg("failed to destroy sandbox after turn hold DB error")
		}
		if sandboxCfg.AuthSocketPath != "" {
			o.closeSandboxAuth(run.ID, log)
		}
		o.failRun(ctx, run, fmt.Sprintf("acquire turn hold: %s", holdErr))
		return fmt.Errorf("acquire turn hold: %w", holdErr)
	}
	if actualContainerID != "" && actualContainerID != sandbox.ID {
		destroyCtx := context.Background()
		if destroyErr := o.provider.Destroy(destroyCtx, sandbox); destroyErr != nil {
			log.Error().Err(destroyErr).Str("losing_container_id", sandbox.ID).Msg("failed to destroy sandbox after losing hydrate race")
		}
		if sandboxCfg.AuthSocketPath != "" {
			o.closeSandboxAuth(run.ID, log)
		}
		// Self-heal: ask the diagnosis helper whether the "winner" is alive
		// (real duplicate → dead-letter via ErrSandboxRaceLoser), an alive
		// preview holder (retry), or a stale orphan (worker crashed mid-turn
		// → CAS-clear and signal retry via ErrStaleSandboxIDCleared). Either
		// way, do NOT failRun — the winner (if any) owns the session row, and
		// the orphan path leaves the row pending for the retry to re-enter
		// cleanly.
		log.Warn().
			Str("winning_container_id", actualContainerID).
			Str("losing_container_id", sandbox.ID).
			Msg("another holder published container_id first; diagnosing whether the winner is alive or a stale orphan")
		diagErr := o.diagnoseAcquireHoldRaceLoss(ctx, run.OrgID, run.ID, actualContainerID, log)
		if errors.Is(diagErr, ErrSandboxPreviewRace) {
			if revertErr := o.sessions.UpdateStatus(ctx, run.OrgID, run.ID, models.SessionStatusPending); revertErr != nil {
				log.Error().Err(revertErr).Msg("failed to revert session to pending after preview won sandbox race")
			}
		} else if errors.Is(diagErr, ErrStaleSandboxIDCleared) {
			if revertErr := o.sessions.UpdateStatus(ctx, run.OrgID, run.ID, models.SessionStatusPending); revertErr != nil {
				log.Error().Err(revertErr).Msg("failed to revert session to pending after stale sandbox cleanup")
			}
		}
		return fmt.Errorf("%w: actual container %s != created %s", diagErr, actualContainerID, sandbox.ID)
	}
	containerStartedAt := time.Now()
	var usageEventID uuid.UUID
	if o.usageTracker != nil {
		usageEventID = o.usageTracker.ContainerStarted(ctx, run.OrgID, run.ID, sandbox, sandboxCfg, containerStartedAt)
	}
	defer func() {
		if !drainInitialQueuedMessages {
			return
		}
		drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer drainCancel()
		o.drainQueuedMessagesAfterProcessedID(drainCtx, run, initialProcessedMessageID, primaryThreadID, log)
	}()
	defer func() {
		exitReason := containerExitReason(ctx, err)
		if o.usageTracker != nil {
			// Use a detached context so the billing write succeeds even if
			// the parent ctx was cancelled (timeout, shutdown).
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			o.usageTracker.ContainerStopped(stopCtx, run.OrgID, run.ID, usageEventID, sandbox.ID, containerStartedAt, exitReason)
		}
		// Use a background context for cleanup since the run context may be cancelled.
		destroyCtx := context.Background()
		var (
			destroyNow bool
			releasedID string
			releaseErr error
		)
		if turnState := automationTurnStateFromContext(ctx); turnState != nil {
			var owned bool
			owned, destroyNow, releasedID, releaseErr = o.releaseAutomationTurnHold(destroyCtx, turnState, run.OrgID, run.ID)
			if releaseErr == nil && !owned {
				log.Warn().Str("container_id", sandbox.ID).Msg("automation turn hold release was fenced out: a newer attempt or the run's completion owns this session's container; leaving it to that owner or the sandbox GC")
				return
			}
		} else {
			destroyNow, releasedID, releaseErr = o.sessions.ReleaseTurnHold(destroyCtx, run.OrgID, run.ID)
		}
		if releaseErr != nil {
			// Fall back to destroy to avoid leaking the container if we
			// can't read the holder state.
			log.Warn().Err(releaseErr).Msg("failed to release turn hold; destroying container anyway")
			destroyNow = true
		}
		if !destroyNow {
			log.Info().Str("container_id", sandbox.ID).Msg("preview is holding the sandbox container; leaving it alive")
			return
		}
		// FinalizeContainerDestroy re-checks holder state atomically and only
		// clears container_id when it still matches the expected ID with no
		// holder active. This closes the window between the release above and
		// the physical destroy below where a new holder could have acquired.
		// Order: clear container_id FIRST (via the CAS) then destroy, so new
		// reuse-path readers hydrate fresh rather than attach to a dying ID.
		expectedID := releasedID
		if expectedID == "" {
			expectedID = sandbox.ID
		}
		cleared, finalizeErr := o.sessions.FinalizeContainerDestroy(destroyCtx, run.OrgID, run.ID, expectedID)
		if finalizeErr != nil {
			log.Warn().Err(finalizeErr).Msg("failed to finalize container destroy; skipping destroy to avoid dropping a live holder's container")
			return
		}
		if !cleared {
			log.Info().Str("container_id", sandbox.ID).Msg("another holder acquired between release and destroy; leaving container alive")
			return
		}
		if destroyErr := o.provider.Destroy(destroyCtx, sandbox); destroyErr != nil {
			log.Error().Err(destroyErr).Msg("failed to destroy sandbox")
		}
		if sandboxCfg.AuthSocketPath != "" {
			o.closeSandboxAuth(run.ID, log)
		}
	}()
	if o.nodeID != "" {
		if err := o.sessions.SetWorkerNodeIDForContainer(ctx, run.OrgID, run.ID, sandbox.ID, o.nodeID); err != nil {
			log.Error().Err(err).
				Str("container_id", sandbox.ID).
				Str("worker_node_id", o.nodeID).
				Msg("persist session worker ownership: CAS failed (container_id moved or worker_node_id held by another worker)")
			o.failRun(ctx, run, fmt.Sprintf("persist session worker ownership: %s", err))
			return fmt.Errorf("persist session worker ownership: %w", err)
		}
	}

	// Register the session with the cancel registry so RequestStop can
	// deliver a graceful interrupt. The actual interactive command handle
	// is attached lazily once the adapter starts it (see runInteractiveAgent
	// in the adapters package); until that point CancelSession falls back
	// to context cancellation.
	deregisterSessionCancel := func() {}
	if o.cancels != nil {
		if primaryThreadID != nil {
			o.cancels.RegisterScopedCause(run.ID, *primaryThreadID, cancel, ResolveCancellationSpec(adapter))
			deregisterSessionCancel = func() { o.cancels.DeregisterScoped(run.ID, *primaryThreadID) }
		} else {
			o.cancels.RegisterCause(run.ID, cancel, ResolveCancellationSpec(adapter))
			deregisterSessionCancel = func() { o.cancels.Deregister(run.ID) }
		}
		defer deregisterSessionCancel()
	}
	if o.threadCancels != nil && primaryThreadID != nil {
		o.threadCancels.RegisterWithSpec(*primaryThreadID, func() { cancel(ErrUserCancelCause) }, ResolveCancellationSpec(adapter))
		defer o.threadCancels.Deregister(*primaryThreadID)
	}
	var threadRuntimeCtl *threadRuntimeControl
	if primaryThreadID != nil {
		threadRuntimeCtl, err = o.startThreadRuntimeControl(ctx, run, *primaryThreadID, sandbox, threadRuntimeSeedMessageIDs(initialSeedMessages), log)
		if err != nil {
			if errors.Is(err, ErrThreadRuntimeAlreadyActive) {
				return fmt.Errorf("start thread runtime: %w", err)
			}
			o.failRun(ctx, run, fmt.Sprintf("start thread runtime: %s", err))
			return fmt.Errorf("start thread runtime: %w", err)
		}
		if threadRuntimeCtl != nil {
			stopHeartbeat := threadRuntimeCtl.StartHeartbeat(ctx, 0, func() { cancel(ErrWorkerDrainCause) })
			defer stopHeartbeat()
			stopInboxPoller := threadRuntimeCtl.StartInboxPoller(ctx, 0, func(deliverCtx context.Context) error {
				return o.DeliverThreadInbox(deliverCtx, run.OrgID, run.ID, *primaryThreadID)
			})
			defer stopInboxPoller()
			defer func() {
				status := models.ThreadRuntimeStatusClosed
				stopReason := "completed"
				lastError := ""
				if err != nil {
					status = models.ThreadRuntimeStatusFailed
					stopReason = "failed"
					lastError = err.Error()
				} else if ctx.Err() != nil {
					status = models.ThreadRuntimeStatusLost
					stopReason = "context_cancelled"
					lastError = ctx.Err().Error()
				}
				stopInboxPoller()
				closeCtx, closeCancel := context.WithTimeout(context.Background(), threadRuntimeStateUpdateTimeout)
				threadRuntimeCtl.Close(closeCtx, status, stopReason, lastError)
				closeCancel()
				refreshCtx, refreshCancel := context.WithTimeout(context.Background(), threadRuntimeStateUpdateTimeout)
				defer refreshCancel()
				keepSessionRunningIfSiblingRuntimesActive(refreshCtx, o.sessions, o.sandboxHolders, run.OrgID, run.ID, log)
				o.admitNextQueuedThread(refreshCtx, run, log)
			}()
		}
	}

	// 8. Clone repo into sandbox. This must happen before auth injection
	// so that /workspace is empty when git clone runs (git clone fails on
	// non-empty directories).
	if repoURL != "" {
		if err := o.provider.CloneRepo(ctx, sandbox, repoURL, branch, token); err != nil {
			o.failRun(ctx, run, fmt.Sprintf("clone repo: %s", err))
			return fmt.Errorf("clone repo: %w", err)
		}

		if run.Origin == models.SessionOriginEvalRun && run.BaseCommitSHA != nil && strings.TrimSpace(*run.BaseCommitSHA) != "" {
			if sandbox.Metadata == nil {
				sandbox.Metadata = make(map[string]string)
			}
			baseCommitSHA := strings.TrimSpace(*run.BaseCommitSHA)
			if err := o.checkoutEvalBaseCommit(ctx, sandbox, baseCommitSHA); err != nil {
				o.failRun(ctx, run, fmt.Sprintf("checkout eval base commit: %s", err))
				return fmt.Errorf("checkout eval base commit %s: %w", baseCommitSHA, err)
			}
			if configRef := evalConfigRefFromSession(run); configRef != "" {
				if err := o.applyEvalConfigOverlay(ctx, sandbox, configRef); err != nil {
					o.failRun(ctx, run, fmt.Sprintf("apply eval config overlay: %s", err))
					return fmt.Errorf("apply eval config overlay %s: %w", configRef, err)
				}
			}
			sandbox.Metadata[SandboxMetadataBaseCommitSHA] = baseCommitSHA
		} else if run.Origin == models.SessionOriginCodeReview {
			_, head, _, checkoutErr := codeReviewCheckoutContextFromSession(run)
			if checkoutErr != nil {
				o.failRun(ctx, run, fmt.Sprintf("resolve review checkout: %s", checkoutErr))
				return checkoutErr
			}
			run.BaseCommitSHA = &head
			if sandbox.Metadata == nil {
				sandbox.Metadata = make(map[string]string)
			}
			sandbox.Metadata[SandboxMetadataBaseCommitSHA] = head
		} else {
			baseCommitSHA, err := o.captureBaseCommitSHA(ctx, sandbox)
			if err != nil {
				log.Warn().Err(err).Msg("failed to capture base commit sha")
			} else if baseCommitSHA != "" {
				if sandbox.Metadata == nil {
					sandbox.Metadata = make(map[string]string)
				}
				sandbox.Metadata[SandboxMetadataBaseCommitSHA] = baseCommitSHA
				run.BaseCommitSHA = &baseCommitSHA
				if dbErr := o.sessions.UpdateBaseCommitSHA(ctx, run.OrgID, run.ID, baseCommitSHA); dbErr != nil {
					log.Warn().Err(dbErr).Str("base_commit_sha", baseCommitSHA).Msg("failed to persist base commit sha")
				}
			}
		}

		// Stamp the resolved target branch (the branch we just cloned from —
		// repo default unless the session overrode it) onto sandbox.Metadata
		// so sessiondiff.Collect can compute a merge-base diff against
		// origin/<branch>. Without this the diff is taken against the frozen
		// baseCommitSHA, which inflates by the entire delta from base to HEAD
		// whenever the user integrates the target branch back into the working
		// branch (e.g. `git pull origin main` or merging main to resolve PR
		// conflicts). Empty branch is unexpected in this path (we just cloned
		// from it) but we guard anyway — Collect treats empty target branch
		// as "fall back to baseCommitSHA".
		if run.Origin == models.SessionOriginCodeReview {
			// A review diff measures edits since the pinned PR head, not the
			// existing PR changes relative to its target branch.
			delete(sandbox.Metadata, SandboxMetadataTargetBranch)
		} else if branch != "" {
			if sandbox.Metadata == nil {
				sandbox.Metadata = make(map[string]string)
			}
			sandbox.Metadata[SandboxMetadataTargetBranch] = branch
		}

		// 8b. Create a working branch so the agent operates on a separate
		// branch from the start, keeping the base branch clean. A per-target
		// automation turn instead checks out the run's exact head, detached,
		// with a display-only working branch.
		workingBranch := designatedWorkingBranch
		if automationTurn != nil {
			o.runSandboxGitBootstrap(ctx, sandbox, sandboxCfg.WorkDir, log)
			if err := o.prepareAutomationTurnWorkspace(ctx, sandbox, repoURL, token, automationTurn, log); err != nil {
				return o.failAutomationTurnRunSetup(ctx, run, sandbox, automationTurn, err, log)
			}
			workingBranch = automationTurnWorkingBranch(automationTurn.pullRequestNumber)
		} else if run.Origin == models.SessionOriginCodeReview {
			prNumber, head, _, checkoutErr := codeReviewCheckoutContextFromSession(run)
			if checkoutErr != nil {
				o.failRun(ctx, run, fmt.Sprintf("resolve review checkout: %s", checkoutErr))
				return checkoutErr
			}
			if err := o.checkoutCodeReviewHead(ctx, sandbox, repoURL, token, prNumber, workingBranch, head); err != nil {
				o.failRun(ctx, run, fmt.Sprintf("checkout review head: %s", err))
				return err
			}
		} else {
			checkoutCmd := fmt.Sprintf("git checkout -b '%s'", shellEscapeSingleQuote(workingBranch))
			var checkoutOut, checkoutErr bytes.Buffer
			exitCode, execErr := o.provider.Exec(ctx, sandbox, checkoutCmd, &checkoutOut, &checkoutErr)
			if execErr != nil || exitCode != 0 {
				o.failRun(ctx, run, fmt.Sprintf("create working branch: exit=%d err=%v stderr=%s", exitCode, execErr, checkoutErr.String()))
				if execErr != nil {
					return fmt.Errorf("create working branch %s: exit=%d err=%w stderr=%s", workingBranch, exitCode, execErr, checkoutErr.String())
				}
				return fmt.Errorf("create working branch %s: exit=%d stderr=%s", workingBranch, exitCode, checkoutErr.String())
			}
		}
		run.WorkingBranch = &workingBranch
		if dbErr := o.sessions.UpdateWorkingBranch(ctx, run.OrgID, run.ID, workingBranch); dbErr != nil {
			log.Warn().Err(dbErr).Str("branch", workingBranch).Msg("failed to persist working branch")
		}

		// 8c. Wire git/gh inside the sandbox up to the per-session credential
		// helper. Runs *after* CloneRepo and the working-branch checkout so
		// the .git directory exists; idempotent so it's safe to re-run on
		// session resume. Skipped when the auth socket isn't bound (legacy
		// or non-integration path).
		o.runSandboxGitBootstrap(ctx, sandbox, sandboxCfg.WorkDir, log)
		if automationTurn != nil {
			if err := o.prepareAutomationTurnRepository(ctx, sandbox, sandboxCfg, automationTurn, log); err != nil {
				o.failRun(ctx, run, fmt.Sprintf("prepare repository: %s", err))
				return fmt.Errorf("prepare repository: %w", err)
			}
			rendered, err := o.renderAutomationTurnPrompt(ctx, sandbox, run, automationTurn, log)
			if err != nil {
				o.failRun(ctx, run, fmt.Sprintf("render automation turn prompt: %s", err))
				return fmt.Errorf("render automation turn prompt: %w", err)
			}
			input.UserMessage = rendered
		} else if err := o.prepareSandboxRepositoryForSession(ctx, o.provider, run, sandbox, sandboxCfg.WorkDir, repositoryPreparationFull, log); err != nil {
			o.failRun(ctx, run, fmt.Sprintf("prepare repository: %s", err))
			return fmt.Errorf("prepare repository: %w", err)
		}
		// 8d. Stamp git identity on the session row for audit. Best-effort —
		// a failure here only affects post-hoc reporting, not the run.
		if authState != nil && authState.source != "" {
			if dbErr := o.sessions.SetGitIdentity(ctx, run.OrgID, run.ID, authState.source, authState.userID); dbErr != nil {
				log.Warn().Err(dbErr).Str("source", authState.source).Msg("failed to persist git identity audit")
			}
		}
	}

	if err := o.ensureCodeReviewInputs(ctx, run, sandbox); err != nil {
		o.failRun(ctx, run, fmt.Sprintf("prepare shared review inputs: %s", err))
		return err
	}

	// 8e. Advertise the live sandbox now that the workspace is populated.
	// sandbox_state='running' is the flag the preview reuse path keys off
	// (see preview.StartRunner.acquireSandbox) to attach to this session's
	// container instead of hydrating from a snapshot. Without this an initial
	// turn left the row at 'none' for its whole lifetime, so a preview started
	// during the first turn found no live sandbox and no snapshot yet and
	// stalled in 'reserved'.
	//
	// It must be published here rather than alongside AcquireTurnHold: the
	// hold is taken right after container create, and a preview attaching in
	// that window would read a config from — and run install/build steps
	// inside — a workspace that CloneRepo above is still populating (git clone
	// also fails outright on a non-empty directory). Best-effort: a failure
	// only costs the preview a snapshot hydrate, so it must not fail the turn.
	if err := o.sessions.UpdateSandboxState(ctx, run.OrgID, run.ID, models.SandboxStateRunning); err != nil {
		log.Warn().Err(err).Msg("failed to update sandbox state to running")
	}

	// 9. Inject auth credentials into the sandbox. Done after clone so the
	//    workspace is available.
	//    - Codex: auth.json is the primary (and only) auth mechanism.
	//    - Claude Code: subscription credentials file is preferred, with
	//      ANTHROPIC_API_KEY env var as the fallback.
	authBillingMode := TokenBillingModeUnknown
	switch run.AgentType {
	case models.AgentTypeCodex:
		mode, err := o.ensureCodexAuth(ctx, run, primaryThreadID, sandbox, sandboxCfg.Env)
		if err != nil {
			return err
		}
		authBillingMode = mode
	case models.AgentTypeClaudeCode:
		mode, err := o.ensureClaudeCodeAuth(ctx, run, primaryThreadID, sandbox, sandboxCfg.Env)
		if err != nil {
			return err
		}
		authBillingMode = mode
	}

	// 9b. Integration tools (143-tools CLI) are pre-installed in the container
	// image. Credentials are injected via env vars (AgentEnv.Resolve), and the
	// skills doc is injected into the prompt (BuildIntegrationSkills). No
	// per-CLI config file injection needed — all agents can shell out directly.
	input.Attachments = o.materializeAttachmentsForMessages(ctx, run.OrgID, sandbox, turnNumber, []models.SessionMessage{derefMessage(latestMsg)}, log)
	if err := o.publishBootstrapCheckpoint(ctx, run, sandbox, runtimeTracker, log); err != nil {
		return err
	}
	prompt, err := adapter.PreparePrompt(ctx, input)
	if err != nil {
		o.failRun(ctx, run, fmt.Sprintf("prepare prompt: %s", err))
		return fmt.Errorf("prepare prompt: %w", err)
	}
	prompt.UsageHint.BillingMode = authBillingMode
	prompt.UsageHint = o.buildTokenUsageHint(ctx, run.AgentType, run.OrgID, run.TriggeredByUserID, sandboxCfg.Env, prompt.UsageHint, sandbox)

	// 10. Execute agent with log streaming.
	o.honorPendingCancelRequest(ctx, run.OrgID, run.ID, log)
	var activityExecution *activityPhaseExecution
	if primaryThreadID != nil {
		var runtimeID, leaseToken *uuid.UUID
		if threadRuntimeCtl != nil {
			runtimeID = &threadRuntimeCtl.runtime.ID
			leaseToken = &threadRuntimeCtl.runtime.LeaseToken
		}
		if threadRuntimeCtl != nil && len(threadRuntimeCtl.seedMessageIDs) > 0 {
			if o.activityPhases != nil {
				activityExecution, err = newSeedActivityPhaseExecution(ctx, o.activityPhases, log,
					run.OrgID, run.ID, *primaryThreadID, turnNumber,
					threadRuntimeCtl.runtime.ID, threadRuntimeCtl.runtime.LeaseToken, threadRuntimeCtl.seedMessageIDs)
				if err == nil {
					threadRuntimeCtl.seedMessageIDs = nil
				}
			} else {
				err = threadRuntimeCtl.admitSeedWithoutPhase(ctx)
			}
		} else {
			activityExecution, err = newActivityPhaseExecution(ctx, o.activityPhases, log,
				run.OrgID, run.ID, *primaryThreadID, turnNumber, runtimeID, leaseToken,
				models.ActivityPhaseTrigger{Kind: models.ActivityPhaseTriggerInitial})
		}
		if err != nil {
			o.failRun(ctx, run, fmt.Sprintf("start activity phase: %s", err))
			return fmt.Errorf("start activity phase: %w", err)
		}
		if activityExecution != nil {
			o.activeActivityPhases.Store(*primaryThreadID, activityExecution)
			defer o.activeActivityPhases.Delete(*primaryThreadID)
		}
	}
	writeCtx := TranscriptWriteContext{ThreadID: primaryThreadID, TurnNumber: turnNumber, ActivityPhase: activityExecution}
	logCh := make(chan LogEntry, 100)
	var logWg sync.WaitGroup
	logErrCh := make(chan error, 1)
	logWg.Add(1)
	go func() {
		defer logWg.Done()
		logErrCh <- o.streamLogs(ctx, run.ID, run.OrgID, run.AgentType, writeCtx, logCh, runtimeTracker)
	}()

	execCtx := WithSandboxProvider(ctx, o.provider)
	var attachers []InteractiveHandleAttacher
	if o.cancels != nil {
		if primaryThreadID != nil {
			attachers = append(attachers, o.cancels.HandleAttacherScoped(run.ID, *primaryThreadID))
		} else {
			attachers = append(attachers, o.cancels.HandleAttacher(run.ID))
		}
	}
	if o.threadCancels != nil && primaryThreadID != nil {
		if threadRuntimeCtl != nil {
			attachers = append(attachers, threadRuntimeCtl.Attacher(o.threadCancels))
		} else {
			attachers = append(attachers, o.threadCancels.HandleAttacher(*primaryThreadID))
		}
	}
	if attacher := NewMultiInteractiveHandleAttacher(attachers...); attacher != nil {
		execCtx = WithInteractiveHandleAttacher(execCtx, attacher)
	}
	automationTurn.markAgentStarted()
	logAgentExecutionCredential(log, sandbox)
	result, err := adapter.Execute(execCtx, sandbox, prompt, logCh)
	close(logCh)
	logWg.Wait()
	streamErr := <-logErrCh

	// 10b. Retry once on token expiration for Codex agents.
	result, err = o.retryOnTokenExpired(ctx, run.AgentType, run.OrgID, run.TriggeredByUserID, run.ID, writeCtx, sandbox, adapter, execCtx, prompt, result, err, runtimeTracker, log)

	// Harvest this execution before a credential fallback can replace its auth file.
	o.harvestExecutedClaudeCodeCredentials(ctx, run, sandbox, authBillingMode, log)

	// 10c. Shed the just-picked credential's in-process health-cache slot if
	// the (possibly retried) result indicates a credential-level failure.
	// No-ops cleanly for agent types whose auth flows do not pass through
	// the unified resolver (e.g. Codex subscription via codexauth.Service).
	runStopRequested := o.fallbackStopRequested(ctx, run.OrgID, run.ID, primaryThreadID, func() StopReason {
		if o.cancels == nil {
			return StopReasonNone
		}
		return o.cancels.StopReason(run.ID)
	}, func() { cancel(ErrUserCancelCause) }, log)
	result, err, _ = o.retrySessionOnCredentialRateLimit(ctx, run, writeCtx, sandboxCfg, sandbox, adapter, execCtx, prompt, result, err, false, runStopRequested, runtimeTracker, log)
	automationTurn.markAgentEnded()
	err = errors.Join(err, streamErr)
	if !parseCredentialFailureSignal(result, time.Now()).RateLimited {
		o.shedOnRunResult(ctx, run.AgentType, run.OrgID, run.TriggeredByUserID, result, err, log, sandbox)
	}

	// From this point every exit releases the initial turn hold and leaves the
	// session in a drainable post-execution state. Prompts appended while
	// run_agent was active need a continuation even when this turn fails,
	// times out, or is cancelled.
	drainInitialQueuedMessages = true

	// 11. Handle result.
	stopReason := StopReasonNone
	if o.cancels != nil {
		stopReason = o.cancels.StopReason(run.ID)
	}
	wasCancelled := stopReason == StopReasonUserCancel || isUserCancelContext(ctx)
	systemStopReason := interruptedStopReason(ctx, stopReason)
	fallbackStatus := models.SessionStatusPending
	if models.SessionStatus(run.Status) == models.SessionStatusRunning {
		fallbackStatus = models.SessionStatusRunning
	}

	if err != nil {
		// Distinguish three cases:
		//   1. User cancellation (durable/typed user cancel only) —
		//      snapshot and return to idle so the session can be continued.
		//      Checked first so an explicit user cancel that races the
		//      deadline is classified as a cancel, not a timeout.
		//   2. System interruption — retry/recover without terminal cancel.
		//   3. context.DeadlineExceeded — session hit its wall-clock limit.
		//      Classify explicitly via failTimedOutSession so the category
		//      is set without relying on text-matching in classifyFailure.
		//   4. Any other unclassified error — fail with the underlying message
		//      and defer classification to the async analyze_failure job. Errors
		//      marked as already recorded retain their structured failure.
		if wasCancelled {
			log.Info().Msg("session cancelled by user")
			deregisterSessionCancel()
			o.handleCancelledSession(ctx, run, sandbox, result, run.CurrentTurn+1, nil, activityExecution, log)
			logAgentRunFinished(log, run, "cancelled", runStartedAt, func(event *zerolog.Event) {
				event.Str("stop_reason", string(models.RuntimeStopReasonUserCancel))
			})
			return fmt.Errorf("%w: %w", ErrSessionCancelled, ctx.Err())
		}
		if systemStopReason == StopReasonWorkerDrain {
			log.Info().Str("stop_reason", string(systemStopReason)).Msg("session interrupted by system stop")
			deregisterSessionCancel()
			o.handleSystemInterruptedSession(ctx, run, sandbox, result, fallbackStatus, systemStopReason, activityExecution, log)
			logAgentRunFinished(log, run, "system_interrupted", runStartedAt, func(event *zerolog.Event) {
				event.Str("stop_reason", string(stopReasonToRuntime(systemStopReason)))
			})
			return fmt.Errorf("%w: %w", ErrSessionInterrupted, err)
		}
		if stopReason != StopReasonNone {
			log.Info().Str("stop_reason", string(stopReason)).Msg("session stopped by runtime policy")
			deregisterSessionCancel()
			o.handlePolicyStoppedSession(ctx, run, sandbox, result, run.CurrentTurn+1, stopReason, activityExecution, log)
			logAgentRunFinished(log, run, "runtime_policy_stopped", runStartedAt, func(event *zerolog.Event) {
				event.Str("stop_reason", string(stopReason))
			})
			return nil
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			elapsed := time.Since(runStartedAt).Round(time.Second)
			o.failTimedOutSession(ctx, run, elapsed, 0, err, log, activityExecution)
			return fmt.Errorf("%w after %s: %w", ErrSessionTimedOut, elapsed, err)
		}
		failureAlreadyRecorded := isRunFailureRecorded(err)
		if !failureAlreadyRecorded {
			o.failRunWithResultAndActivityPhase(ctx, run, &models.SessionResult{Error: strPtr(err.Error())}, err.Error(), activityExecution)
		} else {
			completeActivityPhaseDetached(activityExecution, models.ActivityPhaseStatusFailed, models.ActivityPhaseBoundaryError, log)
		}
		logAgentRunFailed(log, run, err, "failed", runStartedAt, nil)
		if !failureAlreadyRecorded {
			// failRun now terminalizes the primary thread; no explicit update needed here.
			o.enqueueJob(ctx, run.OrgID, "agent", "analyze_failure", map[string]interface{}{
				"session_id": run.ID.String(),
				"org_id":     run.OrgID.String(),
			})
		}
		return fmt.Errorf("execute agent: %w", err)
	}

	// 11a. If the agent exited after receiving SIGINT (user cancel), snapshot
	// the workspace and return the session to idle so it can be continued.
	if wasCancelled {
		log.Info().Msg("agent exited after cancel, snapshotting and returning to idle")
		deregisterSessionCancel()
		o.handleCancelledSession(ctx, run, sandbox, result, run.CurrentTurn+1, nil, activityExecution, log)
		logAgentRunFinished(log, run, "cancelled", runStartedAt, func(event *zerolog.Event) {
			event.Str("stop_reason", string(models.RuntimeStopReasonUserCancel))
		})
		return nil
	}
	if systemStopReason == StopReasonWorkerDrain {
		log.Info().Str("stop_reason", string(systemStopReason)).Msg("agent exited after system stop")
		deregisterSessionCancel()
		o.handleSystemInterruptedSession(ctx, run, sandbox, result, fallbackStatus, systemStopReason, activityExecution, log)
		logAgentRunFinished(log, run, "system_interrupted", runStartedAt, func(event *zerolog.Event) {
			event.Str("stop_reason", string(stopReasonToRuntime(systemStopReason)))
		})
		return ErrSessionInterrupted
	}
	if stopReason != StopReasonNone {
		log.Info().Str("stop_reason", string(stopReason)).Msg("agent exited after runtime policy stop")
		deregisterSessionCancel()
		o.handlePolicyStoppedSession(ctx, run, sandbox, result, run.CurrentTurn+1, stopReason, activityExecution, log)
		logAgentRunFinished(log, run, "runtime_policy_stopped", runStartedAt, func(event *zerolog.Event) {
			event.Str("stop_reason", string(stopReason))
		})
		return nil
	}
	if result != nil && result.RequiresHumanInput {
		log.Info().Msg("agent requested human input, snapshotting and pausing session")
		if err := o.handleHumanInputPause(ctx, run, sandbox, result, run.CurrentTurn+1, primaryThreadID, log); err != nil {
			logAgentRunFailed(log, run, err, "failed", runStartedAt, func(event *zerolog.Event) {
				event.Str("status", string(models.SessionStatusFailed))
			})
			return err
		}
		completeActivityPhaseDetached(activityExecution, models.ActivityPhaseStatusCompleted, models.ActivityPhaseBoundaryHumanInput, log)
		logAgentRunFinished(log, run, "awaiting_input", runStartedAt, func(event *zerolog.Event) {
			event.Str("status", string(models.SessionStatusAwaitingInput))
		})
		return nil
	}
	if result != nil && strings.TrimSpace(result.Error) != "" {
		agentErr := errors.New(strings.TrimSpace(result.Error))
		err = agentErr
		runResult := o.buildRunResult(ctx, run, sandbox, result)
		o.failRunWithResultAndActivityPhase(ctx, run, runResult, agentErr.Error(), activityExecution)
		logAgentRunFailed(log, run, agentErr, "failed", runStartedAt, nil)
		o.enqueueJob(ctx, run.OrgID, "agent", "analyze_failure", map[string]interface{}{
			"session_id": run.ID.String(),
			"org_id":     run.OrgID.String(),
		})
		return fmt.Errorf("execute agent: %w", agentErr)
	}
	if result != nil {
		if err := o.createAssistantMessage(ctx, run.ID, run.OrgID, writeCtx.withTurn(run.CurrentTurn+1), result); err != nil {
			if activityExecution != nil {
				err = fmt.Errorf("persist final assistant response: %w", err)
				o.failRunWithResultAndActivityPhase(ctx, run, &models.SessionResult{Error: strPtr(err.Error())}, err.Error(), activityExecution)
				return err
			}
			log.Warn().Err(err).Msg("failed to persist assistant message for interactive turn")
		}
	}

	// 11b. Snapshot workspace for multi-turn support (does not change session status).
	currentRuntimeID := uuid.Nil
	if threadRuntimeCtl != nil {
		currentRuntimeID = threadRuntimeCtl.runtime.ID
	}
	snapshotKey, snapshotSize, snapshotErr := o.snapshotSessionOnTurnSuccess(ctx, run, sandbox, result, log, currentRuntimeID)
	if snapshotErr != nil {
		log.Warn().Err(snapshotErr).Msg("failed to snapshot session, session will not support follow-up turns")
	} else if snapshotKey != "" {
		runtimeTracker.Record(models.RuntimeProgressTypeCheckpoint, models.RuntimeProgressStrengthStrong, time.Now().UTC(), "")
		lockToken, _ := jobctx.LockTokenFromContext(ctx)
		if automationTurn != nil {
			if _, err := o.publishAutomationCheckpoint(ctx, automationTurn, run, result.AgentSessionID, snapshotKey, models.CheckpointKindTurnComplete, snapshotSize, time.Now().UTC(), models.RuntimeStopReasonNone, true); err != nil {
				log.Warn().Err(err).Msg("failed to publish checkpoint with provenance")
			}
		} else if _, err := o.sessions.PublishCheckpoint(ctx, run.OrgID, run.ID, lockToken, result.AgentSessionID, snapshotKey, models.CheckpointKindTurnComplete, checkpointCapabilityForAgent(run.AgentType), snapshotSize, time.Now().UTC(), nil, models.RuntimeStopReasonNone); err != nil {
			log.Warn().Err(err).Msg("failed to publish checkpoint metadata")
		}
		o.warmMentionIndexFromSandboxAsync(ctx, run, sandbox, snapshotKey, log)
	}

	// Store the successful result.
	runResult := o.buildRunResult(ctx, run, sandbox, result)
	status := models.SessionStatusCompleted
	isInteractive := completesInteractiveTurn(run, snapshotKey)

	if isInteractive {
		turnNumber := run.CurrentTurn + 1
		agentSessionID := result.AgentSessionID
		if agentSessionID == "" && run.AgentSessionID != nil {
			agentSessionID = *run.AgentSessionID
		}
		if automationTurn != nil {
			automationTurnResultDiff(automationTurn, runResult)
			if !automationTurn.checkpointPublished {
				snapshotKey = ""
			}
			if err := o.endAutomationAttempt(ctx, automationTurn, run, models.AutomationRunResultTurnCompleted, agentSessionID, func(sessions SessionStore) error {
				return sessions.UpdateTurnComplete(ctx, run.OrgID, run.ID, turnNumber, runResult, agentSessionID, snapshotKey)
			}); err != nil {
				o.cleanupReviewBundle(ctx, runResult, log)
				return fmt.Errorf("update interactive turn result: %w", err)
			}
			if err := o.automationTurns.TagAssistantMessage(ctx, run.OrgID, run.ID, *automationTurn.run.ThreadID, turnNumber, automationTurn.run.ID); err != nil {
				log.Warn().Err(err).Msg("failed to attribute the assistant message to the automation run")
			}
		} else if err := o.sessions.UpdateTurnComplete(ctx, run.OrgID, run.ID, turnNumber, runResult, agentSessionID, snapshotKey); err != nil {
			o.cleanupReviewBundle(ctx, runResult, log)
			return fmt.Errorf("update interactive turn result: %w", err)
		}
		if primaryThreadID != nil && automationTurn != nil {
			o.completeAutomationThreadTurn(ctx, automationTurn, run.OrgID, *primaryThreadID, turnNumber, agentSessionID, log)
		} else if primaryThreadID != nil && o.sessionThreads != nil {
			if err := o.sessionThreads.CompleteTurn(ctx, run.OrgID, *primaryThreadID, turnNumber, agentSessionID); err != nil {
				log.Warn().Err(err).Str("thread_id", primaryThreadID.String()).Msg("failed to mark primary thread turn complete")
			}
		}
		o.verifySuccessfulTurn(ctx, run, sandbox, result, log)

		log.Info().
			Int("turn", turnNumber).
			Msg("interactive session turn completed and returned to idle")
		logAgentRunFinished(log, run, "idle", runStartedAt, func(event *zerolog.Event) {
			event.
				Str("status", "idle")
		})
		return nil
	}

	durableAutomaticPublication, err := o.persistRunResult(ctx, run, status, runResult)
	if err != nil {
		o.cleanupReviewBundle(ctx, runResult, log)
		return fmt.Errorf("update run result: %w", err)
	}
	// Completion hooks consume the in-memory session after UpdateResult.
	// Keep it aligned with the persisted terminal result so automation runs
	// can distinguish a shippable change from a clean no-op and retain the
	// agent's actual summary instead of a generic fallback.
	run.Status = status
	run.ResultSummary = runResult.ResultSummary
	run.Diff = runResult.Diff
	run.Error = runResult.Error
	o.verifySuccessfulTurn(ctx, run, sandbox, result, log)
	if primaryThreadID != nil && o.sessionThreads != nil {
		if err := o.sessionThreads.UpdateResult(ctx, run.OrgID, *primaryThreadID, models.ThreadStatusCompleted, runResult); err != nil {
			log.Warn().Err(err).Str("thread_id", primaryThreadID.String()).Msg("failed to persist primary thread result")
		}
	}

	// Persist snapshot metadata so the session can be continued later.
	// Uses UpdateSnapshotInfo (not UpdateTurnComplete) to avoid overwriting
	// the status set by UpdateResult above.
	if snapshotKey != "" {
		agentSessionID := result.AgentSessionID
		if agentSessionID == "" && run.AgentSessionID != nil {
			agentSessionID = *run.AgentSessionID
		}
		if err := o.sessions.UpdateSnapshotInfo(ctx, run.OrgID, run.ID, agentSessionID, snapshotKey); err != nil {
			log.Warn().Err(err).Msg("failed to persist snapshot metadata")
		}
	}
	logAgentRunFinished(log, run, string(status), runStartedAt, func(event *zerolog.Event) {
		event.
			Str("status", string(status))
	})

	if !durableAutomaticPublication && o.shouldQueueAutomaticPR(ctx, run, runResult, log) {
		if o.publicationIntents == nil {
			log.Error().Msg("automatic publication coordinator is unavailable")
		} else {
			source := models.SessionPublicationSourceAutomation
			if run.AutomationRunID == nil && run.ProjectTaskID != nil {
				// Project tasks retain their parent-controlled publication contract.
				// They are not agent-readiness requests and must remain independent
				// of the manual-session publication kill switch.
				source = models.SessionPublicationSourceBackend
			}
			request := publicationintent.RequestPullRequest{
				Source:      source,
				TriggerKind: models.SessionPublicationTriggerPolicy,
			}
			if issueSnapshot != nil {
				request.IssueSnapshotID = &issueSnapshot.ID
			}
			result, requestErr := o.publicationIntents.RequestPullRequest(ctx, run.OrgID, run.ID, request)
			if requestErr != nil {
				log.Error().Err(requestErr).Msg("failed to coordinate automatic PR publication")
			} else if result == nil {
				log.Error().Msg("automatic publication coordinator returned no result")
			} else {
				log.Info().Str("publication_status", string(result.Status)).Msg("automatic PR publication coordinated")
			}
		}
	}

	// 13. Update project task status if this run is part of a project.
	if run.ProjectTaskID != nil && o.projectTasks != nil {
		if err := o.projectTasks.OnSessionComplete(ctx, run, status); err != nil {
			o.logger.Warn().Err(err).Str("run_id", run.ID.String()).Msg("failed to update project task on run completion")
		}
	}

	// 14. Bubble session completion to the owning automation_run, if any.
	if run.AutomationRunID != nil && o.automationRuns != nil {
		if err := o.automationRuns.OnSessionComplete(ctx, run, status); err != nil {
			o.logger.Warn().Err(err).Str("run_id", run.ID.String()).Msg("failed to update automation run on session completion")
		}
	}
	if o.automationGoalImprovements != nil {
		if err := o.automationGoalImprovements.OnSessionComplete(ctx, run, status); err != nil {
			o.logger.Warn().Err(err).Str("run_id", run.ID.String()).Msg("failed to update automation goal improvement on session completion")
		}
	}
	o.notifyPagerDutySessionComplete(ctx, run, status, pagerDutySessionCompletionSummary(run))

	return nil
}

func (o *Orchestrator) shouldQueueAutomaticPR(ctx context.Context, run *models.Session, result *models.SessionResult, log zerolog.Logger) bool {
	if run.Origin == models.SessionOriginAutomationGoalImprovement {
		return false
	}
	if result == nil || result.Diff == nil || strings.TrimSpace(*result.Diff) == "" {
		log.Info().Msg("skipping automatic PR creation because the session produced no diff")
		o.enqueueLinearMilestone(ctx, run, string(linear.MilestoneEndedNoPR))
		return false
	}
	if run.ProjectTaskID != nil && run.AutomationRunID == nil {
		// Project tasks predate agent readiness and are explicitly retained by
		// the rollout contract. Their parent project is the publication policy
		// owner, so a successful non-empty task still requests a PR through the
		// shared coordinator.
		return true
	}
	if run.AutomationRunID == nil {
		// Ordinary sessions never publish merely because a process completed
		// with a diff. The agent tool or an explicit user action is the durable
		// readiness signal. When the feature is killed or a turn is ineligible,
		// leave the verified changes visible for manual follow-up.
		if !o.agentPRPublicationEnabled || !o.agentPRPromptEnabled || !agentPRHandoffEligible(run) {
			return false
		}
		if run.PRCreationState == models.PRCreationStateSucceeded {
			// Already published. Standing down is the whole point of the
			// rollout; falling through to the legacy queue here would ask for
			// a second pull request on a session that has one.
			return false
		}
		if lookup, ok := o.sessions.(PublicationIntentLookup); ok {
			hasIntent, intentErr := lookup.HasSessionPublicationIntent(ctx, run.OrgID, run.ID)
			if intentErr != nil {
				log.Warn().Err(intentErr).Msg("failed to check agent publication intent at turn completion")
				return false
			}
			if hasIntent {
				return false
			}
		}
		metrics.RecordAgentPRIntentMissing(ctx, string(run.AgentType), string(run.Origin))
		log.Warn().Msg("eligible implementation completed with unpublished changes and no agent publication intent")
		return false
	}
	if o.automationRuns == nil {
		log.Warn().
			Str("automation_run_id", run.AutomationRunID.String()).
			Msg("skipping automatic PR creation because automation publish policy is unavailable")
		return false
	}
	policy, err := o.automationRuns.AutomaticPublishPolicy(ctx, run.OrgID, *run.AutomationRunID)
	if err != nil {
		log.Error().
			Err(err).
			Str("automation_run_id", run.AutomationRunID.String()).
			Msg("skipping automatic PR creation because automation publish policy could not be resolved")
		return false
	}
	switch policy {
	case models.AutomationPublishPolicyPullRequest:
		return true
	case models.AutomationPublishPolicyNone:
		log.Info().
			Str("automation_run_id", run.AutomationRunID.String()).
			Msg("skipping automatic PR creation because automation publish policy is none")
		return false
	default:
		log.Error().
			Str("automation_run_id", run.AutomationRunID.String()).
			Str("publish_policy", string(policy)).
			Msg("skipping automatic PR creation because automation publish policy is invalid")
		return false
	}
}

// ContinueSession handles a follow-up turn in a multi-turn session.
// It creates a fresh sandbox, restores the snapshot from the previous turn,
// re-injects credentials, runs the agent with --resume, and snapshots again.
//
// Authorization: callers must verify the requesting user is authorized before
// invoking this method. The SendMessage HTTP handler enforces this via org_id
// scoping and ClaimIdleForSession atomicity.
func (o *Orchestrator) ContinueSession(ctx context.Context, session *models.Session, opts *ContinueSessionOptions) (returnErr error) {
	if err := validateContinuationPurpose(session, opts); err != nil {
		return err
	}
	// Create a cancellable context. The cancel registry is populated later
	// once the sandbox is available, so CancelSession can send SIGINT.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var codeReviewTurn *codeReviewTurnState
	if opts != nil && opts.CodeReviewTurn != nil {
		if opts.ThreadID == nil || *opts.ThreadID != opts.CodeReviewTurn.ThreadID || opts.QueuedMessageID == nil || *opts.QueuedMessageID != opts.CodeReviewTurn.MessageID || opts.AutomationTurn != nil || opts.PRRepair != nil || opts.PRFeedback != nil {
			return ErrCodeReviewRecheckLeaseLost
		}
		var err error
		codeReviewTurn, err = o.beginCodeReviewTurn(ctx, session, opts.CodeReviewTurn)
		if err != nil {
			return err
		}
		if codeReviewTurn.resumeProviderID != "" {
			// The receipt, installed snapshot, thread turn, and review inputs
			// were checked together. Ignore any provider ID read from a stale
			// thread/session object passed by the worker.
			resumeID := codeReviewTurn.resumeProviderID
			opts.ThreadAgentSessionID = &resumeID
		}
		ctx = context.WithValue(ctx, codeReviewTurnContextKey{}, true)
	}
	// Auth failures are categorized and persisted inside the credential setup
	// helpers before they return. Convert those direct-return paths to the same
	// terminal per-thread sentinel used by post-execution failures so the worker
	// does not reset and retry an already-failed code-review thread.
	defer func() {
		if returnErr == nil || errors.Is(returnErr, ErrCodeReviewThreadFailed) || !isRunFailureRecorded(returnErr) || opts == nil || !isCodeReviewThreadTurn(session, opts.ThreadID) {
			return
		}
		returnErr = fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, returnErr)
	}()

	log := o.logger.With().
		Str("session_id", session.ID.String()).
		Str("org_id", session.OrgID.String()).
		Int("turn", session.CurrentTurn).
		Logger()
	if codeReviewTurn != nil {
		log = log.With().Bool("code_review_recheck", true).Str("assessment_id", codeReviewTurn.options.AssessmentID.String()).Logger()
	}

	// Gate: if a post-PR snapshot upload is still in flight, hydrating from
	// the prior SnapshotKey would restore stale pre-PR state. Bail out early
	// with ErrSnapshotPending so the worker requeues the job. No state has
	// been mutated yet — this is the cleanest place for the gate. The status
	// stays where the user left it (typically `pr_created`); no failure
	// message is registered because this is a transient wait, not an error.
	prRepairOpts := (*PRRepairContinueOptions)(nil)
	if opts != nil && opts.PRRepair != nil {
		prRepairOpts = opts.PRRepair
	} else if opts != nil && opts.PRFeedback != nil {
		// Feedback uses the same verified PR-head checkout primitive as repair,
		// but keeps its own typed execution identity throughout the worker and
		// prompt path.
		prRepairOpts = &PRRepairContinueOptions{
			PullRequestID:     opts.PRFeedback.PullRequestID,
			PullRequestNumber: opts.PRFeedback.PullRequestNumber,
			HeadSHA:           opts.PRFeedback.HeadSHA,
			WorkspaceMode:     models.PullRequestRepairWorkspaceMode(opts.PRFeedback.WorkspaceMode),
		}
	}
	if prRepairOpts != nil {
		ctx = context.WithValue(ctx, packageSetupPRIdentityKey{}, packageSetupPRIdentity{prRepairOpts.PullRequestNumber, prRepairOpts.HeadSHA})
	}
	prHeadReconstruction := prRepairOpts != nil && prRepairOpts.WorkspaceMode == models.PullRequestRepairWorkspaceModePRHeadReconstruction

	// Per-target automation turn (design doc 125): validate the attempt's
	// identity before anything is written. A reconstructed turn rebuilds
	// the workspace like PR-head reconstruction does.
	var automationTurn *automationTurnState
	turnOpts := AutomationTurnFromContext(ctx)
	if opts != nil && opts.AutomationTurn != nil {
		turnOpts = opts.AutomationTurn
	}
	if turnOpts != nil {
		turnCtx, state, err := o.beginAutomationTurn(ctx, session, turnOpts)
		if err != nil {
			if state != nil && errors.Is(err, ErrAutomationTargetClosed) {
				// Nothing is allocated for this attempt; a container an
				// earlier attempt left behind is released first.
				return o.endClosedTargetTurn(turnCtx, state, session, log)
			}
			return fmt.Errorf("begin automation turn: %w", err)
		}
		ctx = turnCtx
		automationTurn = state
		// Registered before the sandbox exists so it runs after the sandbox
		// and turn hold are released: a preflight outcome must not make the
		// session claimable while this attempt still holds its container. A
		// completion failure fails the job so it retries.
		defer func() {
			if err := o.runPendingPreflight(ctx, automationTurn, session, log); err != nil && returnErr == nil {
				returnErr = err
			}
		}()
	}
	// A review turn may resume natively only from the immediately preceding
	// assessment's exact checkpoint receipt. The shared session provider ID
	// belongs to its parent and is never proof of thread context.
	rebuildWorkspace := prHeadReconstruction || automationTurn.reconstructed() || (codeReviewTurn != nil && codeReviewTurn.resumeProviderID == "")

	if !rebuildWorkspace && session.PendingSnapshotKey != nil && *session.PendingSnapshotKey != "" {
		log.Info().Str("pending_snapshot_key", *session.PendingSnapshotKey).Msg("continue_session waiting for post-PR snapshot upload to land")
		return ErrSnapshotPending
	}

	input, err := o.resolveContinuationInput(ctx, session, opts)
	if err != nil {
		if errors.Is(err, errInvalidContinuationInput) {
			return o.failContinueSessionError(ctx, session, opts, err, log)
		}
		return err
	}
	if input.alreadyApplied {
		log.Info().Int64("message_id", input.latest.ID).Msg("continuation input was already admitted; skipping duplicate execution")
		return ErrContinuationInputAlreadyApplied
	}
	scopedMessages := input.scopedMessages
	latestMsg, pendingMsgs, threadID := input.latest, input.pending, input.threadID
	recoveryTask := input.recoveryTask
	if strings.TrimSpace(latestMsg.Content) == "" && len(latestMsg.Attachments) == 0 {
		return o.failContinueSessionError(ctx, session, opts, errors.New("no user message found for continue_session"), log)
	}

	if threadID != nil && (opts == nil || opts.ThreadID == nil) {
		if opts == nil {
			opts = &ContinueSessionOptions{}
		} else {
			copyOpts := *opts
			opts = &copyOpts
		}
		opts.ThreadID = threadID
	}

	parentAgentSessionID := ""
	if session.AgentSessionID != nil {
		parentAgentSessionID = *session.AgentSessionID
	}
	threadScopedExecution := opts != nil && opts.AgentType != ""
	var cancelScope *cancelledThreadScope
	if threadScopedExecution && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil {
		cancelScope = &cancelledThreadScope{threadID: *opts.ThreadID, parentAgentSessionID: parentAgentSessionID}
	}
	if threadScopedExecution {
		executionSession := *session
		executionSession.AgentType = opts.AgentType
		executionSession.ModelOverride = opts.ModelOverride
		if opts.ReasoningEffort != nil {
			executionSession.ReasoningEffort = opts.ReasoningEffort
		}
		executionSession.AgentSessionID = opts.ThreadAgentSessionID
		session = &executionSession
	}
	if opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil && (session.PrimaryThreadID == nil || *session.PrimaryThreadID == uuid.Nil) {
		threadID := *opts.ThreadID
		session.PrimaryThreadID = &threadID
	}

	var preparationThreadID *uuid.UUID
	if opts != nil {
		preparationThreadID = opts.ThreadID
	}
	preparationMode, reviewRole := o.reviewRepositoryPreparationMode(ctx, session, preparationThreadID, log)
	reviewTiming := session.Origin == models.SessionOriginCodeReview
	hasSnapshot := !rebuildWorkspace &&
		session.SnapshotKey != nil && *session.SnapshotKey != "" &&
		o.snapshots != nil &&
		(session.SandboxState != models.SandboxStateDestroyed || automationTurn.continued())
	reusedExisting := !rebuildWorkspace && session.ContainerID != nil && *session.ContainerID != ""
	workspaceSource := "cold"
	if reusedExisting {
		workspaceSource = "reused"
	} else if hasSnapshot {
		workspaceSource = "restored"
	}
	if reviewTiming {
		logContext := log.With().Str("session_origin", string(session.Origin)).Str("agent_type", string(session.AgentType)).Str("workspace_source", workspaceSource)
		if opts != nil && opts.ThreadID != nil {
			logContext = logContext.Str("thread_id", opts.ThreadID.String())
		}
		if session.ModelOverride != nil {
			logContext = logContext.Str("model", *session.ModelOverride)
		}
		if session.ReasoningEffort != nil {
			logContext = logContext.Str("reasoning_effort", string(*session.ReasoningEffort))
		}
		if reviewRole != "" {
			logContext = logContext.Str("review_role", string(reviewRole))
		}
		if jobID, ok := jobctx.JobIDFromContext(ctx); ok {
			logContext = logContext.Str("job_id", jobID.String())
		}
		if lockToken, ok := jobctx.LockTokenFromContext(ctx); ok {
			logContext = logContext.Str("lock_token", lockToken.String())
		}
		log = logContext.Logger()
		turnStage := observability.BeginStage(true, log, "agent_turn")
		defer func() { turnStage.End(observability.StageOutcome(ctx, returnErr)) }()
	}

	startupTiming := beginReviewStartupTiming(reviewTiming, log)
	defer func() { startupTiming.finish(ctx, returnErr) }()

	// Hold the continuation at the org's max_concurrent_runs quota. The count
	// is of executing turns (sessions running with BeginRuntime's deadlines
	// installed), not of running sessions: ClaimIdle/ClaimForResume mark a
	// session running when its message is accepted, before this job runs, so
	// a running-session count would hold sibling queued continuations against
	// each other until the retry window expired. A session that already holds
	// an executing slot (a thread turn on a live session, a recovery re-entry
	// after a worker loss) is admitted without a count, and is otherwise left
	// out of it; see checkConcurrency. Warm reuse is gated too: a reused
	// container still runs a turn. The gate sits before the recorded-sandbox
	// teardown, the sandbox capacity admission, and any turn hold, so a held
	// continuation leaves nothing to unwind; the worker retries it. The
	// resolved quota also feeds the runtime controller so its extension gate
	// agrees with RunAgent.
	//
	// Code-review sessions (reviewer threads, evidence rechecks) are counted
	// by CountExecutingByOrg, so user runs see their occupancy, but are not
	// held here: reviews have their own physical admission
	// (db.CodeReviewSandboxAvailable in the code review service), and holding
	// them would dead-letter a review with concurrency_timeout after the
	// retry window whenever an org saturates its own quota.
	var maxConcurrent int
	if continuationExemptFromQuota(session) {
		maxConcurrent = o.resolveMaxConcurrent(ctx, session.OrgID)
	} else {
		var concurrencyErr error
		maxConcurrent, concurrencyErr = o.checkConcurrency(ctx, session)
		if concurrencyErr != nil {
			log.Info().Err(concurrencyErr).Msg("concurrency limit reached, continue_session stays queued")
			return concurrencyErr
		}
	}

	// Determine whether we can restore from a snapshot or need a fresh start.
	if rebuildWorkspace && session.ContainerID != nil && *session.ContainerID != "" {
		recordedContainerID := *session.ContainerID
		cleared, clearErr := o.sessions.ClearContainerID(ctx, session.OrgID, session.ID, recordedContainerID)
		if clearErr != nil {
			return fmt.Errorf("clear recorded sandbox before pull request repair reconstruction: %w", clearErr)
		}
		if !cleared {
			return fmt.Errorf("recorded sandbox %s is held by another owner; cannot reconstruct pull request repair workspace", recordedContainerID)
		}
		if destroyErr := o.provider.Destroy(context.Background(), &Sandbox{ID: recordedContainerID, Provider: o.provider.Name()}); destroyErr != nil {
			log.Warn().Err(destroyErr).Str("container_id", recordedContainerID).Msg("failed to destroy recorded sandbox before pull request repair reconstruction")
		}
		session.ContainerID = nil
		session.WorkerNodeID = nil
	}
	var capacityReservation *SandboxCapacityReservation
	if !reusedExisting && o.sandboxCapacity != nil {
		capacityStage := observability.BeginStage(reviewTiming, log, "capacity_admission")
		var capErr error
		capacityReservation, capErr = o.sandboxCapacity.Acquire(ctx, SandboxCapacityRequest{
			Purpose:   "continue_session",
			SessionID: session.ID.String(),
			OrgID:     session.OrgID.String(),
		})
		capacityStage.End(sandboxCapacityStageOutcome(ctx, capErr))
		if capErr != nil {
			log.Info().Err(capErr).Msg("sandbox capacity reached, continue_session stays pending")
			return capErr
		}
		defer capacityReservation.Release()
	}

	// 1. Capture wall-clock start locally; BeginRuntime persists the same
	// instant while atomically transitioning the session row to running.
	// turnStartedAt scopes elapsed to THIS turn only — it excludes any time
	// the session spent idle between turns and includes snapshot restore,
	// sandbox create, and agent execute. See runStartedAt in RunAgent for
	// analogous semantics.
	turnStartedAt := time.Now()
	runtimeCfg := o.resolveRuntimeConfig(ctx, session.OrgID)
	runtimeTracker := newRuntimeProgressTracker(turnStartedAt)
	runtimeController := newRuntimeController(runtimeCfg, o.sessions, o.jobs, o.cancels, log, session.OrgID, session.ID, maxConcurrent, o.isDraining, runtimeTracker)
	runtimeController.SetStopFallback(cancel)
	if isCodeReviewThreadTurn(session, threadID) {
		runtimeController.SetThreadScope(*threadID, true)
	}
	fallbackStatus := session.Status
	if fallbackStatus == "" {
		fallbackStatus = models.SessionStatusIdle
	}
	if err := o.beginRuntimeControl(ctx, runtimeController, session.OrgID, session.ID, fallbackStatus, checkpointCapabilityForAgent(session.AgentType), turnStartedAt, log); err != nil {
		return err
	}
	if err := o.sessions.UpdateSandboxState(ctx, session.OrgID, session.ID, models.SandboxStateRunning); err != nil {
		log.Warn().Err(err).Msg("failed to update sandbox state to running")
	}

	// 2. Get the adapter.
	adapter, ok := o.adapters[session.AgentType]
	if !ok {
		return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("unknown agent type: %s", session.AgentType), log)
	}

	var readOnlyReviewThread *models.SessionThread
	if threadID != nil && *threadID != uuid.Nil && o.sessionThreads != nil {
		thread, threadErr := o.sessionThreads.GetByID(ctx, session.OrgID, *threadID)
		if errors.Is(threadErr, pgx.ErrNoRows) {
			// Legacy tests and pre-existing rows may not be readable through
			// the injected thread store; only read-only review mode needs this
			// guard.
		} else if threadErr != nil {
			log.Warn().Err(threadErr).Str("thread_id", threadID.String()).Msg("failed to load thread for read-only execution guard")
		} else if thread.ExecutionMode == models.ThreadExecutionModeReview && thread.FilesystemMode == models.ThreadFilesystemModeReadOnly {
			threadCopy := thread
			readOnlyReviewThread = &threadCopy
		}
	}
	// Bundle every trailing user message in scope into the prompt seed so
	// rapid mid-turn sends are all delivered to the agent. The latest
	// message remains the "carrier" for thread_id, references, and
	// plan-mode detection — earlier queued messages contribute only their
	// text content. When only a single user message is unprocessed, this
	// reduces to the legacy single-message behavior.
	preparationMode = reviewTurnPreparationMode(preparationMode, pendingMsgs)
	planMode := strings.HasPrefix(latestMsg.Content, planModePrefix)
	promptMessages := pendingMsgs
	if len(recoveryTask) > 0 {
		promptMessages = recoveryTask
	}
	taskMessages := append(append([]models.SessionMessage(nil), input.priorTaskContext...), promptMessages...)
	var userMessage string
	if len(promptMessages) <= 1 {
		userMessage = strings.TrimPrefix(latestMsg.Content, planModePrefix)
	} else {
		var sb strings.Builder
		for i, m := range promptMessages {
			if i > 0 {
				sb.WriteString("\n\n---\n\n")
			}
			sb.WriteString(strings.TrimPrefix(m.Content, planModePrefix))
		}
		userMessage = sb.String()
	}
	if planMode {
		userMessage = "You are in PLAN MODE. Instead of making changes directly, create a detailed implementation plan for the following request. Describe:\n" +
			"1. What files need to be changed and why\n" +
			"2. What specific changes are needed in each file\n" +
			"3. The order of operations\n" +
			"4. Any potential risks or considerations\n\n" +
			"Do NOT make any file changes or use any tools that modify files. Only output the plan as a structured markdown response. " +
			"The user will review the plan and either approve it or request adjustments before you proceed.\n\n" +
			"User's request:\n" + userMessage
	}
	_ = planMode // used by adapters that support explicit plan mode
	revisionContext, revErr := ParseRevisionContext(session.RevisionContext)
	if revErr != nil {
		log.Warn().Err(revErr).Msg("failed to parse session revision context during continue_session")
		revisionContext = nil
	}
	if formatted := FormatRevisionContextForContinuation(revisionContext); formatted != "" {
		userMessage = strings.TrimSpace(userMessage + "\n\n" + formatted)
	}
	if opts != nil && opts.PRFeedback != nil {
		if strings.TrimSpace(opts.PRFeedback.StructuredPrompt) == "" {
			return o.failContinueSessionError(ctx, session, opts, errors.New("PR feedback continuation prompt is empty"), log)
		}
		userMessage = opts.PRFeedback.StructuredPrompt
	}
	if opts != nil && opts.AutomationTurn != nil {
		if strings.TrimSpace(opts.AutomationTurn.StructuredPrompt) == "" {
			return o.failContinueSessionError(ctx, session, opts, errors.New("automation turn prompt is empty"), log)
		}
		userMessage = opts.AutomationTurn.StructuredPrompt
	}

	var humanInputAnswer *HumanInputAnswer
	if opts != nil && opts.HumanInputRequestID != nil {
		if o.humanInputRequests == nil {
			return o.failContinueSessionError(ctx, session, opts, errors.New("human input request store is not configured"), log)
		}
		request, err := o.humanInputRequests.GetByID(ctx, session.OrgID, session.ID, *opts.HumanInputRequestID)
		if err != nil {
			return fmt.Errorf("fetch human input answer: %w", err)
		}
		if request.Status != models.HumanInputRequestStatusAnswered && request.Status != models.HumanInputRequestStatusCancelled {
			return fmt.Errorf("human input request is %s", request.Status)
		}
		humanInputAnswer = humanInputAnswerFromRequest(request)
	}

	// Frame ordinary human follow-up messages so the agent reads the
	// message's intent instead of defaulting to more code changes. Skip
	// turns that already carry their own framing (plan mode, revision or
	// repair context, human-input answers), non-human messages, orchestrated
	// thread executions (e.g. code review), and messages leading with a
	// slash command, which some agent CLIs only honor at the start of the
	// prompt.
	leadsWithSlashCommand := strings.HasPrefix(strings.TrimSpace(userMessage), "/")
	if len(input.priorTaskContext) > 0 && !leadsWithSlashCommand {
		prior := make([]string, 0, len(input.priorTaskContext))
		for _, message := range input.priorTaskContext {
			prior = append(prior, strings.TrimPrefix(message.Content, planModePrefix))
		}
		userMessage = prompts.ContinuationTaskContext(strings.Join(prior, "\n\n---\n\n"), userMessage)
	}
	if !planMode && revisionContext == nil && humanInputAnswer == nil &&
		latestMsg.Source == "" && !threadScopedExecution && !leadsWithSlashCommand {
		userMessage = FollowUpIntentPreamble + userMessage
	}
	if sessionPromptStyle(session) == PromptStyleAnswerOnly && !leadsWithSlashCommand {
		userMessage = AnswerOnlyResumeReminder + userMessage
	}

	// Two distinct turn counters in one ContinueSession run:
	//   sessionTurnNumber  — shared session counter, drives UpdateTurnComplete
	//                        and any session-wide turn outputs (issue
	//                        snapshot, diff history append).
	//   messageTurnNumber  — per-message thread-local turn used for transcript
	//                        ordering, log streaming, retry helpers, and
	//                        assistant-message creation. Falls back to the
	//                        session counter when this isn't a thread-scoped
	//                        continuation.
	sessionTurnNumber := session.CurrentTurn + 1
	messageTurnNumber := sessionTurnNumber
	if threadID != nil && latestMsg.TurnNumber > 0 {
		messageTurnNumber = latestMsg.TurnNumber
	}
	issueSnapshot, err := o.createIssueSnapshotForTurn(ctx, session, sessionTurnNumber)
	if err != nil {
		return fmt.Errorf("resolve issue context: %w", err)
	}
	promptIssue, linkedIssues := o.promptSeedForSession(session, latestMsg, issueSnapshot)
	if promptIssue != nil && promptIssue.ID != uuid.Nil {
		session.PrimaryIssueID = &promptIssue.ID
	}
	hydrateSessionPolicyForExecution(session, promptIssue)

	// 4. Create sandbox.
	if session.Origin == models.SessionOriginCodeReview {
		ctx = withCodeReviewPreparationBudget(ctx)
	}
	sandboxCfg := DefaultSandboxConfig()
	sandboxCfg.SessionID = session.ID.String()
	sandboxCfg.OrgID = session.OrgID.String()
	sandboxCfg.Purpose = "continue_session"
	credentialResolution := o.env.ResolveForModelWithCredential(ctx, session.OrgID, session.AgentType, session.TriggeredByUserID, stringPtrValue(session.ModelOverride))
	if lookupErr := o.executionCredentialLookupError(ctx, session, threadID, messageTurnNumber, credentialResolution); lookupErr != nil {
		return lookupErr
	}
	sandboxCfg.Env = credentialResolution.Env
	if sandboxCfg.Env == nil {
		sandboxCfg.Env = make(map[string]string)
	}
	// Apply the per-session model override before the auth pre-flight so the
	// sandbox sees the effective model/mode selection.
	applyDirectModelOverrideEnv(session.AgentType, session.ModelOverride, sandboxCfg.Env)
	if branch := sessionWorkingBranch(session, promptIssue); branch != "" {
		sandboxCfg.Env[sandboxauth.WorkingBranchEnvVar] = branch
	}
	snapshottedState := models.SandboxStateSnapshotted
	resolvedRepoID := session.RepositoryID
	if resolvedRepoID == nil && promptIssue != nil {
		resolvedRepoID = promptIssue.RepositoryID
	}
	var internalAPIThreadID *uuid.UUID
	if opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil {
		threadIDCopy := *opts.ThreadID
		internalAPIThreadID = &threadIDCopy
	}
	o.injectInternalAPIEnv(ctx, session, resolvedRepoID, internalAPIThreadID, &sandboxCfg, runtimeCfg, log)
	if err := ApplyOrgSandboxNetworkSettings(ctx, o.orgs, session.OrgID, o.staticEgress, &sandboxCfg); err != nil {
		if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusIdle); revertErr != nil {
			log.Error().Err(revertErr).Msg("failed to revert session to idle after sandbox network failure")
		}
		return err
	}
	if authErr := o.env.CheckAuth(session.AgentType, sandboxCfg.Env); authErr != nil {
		authLog := log.Error().Err(authErr).
			Str("session_id", session.ID.String()).
			Str("agent_type", string(session.AgentType))
		var structuredAuthErr *AuthError
		if errors.As(authErr, &structuredAuthErr) {
			authLog = authLog.
				Str("provider", string(structuredAuthErr.Provider)).
				Bool("fallback_candidates_unavailable", structuredAuthErr.FallbackCandidatesUnavailable)
			if structuredAuthErr.RateLimitedUntil != nil {
				authLog = authLog.Time("rate_limited_until", *structuredAuthErr.RateLimitedUntil)
			}
		}
		authLog.Msg("agent auth pre-flight failed during continue_session")
		if o.sessionMessages != nil {
			errMsg := &models.SessionMessage{
				SessionID:  session.ID,
				OrgID:      session.OrgID,
				ThreadID:   threadID,
				TurnNumber: session.CurrentTurn + 1,
				Role:       models.MessageRoleAssistant,
				Content:    authErr.Error(),
			}
			if createErr := o.sessionMessages.Create(ctx, errMsg); createErr != nil {
				log.Error().Err(createErr).Msg("failed to create error message for auth pre-flight failure")
			}
		}
		handled, persistErr := o.failCodeReviewThreadTurn(ctx, session, threadID, &models.SessionResult{Error: strPtr(authErr.Error())}, authErr.Error(), nil, log)
		if persistErr != nil {
			return errors.Join(authErr, persistErr)
		}
		if handled {
			return fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, authErr)
		}
		if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusIdle); revertErr != nil {
			log.Error().Err(revertErr).Msg("failed to revert session to idle after auth pre-flight failure")
		}
		return authErr
	}
	// Look up the session's repo to derive the same WorkDir used on the
	// initial run (see RunAgent). This must match the original: the container
	// WorkingDir and HOME are driven off WorkDir, and the snapshot tar restores
	// files at the original absolute paths, so drifting here leaves the agent
	// running in an empty /workspace while the checkout sits elsewhere.
	// Treat a lookup failure as fatal — revert to idle so the user can retry.
	slug, slugErr := o.sessionRepoSlug(ctx, session)
	if slugErr != nil {
		log.Error().Err(slugErr).Msg("sandbox workdir resolution failed during continue_session")
		o.cleanupContinueSessionStartupFailure(
			ctx,
			session,
			log,
			models.SessionStatusIdle,
			&snapshottedState,
			"failed to revert session to idle after workdir resolution failure",
			"failed to revert sandbox state after workdir resolution failure",
			fmt.Sprintf("Failed to resolve the sandbox workspace: %s\n\nPlease try again in a moment.", slugErr),
			"workdir resolution",
		)
		return fmt.Errorf("resolve workdir: %w", slugErr)
	}
	if slug != "" {
		sandboxCfg.WorkDir = sandboxCfg.HomeDir + "/" + slug
	}
	var targetChangesetID *uuid.UUID
	if opts != nil {
		targetChangesetID = opts.ChangesetID
	}
	if err := o.applyTargetChangesetWorkDir(ctx, session, targetChangesetID, &sandboxCfg); err != nil {
		log.Error().Err(err).Msg("primary changeset worktree resolution failed during continue_session")
		o.cleanupContinueSessionStartupFailure(
			ctx,
			session,
			log,
			models.SessionStatusIdle,
			&snapshottedState,
			"failed to revert session to idle after primary changeset worktree resolution failure",
			"failed to revert sandbox state after primary changeset worktree resolution failure",
			fmt.Sprintf("Failed to resolve the pull request workspace: %s\n\nPlease try again in a moment.", err),
			"primary changeset worktree resolution",
		)
		return fmt.Errorf("resolve primary changeset worktree: %w", err)
	}
	if targetChangesetID != nil {
		if sandboxCfg.Env == nil {
			sandboxCfg.Env = map[string]string{}
		}
		sandboxCfg.Env["143_CHANGESET_ID"] = targetChangesetID.String()
	}
	if _, ok := sandboxCfg.Env["HOME"]; !ok {
		sandboxCfg.Env["HOME"] = sandboxCfg.HomeDir
	}
	startupTiming.advance("review_workspace_liveness")
	// Liveness / cross-node check on reuse. A recorded container_id only
	// means "someone (preview, prior turn) wrote it" — it does NOT prove
	// the container is alive AND on this node's docker daemon. Two cases:
	//
	//   (1) Cross-node claim. session.WorkerNodeID points at a different
	//       worker. Container ids are local to a docker daemon, so any
	//       Exec we issue here would fail "No such container" (historically
	//       misclassified as Codex auth expiry). An IsAlive probe on the
	//       wrong daemon also false-reports dead — running ClearContainerID
	//       in that state would orphan the live container on its real host.
	//       Bail with ErrSandboxOnDifferentNode so the worker re-enqueues;
	//       the correctly-pinned worker (or a future retry post-rollout of
	//       target_node_id job affinity) picks it up. This branch is
	//       defense-in-depth once that affinity lands.
	//
	//   (2) Stale orphan. WorkerNodeID matches us (or is unset, e.g. a
	//       legacy row from before SetWorkerNodeIDForContainer existed),
	//       and the recorded container is gone (rollover, OOM, daemon
	//       eviction). Probe IsAlive; if dead, CAS-clear via
	//       ClearContainerID and return ErrStaleSandboxIDCleared so the
	//       worker retries against a clean row.
	//
	// Probe-or-clear is gated on node match because the IsAlive signal is
	// only authoritative on the daemon that created the container.
	if reusedExisting {
		recordedNode := ""
		if session.WorkerNodeID != nil {
			recordedNode = *session.WorkerNodeID
		}
		switch {
		case recordedNode != "" && recordedNode != o.nodeID:
			if deadTargetNode, ok := jobctx.DeadTargetNodeFromContext(ctx); ok && deadTargetNode == recordedNode {
				cleared, clearErr := o.sessions.ClearContainerID(ctx, session.OrgID, session.ID, *session.ContainerID)
				if clearErr != nil {
					log.Warn().Err(clearErr).
						Str("stale_container_id", *session.ContainerID).
						Str("dead_target_node", deadTargetNode).
						Msg("ClearContainerID failed during dead-node continue_session recovery; retrying for another recovery attempt")
					if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusPending); revertErr != nil {
						log.Error().Err(revertErr).Msg("failed to revert session to pending after dead-node recovery clear failure")
					}
					return ErrSandboxOnDifferentNode
				}
				if !cleared {
					log.Info().
						Str("stale_container_id", *session.ContainerID).
						Str("dead_target_node", deadTargetNode).
						Msg("ClearContainerID CAS lost during dead-node continue_session recovery; retrying against the current row")
					if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusPending); revertErr != nil {
						log.Error().Err(revertErr).Msg("failed to revert session to pending after dead-node recovery CAS miss")
					}
					return ErrStaleSandboxIDCleared
				}
				log.Warn().
					Str("stale_container_id", *session.ContainerID).
					Str("dead_target_node", deadTargetNode).
					Msg("cleared container_id from dead-node continue_session recovery; signaling retry to hydrate on this worker")
				if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusPending); revertErr != nil {
					log.Error().Err(revertErr).Msg("failed to revert session to pending after dead-node recovery clear")
				}
				return ErrStaleSandboxIDCleared
			}
			log.Info().
				Str("container_id", *session.ContainerID).
				Str("recorded_node", recordedNode).
				Str("this_node", o.nodeID).
				Msg("continue_session claimed on the wrong worker; recorded container_id belongs to a sibling node — releasing for the correct worker to pick up")
			if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusPending); revertErr != nil {
				log.Error().Err(revertErr).Msg("failed to revert session to pending after wrong-node detection")
			}
			return ErrSandboxOnDifferentNode
		default:
			probeCtx, cancel := context.WithTimeout(ctx, sandboxRaceProbeTimeout)
			alive, aliveErr := o.provider.IsAlive(probeCtx, &Sandbox{ID: *session.ContainerID, Provider: "docker"})
			cancel()
			switch {
			case aliveErr != nil:
				// The probe was inconclusive: we can't tell whether the
				// recorded container is alive on this daemon or genuinely
				// gone (a docker daemon hiccup, a probe timeout against an
				// unreachable container, etc.). Falling through to docker
				// exec on a stale id surfaces a user-visible "No such
				// container" failure, while clearing on an inconclusive
				// signal would orphan a healthy live container if the
				// daemon merely hiccuped — both are worse than retrying.
				// Bounded by maxRetryableDuration so a permanently broken
				// daemon still dead-letters through the normal path.
				log.Warn().Err(aliveErr).
					Str("container_id", *session.ContainerID).
					Msg("IsAlive probe on recorded container_id failed during continue_session reuse; abandoning attempt so the worker retries instead of attaching to an indeterminate container")
				return o.abandonReuseForRetry(ctx, session, log, "isalive probe error")
			case !alive:
				cleared, clearErr := o.sessions.ClearContainerID(ctx, session.OrgID, session.ID, *session.ContainerID)
				if clearErr != nil {
					// DB error during the clear: container_id state is
					// indeterminate. Abandon the attempt rather than
					// proceeding to docker exec on a known-dead
					// container, which would always surface a user-visible
					// "No such container" failure.
					log.Warn().Err(clearErr).
						Str("stale_container_id", *session.ContainerID).
						Msg("ClearContainerID failed during continue_session reuse liveness check; abandoning attempt so the worker retries against the unchanged row")
					return o.abandonReuseForRetry(ctx, session, log, "clear container_id db error")
				}
				if !cleared {
					// CAS-lost: a peer (typically a preview's
					// FinalizeContainerDestroy on a launch-failed
					// instance) cleared or replaced container_id between
					// our probe and clear. The in-memory
					// session.ContainerID is now stale, so reusing it
					// would attach to a no-longer-current container.
					// Abandon so the next attempt re-fetches a fresh
					// session row.
					log.Info().
						Str("stale_container_id", *session.ContainerID).
						Msg("ClearContainerID CAS lost during continue_session reuse liveness check (a new holder acquired between probe and clear); abandoning attempt so the worker re-fetches the now-active row")
					return o.abandonReuseForRetry(ctx, session, log, "clear container_id cas lost")
				}
				log.Warn().
					Str("stale_container_id", *session.ContainerID).
					Msg("cleared stale orphan container_id during continue_session reuse liveness check; signaling retry to re-enter against the clean row")
				return o.abandonReuseForRetry(ctx, session, log, "stale container_id cleared")
			}
			networkCtx, networkCancel := context.WithTimeout(ctx, sandboxRaceProbeTimeout)
			networkMatches, networkErr := SandboxNetworkMatches(networkCtx, o.provider, &Sandbox{ID: *session.ContainerID, Provider: "docker"}, sandboxCfg.NetworkName, o.staticEgress.NetworkName)
			networkCancel()
			if networkErr != nil {
				log.Warn().Err(networkErr).
					Str("container_id", *session.ContainerID).
					Msg("network probe on recorded container_id failed during continue_session reuse; abandoning attempt so the worker retries instead of attaching to an indeterminate container")
				return o.abandonReuseForRetry(ctx, session, log, "network probe error")
			}
			if !networkMatches {
				log.Warn().
					Str("container_id", *session.ContainerID).
					Str("expected_network", sandboxCfg.NetworkName).
					Str("static_egress_network", o.staticEgress.NetworkName).
					Msg("recorded container_id uses a different sandbox network than the current org setting")
				if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusIdle); revertErr != nil {
					log.Error().Err(revertErr).Msg("failed to revert session to idle after sandbox network mismatch")
				}
				o.registerSandboxFailureMessage(
					ctx,
					session,
					"Restart environment to apply network setting.",
					"sandbox network",
				)
				return fmt.Errorf("restart environment to apply network setting")
			}
		}
	}
	// A sibling code-review thread can publish container_id before its fresh
	// CloneRepo and pull-request checkout finish. Do not acquire the shared
	// turn hold or start this thread's runtime until the checkout proves it is
	// on the review session's authoritative branch and head SHA. Keeping this
	// barrier before AcquireTurnHold also prevents a waiting sibling from
	// releasing the winner's single shared turn-hold bit on timeout.
	if reusedExisting && session.Origin == models.SessionOriginCodeReview && resolvedRepoID != nil && opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil {
		_, expectedHead, _, checkoutErr := codeReviewCheckoutContextFromSession(session)
		if checkoutErr != nil {
			return o.failContinueSessionError(ctx, session, opts, checkoutErr, log)
		}
		expectedBranch := sessionWorkingBranch(session, promptIssue)
		workspaceThreadID := *opts.ThreadID
		workspaceSandbox := &Sandbox{
			ID:        *session.ContainerID,
			Provider:  "docker",
			WorkDir:   sandboxCfg.WorkDir,
			HomeDir:   sandboxCfg.HomeDir,
			SessionID: sandboxCfg.SessionID,
			OrgID:     sandboxCfg.OrgID,
			Purpose:   sandboxCfg.Purpose,
		}
		log.Info().
			Str("container_id", workspaceSandbox.ID).
			Str("expected_branch", expectedBranch).
			Str("expected_head_sha", expectedHead).
			Msg("waiting for reused code review workspace to become ready")
		workspaceStage := observability.BeginStage(reviewTiming, log.With().Str("sandbox_container_id", workspaceSandbox.ID).Logger(), "workspace_ready_wait")
		readyErr := waitForSandboxWorkspaceReady(
			ctx,
			o.provider,
			workspaceSandbox,
			expectedBranch,
			expectedHead,
			reusedCodeReviewWorkspaceReadyTimeout,
			reusedCodeReviewWorkspaceReadyInitialBackoff,
			reusedCodeReviewWorkspaceReadyMaxBackoff,
			func(checkCtx context.Context) error {
				if err := o.stopWorkspaceWaitIfThreadCancelled(checkCtx, session.OrgID, workspaceThreadID); err != nil {
					return err
				}
				return o.stopWorkspaceWaitIfContainerChanged(checkCtx, session.OrgID, session.ID, workspaceSandbox.ID)
			},
			func(checkCtx context.Context) (bool, error) {
				return o.codeReviewInputsPreparationFinished(checkCtx, session, workspaceSandbox)
			},
		)
		if errors.Is(readyErr, ErrThreadCancelledBeforeWorkspaceReady) {
			workspaceStage.End("cancelled")
		} else {
			workspaceStage.End(observability.StageOutcome(ctx, readyErr))
		}
		if readyErr != nil {
			if errors.Is(readyErr, ErrStaleSandboxIDCleared) {
				log.Info().Str("container_id", workspaceSandbox.ID).Msg("reused review workspace was reclaimed while waiting; retrying from durable session state")
				if _, resetErr := o.sessions.ResetAfterLostReuse(ctx, session.OrgID, session.ID); resetErr != nil {
					log.Warn().Err(resetErr).Msg("failed to reopen review turn after workspace reclamation")
				}
				return ErrStaleSandboxIDCleared
			}
			if errors.Is(readyErr, ErrThreadCancelledBeforeWorkspaceReady) {
				log.Info().
					Err(readyErr).
					Str("container_id", workspaceSandbox.ID).
					Str("thread_id", workspaceThreadID.String()).
					Msg("stopped waiting for reused code review workspace because the thread was cancelled")
			} else {
				log.Warn().
					Err(readyErr).
					Str("container_id", workspaceSandbox.ID).
					Msg("reused code review workspace did not become ready before retry")
			}
			if ctx.Err() == nil && !errors.Is(readyErr, ErrSandboxWorkspaceNotReady) && !errors.Is(readyErr, ErrThreadCancelledBeforeWorkspaceReady) {
				return o.failContinueSessionError(ctx, session, opts, readyErr, log)
			}
			return readyErr
		}
		log.Info().
			Str("container_id", workspaceSandbox.ID).
			Str("head_sha", expectedHead).
			Msg("reused code review workspace is ready")
	}
	startupTiming.advance("review_resume_auth")
	var integrationSkills string
	if session.Origin == models.SessionOriginCodeReview {
		var skillsErr error
		integrationSkills, skillsErr = o.codeReviewIntegrationSkills(ctx, session.OrgID)
		if skillsErr != nil {
			return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("resolve code review integration prompt: %w", skillsErr), log)
		}
	} else {
		integrationSkills = o.BuildIntegrationSkills(ctx, session.OrgID)
	}
	if models.HasAutomationActions(session.CapabilitySnapshot) {
		integrationSkills += "\n" + prompts.AutomationActionInstructions()
	}
	integrationInput := &AgentInput{IntegrationSkills: integrationSkills}
	if err := o.appendAutomationPublicationIntentPrompt(ctx, integrationInput, session); err != nil {
		return o.failContinueSessionError(ctx, session, opts, err, log)
	}
	integrationSkills = integrationInput.IntegrationSkills
	restrictedPRFeedback := opts != nil && opts.PRFeedback != nil
	if restrictedPRFeedback {
		// The control plane owns pushes, comments, and review-thread mutations.
		// Do not expose integration tools to the feedback execution sandbox.
		integrationSkills = ""
	}
	var authState *sandboxGitHubAuthState
	var authErr error
	// continueTargetBranch is the resolved target branch (repo default,
	// overridden by session.TargetBranch) — captured during the repo lookup
	// below and stamped onto sandbox.Metadata after sandbox setup so
	// sessiondiff.Collect can compute a merge-base diff against
	// origin/<branch>. Mirrors the branch resolved in RunAgent.
	var continueTargetBranch string

	// Wire the per-session GitHub credential helper for both fresh and
	// reused containers. For reused containers (preview is holding the
	// previously-created container alive across turns), we still need to
	// (re)open the host listener: an orchestrator restart between turns
	// would have killed the original listener while leaving the container
	// running, so the agent's next push would dial a dead socket. The
	// directory bind-mount (see providers.docker.go) means a fresh listener
	// at the deterministic per-session path is always reachable from the
	// alive container, so the recreate is transparent to the agent.
	//
	// For fresh containers we additionally need an installation token to
	// pass into the legacy GITHUB_TOKEN env path that prepareSandboxGitHubAuth
	// falls back to when the resolver isn't wired. Reused containers don't
	// need it: their env was set at create time, prepareSandboxGitHubAuth's
	// env mutations are wasted (but harmless), and we never reach the
	// legacy path with a still-running container anyway.
	repoID := session.RepositoryID
	if repoID == nil && promptIssue != nil {
		repoID = promptIssue.RepositoryID
	}
	if repoID != nil {
		repo, repoErr := o.repositories.GetByID(ctx, session.OrgID, *repoID)
		if repoErr != nil {
			log.Error().Err(repoErr).Msg("failed to fetch repository for continue-session auth wiring")
			o.cleanupContinueSessionStartupFailure(
				ctx,
				session,
				log,
				models.SessionStatusIdle,
				&snapshottedState,
				"failed to revert session to idle after auth wiring repo lookup failure",
				"failed to revert sandbox state after auth wiring repo lookup failure",
				fmt.Sprintf("Failed to prepare GitHub access for the sandbox: %s\n\nPlease try again in a moment.", repoErr),
				"sandbox github auth",
			)
			return fmt.Errorf("fetch repository for auth: %w", repoErr)
		}
		continueTargetBranch = repo.DefaultBranch
		if session.TargetBranch != nil && *session.TargetBranch != "" {
			continueTargetBranch = *session.TargetBranch
		}
		var fallbackToken string
		if !reusedExisting {
			token, tokenErr := o.github.GetInstallationToken(ctx, repo.InstallationID)
			if tokenErr != nil {
				log.Error().Err(tokenErr).Msg("failed to get installation token for continue-session auth wiring")
				o.cleanupContinueSessionStartupFailure(
					ctx,
					session,
					log,
					models.SessionStatusIdle,
					&snapshottedState,
					"failed to revert session to idle after auth wiring token failure",
					"failed to revert sandbox state after auth wiring token failure",
					fmt.Sprintf("Failed to prepare GitHub access for the sandbox: %s\n\nPlease try again in a moment.", tokenErr),
					"sandbox github auth",
				)
				return fmt.Errorf("get installation token for auth: %w", tokenErr)
			}
			fallbackToken = token
		}
		repoCopy := repo
		if !restrictedPRFeedback {
			authState, authErr = o.prepareSandboxGitHubAuth(ctx, session, &repoCopy, fallbackToken, &sandboxCfg, log)
		}
		if authErr != nil {
			log.Error().Err(authErr).Msg("failed to wire GitHub auth for continue-session sandbox")
			o.cleanupContinueSessionStartupFailure(
				ctx,
				session,
				log,
				models.SessionStatusIdle,
				&snapshottedState,
				"failed to revert session to idle after auth wiring failure",
				"failed to revert sandbox state after auth wiring failure",
				fmt.Sprintf("Failed to prepare GitHub access for the sandbox: %s\n\nPlease try again in a moment.", authErr),
				"sandbox github auth",
			)
			return fmt.Errorf("prepare sandbox github auth: %w", authErr)
		}
	}

	startupTiming.advance("review_workspace_acquire")
	// Determine sandbox strategy:
	//   - Reuse: a preview already hydrated the container; attach to it by ID
	//     and skip both Create and Restore.
	//   - Hydrate: a snapshot exists; create a new container and restore the
	//     snapshot via the shared HydrateSandboxFromSnapshot helper.
	//   - Fresh: no snapshot; create a clean container and clone fresh below.
	var sandbox *Sandbox
	switch {
	case reusedExisting:
		sandbox = &Sandbox{
			ID:        *session.ContainerID,
			Provider:  "docker",
			WorkDir:   sandboxCfg.WorkDir,
			HomeDir:   sandboxCfg.HomeDir,
			SessionID: sandboxCfg.SessionID,
			OrgID:     sandboxCfg.OrgID,
			Purpose:   sandboxCfg.Purpose,
		}
		log.Info().Str("container_id", sandbox.ID).Msg("reusing existing sandbox container (preview is holding it)")
	case hasSnapshot:
		restoreStartedAt := time.Now()
		hydrateStage := observability.BeginStage(reviewTiming, log, "workspace_hydration")
		sandbox, err = HydrateSandboxFromSnapshot(ctx, o.provider, o.snapshots, *session.SnapshotKey, sandboxCfg)
		hydrateStage.End(observability.StageOutcome(ctx, err))
		if capacityReservation != nil {
			capacityReservation.Release()
		}
		if err == nil && automationTurn != nil {
			restoreMS := int(time.Since(restoreStartedAt) / time.Millisecond)
			restoreBytes := session.CheckpointSizeBytes
			automationTurn.restoreMS = &restoreMS
			automationTurn.restoreBytes = &restoreBytes
		}
		if err != nil && automationTurn.continued() {
			// A continued per-target turn whose checkpoint cannot be restored
			// rebuilds the workspace in the same session instead of retrying
			// the same unusable checkpoint.
			if fallbackErr := o.fallbackToReconstruction(ctx, automationTurn, session, err, log); fallbackErr != nil {
				o.closeSandboxAuth(session.ID, log)
				return fmt.Errorf("hydrate sandbox: %w (fallback: %w)", err, fallbackErr)
			}
			hasSnapshot = false
			workspaceSource = "cold"
			if reviewTiming {
				log.Info().Str("workspace_source_final", workspaceSource).Msg("code review workspace restoration fell back to cold creation")
			}
			createStage := observability.BeginStage(reviewTiming, log.With().Str("workspace_source_final", workspaceSource).Logger(), "sandbox_create")
			sandbox, err = o.provider.Create(ctx, sandboxCfg)
			createStage.End(observability.StageOutcome(ctx, err))
		}
		if err != nil {
			o.closeSandboxAuth(session.ID, log)
			log.Error().Err(err).Msg("sandbox hydrate failed during continue_session")
			o.cleanupContinueSessionStartupFailure(
				ctx,
				session,
				log,
				models.SessionStatusIdle,
				&snapshottedState,
				"failed to revert session to idle after hydrate failure",
				"failed to revert sandbox state after hydrate failure",
				fmt.Sprintf("Failed to restore the sandbox environment: %s\n\nPlease try again in a moment.", err),
				"sandbox hydrate",
			)
			return fmt.Errorf("hydrate sandbox: %w", err)
		}
	default:
		createStage := observability.BeginStage(reviewTiming, log, "sandbox_create")
		sandbox, err = o.provider.Create(ctx, sandboxCfg)
		createStage.End(observability.StageOutcome(ctx, err))
		if capacityReservation != nil {
			capacityReservation.Release()
		}
		if err != nil {
			o.closeSandboxAuth(session.ID, log)
			log.Error().Err(err).Msg("sandbox creation failed during continue_session")
			o.cleanupContinueSessionStartupFailure(
				ctx,
				session,
				log,
				models.SessionStatusIdle,
				&snapshottedState,
				"failed to revert session to idle after sandbox failure",
				"failed to revert sandbox state after sandbox failure",
				fmt.Sprintf("Failed to start the sandbox environment: %s\n\nPlease try again in a moment. If this persists, check that Docker is running.", err),
				"sandbox creation",
			)
			return fmt.Errorf("create sandbox: %w", err)
		}
	}
	if reviewTiming {
		log = log.With().Str("sandbox_container_id", sandbox.ID).Logger()
		log.Info().Str("workspace_source_final", workspaceSource).Msg("code review workspace selected")
	}
	sandbox = sandboxWithCredentialResolution(sandbox, credentialResolution, sandboxCfg.Env)
	// Re-populate sandbox.Metadata["base_commit_sha"] from the DB so that
	// sessiondiff.Collect can compute `git diff <base> -- .` (the cumulative
	// session diff against the immutable base) instead of falling back to a
	// plain `git diff` against the index. Without this, any continue turn
	// run on a clean working tree (post-PR-push, post-merge) would collect
	// an empty diff and overwrite the persisted authoritative diff, blanking
	// out the Changes tab on the session page even though the PR clearly
	// has changes. RunAgent sets this on the initial clone; the three setup
	// branches above (reuse, hydrate, fresh-clone-on-continue) all leave
	// Metadata empty, so we fix it here once for every continue path.
	//
	// Also re-stamp the resolved target branch so Collect can compute a
	// merge-base diff against origin/<branch>. Without this the post-merge
	// diff includes every commit pulled in from the target branch, inflating
	// the Changes tab from the actual PR delta to the full base..HEAD range.
	if session.BaseCommitSHA != nil && *session.BaseCommitSHA != "" {
		if sandbox.Metadata == nil {
			sandbox.Metadata = make(map[string]string)
		}
		sandbox.Metadata[SandboxMetadataBaseCommitSHA] = *session.BaseCommitSHA
	}
	if session.Origin == models.SessionOriginCodeReview {
		// Review sessions pin BaseCommitSHA to the PR head. Including a
		// target branch would count the PR's existing changes as reviewer
		// writes. Clear any inherited metadata on restored sandboxes too.
		delete(sandbox.Metadata, SandboxMetadataTargetBranch)
	} else if continueTargetBranch != "" {
		if sandbox.Metadata == nil {
			sandbox.Metadata = make(map[string]string)
		}
		sandbox.Metadata[SandboxMetadataTargetBranch] = continueTargetBranch
	}
	// Record the turn hold. Reuse uses a strict container-id CAS so GC cannot
	// clear the row and then have this stale turn republish a dying container.
	// When we freshly hydrated, a concurrent preview hydrate may
	// have published first — in that case actualContainerID differs from
	// sandbox.ID and we must destroy our local container and abort so the
	// user's retry picks up the winner via the reuse path.
	// On DB error we destroy any locally-created sandbox and fail the turn —
	// if we left it alive the reconciler couldn't find it (no container_id
	// row reference) and it would leak.
	var actualContainerID string
	var holdErr error
	if !reusedExisting {
		holdErr = o.markCodeReviewInputsPreparing(ctx, session, sandbox)
	}
	if reusedExisting {
		var acquired bool
		acquired, holdErr = o.sessions.AcquireExistingTurnHold(ctx, session.OrgID, session.ID, sandbox.ID)
		if holdErr == nil && !acquired {
			// A lost strict-CAS can mean either that GC cleared the old ID or
			// that another live turn published a replacement. Only the former
			// may retry directly; the latter needs the normal winner diagnosis.
			actualContainerID, holdErr = o.sessions.PeekContainerID(ctx, session.OrgID, session.ID)
			if holdErr != nil {
				o.closeSandboxAuth(session.ID, log)
				log.Warn().Err(holdErr).Msg("could not classify lost reused-container hold; treating it as a live winner")
				return ErrSandboxRaceLoser
			}
			if actualContainerID == "" {
				var reset bool
				reset, holdErr = o.sessions.ResetAfterLostReuse(ctx, session.OrgID, session.ID)
				if holdErr != nil {
					o.closeSandboxAuth(session.ID, log)
					log.Warn().Err(holdErr).Msg("could not reset a cleared reused-container turn; treating it as a live winner")
					return ErrSandboxRaceLoser
				}
				if reset {
					o.closeSandboxAuth(session.ID, log)
					return ErrStaleSandboxIDCleared
				}
				// The null observation may have lost a race to a successor
				// before ResetAfterLostReuse ran. Re-read with a fresh snapshot.
				actualContainerID, holdErr = o.sessions.PeekContainerID(ctx, session.OrgID, session.ID)
				if holdErr != nil {
					o.closeSandboxAuth(session.ID, log)
					log.Warn().Err(holdErr).Msg("could not classify a changed reused-container hold; treating it as a live winner")
					return ErrSandboxRaceLoser
				}
				if actualContainerID == "" {
					o.closeSandboxAuth(session.ID, log)
					return ErrStaleSandboxIDCleared
				}
			}
			if actualContainerID == sandbox.ID {
				o.closeSandboxAuth(session.ID, log)
				log.Warn().Str("container_id", sandbox.ID).Msg("reused-container hold lost despite unchanged ID; treating it as a live winner")
				return ErrSandboxRaceLoser
			}
		} else {
			actualContainerID = sandbox.ID
		}
	} else if holdErr == nil {
		actualContainerID, holdErr = o.sessions.AcquireTurnHold(ctx, session.OrgID, session.ID, sandbox.ID)
	}
	if holdErr != nil {
		destroyCtx := context.Background()
		if !reusedExisting {
			if destroyErr := o.provider.Destroy(destroyCtx, sandbox); destroyErr != nil {
				log.Error().Err(destroyErr).Str("container_id", sandbox.ID).Msg("failed to destroy sandbox after turn hold DB error")
			}
		}
		// Close the listener regardless of reuse: we opened it during this
		// turn's auth wiring, so it's our responsibility to release it.
		// Server.Close is idempotent and a no-op when no listener exists.
		o.closeSandboxAuth(session.ID, log)
		o.cleanupContinueSessionStartupFailure(
			ctx,
			session,
			log,
			models.SessionStatusIdle,
			nil,
			"failed to revert session to idle after turn hold DB error",
			"",
			fmt.Sprintf("Failed to acquire sandbox lease: %s\n\nPlease try again in a moment.", holdErr),
			"turn hold",
		)
		return fmt.Errorf("acquire turn hold: %w", holdErr)
	}
	if actualContainerID != "" && actualContainerID != sandbox.ID {
		destroyCtx := context.Background()
		// Only destroy the locally-created container. When reusedExisting is
		// true, sandbox.ID came from the row's existing container_id and
		// belongs to whoever set it — tearing it down here would kill a
		// container another holder is still using. On the losing-race path
		// we instead leave it alone; the winner is using actualContainerID.
		if !reusedExisting {
			if destroyErr := o.provider.Destroy(destroyCtx, sandbox); destroyErr != nil {
				log.Error().Err(destroyErr).Str("losing_container_id", sandbox.ID).Msg("failed to destroy sandbox after losing hydrate race")
			}
		}
		// Close the listener regardless of reuse: we opened it during this
		// turn's auth wiring, so it's our responsibility to release it.
		o.closeSandboxAuth(session.ID, log)
		log.Warn().
			Str("winning_container_id", actualContainerID).
			Str("losing_container_id", sandbox.ID).
			Msg("another holder published container_id first; diagnosing whether the winner is alive or a stale orphan")
		// Self-heal: see RunAgent's symmetrical site for rationale. The
		// diagnosis helper either dead-letters this duplicate (real winner
		// active) or CAS-clears a stale orphan and signals retry.
		diagErr := o.diagnoseAcquireHoldRaceLoss(ctx, session.OrgID, session.ID, actualContainerID, log)
		if errors.Is(diagErr, ErrSandboxPreviewRace) {
			if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusIdle); revertErr != nil {
				log.Error().Err(revertErr).Msg("failed to revert session to idle after preview won sandbox race")
			}
		}
		if errors.Is(diagErr, ErrSandboxRaceLoser) && opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil {
			diagErr = ErrSandboxSiblingRace
		}
		return fmt.Errorf("%w: actual container %s != local %s", diagErr, actualContainerID, sandbox.ID)
	}
	containerStartedAt := time.Now()
	var usageEventID uuid.UUID
	if o.usageTracker != nil {
		usageEventID = o.usageTracker.ContainerStarted(ctx, session.OrgID, session.ID, sandbox, sandboxCfg, containerStartedAt)
	}
	drainAfterRelease := false
	defer func() {
		if !drainAfterRelease {
			return
		}
		drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer drainCancel()
		o.drainQueuedMessages(drainCtx, session, latestMsg, threadID, log)
	}()
	defer func() {
		exitReason := containerExitReason(ctx, err)
		if o.usageTracker != nil {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			o.usageTracker.ContainerStopped(stopCtx, session.OrgID, session.ID, usageEventID, sandbox.ID, containerStartedAt, exitReason)
		}
		// Detached context so DB writes + destroy succeed even if ctx was
		// cancelled (user cancel, timeout, shutdown).
		destroyCtx := context.Background()
		var (
			destroyNow bool
			releasedID string
			releaseErr error
		)
		if turnState := automationTurnStateFromContext(ctx); turnState != nil {
			var owned bool
			owned, destroyNow, releasedID, releaseErr = o.releaseAutomationTurnHold(destroyCtx, turnState, session.OrgID, session.ID)
			if releaseErr == nil && !owned {
				log.Warn().Str("container_id", sandbox.ID).Msg("automation turn hold release was fenced out: a newer attempt or the run's completion owns this session's container; leaving it to that owner or the sandbox GC")
				return
			}
		} else {
			destroyNow, releasedID, releaseErr = o.releaseTurnHoldAfterReview(ctx, destroyCtx, session, threadID, preparationThreadID, sandbox, pendingMsgs, returnErr == nil && reviewTiming, log)
		}
		if releaseErr != nil {
			log.Warn().Err(releaseErr).Msg("failed to release turn hold; destroying container anyway")
			destroyNow = true
		}
		if !destroyNow {
			log.Info().Str("container_id", sandbox.ID).Msg("another sandbox holder is retaining the container")
			return
		}
		// FinalizeContainerDestroy re-checks holder state atomically: if a
		// preview or another turn acquired between our release and this
		// destroy, the CAS matches zero rows and we skip destroy so the new
		// holder's container isn't ripped out from under it.
		expectedID := releasedID
		if expectedID == "" {
			expectedID = sandbox.ID
		}
		cleared, finalizeErr := o.sessions.FinalizeContainerDestroy(destroyCtx, session.OrgID, session.ID, expectedID)
		if finalizeErr != nil {
			log.Warn().Err(finalizeErr).Msg("failed to finalize container destroy; skipping destroy to avoid dropping a live holder's container")
			return
		}
		if !cleared {
			log.Info().Str("container_id", sandbox.ID).Msg("another holder acquired between release and destroy; leaving container alive")
			return
		}
		if destroyErr := o.provider.Destroy(destroyCtx, sandbox); destroyErr != nil {
			log.Error().Err(destroyErr).Msg("failed to destroy sandbox")
		}
		o.closeSandboxAuth(session.ID, log)
	}()
	var reviewSetupPin *reviewSetupHold
	if opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil && o.threadRuntimes != nil {
		reviewSetupPin, err = o.acquireReviewSetupHold(ctx, session, sandbox, cancel)
		if err != nil {
			return err
		}
		defer reviewSetupPin.Release()
	}
	if o.nodeID != "" {
		if err := o.sessions.SetWorkerNodeIDForContainer(ctx, session.OrgID, session.ID, sandbox.ID, o.nodeID); err != nil {
			log.Error().Err(err).
				Str("container_id", sandbox.ID).
				Str("worker_node_id", o.nodeID).
				Msg("persist session worker ownership: CAS failed (container_id moved or worker_node_id held by another worker)")
			var failureThreadID *uuid.UUID
			if opts != nil {
				failureThreadID = opts.ThreadID
			}
			return o.finishWorkerOwnershipFailure(ctx, session, failureThreadID, err, log)
		}
	}

	// Register the session with the cancel registry. The interactive
	// command handle is attached lazily by the adapter's runtime helper.
	deregisterSessionCancel := func() {}
	if o.cancels != nil {
		if opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil {
			o.cancels.RegisterScopedCause(session.ID, *opts.ThreadID, cancel, ResolveCancellationSpec(adapter))
			deregisterSessionCancel = func() { o.cancels.DeregisterScoped(session.ID, *opts.ThreadID) }
		} else {
			o.cancels.RegisterCause(session.ID, cancel, ResolveCancellationSpec(adapter))
			deregisterSessionCancel = func() { o.cancels.Deregister(session.ID) }
		}
		defer deregisterSessionCancel()
	}
	// Mirror the registration on the thread-scoped registry so a per-tab
	// cancel can unwind just this thread's run context. The session-level
	// registry remains the legacy path for whole-sandbox cancels.
	if o.threadCancels != nil && opts != nil && opts.ThreadID != nil {
		if codeReviewTurn != nil {
			o.threadCancels.RegisterTurnWithSpec(*opts.ThreadID, codeReviewTurn.options.ExpectedTurn, func() { cancel(ErrUserCancelCause) }, ResolveCancellationSpec(adapter))
		} else {
			o.threadCancels.RegisterWithSpec(*opts.ThreadID, func() { cancel(ErrUserCancelCause) }, ResolveCancellationSpec(adapter))
		}
		defer o.threadCancels.Deregister(*opts.ThreadID)
	}
	var threadRuntimeCtl *threadRuntimeControl
	stopThreadRuntimeHeartbeat := func() {}
	stopThreadRuntimeInboxPoller := func() {}
	initializeThreadRuntime := func() error {
		if opts == nil || opts.ThreadID == nil || *opts.ThreadID == uuid.Nil {
			return nil
		}
		threadRuntimeCtl, err = o.startThreadRuntimeControl(ctx, session, *opts.ThreadID, sandbox, threadRuntimeSeedMessageIDs(pendingMsgs), log)
		if err != nil {
			if errors.Is(err, ErrThreadRuntimeAlreadyActive) {
				return fmt.Errorf("start thread runtime: %w", err)
			}
			return fmt.Errorf("start thread runtime: %w", err)
		}
		if codeReviewTurn != nil && threadRuntimeCtl == nil {
			return fmt.Errorf("code review recheck requires a durable thread runtime owner")
		}
		if threadRuntimeCtl != nil {
			stopThreadRuntimeHeartbeat = threadRuntimeCtl.StartHeartbeat(ctx, 0, func() { cancel(ErrWorkerDrainCause) })
			stopThreadRuntimeInboxPoller = threadRuntimeCtl.StartInboxPoller(ctx, 0, func(deliverCtx context.Context) error {
				return o.DeliverThreadInbox(deliverCtx, session.OrgID, session.ID, *opts.ThreadID)
			})
		}
		return nil
	}
	defer func() { stopThreadRuntimeHeartbeat() }()
	defer func() { stopThreadRuntimeInboxPoller() }()
	defer func() {
		if threadRuntimeCtl == nil {
			return
		}
		status := models.ThreadRuntimeStatusClosed
		stopReason := "completed"
		lastError := ""
		if err != nil {
			status = models.ThreadRuntimeStatusFailed
			stopReason = "failed"
			lastError = err.Error()
		} else if ctx.Err() != nil {
			status = models.ThreadRuntimeStatusLost
			stopReason = "context_cancelled"
			lastError = ctx.Err().Error()
		}
		stopThreadRuntimeInboxPoller()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), threadRuntimeStateUpdateTimeout)
		threadRuntimeCtl.Close(closeCtx, status, stopReason, lastError)
		closeCancel()
		refreshCtx, refreshCancel := context.WithTimeout(context.Background(), threadRuntimeStateUpdateTimeout)
		defer refreshCancel()
		keepSessionRunningIfSiblingRuntimesActive(refreshCtx, o.sessions, o.sandboxHolders, session.OrgID, session.ID, log)
		o.admitNextQueuedThread(refreshCtx, session, log)
	}()
	if session.Origin != models.SessionOriginCodeReview {
		if err := initializeThreadRuntime(); err != nil {
			return err
		}
	}

	startupTiming.advance("review_prompt_setup")
	// 5. Set up the workspace. Three paths:
	//   - Reuse: the container is already live (preview hydrated it); just
	//     re-inject Codex auth and build the resume prompt.
	//   - Hydrate: HydrateSandboxFromSnapshot already did Create+Restore;
	//     re-inject Codex auth and build the resume prompt.
	//   - Fresh: no snapshot; clone repo fresh and build a reconstructed
	//     prompt from the conversation history + stored diff.
	var prompt *AgentPrompt
	var restoredWorkspaceFallbackPrompt func() (*AgentPrompt, error)
	authBillingMode := TokenBillingModeUnknown
	attachmentMessages := taskMessages
	materializedAttachments := o.materializeAttachmentsForMessages(ctx, session.OrgID, sandbox, messageTurnNumber, attachmentMessages, log)
	if reusedExisting || hasSnapshot {
		if reusedExisting && session.Origin != models.SessionOriginCodeReview {
			cfg, err := o.readPackageSetupConfig(ctx, sandbox, sandboxCfg.WorkDir)
			if err != nil {
				return err
			}
			packageSetup, err := o.preparePackageRegistryDependencies(ctx, session, sandbox, cfg)
			if err != nil {
				return err
			}
			if automationTurn != nil && packageSetup != "" {
				fingerprint, err := o.automationTurnDependencyFingerprint(ctx, sandbox, cfg.Dependencies, sandboxCfg.Image)
				if err != nil {
					return err
				}
				automationTurn.applyDependencyFingerprint(fingerprint + ":npm:" + packageSetup)
			}
		}
		// Re-inject agent auth (Codex auth.json or Claude Code credentials.json).
		// Cheap, and catches the case where the file was cleared or drifted
		// while the container was idle (or where the preview created the
		// container without agent credentials).
		switch session.AgentType {
		case models.AgentTypeCodex:
			authStage := observability.BeginStage(reviewTiming, log, "agent_auth")
			mode, err := o.ensureCodexAuth(ctx, session, threadID, sandbox, sandboxCfg.Env)
			authStage.End(observability.StageOutcome(ctx, err))
			if err != nil {
				return err
			}
			authBillingMode = mode
		case models.AgentTypeClaudeCode:
			if err := o.restoreClaudeCodeConfigFromBackup(ctx, sandbox); err != nil {
				log.Warn().Err(err).Msg("failed to restore Claude Code config from backup; continuing with existing sandbox state")
			}
			authStage := observability.BeginStage(reviewTiming, log, "agent_auth")
			mode, err := o.ensureClaudeCodeAuth(ctx, session, threadID, sandbox, sandboxCfg.Env)
			authStage.End(observability.StageOutcome(ctx, err))
			if err != nil {
				return err
			}
			authBillingMode = mode
		}
		if !reusedExisting {
			gitAuthStage := observability.BeginStage(reviewTiming, log, "git_auth_bootstrap")
			o.runSandboxGitBootstrap(ctx, sandbox, sandboxCfg.WorkDir, log)
			gitAuthStage.End("attempted")
			if automationTurn != nil {
				if err := o.prepareAutomationTurnRestoredWorkspace(ctx, session, sandbox, sandboxCfg, automationTurn, log); err != nil {
					return o.failAutomationTurnSetup(ctx, session, opts, sandbox, automationTurn, err, log)
				}
			} else {
				mode, refreshedRole := o.refreshReviewPreparationMode(ctx, session, preparationThreadID, pendingMsgs, preparationMode, log)
				preparationLog := log
				if refreshedRole != "" {
					preparationLog = log.With().Str("review_role", string(refreshedRole)).Logger()
				}
				if err := o.prepareSandboxRepositoryForSession(ctx, o.provider, session, sandbox, sandboxCfg.WorkDir, mode, preparationLog); err != nil {
					return fmt.Errorf("prepare repository: %w", err)
				}
			}
		}
		if automationTurn != nil {
			rendered, err := o.renderAutomationTurnPrompt(ctx, sandbox, session, automationTurn, log)
			if err != nil {
				return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("render automation turn prompt: %w", err), log)
			}
			userMessage = rendered
		}

		commands := canonicalCommands(latestMsg, session.AgentType)
		hasThreadAgentSessionID := session.AgentSessionID != nil && *session.AgentSessionID != ""
		resumeMode := adapter.ResumeMode()
		// missingResumeID covers the case where the adapter resumes by
		// session id but no id was captured from a prior turn — e.g. the
		// session predates session-id capture, or capture failed. Without
		// the id, the adapter falls back to a fresh exec, so we must embed
		// the conversation history into the prompt or the agent loses
		// context. Threaded first turns are handled by the next branch.
		missingResumeID := resumeMode == ResumeBySessionID && !hasThreadAgentSessionID && !threadScopedExecution
		// Both snapshot-path branches that go through PreparePrompt feed it
		// the same context; capture once here so a future field addition
		// can't drift between the two callers.
		buildSnapshotContinueInput := func() *AgentInput {
			return &AgentInput{
				Issue:        promptIssue,
				LinkedIssues: linkedIssues,
				Manual:       session.Origin == models.SessionOriginManual,
				PromptStyle:  sessionPromptStyle(session),
				UserMessage:  userMessage,
				Attachments:  materializedAttachments,
				References: func() []models.SessionInputReference {
					refs := canonicalReferences(latestMsg)
					if len(refs) > 0 {
						return refs
					}
					if promptIssue != nil {
						return manualSessionReferences(promptIssue)
					}
					return nil
				}(),
				Commands: commands,
				ReasoningEffort: func() models.ReasoningEffort {
					if session.ReasoningEffort == nil {
						return ""
					}
					return *session.ReasoningEffort
				}(),
				TokenMode:         session.TokenMode,
				RevisionContext:   revisionContext,
				IntegrationSkills: integrationSkills,
			}
		}
		if threadScopedExecution && !hasThreadAgentSessionID {
			prompt, err = adapter.PreparePrompt(ctx, buildSnapshotContinueInput())
			if err != nil {
				return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("prepare prompt for thread: %w", err), log)
			}
		} else if missingResumeID {
			basePrompt, err := adapter.PreparePrompt(ctx, buildSnapshotContinueInput())
			if err != nil {
				return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("prepare prompt for resume fallback: %w", err), log)
			}
			// Override UserPrompt with conversation history so the agent has
			// prior context when running a fresh exec. The snapshot already
			// restored the workspace, so do not ask the agent to re-apply the
			// stored diff. A per-target turn's prompt already carries its
			// history as bounded untrusted data, so it is used as is.
			if automationTurn != nil {
				basePrompt.UserPrompt = appendAgentAttachmentSection(userMessage, materializedAttachments)
			} else {
				basePrompt.UserPrompt = appendAgentAttachmentSection(o.buildRestoredWorkspaceResumeContext(session, promptIssue, scopedMessages, userMessage), materializedAttachments)
			}
			basePrompt.Continuation = false
			basePrompt.RevisionContext = revisionContext
			prompt = basePrompt
			log.Info().Msg("continuing session with embedded history (no captured agent session id)")
		} else {
			var resumeSessionID string
			if hasThreadAgentSessionID {
				resumeSessionID = *session.AgentSessionID
			}
			// UserMessage carries the user's textarea content verbatim, including
			// any visible /command tokens. Run it through the same slash-command
			// repair helper used by adapter.PreparePrompt so reused/snapshot-backed
			// continuation turns cannot silently drop stored commands when the
			// textarea and commands[] payload disagree.
			prompt = &AgentPrompt{
				Continuation:    true,
				ResumeSessionID: resumeSessionID,
				UserMessage:     appendAgentAttachmentSection(EnsureSlashCommandsInPrompt(userMessage, commands), materializedAttachments),
				MaxTokens:       tokenLimitForMode(session.TokenMode),
				ReasoningEffort: func() models.ReasoningEffort {
					if session.ReasoningEffort == nil {
						return ""
					}
					return *session.ReasoningEffort
				}(),
				RevisionContext: revisionContext,
			}
			if !reusedExisting && resumeMode == ResumeBySessionID && resumeSessionID != "" {
				restoredWorkspaceFallbackPrompt = func() (*AgentPrompt, error) {
					basePrompt, err := adapter.PreparePrompt(ctx, buildSnapshotContinueInput())
					if err != nil {
						return nil, fmt.Errorf("prepare prompt for restored-workspace fallback: %w", err)
					}
					if automationTurn != nil {
						// The restored native session is gone: re-render the
						// turn for embedded history before the fresh exec.
						rerendered, err := o.fallbackToEmbeddedHistory(ctx, sandbox, session, automationTurn, log)
						if err != nil {
							return nil, fmt.Errorf("re-render automation turn for embedded history: %w", err)
						}
						basePrompt.UserPrompt = appendAgentAttachmentSection(rerendered, materializedAttachments)
					} else {
						basePrompt.UserPrompt = appendAgentAttachmentSection(o.buildRestoredWorkspaceResumeContext(session, promptIssue, scopedMessages, userMessage), materializedAttachments)
					}
					basePrompt.Continuation = false
					basePrompt.RevisionContext = revisionContext
					return basePrompt, nil
				}
			}
		}

		if reusedExisting {
			log.Info().Msg("continuing session in reused sandbox (preview holds container)")
		} else {
			log.Info().Msg("continuing session with snapshot restore")
		}
	} else {
		// Path B: No snapshot available — clone repo fresh and provide
		// conversation history + stored diff as context so the agent can
		// reconstruct the prior state.
		log.Info().Msg("continuing session without snapshot, starting fresh")

		issue, repoFullName, authMode, err := o.setupFreshSandboxForThread(ctx, session, threadID, sandbox, sandboxCfg.Env, log, prRepairOpts, automationTurn)
		if err != nil {
			if automationTurn != nil {
				return o.failAutomationTurnSetup(ctx, session, opts, sandbox, automationTurn, err, log)
			}
			if errors.Is(err, ErrStalePullRequestHead) {
				if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, fallbackStatus); revertErr != nil {
					log.Error().Err(revertErr).Msg("failed to restore session status after stale PR head")
				}
				if revertErr := o.sessions.UpdateSandboxState(ctx, session.OrgID, session.ID, models.SandboxStateSnapshotted); revertErr != nil {
					log.Warn().Err(revertErr).Msg("failed to restore sandbox state after stale PR head")
				}
				return err
			}
			if !isRunFailureRecorded(err) {
				return fmt.Errorf("setup fresh sandbox: %w", err)
			}
			return fmt.Errorf("setup fresh sandbox: %w", err)
		}
		authBillingMode = authMode
		if automationTurn != nil {
			if err := o.prepareAutomationTurnRepository(ctx, sandbox, sandboxCfg, automationTurn, log); err != nil {
				return fmt.Errorf("prepare repository: %w", err)
			}
			rendered, err := o.renderAutomationTurnPrompt(ctx, sandbox, session, automationTurn, log)
			if err != nil {
				return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("render automation turn prompt: %w", err), log)
			}
			userMessage = rendered
		} else {
			mode, refreshedRole := o.refreshReviewPreparationMode(ctx, session, preparationThreadID, pendingMsgs, preparationMode, log)
			preparationLog := log
			if refreshedRole != "" {
				preparationLog = log.With().Str("review_role", string(refreshedRole)).Logger()
			}
			if err := o.prepareSandboxRepositoryForSession(ctx, o.provider, session, sandbox, sandboxCfg.WorkDir, mode, preparationLog); err != nil {
				return fmt.Errorf("prepare repository: %w", err)
			}
		}

		// Build a full prompt via PreparePrompt so the agent gets the system
		// prompt with integration skills, memory, and repo conventions.
		input := &AgentInput{
			Issue:        &issue,
			LinkedIssues: linkedIssues,
			Manual:       session.Origin == models.SessionOriginManual,
			PromptStyle:  sessionPromptStyle(session),
			UserMessage:  userMessage,
			Attachments:  materializedAttachments,
			References: func() []models.SessionInputReference {
				refs := canonicalReferences(latestMsg)
				if len(refs) > 0 {
					return refs
				}
				return manualSessionReferences(&issue)
			}(),
			Commands: canonicalCommands(latestMsg, session.AgentType),
			ReasoningEffort: func() models.ReasoningEffort {
				if session.ReasoningEffort == nil {
					return ""
				}
				return *session.ReasoningEffort
			}(),
			TokenMode:       session.TokenMode,
			RevisionContext: revisionContext,
		}
		input.IntegrationSkills = integrationSkills
		if o.memory != nil && repoFullName != "" {
			memResult, memErr := o.memory.GetContextMemories(ctx, MemoryContextRequest{
				OrgID: session.OrgID,
				Repo:  repoFullName,
			})
			if memErr != nil {
				log.Warn().Err(memErr).Str("repo", repoFullName).Msg("failed to retrieve memories for resume context")
			} else if memResult != nil && memResult.Formatted != "" {
				input.ContextDocs = append(input.ContextDocs, memResult.Formatted)
			}
		}

		basePrompt, err := adapter.PreparePrompt(ctx, input)
		if err != nil {
			return o.failContinueSessionError(ctx, session, opts, fmt.Errorf("prepare prompt for resume: %w", err), log)
		}

		// Override UserPrompt with resume context (conversation history + diff).
		// A per-target turn's prompt already carries its history as bounded
		// untrusted data, so it is used as is.
		if automationTurn != nil || codeReviewTurn != nil {
			basePrompt.UserPrompt = appendAgentAttachmentSection(userMessage, materializedAttachments)
		} else {
			basePrompt.UserPrompt = appendAgentAttachmentSection(o.buildResumeContext(session, &issue, scopedMessages, userMessage), materializedAttachments)
		}
		basePrompt.Continuation = false
		basePrompt.RevisionContext = revisionContext
		prompt = basePrompt
	}
	prompt.HumanInputAnswer = humanInputAnswer
	prompt.UsageHint.BillingMode = authBillingMode
	prompt.UsageHint = o.buildTokenUsageHint(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, sandboxCfg.Env, prompt.UsageHint, sandbox)
	if authState != nil && authState.source != "" {
		if dbErr := o.sessions.SetGitIdentity(ctx, session.OrgID, session.ID, authState.source, authState.userID); dbErr != nil {
			log.Warn().Err(dbErr).Str("source", authState.source).Msg("failed to persist git identity audit during continue_session")
		}
	}

	startupTiming.finish(ctx, nil)
	if err := o.ensureCodeReviewInputs(ctx, session, sandbox); err != nil {
		if errors.Is(err, ErrSandboxWorkspaceNotReady) {
			return err
		}
		return o.failContinueSessionError(ctx, session, opts, err, log)
	}

	if session.Origin == models.SessionOriginCodeReview {
		if err := initializeThreadRuntime(); err != nil {
			return err
		}
		reviewSetupPin.Release()
	}

	// Bind ordinary task execution to this job lease before seed admission or
	// provider execution, so recovery cannot adopt a newer drained turn.
	if opts == nil || (opts.PRRepair == nil && opts.PRFeedback == nil && opts.AutomationTurn == nil && opts.CodeReviewTurn == nil && opts.HumanInputRequestID == nil && opts.ChangesetID == nil) {
		if err = o.recordContinuationAttempt(ctx, session, threadRuntimeCtl, latestMsg, taskMessages); err != nil {
			return err
		}
	}
	// 6. Execute agent with log streaming.
	var activityExecution *activityPhaseExecution
	if threadID != nil {
		var runtimeID, leaseToken *uuid.UUID
		trigger := models.ActivityPhaseTrigger{Kind: models.ActivityPhaseTriggerRecovery}
		if threadRuntimeCtl != nil {
			runtimeID = &threadRuntimeCtl.runtime.ID
			leaseToken = &threadRuntimeCtl.runtime.LeaseToken
		}
		if threadRuntimeCtl != nil && len(threadRuntimeCtl.seedMessageIDs) > 0 {
			if o.activityPhases != nil {
				activityExecution, err = newSeedActivityPhaseExecution(ctx, o.activityPhases, log,
					session.OrgID, session.ID, *threadID, messageTurnNumber,
					threadRuntimeCtl.runtime.ID, threadRuntimeCtl.runtime.LeaseToken, threadRuntimeCtl.seedMessageIDs)
				if err == nil {
					threadRuntimeCtl.seedMessageIDs = nil
				}
			} else {
				err = threadRuntimeCtl.admitSeedWithoutPhase(ctx)
			}
		} else {
			activityExecution, err = newActivityPhaseExecution(ctx, o.activityPhases, log,
				session.OrgID, session.ID, *threadID, messageTurnNumber, runtimeID, leaseToken, trigger)
		}
		if err != nil {
			return fmt.Errorf("start activity phase for resume: %w", err)
		}
		if activityExecution != nil {
			o.activeActivityPhases.Store(*threadID, activityExecution)
			defer o.activeActivityPhases.Delete(*threadID)
		}
	}
	if codeReviewTurn != nil {
		// A job can be reclaimed after the initial claim while preflight is
		// preparing a sandbox. Verify the exact lease again after the durable
		// runtime owner exists and just before provider execution.
		owned, claimErr := o.codeReviewTurns.Claim(ctx, session.OrgID, codeReviewTurn.options.AssessmentID, codeReviewTurn.jobID, codeReviewTurn.lockToken, session.ID, codeReviewTurn.options.ThreadID, codeReviewTurn.options.ExpectedTurn, codeReviewTurn.options.MessageID)
		if claimErr != nil {
			return fmt.Errorf("recheck provider launch fence: %w", claimErr)
		}
		if !owned {
			return ErrCodeReviewRecheckLeaseLost
		}
	}
	finalBoundaryReason := models.ActivityPhaseBoundaryFinalResponse
	if planMode {
		finalBoundaryReason = models.ActivityPhaseBoundaryPlanApproval
	}
	writeCtx := TranscriptWriteContext{ThreadID: threadID, TurnNumber: messageTurnNumber, ActivityPhase: activityExecution, FinalBoundaryReason: finalBoundaryReason}
	logCh := make(chan LogEntry, 100)
	var logWg sync.WaitGroup
	logErrCh := make(chan error, 1)
	logWg.Add(1)
	go func() {
		defer logWg.Done()
		logErrCh <- o.streamLogs(ctx, session.ID, session.OrgID, session.AgentType, writeCtx, logCh, runtimeTracker)
	}()

	execCtx := WithSandboxProvider(ctx, o.provider)
	execCtx = WithCodeReviewExecution(execCtx, session, threadID)
	var attachers []InteractiveHandleAttacher
	if o.cancels != nil {
		if opts != nil && opts.ThreadID != nil && *opts.ThreadID != uuid.Nil {
			attachers = append(attachers, o.cancels.HandleAttacherScoped(session.ID, *opts.ThreadID))
		} else {
			attachers = append(attachers, o.cancels.HandleAttacher(session.ID))
		}
	}
	if o.threadCancels != nil && opts != nil && opts.ThreadID != nil {
		if threadRuntimeCtl != nil {
			attachers = append(attachers, threadRuntimeCtl.Attacher(o.threadCancels))
		} else {
			attachers = append(attachers, o.threadCancels.HandleAttacher(*opts.ThreadID))
		}
	}
	if attacher := NewMultiInteractiveHandleAttacher(attachers...); attacher != nil {
		execCtx = WithInteractiveHandleAttacher(execCtx, attacher)
	}
	o.honorPendingCancelRequest(ctx, session.OrgID, session.ID, log)
	automationTurn.markAgentStarted()
	logAgentExecutionCredential(log, sandbox)
	result, err := adapter.Execute(execCtx, sandbox, prompt, logCh)
	if usageErr := o.recordCodeReviewAttemptUsage(ctx, session, codeReviewTurn, "primary", result); usageErr != nil {
		err = errors.Join(err, fmt.Errorf("record recheck provider usage: %w", usageErr))
	}
	if err == nil && restoredWorkspaceFallbackPrompt != nil && shouldRetryResumeFromSnapshot(session, prompt, result) {
		log.Warn().
			Str("agent_type", string(session.AgentType)).
			Str("resume_session_id", prompt.ResumeSessionID).
			Int("exit_code", result.ExitCode).
			Msg("agent resume failed against restored snapshot; retrying with reconstructed context")
		fallbackPrompt, fallbackErr := restoredWorkspaceFallbackPrompt()
		if fallbackErr != nil {
			err = fallbackErr
		} else {
			logAgentExecutionCredential(log, sandbox)
			fallbackResult, fallbackExecErr := adapter.Execute(execCtx, sandbox, fallbackPrompt, logCh)
			if usageErr := o.recordCodeReviewAttemptUsage(ctx, session, codeReviewTurn, "restored_fallback", fallbackResult); usageErr != nil {
				fallbackExecErr = errors.Join(fallbackExecErr, fmt.Errorf("record recheck fallback usage: %w", usageErr))
			}
			if fallbackExecErr != nil {
				err = fmt.Errorf("execute restored-workspace fallback after stale agent resume: %w", fallbackExecErr)
			} else if fallbackResult == nil {
				err = errors.New("restored-workspace fallback after stale agent resume returned no result")
			} else if fallbackResult.ExitCode != 0 {
				msg := strings.TrimSpace(fallbackResult.Error)
				if msg == "" {
					msg = fmt.Sprintf("agent fallback exited with code %d", fallbackResult.ExitCode)
				}
				err = fmt.Errorf("restored-workspace fallback after stale agent resume failed: %s", msg)
				result = fallbackResult
			} else {
				prompt = fallbackPrompt
				result = fallbackResult
			}
		}
	}
	close(logCh)
	logWg.Wait()
	streamErr := <-logErrCh

	// 6b. Retry once on token expiration for Codex agents.
	if codeReviewTurn == nil {
		result, err = o.retryOnTokenExpired(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, session.ID, writeCtx, sandbox, adapter, execCtx, prompt, result, err, runtimeTracker, log)
	}

	// Harvest this execution before a credential fallback can replace its auth file.
	o.harvestExecutedClaudeCodeCredentials(ctx, session, sandbox, authBillingMode, log)

	// 6c. Shed the just-picked credential when the (post-retry) result shows
	// rate-limit or auth-rejected signals. Same semantics as the entry-turn
	// path above; see shedOnRunResult.
	cancelledBeforeFallback := false
	if codeReviewTurn == nil {
		continueStopRequested := o.fallbackStopRequested(ctx, session.OrgID, session.ID, threadID, func() StopReason {
			return o.continueStopReason(session, threadID)
		}, func() {
			cancelledBeforeFallback = true
			cancel(ErrUserCancelCause)
		}, log)
		result, err, _ = o.retrySessionOnCredentialRateLimit(ctx, session, writeCtx, sandboxCfg, sandbox, adapter, execCtx, prompt, result, err, true, continueStopRequested, runtimeTracker, log)
	}
	automationTurn.markAgentEnded()
	err = errors.Join(err, streamErr)
	// Rechecks intentionally skip generic retries, so their rate-limit result
	// still needs to mark the credential that executed before the fenced
	// recheck worker records its failure receipt.
	if codeReviewTurn != nil || !parseCredentialFailureSignal(result, time.Now()).RateLimited {
		o.shedOnRunResult(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, result, err, log, sandbox)
	}

	stopReason := o.continueStopReason(session, threadID)
	wasCancelled := stopReason == StopReasonUserCancel || isUserCancelContext(ctx)
	systemStopReason := interruptedStopReason(ctx, stopReason)
	if codeReviewTurn != nil {
		// Every unsuccessful recheck leaves terminal bookkeeping to the
		// lease-fenced worker receipt after this runtime has unwound. Generic
		// failure/cancel helpers would write an unfenced session or thread row.
		if err != nil {
			return fmt.Errorf("execute code review recheck: %w", err)
		}
		if wasCancelled || systemStopReason != StopReasonNone || stopReason != StopReasonNone || result == nil || result.RequiresHumanInput || strings.TrimSpace(result.Error) != "" {
			return fmt.Errorf("code review recheck turn did not complete successfully")
		}
	}

	if err != nil {
		// User cancel is checked first so an explicit cancel that races the
		// deadline is classified as a cancel, not a timeout.
		if wasCancelled {
			log.Info().Msg("session cancelled by user during continue")
			deregisterSessionCancel()
			reportThreadAgentSessionID(opts, result)
			o.handleCancelledSession(ctx, session, sandbox, result, messageTurnNumber, cancelScope, activityExecution, log)
			drainAfterRelease = true
			return fmt.Errorf("%w: %w", ErrSessionCancelled, ctx.Err())
		}
		if systemStopReason == StopReasonWorkerDrain {
			log.Info().Str("stop_reason", string(systemStopReason)).Msg("session interrupted by system stop during continue")
			deregisterSessionCancel()
			o.handleSystemInterruptedSession(ctx, session, sandbox, result, fallbackStatus, systemStopReason, activityExecution, log)
			return fmt.Errorf("%w: %w", ErrSessionInterrupted, err)
		}
		if stopReason != StopReasonNone {
			log.Info().Str("stop_reason", string(stopReason)).Msg("session stopped by runtime policy during continue")
			deregisterSessionCancel()
			handled, persistErr := o.failPolicyStoppedCodeReviewThreadTurn(ctx, session, threadID, stopReason, activityExecution, log)
			if persistErr != nil {
				return errors.Join(err, persistErr)
			}
			if handled {
				return fmt.Errorf("%w (%s): %w", ErrCodeReviewThreadFailed, stopReason, err)
			}
			o.handlePolicyStoppedSession(ctx, session, sandbox, result, messageTurnNumber, stopReason, activityExecution, log)
			return nil
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			elapsed := time.Since(turnStartedAt).Round(time.Second)
			runResult := &models.SessionResult{Error: strPtr(err.Error())}
			if result != nil {
				runResult = o.buildRunResult(ctx, session, sandbox, result)
			}
			handled, persistErr := o.failCodeReviewThreadTurn(ctx, session, threadID, runResult, err.Error(), activityExecution, log)
			if persistErr != nil {
				return errors.Join(err, persistErr)
			}
			if handled {
				return fmt.Errorf("%w after %s: %w", ErrCodeReviewThreadFailed, elapsed, err)
			}
			o.failTimedOutSession(ctx, session, elapsed, messageTurnNumber, err, log, activityExecution)
			return fmt.Errorf("%w on turn %d after %s: %w", ErrSessionTimedOut, messageTurnNumber, elapsed, err)
		}
		if isRunFailureRecorded(err) && isCodeReviewThreadTurn(session, threadID) {
			return fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, err)
		}
		if !isRunFailureRecorded(err) {
			runResult := &models.SessionResult{Error: strPtr(err.Error())}
			if result != nil {
				runResult = o.buildRunResult(ctx, session, sandbox, result)
			}
			handled, persistErr := o.failCodeReviewThreadTurn(ctx, session, threadID, runResult, err.Error(), activityExecution, log)
			if persistErr != nil {
				return errors.Join(err, persistErr)
			}
			if handled {
				return fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, err)
			}
			o.failRunWithResultAndActivityPhase(ctx, session, runResult, err.Error(), activityExecution)
		} else {
			completeActivityPhaseDetached(activityExecution, models.ActivityPhaseStatusFailed, models.ActivityPhaseBoundaryError, log)
		}
		return fmt.Errorf("execute agent on continue: %w", err)
	}

	// 6c. If cancelled but agent exited gracefully, snapshot and return to idle.
	if wasCancelled {
		log.Info().Msg("agent exited after cancel during continue, returning to idle")
		deregisterSessionCancel()
		reportThreadAgentSessionID(opts, result)
		o.handleCancelledSession(ctx, session, sandbox, result, messageTurnNumber, cancelScope, activityExecution, log)
		drainAfterRelease = true
		if cancelledBeforeFallback {
			// The worker has not seen this cancel yet. Report it so the worker
			// settles the cancel instead of running post-success actions.
			return ErrSessionCancelledBeforeFallback
		}
		return nil
	}
	if systemStopReason == StopReasonWorkerDrain {
		log.Info().Str("stop_reason", string(systemStopReason)).Msg("agent exited after system stop during continue")
		deregisterSessionCancel()
		o.handleSystemInterruptedSession(ctx, session, sandbox, result, fallbackStatus, systemStopReason, activityExecution, log)
		return ErrSessionInterrupted
	}
	if stopReason != StopReasonNone {
		log.Info().Str("stop_reason", string(stopReason)).Msg("agent exited after runtime policy stop during continue")
		deregisterSessionCancel()
		handled, persistErr := o.failPolicyStoppedCodeReviewThreadTurn(ctx, session, threadID, stopReason, activityExecution, log)
		if persistErr != nil {
			return persistErr
		}
		if handled {
			return fmt.Errorf("%w (%s)", ErrCodeReviewThreadFailed, stopReason)
		}
		o.handlePolicyStoppedSession(ctx, session, sandbox, result, messageTurnNumber, stopReason, activityExecution, log)
		return nil
	}
	if result != nil && result.RequiresHumanInput {
		log.Info().Msg("agent requested human input during continue, snapshotting and pausing session")
		if err := o.handleHumanInputPause(ctx, session, sandbox, result, messageTurnNumber, threadID, log); err != nil {
			return err
		}
		completeActivityPhaseDetached(activityExecution, models.ActivityPhaseStatusCompleted, models.ActivityPhaseBoundaryHumanInput, log)
		return nil
	}
	if readOnlyReviewThread != nil {
		handled, guardErr := o.handleReadOnlyReviewThreadResult(ctx, session, sandbox, *readOnlyReviewThread, result, fallbackStatus, log)
		if guardErr != nil {
			return guardErr
		}
		if handled {
			return nil
		}
	}
	if codeReviewTurn != nil && result != nil && strings.TrimSpace(o.resultDiffOrWorkspaceFallback(ctx, session, sandbox, result.Diff)) != "" {
		return fmt.Errorf("code review recheck modified the workspace")
	}
	if result != nil && strings.TrimSpace(result.Error) != "" {
		agentErr := errors.New(strings.TrimSpace(result.Error))
		err = agentErr
		runResult := o.buildRunResult(ctx, session, sandbox, result)
		handled, persistErr := o.failCodeReviewThreadTurn(ctx, session, threadID, runResult, agentErr.Error(), activityExecution, log)
		if persistErr != nil {
			return errors.Join(agentErr, persistErr)
		}
		if handled {
			return fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, agentErr)
		}
		o.failRunWithResultAndActivityPhase(ctx, session, runResult, agentErr.Error(), activityExecution)
		o.failNonPrimaryThreadWithResult(ctx, session, threadID, runResult, log)
		return fmt.Errorf("execute agent on continue: %w", agentErr)
	}

	// 7. Create assistant message with result summary.
	if codeReviewTurn == nil {
		responseStage := observability.BeginStage(reviewTiming, log, "agent_response_persist")
		responseErr := o.createAssistantMessage(ctx, session.ID, session.OrgID, writeCtx, result)
		responseStage.End(observability.StageOutcome(ctx, responseErr))
		if err := responseErr; err != nil {
			if activityExecution != nil {
				err = fmt.Errorf("persist final assistant response: %w", err)
				handled, persistErr := o.failCodeReviewThreadTurn(ctx, session, threadID, &models.SessionResult{Error: strPtr(err.Error())}, err.Error(), activityExecution, log)
				if persistErr != nil {
					return errors.Join(err, persistErr)
				}
				if handled {
					return fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, err)
				}
				o.failRunWithResultAndActivityPhase(ctx, session, &models.SessionResult{Error: strPtr(err.Error())}, err.Error(), activityExecution)
				return err
			}
			log.Warn().Err(err).Msg("failed to create assistant message")
		}
	}
	reportThreadAgentSessionID(opts, result)
	// Fire the thread-scoped turn-complete hook before snapshotting so the
	// caller's bookkeeping (file attribution, cost accumulation) lands in
	// one logical transaction with the assistant message and turn-complete
	// row update. Hook is intentionally fire-and-forget from the
	// orchestrator's perspective; failures inside the callback must not
	// abort the turn. Diff is taken straight from the agent result so we
	// never re-shell into the sandbox.
	if codeReviewTurn == nil && opts != nil && opts.OnTurnComplete != nil && result != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Warn().Interface("panic", r).Msg("OnTurnComplete callback panicked")
				}
			}()
			opts.OnTurnComplete(result)
		}()
	}

	// 8. Snapshot again.
	currentRuntimeID := uuid.Nil
	if threadRuntimeCtl != nil {
		currentRuntimeID = threadRuntimeCtl.runtime.ID
	}
	snapshotStage := observability.BeginStage(reviewTiming, log, "snapshot_save")
	newSnapshotKey, snapshotSize, snapshotErr := o.snapshotSessionOnTurnSuccess(ctx, session, sandbox, result, log, currentRuntimeID)
	snapshotStage.End(observability.StageOutcome(ctx, snapshotErr))
	if snapshotErr != nil {
		log.Warn().Err(snapshotErr).Msg("failed to snapshot session after continue")
	} else if newSnapshotKey != "" {
		runtimeTracker.Record(models.RuntimeProgressTypeCheckpoint, models.RuntimeProgressStrengthStrong, time.Now().UTC(), "")
		lockToken, _ := jobctx.LockTokenFromContext(ctx)
		checkpointAgentSessionID := result.AgentSessionID
		if threadScopedExecution {
			checkpointAgentSessionID = parentAgentSessionID
		}
		if automationTurn != nil {
			if _, err := o.publishAutomationCheckpoint(ctx, automationTurn, session, checkpointAgentSessionID, newSnapshotKey, models.CheckpointKindTurnComplete, snapshotSize, time.Now().UTC(), models.RuntimeStopReasonNone, true); err != nil {
				log.Warn().Err(err).Msg("failed to publish checkpoint with provenance after automation turn")
			}
		} else if codeReviewTurn != nil {
			// The session-wide provider ID belongs to the parent conversation.
			// Completion records this snapshot with the actual thread provider
			// ID; generic checkpoint metadata would misattribute native state.
		} else if _, err := o.sessions.PublishCheckpoint(ctx, session.OrgID, session.ID, lockToken, checkpointAgentSessionID, newSnapshotKey, models.CheckpointKindTurnComplete, checkpointCapabilityForAgent(session.AgentType), snapshotSize, time.Now().UTC(), nil, models.RuntimeStopReasonNone); err != nil {
			log.Warn().Err(err).Msg("failed to publish checkpoint metadata after continue")
		}
		o.warmMentionIndexFromSandboxAsync(ctx, session, sandbox, newSnapshotKey, log)
	}

	// 9. Update turn complete — sets status to idle.
	agentSessionID := result.AgentSessionID
	if threadScopedExecution {
		agentSessionID = parentAgentSessionID
	} else if agentSessionID == "" && session.AgentSessionID != nil {
		agentSessionID = *session.AgentSessionID
	}
	snapshotKey := newSnapshotKey
	if snapshotKey == "" && session.SnapshotKey != nil {
		snapshotKey = *session.SnapshotKey
	}
	runResult := o.buildRunResult(ctx, session, sandbox, result)
	if codeReviewTurn != nil {
		if result == nil {
			return fmt.Errorf("code review recheck completed without adapter result")
		}
		_, err := o.codeReviewTurns.Complete(ctx, models.CodeReviewRecheckTurnCompletion{
			OrgID: session.OrgID, AssessmentID: codeReviewTurn.options.AssessmentID, SessionID: session.ID, ThreadID: codeReviewTurn.options.ThreadID,
			JobID: codeReviewTurn.jobID, LockToken: codeReviewTurn.lockToken, ExpectedTurn: codeReviewTurn.options.ExpectedTurn, SessionTurn: sessionTurnNumber,
			ActivityPhaseID: activityExecution.phaseID(),
			Summary:         result.Summary, Result: runResult, ProviderSessionID: result.AgentSessionID, ParentAgentSessionID: parentAgentSessionID,
			SnapshotKey: newSnapshotKey, NativeContext: prompt != nil && prompt.Continuation && prompt.ResumeSessionID == codeReviewTurn.resumeProviderID && codeReviewTurn.resumeProviderID != "", TokenUsage: runResult.TokenUsage,
		})
		if err != nil {
			o.cleanupReviewBundle(ctx, runResult, log)
			return fmt.Errorf("complete fenced code review recheck: %w", err)
		}
	} else if automationTurn != nil {
		// Per-target turn: the previous checkpoint stays installed when this
		// turn published none, the result marker commits with the status
		// write, and the assistant message is attributed to the run.
		automationTurnResultDiff(automationTurn, runResult)
		automationTurn.nativeContext = prompt != nil && prompt.Continuation && prompt.ResumeSessionID != ""
		if !automationTurn.checkpointPublished {
			snapshotKey = ""
		}
		if err := o.endAutomationAttempt(ctx, automationTurn, session, models.AutomationRunResultTurnCompleted, agentSessionID, func(sessions SessionStore) error {
			return sessions.UpdateTurnComplete(ctx, session.OrgID, session.ID, sessionTurnNumber, runResult, agentSessionID, snapshotKey)
		}); err != nil {
			o.cleanupReviewBundle(ctx, runResult, log)
			return fmt.Errorf("update turn complete: %w", err)
		}
		if err := o.automationTurns.TagAssistantMessage(ctx, session.OrgID, session.ID, *automationTurn.run.ThreadID, messageTurnNumber, automationTurn.run.ID); err != nil {
			log.Warn().Err(err).Msg("failed to attribute the assistant message to the automation run")
		}
	} else {
		resultStage := observability.BeginStage(reviewTiming, log, "result_persistence")
		persistErr := o.sessions.UpdateTurnComplete(ctx, session.OrgID, session.ID, sessionTurnNumber, runResult, agentSessionID, snapshotKey)
		resultStage.End(observability.StageOutcome(ctx, persistErr))
		if persistErr != nil {
			o.cleanupReviewBundle(ctx, runResult, log)
			return fmt.Errorf("update turn complete: %w", persistErr)
		}
	}
	o.verifySuccessfulTurn(ctx, session, sandbox, result, log)

	drainAfterRelease = true

	log.Info().Int("turn", sessionTurnNumber).Int("message_turn", messageTurnNumber).Msg("session turn completed, now idle")
	return nil
}

func sandboxCapacityStageOutcome(ctx context.Context, err error) string {
	if err != nil && ctx.Err() == nil && errors.Is(err, ErrSandboxCapacityReached) {
		return "waiting"
	}
	return observability.StageOutcome(ctx, err)
}

// drainQueuedMessages re-enqueues a continue_session when a user message
// arrived during the just-completed turn. Mid-turn sends are accepted by
// both the session-level fast path (sessions.go) and the thread service's
// queue-only path (thread/service.go); without this drain those messages
// would sit in the database with no agent picking them up.
//
// Called from both the success path and the cancel-back-to-idle path of
// ContinueSession. The session's current status is re-fetched so a drain
// from the cancel path that ended up terminal (snapshot failed → cancelled)
// does not enqueue a job the worker would just refuse. All failure modes
// are logged-only because the next user-triggered send will pick up the
// queued message anyway.
func (o *Orchestrator) drainQueuedMessages(ctx context.Context, session *models.Session, processed *models.SessionMessage, threadID *uuid.UUID, log zerolog.Logger) {
	if processed == nil || o.jobs == nil || o.sessionMessages == nil {
		return
	}
	o.drainQueuedMessagesAfterProcessedID(ctx, session, processed.ID, threadID, log)
}

func (o *Orchestrator) drainQueuedMessagesAfterProcessedID(ctx context.Context, session *models.Session, processedMessageID int64, threadID *uuid.UUID, log zerolog.Logger) {
	if o.jobs == nil || o.sessionMessages == nil {
		return
	}
	messages, err := o.sessionMessages.ListBySession(ctx, session.OrgID, session.ID)
	if err != nil {
		log.Warn().Err(err).Msg("failed to fetch messages for post-turn queue drain")
		return
	}
	// The durable inbox is the primary delivery signal, but legacy and
	// worker-owned sends may predate (or have missed) their inbox entry. A final
	// assistant response in the same thread turn is conclusive evidence that the
	// user message was already consumed. Track the latest response ID so a
	// malformed user row appended after a response with the same turn number is
	// not incorrectly treated as answered.
	type threadTurnKey struct {
		threadID   uuid.UUID
		turnNumber int
	}
	answeredThreadTurns := make(map[threadTurnKey]int64)
	for i := range messages {
		m := messages[i]
		if m.Role != models.MessageRoleAssistant || m.ThreadID == nil {
			continue
		}
		key := threadTurnKey{threadID: *m.ThreadID, turnNumber: m.TurnNumber}
		if m.ID > answeredThreadTurns[key] {
			answeredThreadTurns[key] = m.ID
		}
	}
	terminalCodeReviewThreads := o.terminalCodeReviewThreadsForDrain(ctx, session, log)
	var queued *models.SessionMessage
	for i := range messages {
		m := messages[i]
		if m.Role != models.MessageRoleUser || m.ID <= processedMessageID {
			continue
		}
		// On the session path threadID is nil and we accept only a
		// session-level queued message. On the thread path, any newer user
		// message is drainable: SendMessage can queue a sibling thread while
		// another thread owns the shared parent session.
		if threadID == nil && m.ThreadID != nil {
			continue
		}
		if m.ThreadID != nil {
			key := threadTurnKey{threadID: *m.ThreadID, turnNumber: m.TurnNumber}
			if assistantMessageID := answeredThreadTurns[key]; assistantMessageID > m.ID {
				log.Info().
					Str("thread_id", m.ThreadID.String()).
					Int("turn_number", m.TurnNumber).
					Int64("message_id", m.ID).
					Int64("assistant_message_id", assistantMessageID).
					Msg("skipping already-answered message during queue drain")
				continue
			}
			if terminalThread, terminal := terminalCodeReviewThreads[*m.ThreadID]; terminal {
				log.Info().
					Str("thread_id", terminalThread.ID.String()).
					Int64("message_id", m.ID).
					Str("thread_status", string(terminalThread.Status)).
					Msg("skipping queued message for terminal code review thread")
				continue
			}
		}
		if m.ThreadID != nil && o.threadInbox != nil {
			acked, ackErr := o.threadInbox.IsMessageAcked(ctx, session.OrgID, *m.ThreadID, m.ID)
			if ackErr != nil {
				log.Warn().Err(ackErr).
					Str("thread_id", m.ThreadID.String()).
					Int64("message_id", m.ID).
					Msg("failed to check thread inbox ack state during queue drain")
			}
			if acked {
				continue
			}
		}
		queued = &messages[i]
		break
	}
	if queued == nil {
		return
	}

	// Confirm the session is in a state that can accept another turn before
	// enqueueing. Skipping the GetByID would still be safe (the worker would
	// refuse a job for a non-resumable terminal session), but it would create a
	// noisy dead-letter trail on skipped sessions and future terminal states.
	current, getErr := o.sessions.GetByID(ctx, session.OrgID, session.ID)
	if getErr != nil {
		log.Warn().Err(getErr).Msg("failed to fetch session for queue drain status check")
		return
	}
	if !drainAcceptableStatus(current.Status) {
		return
	}

	// Target the queued message's thread, not the calling thread. A turn
	// finishing on thread A may drain a queued sibling message on thread B;
	// the continuation job and the pending-counter reset must both follow
	// the queued message's owner. Human-input answering happens in the
	// worker (it consumes queued_message_id via
	// answerQueuedHumanInputForContinue), so we do not call
	// answerQueuedHumanInputRequest inline.
	queuedThreadID := queued.ThreadID
	payload := map[string]string{
		"session_id":        session.ID.String(),
		"org_id":            session.OrgID.String(),
		"queued_message_id": strconv.FormatInt(queued.ID, 10),
	}
	if queuedThreadID != nil {
		payload["thread_id"] = queuedThreadID.String()
	}
	// A sibling thread uses its ordinary continuation key so this enqueue
	// collapses with a job that is already pending/running for that thread. The
	// just-completed thread cannot reuse that key because its current worker job
	// is still running until this function returns, so scope that drain to the
	// queued message instead.
	dedupeKey := continueSessionDrainDedupeKey(session.ID, queued.ID)
	if queuedThreadID != nil && (threadID == nil || *queuedThreadID != *threadID) {
		dedupeKey = continueSessionDedupeKey(*queuedThreadID)
	}
	jobID, err := o.jobs.EnqueueWithTarget(ctx, session.OrgID, "agent", "continue_session", payload, 5, &dedupeKey, models.SessionWorkerTarget(session))
	if err != nil {
		log.Warn().Err(err).Msg("failed to enqueue continue_session for queued messages")
		return
	}
	// A nil ID means the enqueue deduplicated against an already-active job.
	// That job may still fail before consuming this message, so preserve the
	// pending counter as its recovery signal. The caller that inserted the
	// winning job is responsible for clearing the counter.
	if jobID != uuid.Nil && queuedThreadID != nil && o.sessionThreads != nil {
		if err := o.sessionThreads.ClearPendingMessages(ctx, session.OrgID, *queuedThreadID); err != nil {
			log.Warn().Err(err).Str("thread_id", queuedThreadID.String()).Msg("failed to clear pending_message_count after drain")
		}
	}
}

func (o *Orchestrator) terminalCodeReviewThreadsForDrain(ctx context.Context, session *models.Session, log zerolog.Logger) map[uuid.UUID]models.SessionThread {
	terminal := make(map[uuid.UUID]models.SessionThread)
	if session == nil || session.Origin != models.SessionOriginCodeReview || o.sessionThreads == nil {
		return terminal
	}
	lister, ok := o.sessionThreads.(sessionThreadDrainLister)
	if !ok {
		log.Warn().Msg("session thread store does not support batched code review queue-drain lookup")
		return terminal
	}
	threads, err := lister.ListBySessionWithOptions(ctx, session.OrgID, session.ID, true)
	if err != nil {
		log.Warn().Err(err).
			Str("session_id", session.ID.String()).
			Msg("failed to list code review threads during queue drain")
		return terminal
	}
	for _, thread := range threads {
		if thread.ExecutionMode != models.ThreadExecutionModeReview || thread.FilesystemMode != models.ThreadFilesystemModeReadOnly {
			continue
		}
		switch thread.Status {
		case models.ThreadStatusCompleted, models.ThreadStatusFailed, models.ThreadStatusCancelled:
			terminal[thread.ID] = thread
		}
	}
	return terminal
}

func (o *Orchestrator) admitNextQueuedThread(ctx context.Context, session *models.Session, log zerolog.Logger) {
	if o == nil || session == nil || o.sessions == nil || o.sessionThreads == nil || o.jobs == nil {
		return
	}
	current, err := o.sessions.GetByID(ctx, session.OrgID, session.ID)
	if err != nil {
		log.Warn().Err(err).
			Str("session_id", session.ID.String()).
			Msg("failed to refresh session before admitting queued thread")
		return
	}
	if current.Status != models.SessionStatusRunning {
		return
	}
	thread, err := o.sessionThreads.ClaimNextQueuedForSession(ctx, current.OrgID, current.ID, models.MaxRunningThreadsPerSession)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		log.Warn().Err(err).
			Str("session_id", current.ID.String()).
			Msg("failed to claim next queued sibling thread")
		return
	}
	payload := map[string]string{
		"session_id": current.ID.String(),
		"thread_id":  thread.ID.String(),
		"org_id":     current.OrgID.String(),
	}
	dedupeKey := continueSessionDedupeKey(thread.ID)
	if _, err := o.jobs.EnqueueWithTarget(ctx, current.OrgID, "agent", "continue_session", payload, 5, &dedupeKey, models.SessionWorkerTarget(&current)); err != nil {
		log.Warn().Err(err).
			Str("thread_id", thread.ID.String()).
			Msg("failed to enqueue queued sibling thread after slot opened")
		if revertErr := o.sessionThreads.UpdateStatus(ctx, current.OrgID, thread.ID, models.ThreadStatusIdle); revertErr != nil {
			log.Warn().Err(revertErr).
				Str("thread_id", thread.ID.String()).
				Msg("failed to revert queued sibling thread after enqueue failure")
		}
	}
}

// drainAcceptableStatus returns true for session states that can absorb
// another continue_session turn. Running and idle are the common paths; the
// resumable statuses cover prompts that arrived during an initial run_agent
// and must be picked up after that run lands in a terminal or paused state.
func drainAcceptableStatus(status models.SessionStatus) bool {
	switch status {
	case models.SessionStatusIdle,
		models.SessionStatusRunning,
		models.SessionStatusAwaitingInput,
		models.SessionStatusNeedsHumanGuidance:
		return true
	}
	return status.IsResumable()
}

// continueSessionDedupeKey mirrors db.ContinueSessionDedupeKey. The agent
// package deliberately avoids importing the db package; this helper keeps
// the dedupe-key shape in lockstep without taking on the dependency. Keep
// these two definitions identical or the dedupe will silently break.
func continueSessionDedupeKey(sessionID uuid.UUID) string {
	return "continue_session:" + sessionID.String()
}

// continueSessionDrainDedupeKey intentionally differs from
// continueSessionDedupeKey because a same-thread drain runs while the current
// continue_session job is still in status='running'. Scoping the key to the
// queued message also collapses concurrent attempts to schedule that work.
func continueSessionDrainDedupeKey(sessionID uuid.UUID, queuedMessageID int64) string {
	return fmt.Sprintf("continue_session_drain:%s:%d", sessionID.String(), queuedMessageID)
}

// setupFreshSandbox clones the session's repository into the sandbox when no
// snapshot is available. Returns the issue (for prompt building) and the repo
// full name (for memory lookup). Handles sessions with or without a repository.
// The resolved env is passed in from the caller so auth injection honors the
// exact credential selection already baked into SandboxConfig.
func (o *Orchestrator) setupFreshSandbox(ctx context.Context, session *models.Session, sandbox *Sandbox, env map[string]string, log zerolog.Logger, repairOpts *PRRepairContinueOptions) (models.Issue, string, TokenBillingMode, error) {
	return o.setupFreshSandboxForThread(ctx, session, session.PrimaryThreadID, sandbox, env, log, repairOpts, nil)
}

func (o *Orchestrator) setupFreshSandboxForThread(ctx context.Context, session *models.Session, threadID *uuid.UUID, sandbox *Sandbox, env map[string]string, log zerolog.Logger, repairOpts *PRRepairContinueOptions, automationTurn *automationTurnState) (models.Issue, string, TokenBillingMode, error) {
	var issue models.Issue
	if session.PrimaryIssueID != nil {
		fetched, err := o.issues.GetByID(ctx, session.OrgID, *session.PrimaryIssueID)
		if err != nil {
			return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("fetch issue: %w", err)
		}
		issue = fetched
	} else if session.Title != nil {
		issue = models.Issue{
			Source:       models.IssueSourceAgent,
			RepositoryID: session.RepositoryID,
			Title:        *session.Title,
		}
	}

	codeReviewPRNumber, codeReviewHeadSHA, codeReviewCheckout, err := codeReviewCheckoutContextFromSession(session)
	if err != nil {
		return models.Issue{}, "", TokenBillingModeUnknown, err
	}
	if codeReviewCheckout {
		if _, err := codeReviewInputIdentityFromSession(session); err != nil {
			return models.Issue{}, "", TokenBillingModeUnknown, err
		}
	}
	if codeReviewCheckout && session.RepositoryID == nil {
		return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("code review session is missing repository")
	}

	// Clone repo if the session has one. sessions.repository_id is the
	// canonical source of truth — session creation copies issue.repository_id
	// into it up front, so execution never needs to re-derive repo from the
	// primary issue.
	var repoFullName string
	if session.RepositoryID != nil {
		repo, err := o.repositories.GetByID(ctx, session.OrgID, *session.RepositoryID)
		if err != nil {
			if automationTurn != nil {
				return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("%w: fetch repository: %v", errAutomationRepositoryUnavailable, err)
			}
			return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("fetch repository: %w", err)
		}
		repoFullName = repo.FullName
		branch := repo.DefaultBranch
		if session.TargetBranch != nil && *session.TargetBranch != "" {
			branch = *session.TargetBranch
		}
		token, err := o.github.GetInstallationToken(ctx, repo.InstallationID)
		if err != nil {
			if automationTurn != nil {
				return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("%w: installation token: %v", errAutomationRepositoryUnavailable, err)
			}
			return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("get installation token: %w", err)
		}
		cloneStage := observability.BeginStage(codeReviewCheckout, log, "repository_clone")
		cloneErr := o.provider.CloneRepo(ctx, sandbox, repo.CloneURL, branch, token)
		cloneStage.End(observability.StageOutcome(ctx, cloneErr))
		if cloneErr != nil {
			return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("clone repo: %w", cloneErr)
		}
		// Configure the git credential helper immediately after the clone, so any
		// subsequent authenticated git operation in this fresh workspace can reach
		// GitHub through the per-session auth socket. CloneRepo scrubs the
		// installation token out of origin, so without the helper in place git
		// would fall back to an interactive credential prompt and fail in the
		// sandbox. (The PR-head fetch below authenticates explicitly and does not
		// depend on this, but running bootstrap here keeps any future git op safe.)
		gitAuthStage := observability.BeginStage(codeReviewCheckout, log, "git_auth_bootstrap")
		o.runSandboxGitBootstrap(ctx, sandbox, sandbox.WorkDir, log)
		gitAuthStage.End("attempted") // This best-effort helper reports failures through its own warnings.
		workingBranch := sessionWorkingBranch(session, &issue)
		if automationTurn != nil {
			// Per-target turns check out the run's exact head, detached; the
			// working branch is display only.
			if err := o.prepareAutomationTurnWorkspace(ctx, sandbox, repo.CloneURL, token, automationTurn, log); err != nil {
				return models.Issue{}, "", TokenBillingModeUnknown, err
			}
			displayBranch := automationTurnWorkingBranch(automationTurn.pullRequestNumber)
			session.WorkingBranch = &displayBranch
		} else if repairOpts != nil && repairOpts.WorkspaceMode == models.PullRequestRepairWorkspaceModePRHeadReconstruction {
			if err := o.checkoutPullRequestHead(ctx, sandbox, repo.CloneURL, token, workingBranch, repairOpts); err != nil {
				return models.Issue{}, "", TokenBillingModeUnknown, err
			}
			session.WorkingBranch = &workingBranch
		} else if codeReviewCheckout {
			if workingBranch == "" {
				return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("code review session is missing working branch")
			}
			checkoutStage := observability.BeginStage(true, log, "review_head_checkout")
			checkoutErr := o.checkoutCodeReviewHead(ctx, sandbox, repo.CloneURL, token, codeReviewPRNumber, workingBranch, codeReviewHeadSHA)
			checkoutStage.End(observability.StageOutcome(ctx, checkoutErr))
			if checkoutErr != nil {
				return models.Issue{}, "", TokenBillingModeUnknown, checkoutErr
			}
			session.WorkingBranch = &workingBranch
		} else if workingBranch != "" {
			var checkoutOut, checkoutErr bytes.Buffer
			exitCode, execErr := o.provider.Exec(ctx, sandbox, fmt.Sprintf("git checkout -b '%s'", shellEscapeSingleQuote(workingBranch)), &checkoutOut, &checkoutErr)
			if execErr != nil {
				return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("create working branch %s: %w", workingBranch, execErr)
			}
			if exitCode != 0 {
				return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("create working branch %s: exit=%d stderr=%s", workingBranch, exitCode, checkoutErr.String())
			}
			session.WorkingBranch = &workingBranch
		}
	}

	// Inject auth credentials into the sandbox.
	authBillingMode := TokenBillingModeUnknown
	switch session.AgentType {
	case models.AgentTypeCodex:
		authStage := observability.BeginStage(codeReviewCheckout, log, "agent_auth")
		mode, err := o.ensureCodexAuth(ctx, session, threadID, sandbox, env)
		authStage.End(observability.StageOutcome(ctx, err))
		if err != nil {
			return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("codex auth injection: %w", err)
		}
		authBillingMode = mode
	case models.AgentTypeClaudeCode:
		authStage := observability.BeginStage(codeReviewCheckout, log, "agent_auth")
		mode, err := o.ensureClaudeCodeAuth(ctx, session, threadID, sandbox, env)
		authStage.End(observability.StageOutcome(ctx, err))
		if err != nil {
			return models.Issue{}, "", TokenBillingModeUnknown, fmt.Errorf("claude code auth injection: %w", err)
		}
		authBillingMode = mode
	}

	return issue, repoFullName, authBillingMode, nil
}

type codeReviewCheckoutContext struct {
	Kind           string `json:"kind"`
	GitHubPRNumber int    `json:"github_pr_number"`
	GitHubRepo     string `json:"github_repo"`
	BaseSHA        string `json:"base_sha"`
	HeadSHA        string `json:"head_sha"`
}

func codeReviewCheckoutContextFromSession(session *models.Session) (int, string, bool, error) {
	if session == nil || session.Origin != models.SessionOriginCodeReview {
		return 0, "", false, nil
	}
	if len(session.RevisionContext) == 0 {
		return 0, "", false, fmt.Errorf("code review session is missing revision context")
	}

	var parsed codeReviewCheckoutContext
	if err := json.Unmarshal(session.RevisionContext, &parsed); err != nil {
		return 0, "", false, fmt.Errorf("parse code review revision context: %w", err)
	}
	if parsed.Kind != "code_review" {
		return 0, "", false, fmt.Errorf("code review revision context has kind %q", parsed.Kind)
	}
	headSHA := strings.TrimSpace(parsed.HeadSHA)
	if parsed.GitHubPRNumber <= 0 || headSHA == "" {
		return 0, "", false, fmt.Errorf("code review revision context is missing pull request number or head SHA")
	}
	return parsed.GitHubPRNumber, headSHA, true, nil
}

func (o *Orchestrator) checkoutPullRequestHead(ctx context.Context, sandbox *Sandbox, repoURL, token, workingBranch string, repairOpts *PRRepairContinueOptions) error {
	if repairOpts == nil {
		return nil
	}
	if repairOpts.HeadSHA == "" {
		return fmt.Errorf("pull request repair reconstruction missing expected head SHA")
	}
	if workingBranch == "" {
		return fmt.Errorf("pull request repair reconstruction missing working branch")
	}

	if repairOpts.PullRequestNumber <= 0 {
		return fmt.Errorf("pull request repair reconstruction missing pull request number")
	}
	return o.checkoutExpectedPullRequestHead(ctx, sandbox, repoURL, token, repairOpts.PullRequestNumber, workingBranch, repairOpts.HeadSHA)
}

func (o *Orchestrator) checkoutExpectedPullRequestHead(ctx context.Context, sandbox *Sandbox, repoURL, token string, pullRequestNumber int, workingBranch, expectedHeadSHA string) error {
	// Fetch the PR head from an explicitly authenticated URL rather than the
	// `origin` remote. CloneRepo scrubs the installation token out of origin
	// after cloning, so `git fetch origin` relies entirely on the credential
	// helper being configured. Authenticating the fetch directly makes it
	// self-sufficient: it does not depend on git-bootstrap having run, so it
	// cannot regress into git falling back to an interactive username prompt
	// (which fails in the sandbox with "could not read Username for
	// 'https://github.com': No such device or address"). Embedding the
	// short-lived token in the fetch URL leaves nothing at rest in .git/config.
	fetchRemote := "origin"
	if token != "" && repoURL != "" {
		fetchRemote = authenticatedGitURL(repoURL, token)
	}
	fetchCmd := fmt.Sprintf("git fetch --quiet --no-tags '%s' 'pull/%d/head'", shellEscapeSingleQuote(fetchRemote), pullRequestNumber)
	var fetchErr bytes.Buffer
	fetchExit, fetchExecErr := o.provider.Exec(ctx, sandbox, fetchCmd, io.Discard, &fetchErr)
	if fetchExecErr != nil {
		return fmt.Errorf("fetch pull request head: %w", fetchExecErr)
	}
	if fetchExit != 0 {
		return fmt.Errorf("fetch pull request head: exit=%d stderr=%s", fetchExit, redactGitToken(fetchErr.String(), token))
	}

	checkoutCmd := fmt.Sprintf("git checkout -B '%s' FETCH_HEAD", shellEscapeSingleQuote(workingBranch))
	var checkoutErr bytes.Buffer
	checkoutExit, checkoutExecErr := o.provider.Exec(ctx, sandbox, checkoutCmd, io.Discard, &checkoutErr)
	if checkoutExecErr != nil {
		return fmt.Errorf("checkout pull request head: %w", checkoutExecErr)
	}
	if checkoutExit != 0 {
		return fmt.Errorf("checkout pull request head: exit=%d stderr=%s", checkoutExit, checkoutErr.String())
	}

	var headOut, headErr bytes.Buffer
	headExit, headExecErr := o.provider.Exec(ctx, sandbox, "git rev-parse HEAD", &headOut, &headErr)
	if headExecErr != nil {
		return fmt.Errorf("verify pull request head: %w", headExecErr)
	}
	if headExit != 0 {
		return fmt.Errorf("verify pull request head: exit=%d stderr=%s", headExit, headErr.String())
	}
	actual := strings.TrimSpace(headOut.String())
	if actual != expectedHeadSHA {
		return fmt.Errorf("%w: expected %s, got %s", ErrStalePullRequestHead, expectedHeadSHA, actual)
	}
	return nil
}

// sessionRepoSlug returns the repo-name slug for the session's repository. The
// returned slug drives WorkDir selection on resume and MUST match what RunAgent
// chose originally, or the container's WorkingDir/HOME diverge from where the
// snapshot tar restored the repo checkout. An empty slug with nil error means
// "no repo is attached" (legitimate, falls back to default WorkDir). Any lookup
// failure is returned as an error so the caller can surface it rather than
// silently diverging.
func (o *Orchestrator) sessionRepoSlug(ctx context.Context, session *models.Session) (string, error) {
	if session.RepositoryID == nil {
		return "", nil
	}
	repo, err := o.repositories.GetByID(ctx, session.OrgID, *session.RepositoryID)
	if err != nil {
		return "", fmt.Errorf("fetch repo for session workdir: %w", err)
	}
	return SlugForRepo(repo.FullName), nil
}

// registerSandboxFailureMessage queues a user-visible assistant message
// to post only if the current continue_session job is dead-lettered —
// posting inline would fire once per retry. Direct callers without a
// jobctx registry drop the hook and must handle the returned error
// themselves. stage labels the warn log emitted if the DB insert fails.
func (o *Orchestrator) registerSandboxFailureMessage(ctx context.Context, session *models.Session, content, stage string) {
	if o.sessionMessages == nil {
		return
	}
	sessionMessages := o.sessionMessages
	sessionID := session.ID
	orgID := session.OrgID
	turnNumber := session.CurrentTurn + 1
	jobctx.RegisterDeadLetterHook(ctx, func(hookCtx context.Context, _ error) {
		errMsg := &models.SessionMessage{
			SessionID:  sessionID,
			OrgID:      orgID,
			TurnNumber: turnNumber,
			Role:       models.MessageRoleAssistant,
			Content:    content,
		}
		// The retryable-timeout dead-letter path fires this hook with a
		// handler context whose deadline has just expired; detach so the
		// terminal-message write isn't racing the very timeout that
		// triggered it, but keep a short bound so we can't hang the poll
		// goroutine on a wedged DB.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(hookCtx), 5*time.Second)
		defer cancel()
		if createErr := sessionMessages.Create(writeCtx, errMsg); createErr != nil {
			o.logger.Error().
				Err(createErr).
				Str("session_id", sessionID.String()).
				Str("org_id", orgID.String()).
				Str("stage", stage).
				Msg("failed to create dead-letter error message")
		}
	})
}

func (o *Orchestrator) cleanupContinueSessionStartupFailure(
	ctx context.Context,
	session *models.Session,
	log zerolog.Logger,
	status models.SessionStatus,
	sandboxState *models.SandboxState,
	statusLogMessage string,
	sandboxStateLogMessage string,
	failureMessage string,
	stage string,
) {
	if isCodeReviewTurnContext(ctx) {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if revertErr := o.sessions.UpdateStatus(cleanupCtx, session.OrgID, session.ID, status); revertErr != nil {
		log.Error().Err(revertErr).Msg(statusLogMessage)
	}
	if sandboxState != nil {
		if revertErr := o.sessions.UpdateSandboxState(cleanupCtx, session.OrgID, session.ID, *sandboxState); revertErr != nil {
			log.Warn().Err(revertErr).Msg(sandboxStateLogMessage)
		}
	}
	if failureMessage != "" {
		o.registerSandboxFailureMessage(cleanupCtx, session, failureMessage, stage)
	}
}

// registerSandboxInfraFailure is the deferred companion to
// failRunWithCategory: it queues the same failure bookkeeping
// (status='failed', failure metadata + Linear milestone, user-visible
// assistant message) on the dead-letter hook so transient retries don't
// churn user state. Use this for failure modes the worker can recover
// from on retry (docker hiccups, exec/file-write errors, sandbox
// destroy/recreate races) — pairing the immediate failRunWithCategory
// with retry produces a flicker (status="failed" → "running" → "failed"
// …) and emits a Linear "failed" milestone on every attempt, even when
// a later retry succeeds.
//
// Direct callers without a job registry get a no-op hook, mirroring
// registerSandboxFailureMessage's existing semantics: such callers
// should handle the returned error path themselves. Tests that want to
// observe the deferred behavior must wrap the context with
// jobctx.WithDeadLetterHooks and explicitly invoke RunDeadLetterHooks.
//
// session is captured by value at registration time so the hook reads
// the same snapshot the caller just observed (turn number, container
// id, etc.), regardless of any later mutations to the underlying
// struct as the orchestrator advances through subsequent setup.
func (o *Orchestrator) registerSandboxInfraFailure(
	ctx context.Context,
	session *models.Session,
	errMsg, category, explanation string,
	nextSteps []string,
	stage string,
) {
	sessionCopy := *session
	jobctx.RegisterDeadLetterHook(ctx, func(hookCtx context.Context, _ error) {
		// Detached + bounded: dead-letter hooks fire on the worker poll
		// goroutine after the handler ctx has been cancelled (worker
		// drain, retryable timeout). A fresh bounded context lets the
		// terminal write land without racing the very cancellation
		// that triggered the hook. 10s leaves room for both the failRun
		// updates and the assistant message insert.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(hookCtx), 10*time.Second)
		defer cancel()
		if failErr := o.failRunWithCategory(writeCtx, &sessionCopy, errMsg, category, explanation, nextSteps); failErr != nil {
			o.logger.Error().Err(failErr).
				Str("session_id", sessionCopy.ID.String()).
				Str("org_id", sessionCopy.OrgID.String()).
				Str("stage", stage).
				Msg("failed to persist categorized sandbox infrastructure failure")
		}
		if o.sessionMessages != nil {
			errEntry := &models.SessionMessage{
				SessionID:  sessionCopy.ID,
				OrgID:      sessionCopy.OrgID,
				TurnNumber: sessionCopy.CurrentTurn + 1,
				Role:       models.MessageRoleAssistant,
				Content:    explanation,
			}
			if createErr := o.sessionMessages.Create(writeCtx, errEntry); createErr != nil {
				o.logger.Error().Err(createErr).
					Str("session_id", sessionCopy.ID.String()).
					Str("org_id", sessionCopy.OrgID.String()).
					Str("stage", stage).
					Msg("failed to create dead-letter error message after sandbox infra failure")
			}
		}
	})
}

// abandonReuseForRetry reverts the session row's transient state and
// returns ErrStaleSandboxIDCleared so the worker re-enqueues the job
// without consuming an attempt counter. Used by the continue_session
// reuse-path liveness check whenever the IsAlive probe or its CAS-clear
// is inconclusive: the safe move is to let the next attempt re-fetch the
// session row and re-probe rather than attaching to a possibly-stale
// container_id and surfacing a user-visible "No such container" error.
//
// The status revert mirrors the existing successful stale-clear path
// (and the GitHub-auth retry paths above): pending lets a fresh worker
// claim re-enter cleanly without tripping the "session is already
// running" branches in the orchestrator's status checks. reason labels
// the log line so on-call can tell the three abandon paths apart.
//
// Deliberately does NOT revert sandbox_state. Sibling failure paths
// (auth wiring, hydrate, sandbox-create around line ~2532 / ~2575 /
// ~2615) revert it to "snapshotted" because they fire AFTER the
// orchestrator has begun creating its own sandbox — there's a fresh
// container to mark as gone. The reuse-path abandon fires BEFORE any
// sandbox creation: container_id either still points at a peer holder
// (aliveErr / CAS-lost) or was just CAS-cleared by us via
// ClearContainerID. In the holder cases sandbox_state legitimately
// remains "running" because someone else's container is still alive;
// in the CAS-cleared case the next attempt's hydrate/create path will
// transition sandbox_state correctly when it republishes container_id.
// Setting "snapshotted" here would either lie about peer-held
// containers or race the next attempt's own state writes.
func (o *Orchestrator) abandonReuseForRetry(ctx context.Context, session *models.Session, log zerolog.Logger, reason string) error {
	if revertErr := o.sessions.UpdateStatus(ctx, session.OrgID, session.ID, models.SessionStatusPending); revertErr != nil {
		log.Error().Err(revertErr).
			Str("reason", reason).
			Msg("failed to revert session to pending after reuse-path abandon; the reaper will re-sync the row")
	}
	return ErrStaleSandboxIDCleared
}

// maxDiffCharsInPrompt is the maximum number of characters from a stored diff
// to include in a resume prompt. Larger diffs are truncated to avoid blowing
// up the agent's token budget.
const maxDiffCharsInPrompt = 50000

// buildResumeContext constructs the user prompt for a resumed session that has
// no snapshot. It includes the issue description, conversation history, and
// the stored diff so the agent understands the prior state and can re-apply
// changes.
func (o *Orchestrator) buildResumeContext(session *models.Session, issue *models.Issue, messages []models.SessionMessage, latestUserMessage string) string {
	var b bytes.Buffer

	b.WriteString("This is a continuation of a previous session. The previous workspace state is not available, so you are starting from a fresh clone.\n\n")

	writeResumeIssueAndHistory(&b, issue, messages)

	// Include the stored diff if available, truncating if very large.
	if session.Diff != nil && *session.Diff != "" {
		diff := *session.Diff
		truncated := false
		if len(diff) > maxDiffCharsInPrompt {
			diff = diff[:maxDiffCharsInPrompt]
			truncated = true
		}
		b.WriteString("## Previous code changes (git diff)\n\nThe following diff was produced in the previous session. Please re-apply these changes as needed:\n\n```diff\n")
		b.WriteString(diff)
		b.WriteString("\n```\n")
		if truncated {
			b.WriteString("\n**Note:** The diff was truncated due to size. The full diff had additional changes not shown above.\n")
		}
		b.WriteString("\n")
	}

	// Include the result summary if available.
	if session.ResultSummary != nil && *session.ResultSummary != "" {
		b.WriteString("## Previous session summary\n\n")
		b.WriteString(*session.ResultSummary)
		b.WriteString("\n\n")
	}

	b.WriteString("## New message\n\n")
	b.WriteString(latestUserMessage)

	return b.String()
}

// buildRestoredWorkspaceResumeContext constructs the user prompt for a
// snapshot-backed continuation where the agent CLI cannot resume by session ID.
// The workspace already contains the previous turn's files, so it includes
// conversation context without asking the agent to re-apply the stored diff.
func (o *Orchestrator) buildRestoredWorkspaceResumeContext(session *models.Session, issue *models.Issue, messages []models.SessionMessage, latestUserMessage string) string {
	var b bytes.Buffer

	b.WriteString("This is a continuation of a previous session. The previous workspace state has been restored from the last saved snapshot, so treat the files on disk as the current state.\n\n")

	writeResumeIssueAndHistory(&b, issue, messages)

	if session.ResultSummary != nil && *session.ResultSummary != "" {
		b.WriteString("## Previous session summary\n\n")
		b.WriteString(*session.ResultSummary)
		b.WriteString("\n\n")
	}

	b.WriteString("## New message\n\n")
	b.WriteString(latestUserMessage)

	return b.String()
}

func appendAgentAttachmentSection(prompt string, attachments []AgentAttachment) string {
	if len(attachments) == 0 {
		return prompt
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompt))
	b.WriteString("\n\n## Attached files\n")
	for _, attachment := range attachments {
		b.WriteString("- ")
		if attachment.LocalPath != "" {
			b.WriteString("`")
			b.WriteString(attachment.LocalPath)
			b.WriteString("`")
			if attachment.ContentType != "" {
				b.WriteString(" (")
				b.WriteString(attachment.ContentType)
				b.WriteString(")")
			}
		} else {
			b.WriteString("unavailable")
		}
		if attachment.OriginalURL != "" {
			b.WriteString(" from ")
			b.WriteString(attachment.OriginalURL)
		}
		if attachment.Error != "" {
			b.WriteString(" - warning: ")
			b.WriteString(attachment.Error)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func writeResumeIssueAndHistory(b *bytes.Buffer, issue *models.Issue, messages []models.SessionMessage) {
	// Include the original issue description for context (especially
	// important for non-manual sessions that may have no prior messages).
	if issue != nil && issue.Description != nil && *issue.Description != "" {
		b.WriteString("## Original issue\n\n**")
		b.WriteString(issue.Title)
		b.WriteString("**\n\n")
		b.WriteString(*issue.Description)
		b.WriteString("\n\n")
	}

	// Include conversation history if available.
	if len(messages) > 1 { // >1 because the latest user message is always present
		b.WriteString("## Previous conversation history\n\n")
		for _, msg := range messages[:len(messages)-1] {
			role := "User"
			if msg.Role == models.MessageRoleAssistant {
				role = "Assistant"
			}
			b.WriteString(fmt.Sprintf("**%s:** %s\n\n", role, msg.Content))
			if len(msg.Attachments) > 0 {
				b.WriteString("Attachments:\n")
				for _, attachment := range msg.Attachments {
					b.WriteString("- ")
					b.WriteString(attachment)
					b.WriteString("\n")
				}
				b.WriteString("\n")
			}
		}
	}
}

func manualSessionReferences(issue *models.Issue) []models.SessionInputReference {
	if issue == nil || issue.Source != models.IssueSourceManual || len(issue.RawData) == 0 {
		return nil
	}

	var payload struct {
		References []models.SessionInputReference `json:"references"`
	}
	if err := json.Unmarshal(issue.RawData, &payload); err != nil {
		return nil
	}

	references := make([]models.SessionInputReference, 0, len(payload.References))
	for _, reference := range payload.References {
		if err := reference.Validate(); err != nil {
			continue
		}
		references = append(references, reference)
	}
	return references
}

// resolveMaxConcurrent returns the org's concurrent-run quota. The org's
// max_concurrent_runs setting is authoritative so this execution gate agrees
// with the API admission gate in handlers.CreateManual; the process-wide
// OrchestratorConfig.MaxConcurrent (or defaultMaxConcurrent) is only the
// fallback when the org store is unavailable or the row cannot be parsed.
// ParseOrgSettings back-fills a size-derived default for a zero value, so a
// readable org always yields a positive quota.
func (o *Orchestrator) resolveMaxConcurrent(ctx context.Context, orgID uuid.UUID) int {
	if o.orgs != nil {
		if org, err := o.orgs.GetByID(ctx, orgID); err == nil {
			if settings, parseErr := models.ParseOrgSettings(org.Settings); parseErr == nil && settings.MaxConcurrentRuns > 0 {
				return settings.MaxConcurrentRuns
			}
		}
	}
	return o.maxConcurrent
}

// continuationExemptFromQuota reports whether a continuation on session skips
// the org's max_concurrent_runs hold. Code-review sessions are exempt: their
// turns are admitted by the code review service's own sandbox capacity gate,
// and they stay counted by CountExecutingByOrg so ordinary runs still see the
// slots reviews occupy.
func continuationExemptFromQuota(session *models.Session) bool {
	return session != nil && session.Origin == models.SessionOriginCodeReview
}

// sessionHoldsExecutingSlot reports whether the session row already carries
// the executing-turn marker (running with BeginRuntime's deadlines installed;
// see SessionStore.CountExecutingByOrg). Such a session occupies one of the
// org's quota slots already, so a further turn on it (a thread turn, or a
// recovery re-entry after a worker loss) adds nothing to the count.
func sessionHoldsExecutingSlot(session *models.Session) bool {
	return session != nil && models.SessionStatus(session.Status) == models.SessionStatusRunning && session.RuntimeHardDeadlineAt != nil
}

// checkConcurrency verifies the org hasn't exceeded its concurrent run limit
// for a turn on session and returns the limit that was applied, so callers
// hand the same value to the runtime controller instead of re-reading org
// settings. The limit is compared against executing turns
// (SessionStore.CountExecutingByOrg), not running sessions, so a
// claimed-but-queued continuation never holds a slot. A session that already
// holds an executing slot is admitted without counting: it is the same slot,
// and counting siblings would let two sessions recovering after a worker
// loss hold each other at quota. Otherwise the session is left out of the
// count so a stale read of its own row cannot hold it either.
func (o *Orchestrator) checkConcurrency(ctx context.Context, session *models.Session) (int, error) {
	maxConcurrent := o.resolveMaxConcurrent(ctx, session.OrgID)
	if sessionHoldsExecutingSlot(session) {
		return maxConcurrent, nil
	}
	count, err := o.sessions.CountExecutingByOrg(ctx, session.OrgID, session.ID)
	if err != nil {
		return maxConcurrent, fmt.Errorf("count executing runs: %w", err)
	}
	if count >= maxConcurrent {
		return maxConcurrent, fmt.Errorf("%w: %d/%d runs active", ErrConcurrencyLimit, count, maxConcurrent)
	}
	return maxConcurrent, nil
}

// TranscriptWriteContext carries the durable execution identity shared by all
// transcript writers for one provider invocation.
type TranscriptWriteContext struct {
	ThreadID            *uuid.UUID
	TurnNumber          int
	ActivityPhaseID     *uuid.UUID
	ActivityPhase       *activityPhaseExecution
	FinalBoundaryReason models.ActivityPhaseBoundaryReason
}

// withTurn rescopes the context to a different turn. A phase belongs to exactly
// one turn, so the phase association is dropped when the turn actually changes:
// writers validate turn ownership and would otherwise reject the whole entry
// rather than just its association.
func (c TranscriptWriteContext) withTurn(turnNumber int) TranscriptWriteContext {
	if turnNumber != c.TurnNumber {
		c.ActivityPhaseID = nil
		c.ActivityPhase = nil
	}
	c.TurnNumber = turnNumber
	return c
}

// phaseAssociation returns the phase to persist alongside an entry written
// under this context. Phases are thread-scoped and session_activity_phases
// .thread_id is NOT NULL, so an unthreaded context carries no phase — every
// transcript writer goes through here so the invariant holds in one place.
func (c TranscriptWriteContext) phaseAssociation() *uuid.UUID {
	if c.ThreadID == nil {
		return nil
	}
	if c.ActivityPhase != nil {
		return c.ActivityPhase.phaseID()
	}
	return c.ActivityPhaseID
}

// forThread rescopes the context to the thread an entry actually resolved to.
// A phase is thread-scoped, so the phase association is dropped when the entry
// belongs to a different thread than the one the context was opened for —
// writers validate phase ownership and would otherwise reject the entry
// entirely rather than just its association.
func (c TranscriptWriteContext) forThread(threadID *uuid.UUID) TranscriptWriteContext {
	if threadID == nil || c.ThreadID == nil || *threadID != *c.ThreadID {
		c.ActivityPhaseID = nil
		c.ActivityPhase = nil
	}
	c.ThreadID = threadID
	return c
}

// streamLogs reads LogEntry values from the channel and persists them to the DB.
// It also normalizes structured or legacy human-input prompts into durable pause records.
func (o *Orchestrator) streamLogs(ctx context.Context, runID, orgID uuid.UUID, agentType models.AgentType, writeCtx TranscriptWriteContext, logCh <-chan LogEntry, tracker *runtimeProgressTracker) error {
	var firstErr error
	for entry := range logCh {
		if tracker != nil {
			if progressType, strength, toolID, ok := runtimeProgressFromLog(entry); ok {
				tracker.Record(progressType, strength, entry.Timestamp, toolID, runtimeToolSummaryFromLog(entry))
			}
		}
		effectiveThreadID := writeCtx.ThreadID
		if effectiveThreadID == nil {
			effectiveThreadID = entry.ThreadID
		}
		entryCtx := writeCtx.forThread(effectiveThreadID)

		var humanInputRecord *models.HumanInputRequest
		if entry.HumanInput != nil {
			var err error
			humanInputRecord, err = o.handleHumanInputRequest(ctx, runID, orgID, agentType, entryCtx, entry.HumanInput)
			if err != nil && firstErr == nil {
				firstErr = err
			}
		} else if entry.Level == "question" {
			req := humanInputRequestFromQuestionLog(entry)
			entry.HumanInput = &req
			entry.Level = "human_input"
			entry.Message = req.Body
			var err error
			humanInputRecord, err = o.handleHumanInputRequest(ctx, runID, orgID, agentType, entryCtx, &req)
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if humanInputRecord != nil {
			annotateHumanInputLogMetadata(&entry, humanInputRecord)
		}

		var metadata json.RawMessage
		if entry.Metadata != nil {
			var err error
			metadata, err = json.Marshal(entry.Metadata)
			if err != nil {
				o.logger.Warn().Err(err).Str("run_id", runID.String()).Msg("failed to marshal log entry metadata")
				metadata = nil
			}
		}

		// A human-input boundary closes the phase as it persists the request, so
		// the prompt's own log must stay attached to the phase it ended rather
		// than falling through to the now-cleared association.
		activityPhaseID := entryCtx.phaseAssociation()
		if humanInputRecord != nil && humanInputRecord.ActivityPhaseID != nil {
			activityPhaseID = humanInputRecord.ActivityPhaseID
		}
		log := &models.SessionLog{
			SessionID:       runID,
			OrgID:           orgID,
			ThreadID:        entryCtx.ThreadID,
			Level:           models.SessionLogLevel(entry.Level),
			Message:         entry.Message,
			Metadata:        metadata,
			TurnNumber:      entryCtx.TurnNumber,
			ActivityPhaseID: activityPhaseID,
		}
		if err := o.agentRunLogs.Create(ctx, log); err != nil {
			o.logger.Error().Err(err).Str("run_id", runID.String()).Msg("failed to persist log entry")
		}
	}
	return firstErr
}

func (o *Orchestrator) handleHumanInputRequest(
	ctx context.Context,
	sessionID, orgID uuid.UUID,
	agentType models.AgentType,
	writeCtx TranscriptWriteContext,
	req *HumanInputRequest,
) (*models.HumanInputRequest, error) {
	if req == nil {
		return nil, nil
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Agent needs input"
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		body = "The agent is waiting for human input."
	}

	if o.humanInputRequests == nil {
		return nil, errors.New("persist human input request: store is unavailable")
	}

	var created *models.HumanInputRequest
	{
		var providerRequestID *string
		if strings.TrimSpace(req.ProviderRequestID) != "" {
			value := strings.TrimSpace(req.ProviderRequestID)
			providerRequestID = &value
		}
		record := &models.HumanInputRequest{
			OrgID:             orgID,
			SessionID:         sessionID,
			ThreadID:          writeCtx.ThreadID,
			TurnNumber:        writeCtx.TurnNumber,
			ActivityPhaseID:   writeCtx.phaseAssociation(),
			AgentType:         agentType,
			ProviderRequestID: providerRequestID,
			Kind:              req.Kind,
			Status:            models.HumanInputRequestStatusPending,
			Title:             title,
			Body:              body,
			Context:           req.Context,
			BlocksPhase:       req.BlocksPhase,
			Choices:           req.Choices,
			ResponseSchema:    req.ResponseSchema,
			ProviderPayload:   req.ProviderPayload,
		}
		if record.Kind == "" {
			record.Kind = models.HumanInputRequestKindFreeText
		}
		reason := models.ActivityPhaseBoundaryHumanInput
		if record.Kind == models.HumanInputRequestKindToolApproval {
			reason = models.ActivityPhaseBoundaryApproval
		}
		var err error
		if record.ActivityPhaseID != nil && writeCtx.ActivityPhase != nil {
			err = writeCtx.ActivityPhase.persistHumanInputAndComplete(ctx, record, reason)
		} else {
			err = o.humanInputRequests.Create(ctx, record)
		}
		if err != nil {
			o.logger.Error().Err(err).Str("session_id", sessionID.String()).Msg("failed to create human input request")
			return nil, fmt.Errorf("persist human input request: %w", err)
		} else {
			created = record
		}
	}

	if o.agentRunQuestions != nil && legacyQuestionCompatible(req.Kind) {
		q := &models.SessionQuestion{
			SessionID:    sessionID,
			OrgID:        orgID,
			QuestionText: body,
			Status:       "pending",
			Context:      req.Context,
			BlocksPhase:  req.BlocksPhase,
		}
		for _, choice := range req.Choices {
			if choice.Label != "" {
				q.Options = append(q.Options, choice.Label)
			}
		}
		if err := o.agentRunQuestions.Create(ctx, q); err != nil {
			o.logger.Warn().Err(err).Str("session_id", sessionID.String()).Msg("failed to create compatibility session question")
		}
	}

	return created, nil
}

func humanInputRequestFromQuestionLog(entry LogEntry) HumanInputRequest {
	body := strings.TrimSpace(entry.Message)
	if body == "" {
		body = "The agent is waiting for human input."
	}
	title := metadataString(entry.Metadata, "title", "header")
	if title == "" {
		title = "Agent needs input"
	}
	var contextText *string
	if context := metadataString(entry.Metadata, "context"); context != "" {
		contextText = &context
	}
	var blocksPhase *string
	if phase := metadataString(entry.Metadata, "blocks_phase", "phase"); phase != "" {
		blocksPhase = &phase
	}
	choices := metadataChoices(entry.Metadata)
	var providerPayload json.RawMessage
	if entry.Metadata != nil {
		if raw, err := json.Marshal(entry.Metadata); err == nil {
			providerPayload = raw
		}
	}
	return HumanInputRequest{
		ProviderRequestID: metadataString(entry.Metadata, "provider_request_id", "request_id", "id"),
		Kind:              models.HumanInputRequestKindFreeText,
		Title:             title,
		Body:              body,
		Context:           contextText,
		BlocksPhase:       blocksPhase,
		Choices:           choices,
		ProviderPayload:   providerPayload,
	}
}

func annotateHumanInputLogMetadata(entry *LogEntry, req *models.HumanInputRequest) {
	if entry == nil || req == nil {
		return
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]interface{}{}
	}
	entry.Metadata["event"] = "session_human_input.created"
	entry.Metadata["human_input_request_id"] = req.ID.String()
	entry.Metadata["request_kind"] = string(req.Kind)
	entry.Metadata["status"] = string(req.Status)
	entry.Metadata["title"] = req.Title
	if req.ProviderRequestID != nil {
		entry.Metadata["provider_request_id"] = *req.ProviderRequestID
	}
}

func metadataString(metadata map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		value, ok := metadata[key]
		if !ok {
			continue
		}
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func metadataChoices(metadata map[string]interface{}) []models.HumanInputChoice {
	value, ok := metadata["options"]
	if !ok {
		value, ok = metadata["choices"]
	}
	if !ok {
		return nil
	}
	var raw []interface{}
	switch typed := value.(type) {
	case []interface{}:
		raw = typed
	case []string:
		raw = make([]interface{}, 0, len(typed))
		for _, option := range typed {
			raw = append(raw, option)
		}
	default:
		return nil
	}
	seen := map[string]int{}
	choices := make([]models.HumanInputChoice, 0, len(raw))
	for _, option := range raw {
		var label string
		var description string
		switch typed := option.(type) {
		case string:
			label = strings.TrimSpace(typed)
		case map[string]interface{}:
			label = firstMetadataOptionString(typed, "label", "title", "name", "value", "id")
			description = firstMetadataOptionString(typed, "description", "detail", "subtitle")
		}
		if label == "" {
			continue
		}
		id := humanInputChoiceID(label)
		if id == "" {
			id = "choice"
		}
		if seen[id] > 0 {
			seen[id]++
			id = fmt.Sprintf("%s-%d", id, seen[id])
		} else {
			seen[id] = 1
		}
		choices = append(choices, models.HumanInputChoice{
			ID:          id,
			Label:       label,
			Description: description,
		})
	}
	return choices
}

func firstMetadataOptionString(option map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := option[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func humanInputChoiceID(label string) string {
	label = strings.ToLower(strings.TrimSpace(label))
	var b strings.Builder
	lastDash := false
	for _, r := range label {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func legacyQuestionCompatible(kind models.HumanInputRequestKind) bool {
	switch kind {
	case "", models.HumanInputRequestKindFreeText, models.HumanInputRequestKindSingleChoice, models.HumanInputRequestKindMultiChoice:
		return true
	default:
		return false
	}
}

func humanInputAnswerFromRequest(req models.HumanInputRequest) *HumanInputAnswer {
	answer := &HumanInputAnswer{
		RequestID:     req.ID,
		Kind:          req.Kind,
		Status:        req.Status,
		AnswerText:    req.AnswerText,
		AnswerPayload: req.AnswerPayload,
		Choices:       req.Choices,
	}
	if req.ProviderRequestID != nil {
		answer.ProviderRequestID = *req.ProviderRequestID
	}
	var payload struct {
		SelectedChoiceIDs []string        `json:"selected_choice_ids"`
		AnswerPayload     json.RawMessage `json:"answer_payload"`
	}
	if len(req.AnswerPayload) > 0 && json.Unmarshal(req.AnswerPayload, &payload) == nil {
		answer.SelectedChoiceIDs = payload.SelectedChoiceIDs
		if len(payload.AnswerPayload) > 0 {
			answer.AnswerPayload = payload.AnswerPayload
		}
	} else if req.Status == models.HumanInputRequestStatusCancelled {
		answer.AnswerPayload = json.RawMessage(`{"decision":"deny","cancelled":true}`)
	}
	return answer
}

// failRun marks a run as failed and records the error.
func (o *Orchestrator) failRun(ctx context.Context, run *models.Session, errMsg string) {
	result := &models.SessionResult{
		Error: strPtr(errMsg),
	}
	o.failRunWithResult(ctx, run, result, errMsg)
}

func (o *Orchestrator) failRunWithResult(ctx context.Context, run *models.Session, result *models.SessionResult, errMsg string) {
	o.failRunWithResultAndActivityPhase(ctx, run, result, errMsg, nil)
}

func (o *Orchestrator) failRunWithResultAndActivityPhase(ctx context.Context, run *models.Session, result *models.SessionResult, errMsg string, activityExecution *activityPhaseExecution) {
	o.failRunWithResultAndPhaseTerminal(ctx, run, result, errMsg, activityExecution, models.ActivityPhaseStatusFailed, models.ActivityPhaseBoundaryError)
}

func (o *Orchestrator) failRunWithResultAndPhaseTerminal(ctx context.Context, run *models.Session, result *models.SessionResult, errMsg string, activityExecution *activityPhaseExecution, phaseStatus models.ActivityPhaseStatus, reason models.ActivityPhaseBoundaryReason) {
	if result == nil {
		result = &models.SessionResult{}
	}
	if result.Error == nil || strings.TrimSpace(*result.Error) == "" {
		result.Error = strPtr(errMsg)
	}
	// Drive the primary thread terminal before publishing the terminal session
	// status. The session SSE closes after its first terminal status event, so
	// every thread field needed by that payload must already be durable.
	// The frontend's "Agent is working…"
	// indicator is bound to the thread status, not the session status, so failing
	// only the session leaves the thread stuck at "running" — the UI keeps spinning
	// until the reaper sweeps it (~2.5h later). updatePrimaryThreadTerminal also
	// publishes a thread-runtime SSE event so any open page flips immediately.
	o.updatePrimaryThreadTerminal(ctx, run, models.ThreadStatusFailed, result, o.logger)
	var err error
	if automationTurn := automationTurnStateFromContext(ctx); automationTurn != nil && !automationTurn.ended {
		// Per-target turn: the failed status and the agent_failed marker
		// commit together; the activity phase closes separately.
		automationTurnResultDiff(automationTurn, result)
		agentSessionID := ""
		if run.AgentSessionID != nil {
			agentSessionID = *run.AgentSessionID
		}
		err = o.endAutomationAttempt(ctx, automationTurn, run, models.AutomationRunResultAgentFailed, agentSessionID, func(sessions SessionStore) error {
			return sessions.UpdateResult(ctx, run.OrgID, run.ID, models.SessionStatusFailed, result)
		})
		if err == nil {
			completeActivityPhaseDetached(activityExecution, phaseStatus, reason, o.logger)
		}
	} else if activityExecution != nil {
		err = activityExecution.persistSessionResultAndComplete(ctx, o.sessions, models.SessionStatusFailed, result, phaseStatus, reason)
	} else {
		err = o.sessions.UpdateResult(ctx, run.OrgID, run.ID, models.SessionStatusFailed, result)
	}
	if err != nil {
		o.logger.Error().Err(err).Str("run_id", run.ID.String()).Msg("failed to update run to failed")
		return
	}
	if run.ProjectTaskID != nil && o.projectTasks != nil {
		if err := o.projectTasks.OnSessionComplete(ctx, run, "failed"); err != nil {
			o.logger.Warn().Err(err).Str("run_id", run.ID.String()).Msg("failed to update project task on run failure")
		}
	}
	if run.AutomationRunID != nil && o.automationRuns != nil {
		if err := o.automationRuns.OnSessionComplete(ctx, run, "failed"); err != nil {
			o.logger.Warn().Err(err).Str("run_id", run.ID.String()).Msg("failed to update automation run on session failure")
		}
	}
	if o.automationGoalImprovements != nil {
		if err := o.automationGoalImprovements.OnSessionComplete(ctx, run, models.SessionStatusFailed); err != nil {
			o.logger.Warn().Err(err).Str("run_id", run.ID.String()).Msg("failed to update automation goal improvement on session failure")
		}
	}
	o.notifyPagerDutySessionComplete(ctx, run, models.SessionStatusFailed, errMsg)
	o.enqueueLinearMilestone(ctx, run, "failed")
}

// continueStopReason is the graceful-stop reason that governs a
// ContinueSession turn. A code review thread turn answers only to its own
// scope, so a sibling reviewer's stop does not affect it.
func (o *Orchestrator) continueStopReason(session *models.Session, threadID *uuid.UUID) StopReason {
	if o.cancels == nil {
		return StopReasonNone
	}
	if isCodeReviewThreadTurn(session, threadID) {
		return o.cancels.StopReasonScoped(session.ID, *threadID)
	}
	return o.cancels.StopReason(session.ID)
}

// fallbackStopRequested reports that a turn is being stopped: a stop recorded
// in the session registry, a durable session cancel request that has not
// reached this worker yet, a tab cancel delivered to the thread's run, or a tab
// cancel already stored on the thread that this worker's executor heartbeat has
// not observed yet. A start clears the stored tab mark, so a set mark belongs
// to the current turn.
//
// A cancel found here has not been delivered through the usual path, so
// onCancel delivers it to the executing run (cancelling its context with
// ErrUserCancelCause) and the turn settles as cancelled, with its workspace
// snapshot. A pending session cancel also goes to every scope of the session,
// as any session cancel does. A failed thread read only skips the fallback:
// ending the turn rate limited is safer than replaying a turn that may have
// been cancelled, but it is not reported as a cancel.
func (o *Orchestrator) fallbackStopRequested(ctx context.Context, orgID, sessionID uuid.UUID, threadID *uuid.UUID, sessionStop func() StopReason, onCancel func(), log zerolog.Logger) func() bool {
	return func() bool {
		if isUserCancelContext(ctx) {
			// A user cancel already reached this run's context.
			onCancel()
			return true
		}
		if reason := sessionStop(); reason != StopReasonNone {
			// A user cancel already reached the registry during its grace
			// period. Settle it as terminal like a cancel found below, so the
			// worker does not treat the stopped turn as a success.
			if reason == StopReasonUserCancel {
				onCancel()
			}
			return true
		}
		if o.honorPendingCancelRequest(ctx, orgID, sessionID, log) {
			onCancel()
			return true
		}
		if threadID == nil || *threadID == uuid.Nil {
			return false
		}
		if o.threadCancels.StopRequested(*threadID) {
			onCancel()
			return true
		}
		if o.sessionThreads == nil {
			return false
		}
		thread, err := o.sessionThreads.GetByID(ctx, orgID, *threadID)
		if err != nil {
			log.Warn().Err(err).Str("thread_id", threadID.String()).Msg("could not read tab cancellation before rate-limit fallback; not retrying")
			return true
		}
		if thread.CancelRequestedAt == nil && thread.Status != models.ThreadStatusCancelled {
			return false
		}
		onCancel()
		return true
	}
}

// fallbackRetryStopped reports that the turn is being stopped, so a rate-limit
// fallback must not replay it on another credential. A graceful stop records
// its reason before the execution context is cancelled, so both are checked.
func fallbackRetryStopped(execCtx context.Context, stopRequested func() bool) bool {
	// Run the stop check first even when the context is already cancelled:
	// it is what settles a user cancel as terminal for the worker.
	if stopRequested != nil && stopRequested() {
		return true
	}
	return execCtx.Err() != nil
}

func logFallbackRetryStopped(log zerolog.Logger, session *models.Session) {
	log.Info().
		Str("session_id", session.ID.String()).
		Str("agent_type", string(session.AgentType)).
		Msg("not retrying on a fallback credential: the turn is being stopped")
}

// reportThreadAgentSessionID hands a thread-scoped turn's own conversation ID
// back to the caller, which records it on the thread that ran.
func reportThreadAgentSessionID(opts *ContinueSessionOptions, result *AgentResult) {
	if opts == nil || opts.ResultAgentSessionID == nil {
		return
	}
	threadAgentSessionID := ""
	if result != nil {
		threadAgentSessionID = result.AgentSessionID
	}
	if threadAgentSessionID == "" && opts.ThreadAgentSessionID != nil {
		threadAgentSessionID = *opts.ThreadAgentSessionID
	}
	*opts.ResultAgentSessionID = threadAgentSessionID
}

func isCodeReviewThreadTurn(run *models.Session, threadID *uuid.UUID) bool {
	return run != nil && run.Origin == models.SessionOriginCodeReview && threadID != nil && *threadID != uuid.Nil
}

func (o *Orchestrator) failContinueSessionError(ctx context.Context, run *models.Session, opts *ContinueSessionOptions, cause error, log zerolog.Logger) error {
	if cause == nil {
		return nil
	}
	if opts != nil && opts.CodeReviewTurn != nil {
		return cause
	}
	var threadID *uuid.UUID
	if opts != nil {
		threadID = opts.ThreadID
	}
	handled, persistErr := o.failCodeReviewThreadTurn(ctx, run, threadID, &models.SessionResult{Error: strPtr(cause.Error())}, cause.Error(), nil, log)
	if persistErr != nil {
		return errors.Join(cause, persistErr)
	}
	if handled {
		return fmt.Errorf("%w: %w", ErrCodeReviewThreadFailed, cause)
	}
	o.failRun(ctx, run, cause.Error())
	return cause
}

// failCodeReviewThreadTurn records a terminal result for one reviewer or
// synthesis thread without changing the shared parent. The durable
// run_code_review controller, not an individual agent turn, decides whether
// the overall review is completed, degraded, or failed.
//
// The handled result is true for code-review thread turns even when the
// persistence write fails. Callers must propagate persistErr without wrapping
// it in ErrCodeReviewThreadFailed so the worker retries the write instead of
// dead-lettering a thread whose terminal result is not durable.
func (o *Orchestrator) failCodeReviewThreadTurn(ctx context.Context, run *models.Session, threadID *uuid.UUID, result *models.SessionResult, errMsg string, activityExecution *activityPhaseExecution, log zerolog.Logger) (handled bool, persistErr error) {
	if !isCodeReviewThreadTurn(run, threadID) {
		return false, nil
	}
	if result == nil {
		result = &models.SessionResult{}
	}
	if result.Error == nil || strings.TrimSpace(*result.Error) == "" {
		result.Error = strPtr(errMsg)
	}
	failureCtx, cancelFailure := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelFailure()
	if o.sessionThreads == nil {
		return true, errors.New("persist code review thread failure: session thread store is not configured")
	}
	if err := o.sessionThreads.UpdateResult(failureCtx, run.OrgID, *threadID, models.ThreadStatusFailed, result); err != nil {
		log.Error().Err(err).
			Str("session_id", run.ID.String()).
			Str("thread_id", threadID.String()).
			Msg("failed to persist code review thread failure")
		return true, fmt.Errorf("persist code review thread failure: %w", err)
	}
	completeActivityPhaseDetached(activityExecution, models.ActivityPhaseStatusFailed, models.ActivityPhaseBoundaryError, log)
	return true, nil
}

func (o *Orchestrator) failNonPrimaryThreadWithResult(ctx context.Context, run *models.Session, threadID *uuid.UUID, result *models.SessionResult, log zerolog.Logger) {
	if o.sessionThreads == nil || run == nil || threadID == nil || *threadID == uuid.Nil {
		return
	}
	if run.PrimaryThreadID != nil && *run.PrimaryThreadID == *threadID {
		return
	}
	if err := o.sessionThreads.UpdateResult(ctx, run.OrgID, *threadID, models.ThreadStatusFailed, result); err != nil {
		log.Warn().Err(err).
			Str("thread_id", threadID.String()).
			Msg("failed to update active thread terminal status")
	}
}

func (o *Orchestrator) notifyPagerDutySessionComplete(ctx context.Context, run *models.Session, status models.SessionStatus, summary string) {
	if o == nil || o.pagerDutyWritebacker == nil || run == nil {
		return
	}
	if err := o.pagerDutyWritebacker.OnSessionComplete(ctx, *run, status, summary); err != nil {
		o.logger.Warn().
			Err(err).
			Str("run_id", run.ID.String()).
			Msg("failed to write PagerDuty session completion status update")
	}
}

func pagerDutySessionCompletionSummary(run *models.Session) string {
	if run == nil {
		return ""
	}
	if run.ResultSummary != nil && strings.TrimSpace(*run.ResultSummary) != "" {
		return *run.ResultSummary
	}
	if run.Error != nil && strings.TrimSpace(*run.Error) != "" {
		return *run.Error
	}
	return ""
}

// enqueueLinearMilestone schedules a linear_milestone job for the terminal
// session lifecycle states ("failed", "ended_no_pr"). The Linear linker is
// the single owner of the attachment subtitle / rolling-comment / state
// transition writes for these events; the orchestrator only fires the
// signal. Best effort — a failed enqueue logs and moves on so terminal
// session bookkeeping isn't held hostage by Linear-side hiccups.
//
// Routes through linear.EnqueueMilestone so the queue/priority/dedupe-key
// shape stays consistent with the PR-event and no-changes paths.
func (o *Orchestrator) enqueueLinearMilestone(ctx context.Context, run *models.Session, event string) {
	if o == nil || run == nil {
		return
	}
	linear.EnqueueMilestone(ctx, o.jobs, o.logger, run.OrgID, run.ID, event, 0)
}

// failRunWithCategory marks a run as failed with a structured failure category,
// explanation, and next steps. Used for well-known failure modes (e.g. auth expiry)
// where we can provide actionable guidance in the UI.
func (o *Orchestrator) failRunWithCategory(ctx context.Context, run *models.Session, errMsg, category, explanation string, nextSteps []string) error {
	return o.failRunWithCategoryForThread(ctx, run, nil, errMsg, category, explanation, nextSteps)
}

// failRunWithCategoryForThread mirrors categorized failure metadata onto the
// exact executing thread in addition to the session's primary thread. Reviewer
// tabs are non-primary threads, so session-level failure bookkeeping alone does
// not give their per-tab UI enough information to explain the failure.
func (o *Orchestrator) failRunWithCategoryForThread(ctx context.Context, run *models.Session, threadID *uuid.UUID, errMsg, category, explanation string, nextSteps []string) error {
	return o.failRunWithCategoryForThreadAndActivityPhase(ctx, run, threadID, errMsg, category, explanation, nextSteps, nil)
}

func (o *Orchestrator) failRunWithCategoryForThreadAndActivityPhase(ctx context.Context, run *models.Session, threadID *uuid.UUID, errMsg, category, explanation string, nextSteps []string, activityExecution *activityPhaseExecution) error {
	result := &models.SessionResult{
		Error:               strPtr(errMsg),
		FailureExplanation:  strPtr(explanation),
		FailureCategory:     strPtr(category),
		FailureNextSteps:    append([]string(nil), nextSteps...),
		FailureRetryAdvised: true,
	}
	handled, persistErr := o.failCodeReviewThreadTurn(ctx, run, threadID, result, errMsg, activityExecution, o.logger)
	if persistErr != nil {
		return persistErr
	}
	if handled {
		return nil
	}
	// Persist the exact executing thread first. failRunWithResult then persists
	// the primary thread before atomically writing and publishing the fully
	// structured terminal session result.
	o.failNonPrimaryThreadWithResult(ctx, run, threadID, result, o.logger)
	o.failRunWithResultAndActivityPhase(ctx, run, result, errMsg, activityExecution)
	return nil
}

// failTimedOutSession handles the common bookkeeping for a session that hit
// its wall-clock deadline: structured failure persisted via
// failRunWithCategory (with FailureCategoryTimeout so no downstream text
// classifier is involved), and a canonical log line for Grafana alerts.
// Uses a fresh cleanup context because the caller's ctx has already
// expired. Pass turnNumber=0 for initial runs; any other value is treated
// as a continue-session turn and surfaced in the user-facing error text.
// underlyingErr is the error returned by the adapter/exec path (often
// context.DeadlineExceeded, sometimes a wrapped Docker/exec error) and is
// attached to the log event so on-call can tell at a glance whether the
// deadline tripped the adapter or something downstream.
// retryAdvised is hard-coded true inside failRunWithCategory; the default
// fits the "transient slowness" case and we accept the small false-positive
// rate where a session is structurally too large to ever fit.
func (o *Orchestrator) failTimedOutSession(ctx context.Context, run *models.Session, elapsed time.Duration, turnNumber int, underlyingErr error, log zerolog.Logger, activityExecution *activityPhaseExecution) {
	// Single canonical log per timeout: includes the canonical message that
	// SessionTimeoutBurst alerts key off, plus the platform-health fields
	// (agent_type, outcome, duration_ms) that the platform-health dashboard
	// uses. Emitting only one event keeps the alert and dashboard counts in
	// sync — a separate "agent run failed" event would double-count timeouts.
	event := log.Error().Err(underlyingErr).
		Str("agent_type", string(run.AgentType)).
		Str("outcome", "timeout").
		Float64("duration_ms", observability.DurationMillis(elapsed)).
		Dur("elapsed", elapsed)
	if turnNumber > 0 {
		event = event.Int("turn", turnNumber)
	}
	event.Msg(canonicalTimeoutLogMessage)

	// Detached from the expired deadline but keeping the context's values,
	// so a per-target turn's failure still ends its attempt with a marker.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cleanupCancel()

	// Sub-second elapsed almost always means the handler ctx was already
	// expired on entry (e.g. a retry picked up a job whose budget had
	// already been spent). Saying "after 0s" reads as a bug report; frame
	// it as "before the run could start" so the user-visible text matches
	// reality.
	elapsedDesc := fmt.Sprintf("after %s of execution", elapsed)
	if elapsed < time.Second {
		elapsedDesc = "before the run could meaningfully start (the context deadline had already passed when the orchestrator picked up the job)"
	}

	var errMsg, explanation string
	if turnNumber > 0 {
		errMsg = fmt.Sprintf("Session timed out %s on turn %d. Raise max_session_duration_seconds in org settings or break the remaining work into a shorter follow-up turn.", elapsedDesc, turnNumber)
		// Continue-session may still have a prior snapshot that is usable
		// for a follow-up — don't claim the session's state is gone.
		explanation = "This turn hit the configured wall-clock limit before the agent finished. Work done during this turn was not snapshotted, but the prior turn's snapshot (if any) is still available for a follow-up."
	} else {
		errMsg = fmt.Sprintf("Session timed out %s. Raise max_session_duration_seconds in org settings or split the task into smaller sub-tasks.", elapsedDesc)
		explanation = "The session hit its configured wall-clock limit before the agent could finish. Any work committed inside the sandbox during this run was discarded — no snapshot was taken."
	}
	if failErr := o.failRunWithCategoryForThreadAndActivityPhase(cleanupCtx, run, nil,
		errMsg,
		FailureCategoryTimeout,
		explanation,
		[]string{
			"Raise Max session duration on the Coding agents settings page if these runs legitimately need more time",
			"Split the task into smaller sub-tasks so each fits inside the limit",
			"Retry the session — transient slowness (LLM latency, git clone) may have pushed the run over the edge",
		},
		activityExecution,
	); failErr != nil {
		log.Error().Err(failErr).Msg("failed to persist timed-out session")
	}
	// failRun (via failRunWithCategory) terminalizes the primary thread.
}

// ensureCodexAuth injects Codex auth credentials into the sandbox. On failure
// it distinguishes three buckets:
//
//  1. Genuine auth invalidity (refresh-token revoked) — tagged at the source
//     via wrapCodexAuthInvalid in env.go and surfaced as codex_auth_expired
//     with a re-authenticate CTA. Permanent: marked failed inline since no
//     retry will help.
//  2. Sandbox/transport errors (Docker exec or file-write failure against a
//     container that's gone or a daemon that's hiccuping) — surfaced as
//     codex_auth_inject_failed with a retry CTA. Transient: deferred to the
//     dead-letter hook so the failure bookkeeping (status='failed' + Linear
//     "failed" milestone + user-visible assistant message) only fires when
//     retries are exhausted. Otherwise every retry would emit a stale Linear
//     "failed" ping and flicker session.status to "failed" mid-flight.
//  3. No credential configured — permanent, marked failed inline.
//
// It returns the resolved billing mode so downstream usage normalization can
// distinguish direct provider-reported USD from derived subscription credits.
func (o *Orchestrator) ensureCodexAuth(ctx context.Context, run *models.Session, threadID *uuid.UUID, sandbox *Sandbox, env map[string]string) (TokenBillingMode, error) {
	if lookupErr := o.executionCredentialLookupError(ctx, run, threadID, run.CurrentTurn+1, sandbox.credentialResolution); lookupErr != nil {
		return TokenBillingModeUnknown, lookupErr
	}
	// For Codex, OPENAI_API_KEY is only populated when AgentEnv resolved an
	// OpenAI API-key credential. Subscription-backed Codex auth uses auth.json
	// instead and does not inject OPENAI_API_KEY. That makes the env var itself
	// authoritative across both unified and legacy fallback resolution paths.
	if env["OPENAI_API_KEY"] != "" {
		return TokenBillingModeAPIKey, nil
	}

	var injected bool
	var err error
	if sandbox.credentialResolution != nil && o.env.codingCredentials != nil {
		injected, err = o.env.InjectCodexAuthForCredential(ctx, run.OrgID, sandbox, sandbox.credentialResolution.Credential)
	} else {
		injected, err = o.env.InjectCodexAuthForUser(ctx, run.OrgID, run.TriggeredByUserID, sandbox)
	}
	if err != nil {
		if errors.Is(err, ErrCodexAuthInvalid) {
			if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
				fmt.Sprintf("codex auth injection failed: %s", err),
				FailureCategoryCodexAuth,
				"Your ChatGPT authentication has expired or was revoked. Please re-authenticate to continue using Codex.",
				[]string{"Re-authenticate with ChatGPT from the session page to sign in again"},
			); failErr != nil {
				return TokenBillingModeUnknown, errors.Join(fmt.Errorf("codex auth injection: %w", err), failErr)
			}
			return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("codex auth injection: %w", err))
		}
		// Transient infra failure: defer the user-facing failure to the
		// dead-letter hook so retries don't churn session.status, emit
		// false Linear "failed" milestones, or flash a "failed" banner
		// in the UI that snaps back when a later attempt succeeds.
		o.registerSandboxInfraFailure(ctx, run,
			fmt.Sprintf("codex auth injection failed: %s", err),
			FailureCategoryCodexAuthInject,
			"Could not inject ChatGPT credentials into the sandbox because of an infrastructure error (Docker exec or file write failed). Your ChatGPT authentication itself is still valid — retry the session.",
			[]string{"Retry the session — the underlying sandbox error is usually transient", "If retries keep failing, check the worker logs for Docker errors"},
			"codex auth injection",
		)
		return TokenBillingModeUnknown, fmt.Errorf("codex auth injection: %w", err)
	}
	if !injected {
		if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
			"no credentials configured for codex: connect ChatGPT from the Overview page",
			FailureCategoryCodexAuth,
			"No ChatGPT credentials are configured. Please connect your ChatGPT account to use Codex.",
			[]string{"Re-authenticate with ChatGPT from the session page to sign in"},
		); failErr != nil {
			return TokenBillingModeUnknown, errors.Join(errors.New("no credentials for codex agent"), failErr)
		}
		return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("no credentials for codex agent"))
	}
	return TokenBillingModeSubscription, nil
}

func (o *Orchestrator) buildTokenUsageHint(
	ctx context.Context,
	agentType models.AgentType,
	orgID uuid.UUID,
	userID *uuid.UUID,
	env map[string]string,
	fallback TokenUsageHint,
	sandboxes ...*Sandbox,
) TokenUsageHint {
	hint := fallback
	hint.AgentType = agentType
	hint.EffectiveModel = o.effectiveAgentModel(ctx, orgID, agentType, env, fallback.EffectiveModel)
	hint.BillingMode = o.billingModeForAgent(ctx, agentType, orgID, userID, env, fallback.BillingMode, sandboxes...)
	return hint
}

func (o *Orchestrator) effectiveAgentModel(ctx context.Context, orgID uuid.UUID, agentType models.AgentType, env map[string]string, fallback string) string {
	if env == nil {
		env = map[string]string{}
	}
	switch agentType {
	case models.AgentTypePi:
		if env["PI_MODEL_CUSTOM"] != "" {
			return env["PI_MODEL_CUSTOM"]
		}
	case models.AgentTypeAmp:
		if env["AMP_MODE"] == "" {
			if fallback != "" {
				return fallback
			}
			return models.AmpModeSmart
		}
	}
	if envVar := models.ModelEnvVarForAgentType(agentType); envVar != "" && env[envVar] != "" {
		return env[envVar]
	}
	if o.env != nil {
		if agentConfig, ok := o.env.loadAgentConfig(ctx, orgID, agentType); ok {
			if envVar := models.ModelEnvVarForAgentType(agentType); envVar != "" {
				if cfg := agentConfig[string(agentType)]; cfg != nil && cfg[envVar] != "" {
					return cfg[envVar]
				}
			}
		}
	}
	return fallback
}

func (o *Orchestrator) billingModeForAgent(
	ctx context.Context,
	agentType models.AgentType,
	orgID uuid.UUID,
	userID *uuid.UUID,
	env map[string]string,
	fallback TokenBillingMode,
	sandboxes ...*Sandbox,
) TokenBillingMode {
	if fallback != "" && fallback != TokenBillingModeUnknown {
		return fallback
	}
	if len(sandboxes) > 0 && sandboxes[0] != nil && sandboxes[0].credentialResolution != nil {
		selection := sandboxes[0].credentialResolution.Credential
		if selection != nil {
			cfg, compatible := compatibleCodingProviderConfig(selection.Credential.Provider, selection.Credential.Config)
			if compatible && codingProviderConfigIsAPIKey(cfg) {
				return TokenBillingModeAPIKey
			}
			switch selection.Credential.Provider {
			case models.ProviderOpenAISubscription, models.ProviderAnthropicSubscription:
				return TokenBillingModeSubscription
			}
		}
	}
	switch agentType {
	case models.AgentTypeCodex:
		if env["OPENAI_API_KEY"] != "" {
			return TokenBillingModeAPIKey
		}
		return TokenBillingModeSubscription
	case models.AgentTypeClaudeCode:
		if o.unifiedCodingCredentialIsAPIKeyForSandbox(ctx, orgID, userID, models.ProviderAnthropic, firstSandbox(sandboxes)) {
			return TokenBillingModeAPIKey
		}
		if o.claudeCodeAuth != nil {
			active, err := o.claudeCodeAuth.HasActiveSubscription(ctx, orgID)
			if err == nil && active {
				return TokenBillingModeSubscription
			}
		}
		if env["ANTHROPIC_API_KEY"] != "" {
			return TokenBillingModeAPIKey
		}
		return TokenBillingModeUnknown
	case models.AgentTypeAmp, models.AgentTypePi, models.AgentTypeOpenCode:
		return TokenBillingModeAPIKey
	default:
		return TokenBillingModeUnknown
	}
}

// buildRunResult converts an AgentResult into the DB update struct.
func (o *Orchestrator) buildRunResult(ctx context.Context, run *models.Session, sandbox *Sandbox, result *AgentResult) *models.SessionResult {
	var tokenUsage []byte
	var modelUsed *string
	if HasPersistableTokenUsage(result.TokenUsage) {
		marshaled, err := json.Marshal(result.TokenUsage)
		if err != nil {
			o.logger.Warn().Err(err).Msg("failed to marshal token usage")
		} else {
			tokenUsage = marshaled
		}
	}
	if result.TokenUsage.NativeUsage != nil && result.TokenUsage.NativeUsage.Model != "" {
		modelUsed = strPtr(result.TokenUsage.NativeUsage.Model)
	}

	headSHA := o.captureCurrentHeadSHA(ctx, sandbox)
	workspaceDirty := o.captureWorkspaceDirty(ctx, sandbox)
	diff := o.resultDiffOrWorkspaceFallback(ctx, run, sandbox, result.Diff)
	bundleMeta := o.captureReviewBundle(ctx, run, sandbox, diff)

	sessionResult := &models.SessionResult{
		TokenUsage:         tokenUsage,
		ModelUsed:          modelUsed,
		ResultSummary:      strPtr(result.Summary),
		Diff:               strPtr(diff),
		Error:              strPtr(result.Error),
		DiffBaseCommitSHA:  run.BaseCommitSHA,
		DiffHeadCommitSHA:  headSHA,
		DiffWorkspaceDirty: workspaceDirty,
		DiffCollectedAt:    timePtr(time.Now().UTC()),
		DiffSource:         "turn_complete",
	}
	if bundleMeta.Key != "" {
		version := bundleMeta.Version
		sessionResult.ReviewBundleKey = &bundleMeta.Key
		sessionResult.ReviewBundleVersion = &version
		sessionResult.ReviewBundleCompressedBytes = bundleMeta.CompressedBytes
		sessionResult.ReviewBundleUncompressedBytes = bundleMeta.UncompressedBytes
		sessionResult.ReviewBundleFileCount = bundleMeta.FileCount
		sessionResult.ReviewBundleSkippedCount = bundleMeta.SkippedCount
		sessionResult.ReviewBundleTruncated = bundleMeta.Truncated
	}
	return sessionResult
}

func (o *Orchestrator) captureReviewBundle(ctx context.Context, run *models.Session, sandbox *Sandbox, diff string) reviewbundle.Metadata {
	if o == nil || o.snapshots == nil || o.provider == nil || run == nil || sandbox == nil || strings.TrimSpace(diff) == "" {
		return reviewbundle.Metadata{}
	}
	if run.BaseCommitSHA == nil || strings.TrimSpace(*run.BaseCommitSHA) == "" {
		return reviewbundle.Metadata{}
	}
	meta, err := reviewbundle.Capture(ctx, o.snapshots, func(execCtx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
		return o.provider.Exec(execCtx, sandbox, cmd, stdout, stderr)
	}, run.OrgID, run.ID, diff, reviewbundle.Options{})
	if err != nil {
		o.logger.Warn().
			Err(err).
			Str("session_id", run.ID.String()).
			Msg("failed to capture review bundle")
		return reviewbundle.Metadata{}
	}
	return meta
}

func (o *Orchestrator) cleanupReviewBundle(ctx context.Context, result *models.SessionResult, log zerolog.Logger) {
	if o == nil || o.snapshots == nil || result == nil || result.ReviewBundleKey == nil || *result.ReviewBundleKey == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := o.snapshots.Delete(cleanupCtx, *result.ReviewBundleKey); err != nil && !errors.Is(err, storage.ErrSnapshotNotFound) {
		log.Warn().
			Err(err).
			Str("review_bundle_key", *result.ReviewBundleKey).
			Msg("failed to delete orphaned review bundle after result persistence failure")
	}
}

func (o *Orchestrator) resultDiffOrWorkspaceFallback(ctx context.Context, run *models.Session, sandbox *Sandbox, resultDiff string) string {
	if strings.TrimSpace(resultDiff) != "" || run == nil {
		return resultDiff
	}
	baseCommitSHA := derefString(run.BaseCommitSHA)
	if baseCommitSHA == "" {
		return resultDiff
	}
	targetBranch := derefString(run.TargetBranch)
	if run.Origin == models.SessionOriginCodeReview {
		// Match the adapter's pinned-head comparison when it returns no diff.
		targetBranch = ""
	}
	diff, err := o.collectWorkspaceDiff(ctx, sandbox, baseCommitSHA, targetBranch)
	if err != nil {
		if !errors.Is(err, errNoBaseCommitSHA) {
			o.logger.Warn().
				Err(err).
				Str("session_id", run.ID.String()).
				Str("base_commit_sha", baseCommitSHA).
				Str("target_branch", targetBranch).
				Msg("failed to recompute workspace diff after empty agent result diff")
		}
		return resultDiff
	}
	return diff
}

func (o *Orchestrator) captureCurrentHeadSHA(ctx context.Context, sandbox *Sandbox) *string {
	if sandbox == nil {
		return nil
	}
	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, "git rev-parse HEAD", &stdout, &stderr)
	if err != nil {
		o.logger.Warn().Err(err).Msg("failed to capture current head sha")
		return nil
	}
	if exitCode != 0 {
		o.logger.Warn().Int("exit_code", exitCode).Str("stderr", stderr.String()).Msg("failed to capture current head sha")
		return nil
	}
	headSHA := strings.TrimSpace(stdout.String())
	if headSHA == "" {
		return nil
	}
	return &headSHA
}

func (o *Orchestrator) captureWorkspaceDirty(ctx context.Context, sandbox *Sandbox) bool {
	if sandbox == nil {
		return false
	}
	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, "git status --porcelain --untracked-files=all -- .", &stdout, &stderr)
	if err != nil {
		o.logger.Warn().Err(err).Msg("failed to capture workspace dirty state")
		return false
	}
	if exitCode != 0 {
		o.logger.Warn().Int("exit_code", exitCode).Str("stderr", stderr.String()).Msg("failed to capture workspace dirty state")
		return false
	}
	return strings.TrimSpace(stdout.String()) != ""
}

func (o *Orchestrator) captureBaseCommitSHA(ctx context.Context, sandbox *Sandbox) (string, error) {
	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, "git rev-parse HEAD", &stdout, &stderr)
	if err != nil {
		return "", fmt.Errorf("capture base commit sha: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("capture base commit sha: exit=%d stderr=%s", exitCode, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (o *Orchestrator) checkoutEvalBaseCommit(ctx context.Context, sandbox *Sandbox, baseCommitSHA string) error {
	baseCommitSHA = strings.TrimSpace(baseCommitSHA)
	if baseCommitSHA == "" {
		return fmt.Errorf("base commit sha is required")
	}
	escapedSHA := shellEscapeSingleQuote(baseCommitSHA)
	ensureCmd := fmt.Sprintf("git cat-file -e '%s^{commit}' || git fetch --depth=1 origin '%s'", escapedSHA, escapedSHA)
	var ensureErr bytes.Buffer
	if exitCode, execErr := o.provider.Exec(ctx, sandbox, ensureCmd, io.Discard, &ensureErr); execErr != nil {
		return fmt.Errorf("ensure base commit: %w", execErr)
	} else if exitCode != 0 {
		return fmt.Errorf("ensure base commit: exit=%d stderr=%s", exitCode, ensureErr.String())
	}
	checkoutCmd := fmt.Sprintf("git checkout --detach '%s'", escapedSHA)
	var checkoutErr bytes.Buffer
	if exitCode, execErr := o.provider.Exec(ctx, sandbox, checkoutCmd, io.Discard, &checkoutErr); execErr != nil {
		return fmt.Errorf("checkout base commit: %w", execErr)
	} else if exitCode != 0 {
		return fmt.Errorf("checkout base commit: exit=%d stderr=%s", exitCode, checkoutErr.String())
	}
	return nil
}

func evalConfigRefFromSession(session *models.Session) string {
	if session == nil || len(session.InputManifest) == 0 {
		return ""
	}
	var manifest struct {
		ConfigRef string `json:"config_ref"`
	}
	if err := json.Unmarshal(session.InputManifest, &manifest); err != nil {
		return ""
	}
	return strings.TrimSpace(manifest.ConfigRef)
}

func (o *Orchestrator) applyEvalConfigOverlay(ctx context.Context, sandbox *Sandbox, configRef string) error {
	configRef = strings.TrimSpace(configRef)
	if configRef == "" {
		return nil
	}
	escapedRef := shellEscapeSingleQuote(configRef)
	cmd := fmt.Sprintf(`set -eu
if ! git cat-file -e '%s^{commit}' 2>/dev/null; then
  git fetch --depth=1 origin '%s'
fi
for path in AGENTS.md CLAUDE.md .claude .143 .codex; do
  if git cat-file -e '%s:'"$path" 2>/dev/null; then
    git checkout '%s' -- "$path"
  fi
done`, escapedRef, escapedRef, escapedRef, escapedRef)
	var stderr bytes.Buffer
	if exitCode, execErr := o.provider.Exec(ctx, sandbox, cmd, io.Discard, &stderr); execErr != nil {
		return fmt.Errorf("apply config overlay: %w", execErr)
	} else if exitCode != 0 {
		return fmt.Errorf("apply config overlay: exit=%d stderr=%s", exitCode, stderr.String())
	}
	return nil
}

// enqueueJob is a helper that enqueues a job and logs errors without failing the caller.
func (o *Orchestrator) enqueueJob(ctx context.Context, orgID uuid.UUID, queue, jobType string, payload map[string]interface{}) {
	_, err := o.jobs.Enqueue(ctx, orgID, queue, jobType, payload, 0, nil)
	if err != nil {
		o.logger.Error().Err(err).
			Str("job_type", jobType).
			Msg("failed to enqueue follow-up job")
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// injectClaudeCodeAuth writes a ~/.claude/.credentials.json file into the
// sandbox if an active Claude Code subscription exists for this org. The
// Claude Code CLI prefers the credentials file over ANTHROPIC_API_KEY env
// vars, so when a subscription is present the file path wins even though
// resolveAgentEnv still sets ANTHROPIC_API_KEY as a fallback. Returns the
// injection result plus the Claude subscription account type when the file was
// written, false when no subscription exists so the API-key fallback should be
// used, or an error on failure.
//
// Credentials file schema: the shape (claudeAiOauth.{accessToken,
// refreshToken, expiresAt, scopes, subscriptionType, rateLimitTier}) mirrors
// what the Claude Code CLI writes itself when a user runs `claude login`.
// expiresAt is milliseconds-since-epoch. Scopes is the array form the CLI
// uses; we translate from the space-separated `scope` response string when
// the tokens are issued. If Anthropic ever changes this format, update this
// marshal block and the AnthropicSubscription struct together.
func (o *Orchestrator) injectClaudeCodeAuth(ctx context.Context, orgID uuid.UUID, userID *uuid.UUID, sandbox *Sandbox) (bool, string, error) {
	if o.claudeCodeAuth == nil || (sandbox.credentialResolution != nil && o.env != nil && o.env.codingCredentials != nil) {
		return false, "", nil
	}

	sub, credID, err := o.claudeCodeAuth.GetValidToken(ctx, orgID)
	if err != nil {
		return false, "", fmt.Errorf("get claude code subscription token: %w", err)
	}
	if sub == nil {
		return false, "", nil
	}
	if credID != nil && o.env != nil {
		o.env.recordCredentialPick(orgID, userID, models.ProviderAnthropic, models.DecryptedCodingCredential{
			ID:       *credID,
			OrgID:    orgID,
			Provider: models.ProviderAnthropicSubscription,
			Status:   models.CodingCredentialStatusActive,
			Config:   models.FromAnthropicSubscription(*sub),
		})
	}

	injected, err := o.writeClaudeCodeAuth(ctx, orgID, sandbox, *sub)
	return injected, sub.AccountType, err
}

func (o *Orchestrator) writeClaudeCodeAuth(ctx context.Context, orgID uuid.UUID, sandbox *Sandbox, sub models.AnthropicSubscription) (bool, error) {
	oauthPayload := map[string]interface{}{
		"accessToken":  sub.AccessToken,
		"refreshToken": sub.RefreshToken,
		"expiresAt":    sub.ExpiresAt.UnixMilli(),
	}
	if len(sub.Scopes) > 0 {
		oauthPayload["scopes"] = sub.Scopes
	}
	if sub.AccountType != "" {
		oauthPayload["subscriptionType"] = sub.AccountType
	}
	if sub.RateLimitTier != "" {
		oauthPayload["rateLimitTier"] = sub.RateLimitTier
	}
	credsJSON, err := json.Marshal(map[string]interface{}{"claudeAiOauth": oauthPayload})
	if err != nil {
		return false, fmt.Errorf("marshal claude credentials: %w", err)
	}

	authDir := path.Join(sandbox.HomeDir, ".claude")
	credsPath := authDir + "/.credentials.json"

	// Single-quote each path defensively even though HomeDir is orchestrator-
	// controlled today; a future refactor could start threading user input
	// through HomeDir and we don't want a silent shell-injection footgun.
	// We combine mkdir + pre-create-with-0600 into one Exec so there is no
	// window where the credentials file exists at the shell's default umask
	// (typically 0644) before being locked down. `install -m 600 /dev/null`
	// creates an empty file with mode 0600 atomically; the subsequent
	// WriteFile uses POSIX `>` truncation, which preserves the existing
	// file's mode rather than re-applying the umask.
	prepCmd := fmt.Sprintf(
		"mkdir -p '%s' && install -m 600 /dev/null '%s'",
		shellEscapeSingleQuote(authDir),
		shellEscapeSingleQuote(credsPath),
	)

	var prepOut, prepErr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, prepCmd, &prepOut, &prepErr)
	if err != nil {
		return false, fmt.Errorf("prepare claude credentials file: %w", err)
	}
	if exitCode != 0 {
		return false, fmt.Errorf("prepare claude credentials file: exited with code %d: %s", exitCode, prepErr.String())
	}

	if err := o.provider.WriteFile(ctx, sandbox, credsPath, credsJSON); err != nil {
		return false, fmt.Errorf("write claude credentials: %w", err)
	}

	o.logger.Debug().
		Str("org_id", orgID.String()).
		Msg("injected claude subscription credentials into sandbox")

	return true, nil
}

// harvestExecutedClaudeCodeCredentials runs before the next attempt can alter
// auth files, and only after this credential's CLI has actually executed.
func (o *Orchestrator) harvestExecutedClaudeCodeCredentials(ctx context.Context, session *models.Session, sandbox *Sandbox, billingMode TokenBillingMode, log zerolog.Logger) {
	if _, harvestErr := o.harvestClaudeCodeCredentials(ctx, session, sandbox, billingMode, log); harvestErr != nil {
		log.Warn().
			Err(harvestErr).
			Str("session_id", session.ID.String()).
			Msg("failed to harvest Claude Code OAuth credentials from sandbox")
	}
}

func (o *Orchestrator) harvestClaudeCodeCredentials(ctx context.Context, session *models.Session, sandbox *Sandbox, billingMode TokenBillingMode, log zerolog.Logger) (bool, error) {
	if o == nil || session == nil || sandbox == nil {
		return false, nil
	}
	if session.AgentType != models.AgentTypeClaudeCode || billingMode != TokenBillingModeSubscription {
		return false, nil
	}
	if o.env == nil || o.provider == nil || o.claudeCodeAuth == nil {
		return false, nil
	}
	store, ok := o.claudeCodeAuth.(ClaudeCodeAuthTokenStore)
	if !ok {
		return false, nil
	}

	var credentialID uuid.UUID
	var credential *models.DecryptedCodingCredential
	if sandbox.credentialResolution != nil && o.env.codingCredentials != nil {
		selection := sandbox.credentialResolution.Credential
		if selection == nil {
			return false, nil
		}
		credentialID = selection.Credential.ID
		credential = &selection.Credential
	} else {
		rec, found := o.env.lookupRecentPickRecord(session.OrgID, session.TriggeredByUserID, models.ProviderAnthropic)
		if !found {
			return false, nil
		}
		credentialID = rec.credID
		credential = rec.credential
	}
	if credentialID == uuid.Nil {
		return false, nil
	}

	scope := models.Scope{OrgID: session.OrgID}
	var existing *models.AnthropicSubscription
	if credential != nil {
		if credential.Provider != models.ProviderAnthropicSubscription {
			return false, nil
		}
		scope = credential.Scope()
		if cfg, ok := credential.Config.(models.AnthropicSubscriptionConfig); ok {
			if cfg.IsSetupToken() {
				return false, nil
			}
			existing = &models.AnthropicSubscription{
				AccessToken:   cfg.AccessToken,
				RefreshToken:  cfg.RefreshToken,
				ExpiresAt:     cfg.ExpiresAt,
				AccountType:   cfg.AccountType,
				RateLimitTier: cfg.RateLimitTier,
				Scopes:        cfg.Scopes,
			}
		}
	}

	credsPath := path.Join(sandbox.HomeDir, ".claude", ".credentials.json")
	raw, err := o.provider.ReadFile(ctx, sandbox, credsPath)
	if err != nil {
		if isSandboxFileMissing(err) {
			return false, nil
		}
		return false, fmt.Errorf("read claude credentials: %w", err)
	}

	sub, err := parseClaudeCodeCredentialsFile(raw, existing)
	if err != nil {
		return false, err
	}
	if existing != nil && !anthropicSubscriptionChanged(*existing, sub) {
		return false, nil
	}
	stored, err := store.StoreTokenByID(ctx, scope, credentialID, sub)
	if err != nil {
		return false, fmt.Errorf("store harvested claude credentials: %w", err)
	}
	if !stored {
		return false, nil
	}

	scopeKind := "org"
	if scope.IsPersonal() {
		scopeKind = "personal"
	}
	log.Info().
		Str("cred_id", credentialID.String()).
		Str("scope", scopeKind).
		Msg("harvested refreshed Claude Code OAuth token from sandbox")
	return true, nil
}

func parseClaudeCodeCredentialsFile(raw []byte, existing *models.AnthropicSubscription) (models.AnthropicSubscription, error) {
	var payload struct {
		ClaudeAiOAuth struct {
			AccessToken      string   `json:"accessToken"`
			RefreshToken     string   `json:"refreshToken"`
			ExpiresAt        int64    `json:"expiresAt"`
			Scopes           []string `json:"scopes"`
			SubscriptionType string   `json:"subscriptionType"`
			RateLimitTier    string   `json:"rateLimitTier"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return models.AnthropicSubscription{}, fmt.Errorf("parse claude credentials: %w", err)
	}

	oauth := payload.ClaudeAiOAuth
	if oauth.AccessToken == "" {
		return models.AnthropicSubscription{}, errors.New("sandbox Claude credentials missing access token")
	}
	if oauth.RefreshToken == "" {
		if existing == nil || existing.RefreshToken == "" {
			return models.AnthropicSubscription{}, errors.New("sandbox Claude credentials missing refresh token")
		}
		oauth.RefreshToken = existing.RefreshToken
	}
	if oauth.ExpiresAt <= 0 {
		return models.AnthropicSubscription{}, errors.New("sandbox Claude credentials missing expiration")
	}

	sub := models.AnthropicSubscription{
		AccessToken:   oauth.AccessToken,
		RefreshToken:  oauth.RefreshToken,
		ExpiresAt:     time.UnixMilli(oauth.ExpiresAt),
		AccountType:   oauth.SubscriptionType,
		RateLimitTier: oauth.RateLimitTier,
		Scopes:        oauth.Scopes,
	}
	if existing != nil {
		if sub.AccountType == "" {
			sub.AccountType = existing.AccountType
		}
		if sub.RateLimitTier == "" {
			sub.RateLimitTier = existing.RateLimitTier
		}
		if len(sub.Scopes) == 0 {
			sub.Scopes = existing.Scopes
		}
	}
	if sub.IsExpired() {
		return models.AnthropicSubscription{}, errors.New("sandbox Claude credentials are expired")
	}
	if time.Until(sub.ExpiresAt) > maxClaudeCodeHarvestedTokenLifetime {
		return models.AnthropicSubscription{}, errors.New("sandbox Claude credentials expiration is implausibly far in the future")
	}
	if existing != nil && anthropicSubscriptionChanged(*existing, sub) && !sub.ExpiresAt.After(existing.ExpiresAt) {
		return models.AnthropicSubscription{}, errors.New("sandbox Claude credentials changed without a later expiration")
	}
	return sub, nil
}

func anthropicSubscriptionChanged(existing, next models.AnthropicSubscription) bool {
	if existing.AccessToken != next.AccessToken ||
		existing.RefreshToken != next.RefreshToken ||
		existing.ExpiresAt.UnixMilli() != next.ExpiresAt.UnixMilli() ||
		existing.AccountType != next.AccountType ||
		existing.RateLimitTier != next.RateLimitTier {
		return true
	}
	if len(existing.Scopes) != len(next.Scopes) {
		return true
	}
	for i := range existing.Scopes {
		if existing.Scopes[i] != next.Scopes[i] {
			return true
		}
	}
	return false
}

func (o *Orchestrator) injectUnifiedClaudeCodeAuth(ctx context.Context, orgID uuid.UUID, userID *uuid.UUID, sandbox *Sandbox, env map[string]string) (bool, string, error) {
	if o.env == nil || o.env.codingCredentials == nil {
		return false, "", nil
	}

	if sandbox.credentialResolution != nil {
		if selection := sandbox.credentialResolution.Credential; selection != nil {
			return o.injectPickedUnifiedClaudeCodeAuth(ctx, orgID, sandbox, env, selection.Credential)
		}
		return false, "", nil
	}

	if picked, ok := o.env.lookupRecentCredential(orgID, userID, models.ProviderAnthropic); ok {
		return o.injectPickedUnifiedClaudeCodeAuth(ctx, orgID, sandbox, env, picked)
	}

	_, picked, handled := o.env.pickFromCodingProviderSet(ctx, orgID, userID, models.ProviderAnthropic, []models.ProviderName{
		models.ProviderAnthropic,
		models.ProviderAnthropicSubscription,
	})
	if !handled || picked == nil {
		return false, "", nil
	}
	return o.injectPickedUnifiedClaudeCodeAuth(ctx, orgID, sandbox, env, *picked)
}

func (o *Orchestrator) injectPickedUnifiedClaudeCodeAuth(ctx context.Context, orgID uuid.UUID, sandbox *Sandbox, env map[string]string, picked models.DecryptedCodingCredential) (bool, string, error) {
	if picked.Provider != models.ProviderAnthropicSubscription {
		return false, "", nil
	}
	cfg, ok := picked.Config.(models.AnthropicSubscriptionConfig)
	if !ok {
		return false, "", nil
	}
	if cfg.IsSetupToken() {
		if cfg.OAuthToken == "" || cfg.IsExpired() {
			return false, "", nil
		}
		if env == nil {
			return false, "", fmt.Errorf("sandbox env is required for Claude Code setup-token auth")
		}
		if err := o.removeClaudeCodeCredentialsFile(ctx, sandbox); err != nil {
			return false, "", err
		}
		env["CLAUDE_CODE_OAUTH_TOKEN"] = cfg.OAuthToken
		delete(env, "ANTHROPIC_API_KEY")
		delete(env, "ANTHROPIC_AUTH_TOKEN")
		o.logger.Debug().
			Str("org_id", orgID.String()).
			Msg("injected claude setup-token auth into sandbox env")
		return true, cfg.AccountType, nil
	}
	if cfg.AccessToken == "" || cfg.RefreshToken == "" {
		return false, "", nil
	}
	sub := models.AnthropicSubscription{
		AccessToken:   cfg.AccessToken,
		RefreshToken:  cfg.RefreshToken,
		ExpiresAt:     cfg.ExpiresAt,
		AccountType:   cfg.AccountType,
		RateLimitTier: cfg.RateLimitTier,
		Scopes:        cfg.Scopes,
	}
	if sub.NeedsRefresh(codexSubscriptionRefreshWindow) {
		refresher, ok := o.claudeCodeAuth.(ClaudeCodeAuthRefresher)
		if ok {
			// Build scope from the picked row's UserID. Personal credentials
			// (UserID != nil) require their scope on the lookup; passing
			// org scope would miss them in coding_credentials and surface
			// as "credential not found".
			scope := models.Scope{OrgID: orgID, UserID: picked.UserID}
			refreshed, err := refresher.RefreshTokenByID(ctx, scope, picked.ID)
			if err == nil && refreshed != nil {
				sub = *refreshed
			} else if sub.IsExpired() {
				if err != nil {
					return false, "", fmt.Errorf("refresh unified claude subscription %s: %w", picked.ID, err)
				}
				return false, "", fmt.Errorf("refresh unified claude subscription %s returned no token", picked.ID)
			} else if err != nil {
				o.logger.Warn().
					Err(err).
					Str("cred_id", picked.ID.String()).
					Msg("unified claude subscription refresh failed; using cached token")
			}
		} else if sub.IsExpired() {
			return false, "", fmt.Errorf("unified claude subscription %s is expired and no refresh provider is configured", picked.ID)
		}
	}
	injected, err := o.writeClaudeCodeAuth(ctx, orgID, sandbox, sub)
	return injected, sub.AccountType, err
}

// ensureClaudeCodeAuth guarantees that the Claude Code agent has at least one
// credential path available in the sandbox. When the unified resolver selected
// an API key, that key wins; otherwise subscription file injection is preferred
// over the legacy ANTHROPIC_API_KEY fallback. The run only fails when neither
// path is configured.
func (o *Orchestrator) ensureClaudeCodeAuth(ctx context.Context, run *models.Session, threadID *uuid.UUID, sandbox *Sandbox, env map[string]string) (TokenBillingMode, error) {
	if lookupErr := o.executionCredentialLookupError(ctx, run, threadID, run.CurrentTurn+1, sandbox.credentialResolution); lookupErr != nil {
		return TokenBillingModeUnknown, lookupErr
	}
	claudeCodeVersion := o.detectClaudeCodeVersion(ctx, sandbox)
	model := env[models.ModelEnvVarForAgentType(models.AgentTypeClaudeCode)]
	if env["ANTHROPIC_API_KEY"] != "" && o.unifiedCodingCredentialIsAPIKeyForSandbox(ctx, run.OrgID, run.TriggeredByUserID, models.ProviderAnthropic, sandbox) {
		// prepareClaudeCodeAPIKeyFallback also removes any stale
		// ~/.claude/.credentials.json left behind by a previous
		// subscription-billed turn on a reused container — the CLI prefers
		// the credentials file over the env var, so leaving it in place
		// would silently bill a revoked/stale subscription token.
		if fallbackErr := o.prepareClaudeCodeAPIKeyFallback(ctx, run, sandbox, env); fallbackErr != nil {
			if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
				fmt.Sprintf("claude API-key auth could not be prepared: %s", fallbackErr),
				FailureCategoryClaudeCodeAuth,
				"The Anthropic API key is configured, but the sandbox could not be prepared to use it because stale Claude credentials could not be cleared.",
				[]string{"Retry the session after verifying sandbox access"},
			); failErr != nil {
				return TokenBillingModeUnknown, errors.Join(fmt.Errorf("prepare claude code API-key auth: %w", fallbackErr), failErr)
			}
			return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("prepare claude code API-key auth: %w", fallbackErr))
		}
		return TokenBillingModeAPIKey, nil
	}

	injected, accountType, err := o.injectUnifiedClaudeCodeAuth(ctx, run.OrgID, run.TriggeredByUserID, sandbox, env)
	if err != nil {
		if fallbackErr := o.prepareClaudeCodeAPIKeyFallback(ctx, run, sandbox, env); fallbackErr == nil {
			o.logger.Warn().
				Err(err).
				Str("org_id", run.OrgID.String()).
				Str("session_id", run.ID.String()).
				Msg("unified claude subscription injection failed; continuing with Anthropic API-key fallback")
			return TokenBillingModeAPIKey, nil
		}
		if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
			fmt.Sprintf("unified claude subscription injection failed: %s", err),
			FailureCategoryClaudeCodeAuth,
			"Your Claude subscription token could not be injected into the sandbox. The token may have been revoked or the refresh failed.",
			[]string{"Reconnect your Claude subscription from Account settings"},
		); failErr != nil {
			return TokenBillingModeUnknown, errors.Join(fmt.Errorf("unified claude code auth injection: %w", err), failErr)
		}
		return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("unified claude code auth injection: %w", err))
	}
	if injected {
		setClaudeCodePermissionMode(sandbox, claudeCodePermissionModeForAuth(TokenBillingModeSubscription, accountType, model, claudeCodeVersion))
		return TokenBillingModeSubscription, nil
	}

	injected, accountType, err = o.injectClaudeCodeAuth(ctx, run.OrgID, run.TriggeredByUserID, sandbox)
	if err != nil {
		if fallbackErr := o.prepareClaudeCodeAPIKeyFallback(ctx, run, sandbox, env); fallbackErr == nil {
			o.logger.Warn().
				Err(err).
				Str("org_id", run.OrgID.String()).
				Str("session_id", run.ID.String()).
				Msg("claude subscription injection failed; continuing with Anthropic API-key fallback")
			return TokenBillingModeAPIKey, nil
		} else if !errors.Is(fallbackErr, errClaudeCodeFallbackUnavailable) {
			if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
				fmt.Sprintf("claude subscription injection failed and API-key fallback could not be prepared: %s", fallbackErr),
				FailureCategoryClaudeCodeAuth,
				"Your Claude subscription token could not be injected, and the sandbox could not be prepared to use the Anthropic API key fallback.",
				[]string{"Retry the session after reconnecting your Claude subscription or verifying Anthropic credentials"},
			); failErr != nil {
				return TokenBillingModeUnknown, errors.Join(fmt.Errorf("prepare claude code API-key fallback: %w", fallbackErr), failErr)
			}
			return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("prepare claude code API-key fallback: %w", fallbackErr))
		}
		if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
			fmt.Sprintf("claude subscription injection failed: %s", err),
			FailureCategoryClaudeCodeAuth,
			"Your Claude subscription token could not be injected into the sandbox. The token may have been revoked or the refresh failed.",
			[]string{"Reconnect your Claude subscription from Account settings"},
		); failErr != nil {
			return TokenBillingModeUnknown, errors.Join(fmt.Errorf("claude code auth injection: %w", err), failErr)
		}
		return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("claude code auth injection: %w", err))
	}
	if injected {
		setClaudeCodePermissionMode(sandbox, claudeCodePermissionModeForAuth(TokenBillingModeSubscription, accountType, model, claudeCodeVersion))
		return TokenBillingModeSubscription, nil
	}

	// No subscription — check for an Anthropic API-key fallback. The env var
	// was already baked into sandboxCfg.Env by resolveAgentEnv, so if the
	// credential exists the sandbox is already configured.
	if fallbackErr := o.prepareClaudeCodeAPIKeyFallback(ctx, run, sandbox, env); fallbackErr == nil {
		return TokenBillingModeAPIKey, nil
	} else if !errors.Is(fallbackErr, errClaudeCodeFallbackUnavailable) {
		if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
			fmt.Sprintf("claude API-key fallback could not be prepared: %s", fallbackErr),
			FailureCategoryClaudeCodeAuth,
			"The Anthropic API key fallback is configured, but the sandbox could not be prepared to use it because stale Claude credentials could not be cleared.",
			[]string{"Retry the session after reconnecting your Claude subscription or verifying sandbox access"},
		); failErr != nil {
			return TokenBillingModeUnknown, errors.Join(fmt.Errorf("prepare claude code API-key fallback: %w", fallbackErr), failErr)
		}
		return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("prepare claude code API-key fallback: %w", fallbackErr))
	}

	// Distinguish "never connected anything" from "a subscription exists but
	// was invalidated" — telling a user who DID connect a subscription that
	// no credentials are configured sends them hunting in the wrong place.
	if o.claudeCodeInvalidSubscriptionExists(ctx, run) {
		if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
			"claude subscription is marked invalid; reconnect required",
			FailureCategoryClaudeCodeAuth,
			"Your Claude subscription is no longer valid (its token was rejected or revoked), so it was removed from rotation. Reconnect it from Account settings to continue.",
			[]string{
				"Reconnect your Claude subscription from Account settings",
				"Or add an Anthropic API key in Account settings",
			},
		); failErr != nil {
			return TokenBillingModeUnknown, errors.Join(errors.New("claude subscription invalid for claude code agent"), failErr)
		}
		return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("claude subscription invalid for claude code agent"))
	}

	if failErr := o.failRunWithCategoryForThread(ctx, run, threadID,
		"no credentials configured for Claude Code: connect a Claude subscription or add an Anthropic API key",
		FailureCategoryClaudeCodeAuth,
		"No Claude Code credentials are configured. Connect your Claude subscription (recommended) or add an Anthropic API key from Account settings.",
		[]string{
			"Connect a Claude subscription from Account settings",
			"Or add an Anthropic API key in Account settings",
		},
	); failErr != nil {
		return TokenBillingModeUnknown, errors.Join(errors.New("no credentials for claude code agent"), failErr)
	}
	return TokenBillingModeUnknown, markRunFailureRecorded(fmt.Errorf("no credentials for claude code agent"))
}

// claudeCodeInvalidSubscriptionExists probes whether the run's org (or the
// triggering user's personal stack) holds a Claude subscription that has been
// marked invalid. Best-effort: probe errors fall back to the generic
// missing-credentials failure rather than blocking the run's error path.
func (o *Orchestrator) claudeCodeInvalidSubscriptionExists(ctx context.Context, run *models.Session) bool {
	prober, ok := o.claudeCodeAuth.(ClaudeCodeInvalidSubscriptionProber)
	if !ok {
		return false
	}
	scopes := []models.Scope{{OrgID: run.OrgID}}
	if run.TriggeredByUserID != nil {
		scopes = append(scopes, models.Scope{OrgID: run.OrgID, UserID: run.TriggeredByUserID})
	}
	for _, scope := range scopes {
		invalid, err := prober.HasInvalidSubscription(ctx, scope)
		if err != nil {
			o.logger.Warn().
				Err(err).
				Str("org_id", run.OrgID.String()).
				Str("session_id", run.ID.String()).
				Msg("invalid-subscription probe failed; reporting generic missing-credentials failure")
			continue
		}
		if invalid {
			return true
		}
	}
	return false
}

var errClaudeCodeFallbackUnavailable = errors.New("claude code API-key fallback unavailable")

func IsClaudeCodeFallbackUnavailable(err error) bool {
	return errors.Is(err, errClaudeCodeFallbackUnavailable)
}

func (o *Orchestrator) prepareClaudeCodeAPIKeyFallback(ctx context.Context, run *models.Session, sandbox *Sandbox, env map[string]string) error {
	if env["ANTHROPIC_API_KEY"] == "" {
		return errClaudeCodeFallbackUnavailable
	}
	delete(env, "ANTHROPIC_AUTH_TOKEN")
	delete(env, "CLAUDE_CODE_OAUTH_TOKEN")

	if err := o.removeClaudeCodeCredentialsFile(ctx, sandbox); err != nil {
		return err
	}
	version := o.detectClaudeCodeVersion(ctx, sandbox)
	model := env[models.ModelEnvVarForAgentType(models.AgentTypeClaudeCode)]
	setClaudeCodePermissionMode(sandbox, claudeCodePermissionModeForAuth(TokenBillingModeAPIKey, "", model, version))
	return nil
}

func (o *Orchestrator) detectClaudeCodeVersion(ctx context.Context, sandbox *Sandbox) string {
	if o == nil {
		return ""
	}
	return detectClaudeCodeVersion(ctx, sandbox, o.provider, o.logger)
}

func (o *Orchestrator) removeClaudeCodeCredentialsFile(ctx context.Context, sandbox *Sandbox) error {
	credsPath := path.Join(sandbox.HomeDir, ".claude", ".credentials.json")
	if _, err := o.provider.ReadFile(ctx, sandbox, credsPath); err != nil {
		if isSandboxFileMissing(err) {
			return nil
		}
		return fmt.Errorf("check stale claude credentials: %w", err)
	}

	cmd := fmt.Sprintf("rm -f '%s'", shellEscapeSingleQuote(credsPath))

	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, cmd, &stdout, &stderr)
	if err != nil {
		return fmt.Errorf("remove stale claude credentials: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("remove stale claude credentials: exited with code %d: %s", exitCode, stderr.String())
	}
	return nil
}

func (o *Orchestrator) removeCodexAuthFile(ctx context.Context, sandbox *Sandbox) error {
	authPath := path.Join(sandbox.HomeDir, ".codex", "auth.json")
	if _, err := o.provider.ReadFile(ctx, sandbox, authPath); err != nil {
		if isSandboxFileMissing(err) {
			return nil
		}
		return fmt.Errorf("check stale codex auth: %w", err)
	}

	cmd := fmt.Sprintf("rm -f '%s'", shellEscapeSingleQuote(authPath))
	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, cmd, &stdout, &stderr)
	if err != nil {
		return fmt.Errorf("remove stale codex auth: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("remove stale codex auth: exited with code %d: %s", exitCode, stderr.String())
	}
	return nil
}

func (o *Orchestrator) restoreClaudeCodeConfigFromBackup(ctx context.Context, sandbox *Sandbox) error {
	if sandbox == nil || sandbox.HomeDir == "" {
		return nil
	}

	configPath := path.Join(sandbox.HomeDir, ".claude.json")
	backupDir := path.Join(sandbox.HomeDir, ".claude", "backups")
	cmd := fmt.Sprintf(
		"if [ ! -f '%s' ] && [ -d '%s' ]; then latest=$(ls -t '%s'/.claude.json.backup.* 2>/dev/null | head -n 1); if [ -n \"$latest\" ]; then cp \"$latest\" '%s' && chmod 600 '%s'; fi; fi",
		shellEscapeSingleQuote(configPath),
		shellEscapeSingleQuote(backupDir),
		shellEscapeSingleQuote(backupDir),
		shellEscapeSingleQuote(configPath),
		shellEscapeSingleQuote(configPath),
	)

	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, cmd, &stdout, &stderr)
	if err != nil {
		return fmt.Errorf("restore claude config backup: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("restore claude config backup: exited with code %d: %s", exitCode, stderr.String())
	}
	return nil
}

func isSandboxFileMissing(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "file not found") || strings.Contains(msg, "no such file")
}

// BuildIntegrationSkills generates a CLI skills doc from the org's integration
// credentials. The doc is injected into the agent's system prompt so it knows
// what 143-tools commands are available in the sandbox.
func (o *Orchestrator) BuildIntegrationSkills(ctx context.Context, orgID uuid.UUID) string {
	if o.credentials == nil {
		return ""
	}
	ic := o.env.fetchIntegrationCredentials(ctx, orgID)
	settings := models.OrgSettings{}
	if o.internalAPIURL != "" && o.internalAPISecret != "" {
		var err error
		settings, err = o.sandboxAuthOrgSettings(ctx, orgID)
		if err != nil {
			o.logger.Warn().Err(err).Str("org_id", orgID.String()).Msg("failed to load org settings for session tab tools; hiding tools from skills doc")
			// Preserve the legacy best-effort behavior for non-review sessions.
			disabled := false
			settings.CodingAgentTabToolsEnabled = &disabled
		}
	}
	return renderCodeReviewIntegrationSkills(ic, o.github != nil, o.internalAPIURL != "" && o.internalAPISecret != "", settings)
}

func (o *Orchestrator) codeReviewIntegrationSkills(ctx context.Context, orgID uuid.UUID) (string, error) {
	if !o.codeReviewInputsStrict || o.memory != nil {
		// Legacy reviews remain best effort. Configured memory is currently
		// unfingerprintable, so capture excludes those turns from reuse.
		return o.BuildIntegrationSkills(ctx, orgID), nil
	}
	resolver := CodeReviewExternalContextResolver{
		Credentials:    o.credentials,
		Orgs:           o.orgs,
		GitHubTools:    o.github != nil,
		SessionTools:   o.internalAPIURL != "" && o.internalAPISecret != "",
		MemoryInjected: o.memory != nil,
	}
	doc, _, err := resolver.ResolveCodeReviewExternalContext(ctx, orgID)
	return doc, err
}

func (o *Orchestrator) SetCodeReviewInputsStrict(enabled bool) { o.codeReviewInputsStrict = enabled }

func (o *Orchestrator) CodeReviewMemoryContextConfigured() bool { return o.memory != nil }

// handleCancelledSession snapshots the workspace and returns the session to idle
// (if snapshot succeeds) or marks it as cancelled (if not). This is shared by
// both RunAgent and ContinueSession to avoid duplication.
//
// result may be nil (e.g. when the agent was force-killed and returned an error).
// cancelledThreadScope marks a cancelled turn that ran on a session thread
// (tab) with its own conversation. As on success, session-level state keeps
// the parent conversation, and the tab's own conversation is recorded only on
// the thread that ran.
type cancelledThreadScope struct {
	threadID             uuid.UUID
	parentAgentSessionID string
}

func (o *Orchestrator) handleCancelledSession(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult, turnNumber int, scope *cancelledThreadScope, activityExecution *activityPhaseExecution, log zerolog.Logger) {
	// Detached from cancellation, but keeps the context's values (job lease,
	// automation turn state).
	bgCtx := context.WithoutCancel(ctx)
	lockToken, _ := jobctx.LockTokenFromContext(ctx)
	automationTurn := automationTurnStateFromContext(ctx)

	// Attempt to snapshot so the session can be continued later.
	snapshotKey, snapshotSize, snapshotErr := o.snapshotSession(bgCtx, session, sandbox, nil)
	if snapshotErr != nil {
		log.Warn().Err(snapshotErr).Msg("failed to snapshot cancelled session")
	}

	// Resolve the agent session ID — prefer the result if the agent exited
	// gracefully, otherwise fall back to whatever was on the session.
	agentSessionID := ""
	if result != nil && result.AgentSessionID != "" {
		agentSessionID = result.AgentSessionID
	} else if session.AgentSessionID != nil {
		agentSessionID = *session.AgentSessionID
	}
	sessionAgentSessionID := agentSessionID
	if scope != nil {
		sessionAgentSessionID = scope.parentAgentSessionID
	}

	// If we got a snapshot, return to idle via UpdateTurnComplete so the user
	// can continue the conversation. Otherwise, mark as cancelled (terminal).
	if automationTurn != nil {
		// Per-target turn: a cancelled attempt publishes its checkpoint with
		// provenance (review incomplete) and ends with a cancelled marker in
		// the same transaction as the status write.
		o.endCancelledAutomationTurn(bgCtx, automationTurn, session, sessionAgentSessionID, agentSessionID, snapshotKey, snapshotSize, turnNumber, activityExecution, log)
		return
	}
	if snapshotKey != "" {
		checkpointedAt := time.Now().UTC()
		if _, err := o.sessions.PublishCheckpoint(bgCtx, session.OrgID, session.ID, lockToken, sessionAgentSessionID, snapshotKey, models.CheckpointKindGracefulStop, checkpointCapabilityForAgent(session.AgentType), snapshotSize, checkpointedAt, nil, models.RuntimeStopReasonUserCancel); err != nil {
			log.Warn().Err(err).Msg("failed to publish cancelled-session checkpoint metadata")
		}
		o.warmMentionIndexFromSandboxAsync(bgCtx, session, sandbox, snapshotKey, log)
		var updateErr error
		if activityExecution != nil {
			updateErr = activityExecution.persistTurnCompleteAndComplete(bgCtx, o.sessions, turnNumber, nil, sessionAgentSessionID, snapshotKey, models.ActivityPhaseStatusCancelled, models.ActivityPhaseBoundaryCancelled)
		} else {
			updateErr = o.sessions.UpdateTurnComplete(bgCtx, session.OrgID, session.ID, turnNumber, nil, sessionAgentSessionID, snapshotKey)
		}
		if updateErr != nil {
			err := updateErr
			log.Warn().Err(err).Msg("failed to return cancelled session to idle")
			if activityExecution != nil {
				err = activityExecution.persistSessionStatusAndComplete(bgCtx, o.sessions, models.SessionStatusCancelled, models.ActivityPhaseStatusCancelled, models.ActivityPhaseBoundaryCancelled)
			} else {
				err = o.sessions.UpdateStatus(bgCtx, session.OrgID, session.ID, models.SessionStatusCancelled)
			}
			if err != nil {
				log.Error().Err(err).Msg("failed to terminalize cancelled session after idle transition failure")
			}
			o.updatePrimaryThreadTerminal(bgCtx, session, models.ThreadStatusCancelled, nil, log)
		} else {
			log.Info().Int("turn", turnNumber).Msg("cancelled session returned to idle")
			// A secondary tab's conversation belongs on that tab, which its
			// caller settles; the primary thread keeps its own.
			executedOnPrimary := scope == nil || session.PrimaryThreadID == nil || scope.threadID == *session.PrimaryThreadID
			if executedOnPrimary && o.sessionThreads != nil && session.PrimaryThreadID != nil && *session.PrimaryThreadID != uuid.Nil {
				if threadErr := o.sessionThreads.CompleteTurn(bgCtx, session.OrgID, *session.PrimaryThreadID, turnNumber, agentSessionID); threadErr != nil {
					log.Warn().Err(threadErr).Str("thread_id", session.PrimaryThreadID.String()).Msg("failed to return primary thread to idle after cancel")
				}
			}
		}
	} else {
		var err error
		if activityExecution != nil {
			err = activityExecution.persistSessionStatusAndComplete(bgCtx, o.sessions, models.SessionStatusCancelled, models.ActivityPhaseStatusCancelled, models.ActivityPhaseBoundaryCancelled)
		} else {
			err = o.sessions.UpdateStatus(bgCtx, session.OrgID, session.ID, models.SessionStatusCancelled)
		}
		if err != nil {
			log.Error().Err(err).Msg("failed to terminalize cancelled session")
		}
		o.updatePrimaryThreadTerminal(bgCtx, session, models.ThreadStatusCancelled, nil, log)
	}
}

// handleSystemInterruptedSession preserves the workspace if possible and
// restores the pre-turn status without advancing current_turn. Unlike user
// cancellation, this path is recoverable: the worker returns a retryable error
// so the same accepted turn can run again.
func (o *Orchestrator) handleSystemInterruptedSession(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult, fallbackStatus models.SessionStatus, reason StopReason, activityExecution *activityPhaseExecution, log zerolog.Logger) {
	bgCtx := context.WithoutCancel(ctx)
	lockToken, _ := jobctx.LockTokenFromContext(ctx)
	automationTurn := automationTurnStateFromContext(ctx)
	runtimeReason := stopReasonToRuntime(reason)
	if runtimeReason == models.RuntimeStopReasonNone {
		runtimeReason = models.RuntimeStopReasonWorkerRecovery
	}
	if fallbackStatus == "" || fallbackStatus.IsTerminal() {
		fallbackStatus = models.SessionStatusIdle
	}

	if markErr := o.sessions.MarkRuntimeStopRequested(bgCtx, session.OrgID, session.ID, runtimeReason, time.Now().UTC()); markErr != nil {
		log.Warn().Err(markErr).Str("runtime_stop_reason", string(runtimeReason)).Msg("failed to persist system interruption reason")
	}

	snapshotKey, snapshotSize, snapshotErr := o.snapshotSession(bgCtx, session, sandbox, nil)
	if snapshotErr != nil {
		log.Warn().Err(snapshotErr).Str("runtime_stop_reason", string(runtimeReason)).Msg("failed to snapshot interrupted session")
	} else if snapshotKey != "" {
		agentSessionID := ""
		if result != nil && result.AgentSessionID != "" {
			agentSessionID = result.AgentSessionID
		} else if session.AgentSessionID != nil {
			agentSessionID = *session.AgentSessionID
		}
		checkpointedAt := time.Now().UTC()
		if automationTurn != nil {
			// The interrupted attempt's checkpoint carries provenance with the
			// review marked incomplete; the attempt itself is retried, so no
			// marker is written here.
			if _, err := o.publishAutomationCheckpoint(bgCtx, automationTurn, session, agentSessionID, snapshotKey, models.CheckpointKindGracefulStop, snapshotSize, checkpointedAt, runtimeReason, false); err != nil {
				log.Warn().Err(err).Str("runtime_stop_reason", string(runtimeReason)).Msg("failed to publish interrupted automation turn checkpoint with provenance")
			}
		} else if _, err := o.sessions.PublishCheckpoint(bgCtx, session.OrgID, session.ID, lockToken, agentSessionID, snapshotKey, models.CheckpointKindGracefulStop, checkpointCapabilityForAgent(session.AgentType), snapshotSize, checkpointedAt, nil, runtimeReason); err != nil {
			log.Warn().Err(err).Str("runtime_stop_reason", string(runtimeReason)).Msg("failed to publish interrupted-session checkpoint metadata")
		}
		if updater, ok := o.sessions.(workspaceSnapshotUpdater); ok {
			if err := updater.UpdateWorkspaceSnapshot(bgCtx, session.OrgID, session.ID, snapshotKey, nil); err != nil {
				log.Warn().Err(err).Msg("failed to persist interrupted-session workspace snapshot")
			}
		} else {
			log.Warn().Msg("session store does not support interrupted-session workspace snapshot update")
		}
		o.warmMentionIndexFromSandboxAsync(bgCtx, session, sandbox, snapshotKey, log)
	}

	var statusErr error
	if automationTurn != nil {
		// Fenced by the attempt: a paused worker whose job was reclaimed must
		// not reset the next attempt's session.
		statusErr = o.endInterruptedAutomationTurn(bgCtx, automationTurn, session, fallbackStatus)
		if statusErr == nil {
			completeActivityPhaseDetached(activityExecution, models.ActivityPhaseStatusInterrupted, models.ActivityPhaseBoundaryMaintenance, log)
		} else if errors.Is(statusErr, ErrAutomationAttemptLost) {
			log.Warn().Str("run_id", automationTurn.run.ID.String()).Msg("interrupted automation turn lost its lease; leaving the session to the attempt that owns it")
			return
		}
	} else if activityExecution != nil {
		statusErr = activityExecution.persistSessionStatusAndComplete(bgCtx, o.sessions, fallbackStatus, models.ActivityPhaseStatusInterrupted, models.ActivityPhaseBoundaryMaintenance)
	} else {
		statusErr = o.sessions.UpdateStatus(bgCtx, session.OrgID, session.ID, fallbackStatus)
	}
	if statusErr != nil {
		err := statusErr
		log.Warn().Err(err).Str("status", string(fallbackStatus)).Msg("failed to restore session status after system interruption")
	}
	// Surface the interruption at the session level so the UI's recovery banner
	// ("Restoring runtime from checkpoint") fires while the requeued turn waits to
	// resume — matching how lost-job reclaim queues session recovery. Without this
	// the banner stays hidden (it reads session.recovery_state, not the thread's)
	// and the only signal is a "running" thread, i.e. a bare "Agent is working…".
	// BeginRuntime / RecoverSession clear recovery_state once the turn resumes.
	queuedAt := time.Now().UTC()
	if err := o.sessions.UpdateRecoveryState(bgCtx, session.OrgID, session.ID, models.RecoveryStateQueued, &queuedAt, nil, false); err != nil {
		log.Warn().Err(err).Msg("failed to mark session recovery as queued after system interruption")
	}
	if o.sessionThreads != nil && session.PrimaryThreadID != nil && *session.PrimaryThreadID != uuid.Nil {
		if recorder, ok := o.sessionThreads.(sessionThreadRecoveryMetadataStore); ok {
			if err := recorder.RecordRecoveryMetadata(bgCtx, session.OrgID, *session.PrimaryThreadID, runtimeReason, time.Now().UTC(), string(models.RecoveryStateQueued), string(runtimeReason)); err != nil {
				log.Warn().Err(err).Str("thread_id", session.PrimaryThreadID.String()).Str("runtime_stop_reason", string(runtimeReason)).Msg("failed to persist thread recovery metadata")
			}
		}
	}
}

func (o *Orchestrator) handleHumanInputPause(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult, turnNumber int, threadID *uuid.UUID, log zerolog.Logger) error {
	automationTurn := automationTurnStateFromContext(ctx)
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	lockToken, _ := jobctx.LockTokenFromContext(ctx)
	agentSessionID := ""
	if result != nil && result.AgentSessionID != "" {
		agentSessionID = result.AgentSessionID
	} else if session.AgentSessionID != nil {
		agentSessionID = *session.AgentSessionID
	}

	// Human-input deferral is an intentional pause, even when the provider
	// reports it with a non-zero process exit. Snapshot directly instead of
	// using the success-path guard, or a valid deferred prompt can become
	// non-resumable after worker/container loss.
	snapshotKey, snapshotSize, snapshotErr := o.snapshotSession(bgCtx, session, sandbox, result)
	if snapshotErr != nil {
		log.Warn().Err(snapshotErr).Msg("failed to snapshot session while awaiting human input")
		err := fmt.Errorf("human input checkpoint snapshot: %w", snapshotErr)
		return o.failHumanInputPause(bgCtx, session, threadID, err, log)
	}
	if snapshotKey == "" {
		err := errors.New("human input checkpoint snapshot was not persisted")
		log.Warn().Msg(err.Error())
		return o.failHumanInputPause(bgCtx, session, threadID, err, log)
	}

	checkpointedAt := time.Now().UTC()
	var published bool
	var err error
	if automationTurn != nil {
		published, err = o.publishAutomationCheckpoint(bgCtx, automationTurn, session, agentSessionID, snapshotKey, models.CheckpointKindGracefulStop, snapshotSize, checkpointedAt, models.RuntimeStopReasonNone, false)
	} else {
		published, err = o.sessions.PublishCheckpoint(bgCtx, session.OrgID, session.ID, lockToken, agentSessionID, snapshotKey, models.CheckpointKindGracefulStop, checkpointCapabilityForAgent(session.AgentType), snapshotSize, checkpointedAt, nil, models.RuntimeStopReasonNone)
	}
	if err != nil {
		wrappedErr := fmt.Errorf("human input checkpoint metadata: %w", err)
		log.Warn().Err(wrappedErr).Msg("failed to publish human-input checkpoint metadata")
		return o.failHumanInputPause(bgCtx, session, threadID, wrappedErr, log)
	}
	if !published {
		err := errors.New("human input checkpoint metadata was rejected")
		log.Warn().Msg(err.Error())
		return o.failHumanInputPause(bgCtx, session, threadID, err, log)
	}
	if automationTurn != nil {
		// Per-target turn: the pause ends the attempt with an awaiting_input
		// marker committed with the status write; the completer retires the
		// generation so a person can answer in the now-ordinary session.
		if err := o.endAutomationAttempt(bgCtx, automationTurn, session, models.AutomationRunResultAwaitingInput, agentSessionID, func(sessions SessionStore) error {
			if err := sessions.UpdateSnapshotInfo(bgCtx, session.OrgID, session.ID, agentSessionID, snapshotKey); err != nil {
				return fmt.Errorf("human input snapshot metadata: %w", err)
			}
			return sessions.UpdateStatus(bgCtx, session.OrgID, session.ID, models.SessionStatusAwaitingInput)
		}); err != nil {
			log.Warn().Err(err).Msg("failed to mark automation turn awaiting human input")
			return o.failHumanInputPause(bgCtx, session, threadID, fmt.Errorf("human input awaiting status: %w", err), log)
		}
	} else {
		if err := o.sessions.UpdateSnapshotInfo(bgCtx, session.OrgID, session.ID, agentSessionID, snapshotKey); err != nil {
			wrappedErr := fmt.Errorf("human input snapshot metadata: %w", err)
			log.Warn().Err(wrappedErr).Msg("failed to persist human-input snapshot metadata")
			return o.failHumanInputPause(bgCtx, session, threadID, wrappedErr, log)
		}

		if err := o.sessions.UpdateStatus(bgCtx, session.OrgID, session.ID, models.SessionStatusAwaitingInput); err != nil {
			log.Warn().Err(err).Msg("failed to mark session awaiting human input")
			wrappedErr := fmt.Errorf("human input awaiting status: %w", err)
			return o.failHumanInputPause(bgCtx, session, threadID, wrappedErr, log)
		}
	}
	if threadID != nil && o.sessionThreads != nil {
		if err := o.sessionThreads.UpdateStatus(bgCtx, session.OrgID, *threadID, models.ThreadStatusAwaitingInput); err != nil {
			log.Warn().Err(err).Str("thread_id", threadID.String()).Msg("failed to mark thread awaiting human input")
		}
		if recorder, ok := o.sessionThreads.(sessionThreadRecoveryMetadataStore); ok {
			if err := recorder.RecordRecoveryMetadata(bgCtx, session.OrgID, *threadID, models.RuntimeStopReasonNone, checkpointedAt, string(models.RecoveryStateQueued), string(models.DrainIntentHumanInputCheckpoint)); err != nil {
				log.Warn().Err(err).Str("thread_id", threadID.String()).Msg("failed to persist human-input checkpoint thread metadata")
			}
		}
	}
	log.Info().Int("turn", turnNumber).Bool("snapshot", snapshotKey != "").Msg("session paused for human input")
	return nil
}

func (o *Orchestrator) failHumanInputPause(ctx context.Context, session *models.Session, threadID *uuid.UUID, err error, log zerolog.Logger) error {
	o.failRun(ctx, session, err.Error())
	failedThreadID := threadID
	if failedThreadID == nil || *failedThreadID == uuid.Nil {
		failedThreadID = session.PrimaryThreadID
	}
	if o.sessionThreads != nil && failedThreadID != nil && *failedThreadID != uuid.Nil {
		result := &models.SessionResult{Error: strPtr(err.Error())}
		if threadErr := o.sessionThreads.UpdateResult(ctx, session.OrgID, *failedThreadID, models.ThreadStatusFailed, result); threadErr != nil {
			log.Warn().Err(threadErr).Str("thread_id", failedThreadID.String()).Msg("failed to mark thread failed after human-input pause failure")
		}
	}
	return err
}

func (o *Orchestrator) handleReadOnlyReviewThreadResult(ctx context.Context, session *models.Session, sandbox *Sandbox, thread models.SessionThread, result *AgentResult, fallbackStatus models.SessionStatus, log zerolog.Logger) (bool, error) {
	if result == nil {
		return false, nil
	}
	diff := strings.TrimSpace(result.Diff)
	if diff == "" {
		diff = strings.TrimSpace(o.resultDiffOrWorkspaceFallback(ctx, session, sandbox, result.Diff))
	}
	if diff == "" {
		return false, nil
	}

	log.Warn().
		Str("thread_id", thread.ID.String()).
		Int("diff_bytes", len(diff)).
		Msg("read-only review thread produced workspace changes; continuing")
	return false, nil
}

// snapshotSessionOnTurnSuccess wraps snapshotSession with the guard the
// "normal completion" paths (RunAgent / ContinueSession success branches)
// need: skip the snapshot when result.ExitCode != 0. That's the signal that
// the agent CLI — and likely the sandbox runtime under it — crashed mid-turn,
// leaving the workspace incoherent.
//
// The cancel and policy-stop paths intentionally do NOT use this wrapper:
// their non-zero exits just mean the agent caught the signal and shut down
// cleanly, so the workspace state is still valid. Calling this only on the
// success path keeps both invariants:
//   - graceful stops still produce a resumable checkpoint
//   - a sandbox crash never overwrites a known-good prior snapshot with a
//     truncated archive (incident: a 298-byte garbage upload bricked an
//     active session for the rest of its lifetime)
func (o *Orchestrator) snapshotSessionOnTurnSuccess(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult, log zerolog.Logger, currentRuntimeID ...uuid.UUID) (string, int64, error) {
	if result != nil && result.ExitCode != 0 {
		log.Warn().
			Int("exit_code", result.ExitCode).
			Str("agent_error", truncateForLog(result.Error, 256)).
			Msg("agent exited non-zero on the success path; skipping snapshot to preserve any prior good checkpoint")
		return "", 0, nil
	}
	if o != nil && o.sandboxHolders != nil && session != nil {
		active := 0
		var err error
		if len(currentRuntimeID) > 0 && currentRuntimeID[0] != uuid.Nil {
			active, err = o.sandboxHolders.CountActiveThreadRuntimesBySessionExcluding(ctx, session.OrgID, session.ID, currentRuntimeID[0])
		} else {
			active, err = o.sandboxHolders.CountActiveThreadRuntimesBySession(ctx, session.OrgID, session.ID)
		}
		if err != nil {
			return "", 0, fmt.Errorf("check active thread runtime holders before snapshot: %w", err)
		}
		if active > 0 {
			log.Info().
				Int("active_sibling_runtime_holders", active).
				Str("session_id", session.ID.String()).
				Msg("skipping turn-complete snapshot while sibling thread runtimes are mutating the shared sandbox")
			return "", 0, nil
		}
	}
	return o.snapshotSession(ctx, session, sandbox, result)
}

func (o *Orchestrator) publishBootstrapCheckpoint(ctx context.Context, session *models.Session, sandbox *Sandbox, runtimeTracker *runtimeProgressTracker, log zerolog.Logger) error {
	snapshotKey, snapshotSize, snapshotErr := o.snapshotSession(ctx, session, sandbox, nil)
	if snapshotErr != nil {
		log.Warn().Err(snapshotErr).Msg("failed to publish bootstrap checkpoint; session will recover from the next durable checkpoint")
		return nil
	}
	if snapshotKey == "" {
		return nil
	}
	if runtimeTracker != nil {
		runtimeTracker.Record(models.RuntimeProgressTypeCheckpoint, models.RuntimeProgressStrengthWeak, time.Now().UTC(), "")
	}
	lockToken, _ := jobctx.LockTokenFromContext(ctx)
	agentSessionID := ""
	if session.AgentSessionID != nil {
		agentSessionID = *session.AgentSessionID
	}
	var published bool
	var err error
	if automationTurn := automationTurnStateFromContext(ctx); automationTurn != nil {
		published, err = o.publishAutomationCheckpoint(ctx, automationTurn, session, agentSessionID, snapshotKey, models.CheckpointKindBootstrap, snapshotSize, time.Now().UTC(), models.RuntimeStopReasonNone, false)
	} else {
		published, err = o.sessions.PublishCheckpoint(ctx, session.OrgID, session.ID, lockToken, agentSessionID, snapshotKey, models.CheckpointKindBootstrap, checkpointCapabilityForAgent(session.AgentType), snapshotSize, time.Now().UTC(), nil, models.RuntimeStopReasonNone)
	}
	if err != nil {
		log.Warn().Err(err).Msg("failed to publish bootstrap checkpoint metadata")
		if ownerKind, ok := jobctx.OwnerKindFromContext(ctx); ok && ownerKind == string(models.JobOwnerKindSessionExecutor) {
			return fmt.Errorf("publish bootstrap checkpoint metadata: %w", err)
		}
		return nil
	}
	if !published {
		log.Warn().Msg("bootstrap checkpoint metadata was not published")
		if ownerKind, ok := jobctx.OwnerKindFromContext(ctx); ok && ownerKind == string(models.JobOwnerKindSessionExecutor) {
			return fmt.Errorf("publish bootstrap checkpoint metadata: lost fenced ownership")
		}
	}
	return nil
}

// snapshotSession snapshots the sandbox workspace to object storage for multi-turn support.
// If snapshots are not configured, this is a no-op. This only saves the snapshot
// and updates sandbox state — it does NOT change session status or call UpdateTurnComplete.
// result is unused but kept in the signature for future extensibility (e.g. metadata).
//
// Most callers should use snapshotSessionOnTurnSuccess; only the cancel and
// policy-stop paths legitimately bypass the exit-code guard because they
// know the non-zero exit was a graceful shutdown.
func (o *Orchestrator) snapshotSession(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult) (string, int64, error) {
	if o.snapshots == nil {
		return "", 0, nil
	}

	snapshotKey := fmt.Sprintf("snapshots/%s/%s/workspace.tar.zst", session.OrgID, session.ID)
	if automationTurn := automationTurnStateFromContext(ctx); automationTurn != nil {
		// An owned session's checkpoints are immutable per publication: the
		// key names the attempt, so an upload whose provenance write fails
		// or loses its lease cannot overwrite the blob the installed key and
		// provenance still describe. Superseded blobs are the snapshot
		// reaper's.
		snapshotKey = automationTurnSnapshotKey(session.OrgID, session.ID, automationTurn.run.ID, automationTurn.run.Attempt, time.Now().UTC())
	}

	for attempt := 1; attempt <= retryableSnapshotSaveMaxAttempts; attempt++ {
		reader, err := o.provider.Snapshot(ctx, sandbox)
		if err != nil {
			return "", 0, fmt.Errorf("snapshot sandbox: %w", err)
		}

		countingReader := &countingReadCloser{ReadCloser: reader}
		saveErr := o.snapshots.Save(ctx, snapshotKey, countingReader)
		closeErr := reader.Close()
		if saveErr == nil && closeErr == nil {
			// Store the snapshot key on the session for subsequent use.
			session.SnapshotKey = &snapshotKey
			o.logger.Info().
				Str("session_id", session.ID.String()).
				Str("org_id", session.OrgID.String()).
				Str("sandbox_id", sandbox.ID).
				Str("snapshot_key", snapshotKey).
				Int64("snapshot_size_bytes", countingReader.n).
				Msg("session snapshot saved")
			return snapshotKey, countingReader.n, nil
		}

		if saveErr == nil {
			saveErr = closeErr
		}
		if closeErr != nil && saveErr != closeErr {
			o.logger.Warn().Err(closeErr).Int("attempt", attempt).Msg("snapshot reader close returned an additional error after save failure")
		}
		if !isRetryableSnapshotSaveError(saveErr) || attempt == retryableSnapshotSaveMaxAttempts {
			return "", 0, fmt.Errorf("save snapshot to storage: %w", saveErr)
		}
		o.logger.Warn().
			Err(saveErr).
			Int("attempt", attempt).
			Int("max_attempts", retryableSnapshotSaveMaxAttempts).
			Str("snapshot_key", snapshotKey).
			Msg("retrying snapshot after transient git pack churn")
		if waitErr := waitForRetryableSnapshotSave(ctx, attempt); waitErr != nil {
			return "", 0, fmt.Errorf("save snapshot to storage: %w", waitErr)
		}
	}

	return "", 0, fmt.Errorf("save snapshot to storage: retry loop exhausted for %s", snapshotKey)
}

type countingReadCloser struct {
	io.ReadCloser
	n int64
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.n += int64(n)
	return n, err
}

// truncateForLog clips s to at most max bytes (rune-safe), appending "…"
// when truncation occurs. Used when an unbounded user/CLI string is included
// in a structured log field.
func truncateForLog(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	// Trim back to the previous rune boundary so we don't split a UTF-8
	// codepoint when the cutoff lands mid-encoding.
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

func (o *Orchestrator) failPolicyStoppedCodeReviewThreadTurn(ctx context.Context, session *models.Session, threadID *uuid.UUID, reason StopReason, activityExecution *activityPhaseExecution, log zerolog.Logger) (bool, error) {
	if !isCodeReviewThreadTurn(session, threadID) {
		return false, nil
	}
	// A reviewer has no independent resumable checkpoint. Snapshotting here
	// would replace the shared parent's checkpoint while sibling reviewers may
	// still be using the workspace. Leave parent lifecycle and fallback to the
	// review controller, just as for provider and deadline failures.
	errMsg, explanation, nextSteps := gracefulStopFailure(reason, false, false)
	result := &models.SessionResult{
		Error:               strPtr(errMsg),
		FailureExplanation:  strPtr(explanation),
		FailureCategory:     strPtr(FailureCategoryTimeout),
		FailureNextSteps:    append([]string(nil), nextSteps...),
		FailureRetryAdvised: true,
	}
	return o.failCodeReviewThreadTurn(ctx, session, threadID, result, errMsg, activityExecution, log)
}

func (o *Orchestrator) handlePolicyStoppedSession(ctx context.Context, session *models.Session, sandbox *Sandbox, result *AgentResult, turnNumber int, reason StopReason, activityExecution *activityPhaseExecution, log zerolog.Logger) {
	checkpointCtx, checkpointCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer checkpointCancel()

	lockToken, _ := jobctx.LockTokenFromContext(ctx)
	automationTurn := automationTurnStateFromContext(ctx)
	checkpointedAt := time.Now().UTC()
	agentSessionID := ""
	if result != nil && result.AgentSessionID != "" {
		agentSessionID = result.AgentSessionID
	} else if session.AgentSessionID != nil {
		agentSessionID = *session.AgentSessionID
	}

	snapshotKey, snapshotSize, snapshotErr := o.snapshotSession(checkpointCtx, session, sandbox, result)
	var checkpointErrText *string
	if snapshotErr != nil {
		errMsg := snapshotErr.Error()
		checkpointErrText = &errMsg
	}
	if automationTurn != nil && snapshotKey != "" {
		if _, err := o.publishAutomationCheckpoint(checkpointCtx, automationTurn, session, agentSessionID, snapshotKey, models.CheckpointKindGracefulStop, snapshotSize, checkpointedAt, stopReasonToRuntime(reason), false); err != nil {
			log.Warn().Err(err).Msg("failed to publish graceful-stop checkpoint with provenance")
		}
	} else if snapshotKey != "" || checkpointErrText != nil {
		if _, err := o.sessions.PublishCheckpoint(checkpointCtx, session.OrgID, session.ID, lockToken, agentSessionID, snapshotKey, models.CheckpointKindGracefulStop, checkpointCapabilityForAgent(session.AgentType), snapshotSize, checkpointedAt, checkpointErrText, stopReasonToRuntime(reason)); err != nil {
			log.Warn().Err(err).Msg("failed to publish graceful-stop checkpoint metadata")
		}
	}

	errMsg, explanation, nextSteps := gracefulStopFailure(reason, snapshotKey != "", session.SnapshotKey != nil && *session.SnapshotKey != "")
	// The terminal write keeps the context's values so a per-target turn's
	// failure ends its attempt with a marker.
	terminalCtx, terminalCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer terminalCancel()
	terminalResult := &models.SessionResult{
		Error:               strPtr(errMsg),
		FailureExplanation:  strPtr(explanation),
		FailureCategory:     strPtr(FailureCategoryTimeout),
		FailureNextSteps:    append([]string(nil), nextSteps...),
		FailureRetryAdvised: true,
	}
	o.failRunWithResultAndPhaseTerminal(terminalCtx, session, terminalResult, errMsg, activityExecution, models.ActivityPhaseStatusCancelled, models.ActivityPhaseBoundaryStopped)
	// failRun (via failRunWithCategory) terminalizes the primary thread.

	if snapshotKey != "" {
		warmCtx, warmCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer warmCancel()
		o.warmMentionIndexFromSandbox(warmCtx, session, sandbox, snapshotKey, log)
	}
}

func gracefulStopFailure(reason StopReason, checkpointedThisTurn, hadPriorCheckpoint bool) (string, string, []string) {
	reasonText := "The session reached its runtime budget."
	switch reason {
	case StopReasonNoProgress:
		reasonText = "The session stopped after going too long without meaningful progress."
	case StopReasonAbsoluteCeiling:
		reasonText = "The session hit the absolute runtime ceiling."
	}

	if checkpointedThisTurn {
		return reasonText + " The latest state was saved.", reasonText + " We stopped the run cleanly and saved a resumable checkpoint for the latest state.", []string{
			"Resume the session from the saved checkpoint",
			"Provide narrower follow-up guidance if the run was heading into a large search space",
			"Retry later if the repository or toolchain was unusually slow",
		}
	}
	if hadPriorCheckpoint {
		return reasonText + " The latest turn could not be checkpointed, but the previous checkpoint is still available.", reasonText + " We rolled the session back to the previously committed checkpoint because the current turn could not be saved cleanly.", []string{
			"Resume from the previous checkpoint",
			"Split the remaining work into a smaller follow-up turn",
			"Retry later if the stop happened during a large tool invocation",
		}
	}
	return reasonText + " The latest in-flight work could not be saved.", reasonText + " The run had to stop before any durable checkpoint was available for this turn.", []string{
		"Retry the session from scratch",
		"Split the task into smaller pieces so checkpoints publish sooner",
		"Reduce broad repository scans or long-running commands in the prompt",
	}
}

func (o *Orchestrator) createAssistantMessage(ctx context.Context, sessionID, orgID uuid.UUID, writeCtx TranscriptWriteContext, result *AgentResult) error {
	if o.sessionMessages == nil {
		return nil
	}

	assistantMsg := &models.SessionMessage{
		SessionID:       sessionID,
		OrgID:           orgID,
		ThreadID:        writeCtx.ThreadID,
		TurnNumber:      writeCtx.TurnNumber,
		Role:            models.MessageRoleAssistant,
		Content:         result.Summary,
		ActivityPhaseID: writeCtx.phaseAssociation(),
	}
	if HasPersistableTokenUsage(result.TokenUsage) {
		tokenJSON, err := json.Marshal(result.TokenUsage)
		if err != nil {
			return fmt.Errorf("marshal token usage: %w", err)
		}
		assistantMsg.TokenUsage = tokenJSON
	}
	if assistantMsg.ActivityPhaseID != nil && writeCtx.ActivityPhase != nil {
		reason := writeCtx.FinalBoundaryReason
		if reason == "" {
			reason = models.ActivityPhaseBoundaryFinalResponse
		}
		if err := writeCtx.ActivityPhase.persistAssistantAndComplete(ctx, assistantMsg, reason); err != nil {
			return err
		}
	} else {
		if err := o.sessionMessages.Create(ctx, assistantMsg); err != nil {
			return err
		}
	}
	if marker, ok := o.agentRunLogs.(interface {
		MarkAssistantTranscriptDuplicate(ctx context.Context, orgID, sessionID uuid.UUID, threadID *uuid.UUID, turnNumber int, message string) error
	}); ok && result.Summary != "" {
		if err := marker.MarkAssistantTranscriptDuplicate(ctx, orgID, sessionID, writeCtx.ThreadID, writeCtx.TurnNumber, result.Summary); err != nil {
			o.logger.Warn().
				Err(err).
				Str("session_id", sessionID.String()).
				Str("org_id", orgID.String()).
				Int("turn_number", writeCtx.TurnNumber).
				Msg("failed to mark assistant output log as transcript duplicate")
		}
	}
	return nil
}

// tokenLimitForMode returns the max token limit based on the session's token mode.
// Optional context limits from org settings override the defaults when provided.
func tokenLimitForMode(mode models.SessionTokenMode, limits ...models.ContextLimits) int {
	var lowMax, highMax int
	if len(limits) > 0 && limits[0].AgentLowTokenMax > 0 {
		lowMax = limits[0].AgentLowTokenMax
	} else {
		lowMax = 50000
	}
	if len(limits) > 0 && limits[0].AgentHighTokenMax > 0 {
		highMax = limits[0].AgentHighTokenMax
	} else {
		highMax = 200000
	}

	switch mode {
	case models.SessionTokenModeHigh:
		return highMax
	default:
		return lowMax
	}
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func stringPtrValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// updatePrimaryThreadTerminal mirrors a session-level terminal transition onto
// the seeded primary thread row. When result is non-nil, it persists the same
// failure_explanation / failure_category / result_summary / diff the session
// got so per-thread review surfaces (Phase 2) have data to display; when nil,
// it just transitions the status (e.g. cancel without a result payload). All
// errors are logged best-effort because this is bookkeeping — a failure here
// must not abort the surrounding session-level cleanup.
// finishWorkerOwnershipFailure reports a failed worker-ownership CAS on a
// continued turn. The reverts use a detached context because this site also
// fires during rolling-deploy cancellation, where a cancelled context would
// silently leave the session and thread at "running" forever. They are
// skipped for an owned session, whose release belongs to its completion or
// to the recovery that took its attempt away; the failure itself is always
// returned, so the turn fails and its job retries rather than succeeding
// with no result.
func (o *Orchestrator) finishWorkerOwnershipFailure(ctx context.Context, session *models.Session, threadID *uuid.UUID, ownershipErr error, log zerolog.Logger) error {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cleanupCancel()
	if automationTurnStateFromContext(ctx) != nil {
		log.Warn().Msg("skipping the session revert for a per-target automation turn: its completion owns the release")
	} else {
		if revertErr := o.sessions.UpdateStatus(cleanupCtx, session.OrgID, session.ID, models.SessionStatusIdle); revertErr != nil {
			log.Error().Err(revertErr).Msg("failed to revert session to idle after worker ownership persistence failure")
		}
		// Mirror the session revert onto the active thread. The handler
		// also resets thread.status on error, but it can miss when its own
		// ctx is cancelled mid-shutdown (the exact scenario this failure
		// path tends to fire in). Belt-and-suspenders here is what unblocks
		// the UI for the user that just sent a message.
		if threadID != nil && o.sessionThreads != nil {
			if revertErr := o.sessionThreads.UpdateStatus(cleanupCtx, session.OrgID, *threadID, models.ThreadStatusIdle); revertErr != nil {
				log.Error().Err(revertErr).
					Str("thread_id", threadID.String()).
					Msg("failed to revert thread to idle after worker ownership persistence failure")
			}
		}
	}
	o.registerSandboxFailureMessage(
		ctx,
		session,
		fmt.Sprintf("Failed to persist sandbox worker ownership: %s\n\nPlease try again in a moment.", ownershipErr),
		"sandbox ownership",
	)
	return fmt.Errorf("persist session worker ownership: %w", ownershipErr)
}

func (o *Orchestrator) updatePrimaryThreadTerminal(ctx context.Context, run *models.Session, status models.ThreadStatus, result *models.SessionResult, log zerolog.Logger) {
	if o.sessionThreads == nil || run == nil || run.PrimaryThreadID == nil || *run.PrimaryThreadID == uuid.Nil {
		return
	}
	threadID := *run.PrimaryThreadID
	// A per-target turn's thread is written under the attempt fence: this
	// path runs on failure, where the attempt may already have been taken
	// away by a recovery, and an unfenced write would mark a thread that a
	// later turn is running on.
	if turnState := automationTurnStateFromContext(ctx); turnState != nil && o.automationTurns != nil {
		o.failAutomationThreadTurn(ctx, turnState, run.OrgID, threadID, status, result, log)
		return
	}
	var err error
	if result != nil {
		err = o.sessionThreads.UpdateResult(ctx, run.OrgID, threadID, status, result)
	} else {
		err = o.sessionThreads.UpdateStatus(ctx, run.OrgID, threadID, status)
	}
	if err != nil {
		log.Warn().Err(err).
			Str("thread_id", threadID.String()).
			Str("status", string(status)).
			Msg("failed to update primary thread terminal status")
	}
}

func timePtr(t time.Time) *time.Time {
	return &t
}

// ResolveSessionTimeout returns the per-session wall-clock timeout for the
// given org, reading OrgSettings.MaxSessionDurationSeconds.
// ParseOrgSettings always normalises the value (defaulting to
// DefaultMaxSessionDurationSeconds and clamping into [Min, Max]), so the
// only path that hits the DefaultSandboxTimeout fallback is the one where
// we cannot reach the org store at all — nil store, DB outage, or a
// malformed settings row. Safe to call with a nil OrgStore.
func (o *Orchestrator) ResolveSessionTimeout(ctx context.Context, orgID uuid.UUID) time.Duration {
	if o.orgs != nil {
		if org, err := o.orgs.GetByID(ctx, orgID); err == nil {
			if orgSettings, parseErr := models.ParseOrgSettings(org.Settings); parseErr == nil {
				return time.Duration(orgSettings.MaxSessionDurationSeconds) * time.Second
			}
		}
	}
	return DefaultSandboxTimeout
}

func (o *Orchestrator) ResolveAbsoluteRuntimeCeiling(ctx context.Context, orgID uuid.UUID) time.Duration {
	return o.resolveRuntimeConfig(ctx, orgID).AbsoluteRuntimeCeiling
}

const maxBranchSlugLen = 60

var nonAlphanumRegexp = regexp.MustCompile(`[^a-z0-9]+`)

// slugifyForBranch converts a title into a lowercase, hyphen-separated slug
// suitable for use in a git branch name.
func slugifyForBranch(s string) string {
	s = strings.ToLower(s)
	s = nonAlphanumRegexp.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > maxBranchSlugLen {
		s = s[:maxBranchSlugLen]
		if i := strings.LastIndex(s, "-"); i > 0 {
			s = s[:i]
		}
	}
	return s
}

func sessionWorkingBranch(run *models.Session, issue *models.Issue) string {
	if run != nil && run.WorkingBranch != nil && *run.WorkingBranch != "" {
		return *run.WorkingBranch
	}
	return formatWorkingBranch(run, issue)
}

// formatWorkingBranch generates a branch name for an agent session.
// Format: 143/<short-id>/<slug> so the local working branch and the PR push
// branch stay identical across fresh runs, resumes, and PR creation.
func formatWorkingBranch(run *models.Session, issue *models.Issue) string {
	short := run.ID.String()[:8]

	// Prefer the session title (set for manual sessions) over the issue title.
	title := issue.Title
	if run.Title != nil && *run.Title != "" {
		title = *run.Title
	}

	slug := slugifyForBranch(title)
	if slug == "" {
		slug = "session"
	}

	return fmt.Sprintf("143/%s/%s", short, slug)
}

// shellEscapeSingleQuote escapes single quotes for safe use in shell commands.
func shellEscapeSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "'\\''")
}

// authenticatedGitURL embeds a short-lived installation token into an https git
// URL, mirroring DockerProvider.CloneRepo so authenticated fetches work without
// relying on the credential helper being configured yet.
func authenticatedGitURL(repoURL, token string) string {
	if token == "" {
		return repoURL
	}
	return strings.Replace(repoURL, "https://", fmt.Sprintf("https://x-access-token:%s@", token), 1)
}

// redactGitToken removes an installation token from a string so it is safe to
// surface in error messages.
func redactGitToken(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

var errNoBaseCommitSHA = errors.New("base commit sha is required")

func (o *Orchestrator) collectWorkspaceDiff(ctx context.Context, sandbox *Sandbox, baseCommitSHA, targetBranch string) (string, error) {
	var checkStdout, checkStderr bytes.Buffer
	checkExit, err := o.provider.Exec(ctx, sandbox, "git rev-parse --is-inside-work-tree", &checkStdout, &checkStderr)
	if err != nil {
		return "", fmt.Errorf("check git repo: %w", err)
	}
	if checkExit != 0 {
		return "", nil
	}
	if baseCommitSHA == "" {
		return "", errNoBaseCommitSHA
	}

	diffBase := o.resolveWorkspaceDiffBase(ctx, sandbox, baseCommitSHA, targetBranch)
	diffCmd := fmt.Sprintf("git diff --find-renames --binary %s -- .", shellEscapeSingleQuote(diffBase))

	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, diffCmd, &stdout, &stderr)
	if err != nil {
		return "", fmt.Errorf("exec git diff: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("git diff exited with code %d: %s", exitCode, stderr.String())
	}

	untrackedDiff, err := o.collectUntrackedDiffs(ctx, sandbox)
	if err != nil {
		return "", err
	}
	return stdout.String() + untrackedDiff, nil
}

func (o *Orchestrator) resolveWorkspaceDiffBase(ctx context.Context, sandbox *Sandbox, baseCommitSHA, targetBranch string) string {
	if targetBranch == "" {
		return baseCommitSHA
	}

	escapedBranch := shellEscapeSingleQuote(targetBranch)
	var fetchErr bytes.Buffer
	// --end-of-options ensures the branch is always parsed as a refspec, never
	// as a git option, even if upstream ref validation is ever bypassed.
	fetchCmd := fmt.Sprintf("git fetch --quiet --no-tags --end-of-options origin '%s'", escapedBranch)
	fetchExit, fetchExecErr := o.provider.Exec(ctx, sandbox, fetchCmd, io.Discard, &fetchErr)

	var mbOut, mbErr bytes.Buffer
	mbCmd := fmt.Sprintf("git merge-base 'origin/%s' HEAD", escapedBranch)
	exitCode, err := o.provider.Exec(ctx, sandbox, mbCmd, &mbOut, &mbErr)
	if err != nil || exitCode != 0 {
		o.logger.Debug().
			Str("target_branch", targetBranch).
			Str("fallback_base_commit_sha", baseCommitSHA).
			Int("fetch_exit", fetchExit).
			AnErr("fetch_exec_err", fetchExecErr).
			Str("fetch_stderr", strings.TrimSpace(fetchErr.String())).
			Int("merge_base_exit", exitCode).
			AnErr("merge_base_exec_err", err).
			Str("merge_base_stderr", strings.TrimSpace(mbErr.String())).
			Msg("workspace diff: merge-base unavailable, falling back to base commit sha")
		return baseCommitSHA
	}
	mb := strings.TrimSpace(mbOut.String())
	if mb == "" {
		return baseCommitSHA
	}
	return mb
}

func (o *Orchestrator) collectUntrackedDiffs(ctx context.Context, sandbox *Sandbox) (string, error) {
	var stdout, stderr bytes.Buffer
	exitCode, err := o.provider.Exec(ctx, sandbox, "git ls-files --others --exclude-standard -- .", &stdout, &stderr)
	if err != nil {
		return "", fmt.Errorf("list untracked files: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("git ls-files exited with code %d: %s", exitCode, stderr.String())
	}

	var builder strings.Builder
	for _, filePath := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		filePath = strings.TrimSpace(filePath)
		if filePath == "" {
			continue
		}

		var fileStdout, fileStderr bytes.Buffer
		cmd := fmt.Sprintf("git diff --find-renames --binary --no-index -- /dev/null '%s'", shellEscapeSingleQuote(filePath))
		exitCode, err = o.provider.Exec(ctx, sandbox, cmd, &fileStdout, &fileStderr)
		if err != nil {
			return "", fmt.Errorf("diff untracked file %s: %w", filePath, err)
		}
		if exitCode != 0 && exitCode != 1 {
			return "", fmt.Errorf("git diff for untracked file %s exited with code %d: %s", filePath, exitCode, fileStderr.String())
		}
		builder.WriteString(fileStdout.String())
	}
	return builder.String(), nil
}

// isTokenExpiredError returns true if the error string indicates the Codex CLI
// received a 401 token_expired response from ChatGPT's backend API. This is
// used to trigger a single retry with a refreshed token.
//
// Note: these strings are intentionally NOT covered by isRefreshTokenError
// in the Codex adapter (which filters refresh_token_reused, invalid_grant, etc.).
// token_expired errors must flow through to result.Error so this retry can fire.
func isTokenExpiredError(errMsg string) bool {
	if errMsg == "" {
		return false
	}
	return strings.Contains(errMsg, "token_expired") ||
		strings.Contains(errMsg, "token is expired") ||
		strings.Contains(errMsg, "Provided authentication token is expired")
}

// retryOnTokenExpired checks whether the Codex CLI failed with a token_expired
// error and, if so, refreshes the token, re-injects auth.json, and retries
// execution once. Returns the (possibly updated) result and error.
func (o *Orchestrator) retryOnTokenExpired(
	ctx context.Context,
	agentType models.AgentType,
	orgID uuid.UUID,
	userID *uuid.UUID,
	sessionID uuid.UUID,
	writeCtx TranscriptWriteContext,
	sandbox *Sandbox,
	adapter AgentAdapter,
	execCtx context.Context,
	prompt *AgentPrompt,
	result *AgentResult,
	err error,
	runtimeTracker *runtimeProgressTracker,
	log zerolog.Logger,
) (*AgentResult, error) {
	if agentType != models.AgentTypeCodex || result == nil || !isTokenExpiredError(result.Error) {
		return result, err
	}

	log.Warn().Msg("codex CLI hit token_expired, refreshing token and retrying")

	var reinjected bool
	var reinjectErr error
	if sandbox.credentialResolution != nil && o.env.codingCredentials != nil {
		reinjected, reinjectErr = o.env.RefreshCodexAuthForCredential(ctx, orgID, sandbox, sandbox.credentialResolution.Credential)
	} else {
		reinjected, reinjectErr = o.env.InjectCodexAuthForUser(ctx, orgID, userID, sandbox)
	}
	if reinjectErr != nil {
		log.Warn().Err(reinjectErr).Msg("failed to re-inject codex auth for retry")
		return result, err
	}
	if !reinjected {
		return result, err
	}

	retryLogCh := make(chan LogEntry, 100)
	var retryLogWg sync.WaitGroup
	retryLogErrCh := make(chan error, 1)
	retryLogWg.Add(1)
	go func() {
		defer retryLogWg.Done()
		retryLogErrCh <- o.streamLogs(ctx, sessionID, orgID, agentType, writeCtx, retryLogCh, runtimeTracker)
	}()

	logAgentExecutionCredential(log, sandbox)
	result, err = adapter.Execute(execCtx, sandbox, prompt, retryLogCh)
	close(retryLogCh)
	retryLogWg.Wait()
	err = errors.Join(err, <-retryLogErrCh)

	log.Info().Msg("codex CLI retry after token refresh completed")
	return result, err
}

func (o *Orchestrator) retrySessionOnCredentialRateLimit(
	ctx context.Context,
	session *models.Session,
	writeCtx TranscriptWriteContext,
	sandboxCfg SandboxConfig,
	sandbox *Sandbox,
	adapter AgentAdapter,
	execCtx context.Context,
	prompt *AgentPrompt,
	result *AgentResult,
	err error,
	createBlockedMessage bool,
	stopRequested func() bool,
	runtimeTracker *runtimeProgressTracker,
	log zerolog.Logger,
) (*AgentResult, error, bool) {
	signal := parseCredentialFailureSignal(result, time.Now())
	if !signal.RateLimited {
		return result, err, false
	}

	o.shedOnRunResult(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, result, err, log, sandbox)
	if fallbackRetryStopped(execCtx, stopRequested) {
		logFallbackRetryStopped(log, session)
		return result, err, false
	}

	resolution := o.resolveSessionCredentials(ctx, session, sandboxCfg)
	if resolution.credentialLookupErr != nil {
		// A already executed and its input may be durably acknowledged. Settle
		// that result normally rather than replaying the turn on a lookup retry.
		log.Warn().Err(resolution.credentialLookupErr).Msg("fallback credential lookup failed after agent execution; preserving executed result")
		return result, err, false
	}
	refreshedEnv := resolution.Env
	if authErr := o.env.CheckAuth(session.AgentType, refreshedEnv); authErr != nil {
		logCredentialRateLimitBlocked(log, session, authErr)
		if createBlockedMessage {
			o.createContinueAuthFailureMessage(ctx, session, writeCtx.ThreadID, authErr, log)
		}
		return result, authErr, false
	}

	// Prepare the next attempt on its own value. Failed preparation can leave
	// the shared filesystem partially changed, so never harvest it; retain A's
	// binding with A's returned result until B is actually ready to execute.
	retrySandbox := sandboxWithCredentialResolution(sandbox, resolution, refreshedEnv)
	authBillingMode, authErr := o.prepareAgentAuthForRetry(ctx, session, writeCtx.ThreadID, retrySandbox, refreshedEnv)
	if authErr != nil {
		return result, authErr, false
	}
	// A stop can arrive while the fallback credential is prepared. Check again
	// before switching the binding so a stopped turn is never replayed.
	if fallbackRetryStopped(execCtx, stopRequested) {
		logFallbackRetryStopped(log, session)
		return result, err, false
	}
	*sandbox = *retrySandbox
	prompt.UsageHint.BillingMode = authBillingMode
	prompt.UsageHint = o.buildTokenUsageHint(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, refreshedEnv, prompt.UsageHint, sandbox)

	log.Info().
		Str("session_id", session.ID.String()).
		Str("agent_type", string(session.AgentType)).
		Msg("retrying agent session with fallback credential after rate-limit signal")

	retryLogCh := make(chan LogEntry, 100)
	var retryLogWg sync.WaitGroup
	retryLogErrCh := make(chan error, 1)
	retryLogWg.Add(1)
	go func() {
		defer retryLogWg.Done()
		retryLogErrCh <- o.streamLogs(ctx, session.ID, session.OrgID, session.AgentType, writeCtx, retryLogCh, runtimeTracker)
	}()
	logAgentExecutionCredential(log, sandbox)
	retryResult, retryErr := adapter.Execute(execCtx, sandbox, prompt, retryLogCh)
	close(retryLogCh)
	retryLogWg.Wait()
	retryErr = errors.Join(retryErr, <-retryLogErrCh)

	retryResult, retryErr = o.retryOnTokenExpired(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, session.ID, writeCtx, sandbox, adapter, execCtx, prompt, retryResult, retryErr, runtimeTracker, log)
	o.harvestExecutedClaudeCodeCredentials(ctx, session, sandbox, authBillingMode, log)
	if parseCredentialFailureSignal(retryResult, time.Now()).RateLimited {
		o.shedOnRunResult(ctx, session.AgentType, session.OrgID, session.TriggeredByUserID, retryResult, retryErr, log, sandbox)
		// Probe availability only. This candidate never executes, so keep the
		// sandbox bound to the fallback credential whose result is returned.
		probe := o.resolveSessionCredentials(ctx, session, sandboxCfg)
		if probe.credentialLookupErr != nil {
			// This probe cannot change an attempt that already ran. Preserve B's
			// result and error, and do not publish a misleading auth-block message.
			log.Warn().Err(probe.credentialLookupErr).Msg("credential availability probe failed after fallback execution; preserving executed result")
			return retryResult, retryErr, true
		}
		refreshedEnv = probe.Env
		if authErr := o.env.CheckAuth(session.AgentType, refreshedEnv); authErr != nil {
			logCredentialRateLimitBlocked(log, session, authErr)
			if createBlockedMessage {
				o.createContinueAuthFailureMessage(ctx, session, writeCtx.ThreadID, authErr, log)
			}
			return retryResult, authErr, true
		}
	}
	return retryResult, retryErr, true
}

func (o *Orchestrator) resolveSessionCredentials(ctx context.Context, session *models.Session, sandboxCfg SandboxConfig) *resolvedAgentEnv {
	resolution := o.env.ResolveForModelWithCredential(ctx, session.OrgID, session.AgentType, session.TriggeredByUserID, stringPtrValue(session.ModelOverride))
	refreshedEnv := refreshAgentCredentialEnv(sandboxCfg.Env, resolution.Env, session.AgentType)
	if refreshedEnv == nil {
		refreshedEnv = make(map[string]string)
	}
	applyDirectModelOverrideEnv(session.AgentType, session.ModelOverride, refreshedEnv)
	if branch := sandboxCfg.Env[sandboxauth.WorkingBranchEnvVar]; branch != "" {
		refreshedEnv[sandboxauth.WorkingBranchEnvVar] = branch
	}
	if _, ok := refreshedEnv["HOME"]; !ok {
		refreshedEnv["HOME"] = sandboxCfg.HomeDir
	}
	resolution.Env = refreshedEnv
	return resolution
}

// executionCredentialLookupFailure keeps a transient lookup failure separate
// from a definitive absent credential and from the agent's execution result.
type executionCredentialLookupFailure struct {
	cause error
}

func (e *executionCredentialLookupFailure) Error() string {
	return fmt.Sprintf("resolve execution credential: %s", e.cause)
}

func (e *executionCredentialLookupFailure) Unwrap() error { return e.cause }

type credentialLookupDeadLetterStore interface {
	FailCredentialLookupForDeadLetter(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, int, string) (bool, error)
}

func (o *Orchestrator) executionCredentialLookupError(ctx context.Context, session *models.Session, threadID *uuid.UUID, expectedTurn int, resolution *resolvedAgentEnv) error {
	if resolution == nil || resolution.credentialLookupErr == nil {
		return nil
	}
	err := &executionCredentialLookupFailure{cause: resolution.credentialLookupErr}
	explanation := "Coding credentials could not be loaded because of a temporary infrastructure error. Retry the session."
	nextSteps := []string{"Retry the session when the credential service is available"}
	if isCodeReviewTurnContext(ctx) {
		// Recheck failure receipts remain owned by their lease-fenced worker.
		return err
	}
	if isCodeReviewThreadTurn(session, threadID) {
		store, supported := o.sessionThreads.(credentialLookupDeadLetterStore)
		jobID, hasJob := jobctx.JobIDFromContext(ctx)
		if !supported || !hasJob || jobID == uuid.Nil || expectedTurn < 1 {
			return err
		}
		// Snapshot the exact unstarted job/turn. The store atomically checks
		// exhaustion, assessment ownership, and absence of a replacement runtime
		// before marking this thread; a later or unrelated failure cannot do so.
		sessionCopy, threadCopy := *session, *threadID
		jobctx.RegisterDeadLetterHook(ctx, func(hookCtx context.Context, terminalErr error) {
			if !errors.Is(terminalErr, err) {
				return
			}
			writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(hookCtx), 10*time.Second)
			defer cancelWrite()
			failed, persistErr := store.FailCredentialLookupForDeadLetter(writeCtx, sessionCopy.OrgID, sessionCopy.ID, threadCopy, jobID, expectedTurn, explanation)
			if persistErr != nil {
				o.logger.Error().Err(persistErr).
					Str("session_id", sessionCopy.ID.String()).Str("thread_id", threadCopy.String()).
					Msg("failed to persist exhausted review credential lookup")
			} else if failed {
				o.logger.Warn().Err(terminalErr).
					Str("session_id", sessionCopy.ID.String()).Str("thread_id", threadCopy.String()).
					Msg("recorded exhausted review credential lookup for controller reconciliation")
			}
		})
		return err
	}
	if session.Origin != models.SessionOriginCodeReview {
		o.registerSandboxInfraFailure(ctx, session, err.Error(), FailureCategoryTooling, explanation, nextSteps, "coding credential resolution")
	}
	return err
}

// sandboxWithCredentialResolution keeps execution-only credentials off the
// provider's shared sandbox handle, including handles returned during reuse.
func sandboxWithCredentialResolution(sandbox *Sandbox, resolution *resolvedAgentEnv, env map[string]string) *Sandbox {
	owned := *sandbox
	owned.credentialResolution = resolution
	owned.Env = cloneStringMap(env)
	owned.Metadata = cloneStringMap(sandbox.Metadata)
	return &owned
}

func logAgentExecutionCredential(log zerolog.Logger, sandbox *Sandbox) {
	if sandbox == nil || sandbox.credentialResolution == nil || sandbox.credentialResolution.Credential == nil {
		return
	}
	selection := sandbox.credentialResolution.Credential
	log.Info().
		Str("credential_id", selection.Credential.ID.String()).
		Str("credential_provider", string(selection.Credential.Provider)).
		Str("credential_scope", string(selection.Binding.CredentialScope)).
		Msg("agent execution credential selected")
}

func firstSandbox(sandboxes []*Sandbox) *Sandbox {
	if len(sandboxes) == 0 {
		return nil
	}
	return sandboxes[0]
}

func (o *Orchestrator) unifiedCodingCredentialIsAPIKeyForSandbox(ctx context.Context, orgID uuid.UUID, userID *uuid.UUID, provider models.ProviderName, sandbox *Sandbox) bool {
	if sandbox != nil && sandbox.credentialResolution != nil {
		selection := sandbox.credentialResolution.Credential
		if selection == nil {
			return false
		}
		cfg, compatible := compatibleCodingProviderConfig(selection.Credential.Provider, selection.Credential.Config)
		return compatible && codingProviderConfigIsAPIKey(cfg)
	}
	return o.env != nil && o.env.unifiedCodingCredentialIsAPIKey(ctx, orgID, userID, provider)
}

func applyDirectModelOverrideEnv(agentType models.AgentType, modelOverride *string, env map[string]string) {
	if env == nil || modelOverride == nil || strings.TrimSpace(*modelOverride) == "" {
		return
	}
	if agentType == models.AgentTypeOpenCode {
		// OpenCode accepts logical model IDs in stored session config, but its
		// CLI requires the resolved physical provider/model route. ResolveForModel
		// has already translated the override into OPENCODE_MODEL.
		return
	}
	if envVar := models.ModelEnvVarForAgentType(agentType); envVar != "" {
		env[envVar] = *modelOverride
	}
}

func refreshAgentCredentialEnv(current, resolved map[string]string, agentType models.AgentType) map[string]string {
	out := cloneStringMap(current)
	if out == nil {
		out = make(map[string]string)
	}
	clearAgentCredentialEnv(out, agentType)
	for k, v := range resolved {
		out[k] = v
	}
	return out
}

// RefreshAgentCredentialEnv replaces only the agent credential keys in current
// with a fresh AgentEnv.Resolve result, preserving execution-scoped values such
// as HOME, GitHub auth, internal API tokens, branch metadata, and socket paths.
func RefreshAgentCredentialEnv(current, resolved map[string]string, agentType models.AgentType) map[string]string {
	return refreshAgentCredentialEnv(current, resolved, agentType)
}

func clearAgentCredentialEnv(env map[string]string, agentType models.AgentType) {
	for _, key := range []string{
		internalAuthBlockedKey,
		internalAuthBlockedProviderKey,
		internalAuthBlockedRateLimitedUntilKey,
		internalAuthBlockedFallbackCandidatesUnavailableKey,
	} {
		delete(env, key)
	}
	switch agentType {
	case models.AgentTypeClaudeCode:
		delete(env, "ANTHROPIC_API_KEY")
		delete(env, "ANTHROPIC_AUTH_TOKEN")
		delete(env, "ANTHROPIC_BASE_URL")
		delete(env, "CLAUDE_CODE_OAUTH_TOKEN")
	case models.AgentTypeCodex:
		delete(env, "OPENAI_API_KEY")
		delete(env, "OPENAI_BASE_URL")
	case models.AgentTypeAmp:
		delete(env, "AMP_API_KEY")
	case models.AgentTypePi:
		delete(env, "PI_API_KEY")
	case models.AgentTypeOpenCode:
		delete(env, "OPENCODE_API_KEY")
		delete(env, "OPENCODE_BASE_URL")
		delete(env, "OPENCODE_BACKING_PROVIDER")
		delete(env, "OPENCODE_DISABLE_AUTOUPDATE")
		delete(env, "OPENCODE_DISABLE_DEFAULT_PLUGINS")
		delete(env, "OPENCODE_DISABLE_MODELS_FETCH")
		delete(env, "OPENCODE_CONFIG_CONTENT")
		delete(env, "OPENCODE_PERMISSION")
		delete(env, "OPENCODE_MODEL")
		delete(env, "ANTHROPIC_API_KEY")
		delete(env, "ANTHROPIC_BASE_URL")
		delete(env, "OPENAI_API_KEY")
		delete(env, "OPENAI_BASE_URL")
		delete(env, "GEMINI_API_KEY")
		delete(env, "OPENROUTER_API_KEY")
		delete(env, "OPENROUTER_BASE_URL")
	}
}

func (o *Orchestrator) prepareAgentAuthForRetry(ctx context.Context, session *models.Session, threadID *uuid.UUID, sandbox *Sandbox, env map[string]string) (TokenBillingMode, error) {
	switch session.AgentType {
	case models.AgentTypeCodex:
		if env["OPENAI_API_KEY"] != "" {
			return TokenBillingModeAPIKey, o.removeCodexAuthFile(ctx, sandbox)
		}
		return o.ensureCodexAuth(ctx, session, threadID, sandbox, env)
	case models.AgentTypeClaudeCode:
		return o.ensureClaudeCodeAuth(ctx, session, threadID, sandbox, env)
	default:
		return TokenBillingModeUnknown, nil
	}
}

func logCredentialRateLimitBlocked(log zerolog.Logger, session *models.Session, authErr error) {
	authLog := log.Error().Err(authErr).
		Str("session_id", session.ID.String()).
		Str("agent_type", string(session.AgentType))
	var structuredAuthErr *AuthError
	if errors.As(authErr, &structuredAuthErr) {
		authLog = authLog.
			Str("provider", string(structuredAuthErr.Provider)).
			Bool("fallback_candidates_unavailable", structuredAuthErr.FallbackCandidatesUnavailable)
		if structuredAuthErr.RateLimitedUntil != nil {
			authLog = authLog.Time("rate_limited_until", *structuredAuthErr.RateLimitedUntil)
		}
	}
	authLog.Msg("fallback credentials unavailable after rate-limit signal")
}

func (o *Orchestrator) createContinueAuthFailureMessage(ctx context.Context, session *models.Session, threadID *uuid.UUID, authErr error, log zerolog.Logger) {
	if o.sessionMessages == nil {
		return
	}
	errMsg := &models.SessionMessage{
		SessionID:  session.ID,
		OrgID:      session.OrgID,
		ThreadID:   threadID,
		TurnNumber: session.CurrentTurn + 1,
		Role:       models.MessageRoleAssistant,
		Content:    authErr.Error(),
	}
	if createErr := o.sessionMessages.Create(ctx, errMsg); createErr != nil {
		log.Error().Err(createErr).Msg("failed to create error message for auth pre-flight failure")
	}
}

// shedOnRunResult forwards rate-limit / auth-rejected signals from a finished
// run back into the unified credential store's in-process health cache so the
// next pickFromCodingProvider walk for the same (orgID, userID, provider)
// skips the just-failed credential until its TTL expires. The OAuth services
// independently flip persisted credential status to "invalid" on hard auth
// failures; this is the fast-path hint that prevents repeat picks before the
// resolver cache refreshes.
//
// Provider mapping is intentionally limited to agent types whose runtime auth
// flows go through AgentEnv credential selection. Unified Codex subscription
// rows are recorded under the OpenAI request provider too, so subscription
// usage-limit output sheds the picked subscription row and lets the retry pick
// the next Codex/OpenAI credential.
func (o *Orchestrator) shedOnRunResult(ctx context.Context, agentType models.AgentType, orgID uuid.UUID, userID *uuid.UUID, result *AgentResult, runErr error, log zerolog.Logger, sandboxes ...*Sandbox) {
	if o.env == nil || result == nil {
		return
	}
	provider := codingProviderForAgent(agentType)
	if provider == "" {
		return
	}
	signal := parseCredentialFailureSignal(result, time.Now())
	sandbox := firstSandbox(sandboxes)
	if sandbox != nil && sandbox.credentialResolution != nil {
		selection := sandbox.credentialResolution.Credential
		if selection == nil {
			return
		}
		boundLog := log.With().
			Str("cred_id", selection.Credential.ID.String()).
			Str("credential_provider", string(selection.Credential.Provider)).
			Str("credential_scope", string(selection.Binding.CredentialScope)).Logger()
		switch {
		case signal.AuthRejected:
			boundLog.Warn().Msg("shedding credential after auth-rejected signal in run result")
			o.env.ShedAuthRejectedForCredential(ctx, selection)
		case signal.RateLimited:
			boundLog.Warn().Time("rate_limited_until", signal.RateLimitedUntil).Msg("shedding credential after rate-limit signal in run result")
			o.env.ShedRateLimitedForCredential(ctx, selection, signal)
		}
		return
	}
	switch {
	case signal.AuthRejected:
		log.Warn().
			Str("agent_type", string(agentType)).
			Str("provider", string(provider)).
			Msg("shedding credential after auth-rejected signal in run result")
		o.env.ShedAuthRejectedWithContext(ctx, orgID, userID, provider)
	case signal.RateLimited:
		log.Warn().
			Str("agent_type", string(agentType)).
			Str("provider", string(provider)).
			Time("rate_limited_until", signal.RateLimitedUntil).
			Msg("shedding credential after rate-limit signal in run result")
		o.env.ShedRateLimitedWithSignal(ctx, orgID, userID, provider, signal)
	}
	_ = runErr // accepted for symmetry with the call sites; the result.Error string is the canonical signal today
}

const defaultCredentialRateLimitTTL = 15 * time.Minute

func parseCredentialFailureSignal(result *AgentResult, now time.Time) CredentialFailureSignal {
	if result == nil {
		return CredentialFailureSignal{}
	}
	msg := strings.TrimSpace(result.Error)
	lower := strings.ToLower(msg)
	if result.CredentialFailure != nil {
		signal := *result.CredentialFailure
		if msg != "" {
			signal.Message = msg
		}
		if signal.RateLimited && signal.RateLimitedUntil.IsZero() {
			signal.RateLimitedUntil = parseCredentialRateLimitUntil(lower, now)
			if signal.RateLimitedUntil.IsZero() {
				signal.RateLimitedUntil = now.Add(defaultCredentialRateLimitTTL)
			}
		}
		return signal
	}
	switch {
	case isAuthRejectedError(lower):
		return CredentialFailureSignal{AuthRejected: true, Message: msg}
	case isRateLimitedError(lower):
		until := parseCredentialRateLimitUntil(lower, now)
		if until.IsZero() {
			until = now.Add(defaultCredentialRateLimitTTL)
		}
		return CredentialFailureSignal{RateLimited: true, RateLimitedUntil: until, Message: msg}
	default:
		return CredentialFailureSignal{}
	}
}

// CredentialFailureSignalFromResult exposes the runtime credential-failure
// parser to service packages that execute adapters outside the orchestrator
// but still need to shed and retry the same unified coding credentials.
func CredentialFailureSignalFromResult(result *AgentResult, now time.Time) CredentialFailureSignal {
	return parseCredentialFailureSignal(result, now)
}

// codingProviderForAgent maps an agent type to the unified request provider
// used for credential picking and shedding.
func codingProviderForAgent(agentType models.AgentType) models.ProviderName {
	switch agentType {
	case models.AgentTypeClaudeCode:
		return models.ProviderAnthropic
	case models.AgentTypeCodex:
		return models.ProviderOpenAI
	case models.AgentTypeAmp:
		return models.ProviderAmp
	case models.AgentTypePi:
		return models.ProviderPi
	case models.AgentTypeOpenCode:
		return models.ProviderOpenCode
	default:
		return ""
	}
}

// isRateLimitedError matches the same surface as the failure classifier so
// shedding stays consistent with the user-facing api_error category.
func isRateLimitedError(errMsg string) bool {
	if errMsg == "" {
		return false
	}
	return strings.Contains(errMsg, "rate limit") ||
		strings.Contains(errMsg, "rate_limit") ||
		strings.Contains(errMsg, "429") ||
		strings.Contains(errMsg, "too many requests") ||
		strings.Contains(errMsg, "quota exceeded") ||
		strings.Contains(errMsg, "usage limit") ||
		strings.Contains(errMsg, "weekly limit")
}

// isAuthRejectedError detects 401-class signals indicating the credential is
// structurally bad (expired refresh, revoked, invalid key). Token-expired
// transients are excluded because retryOnTokenExpired already refreshed and
// retried; if that retry succeeded the result is clean, and if it failed the
// error text shifts to the strings matched here.
func isAuthRejectedError(errMsg string) bool {
	if errMsg == "" {
		return false
	}
	return strings.Contains(errMsg, "refresh_token_reused") ||
		strings.Contains(errMsg, "token_revoked") ||
		strings.Contains(errMsg, "token_invalidated") ||
		strings.Contains(errMsg, "access token could not be refreshed") ||
		strings.Contains(errMsg, "invalid_grant") ||
		strings.Contains(errMsg, "invalid api key") ||
		strings.Contains(errMsg, "invalid_api_key") ||
		strings.Contains(errMsg, "invalid api token") ||
		isInvalidAuthTokenMessage(errMsg) ||
		strings.Contains(errMsg, "401 unauthorized") ||
		strings.Contains(errMsg, "401 unauthenticated") ||
		strings.Contains(errMsg, "authentication_error")
}

func isInvalidAuthTokenMessage(errMsg string) bool {
	if !strings.Contains(errMsg, "invalid token") {
		return false
	}
	return strings.Contains(errMsg, "401") ||
		strings.Contains(errMsg, "unauthorized") ||
		strings.Contains(errMsg, "unauthenticated") ||
		strings.Contains(errMsg, "authentication") ||
		strings.Contains(errMsg, "auth") ||
		strings.Contains(errMsg, "api")
}

var (
	retryAfterRe     = regexp.MustCompile(`retry-after[=: ]+([0-9]+)`)
	tryAgainOnDateRe = regexp.MustCompile(`try again at ([a-z]{3,9}) ([0-9]{1,2})(?:st|nd|rd|th)?,?\s+([0-9]{4})\s+([0-9]{1,2})(?::([0-9]{2}))?\s*(am|pm)?`)
	tryAgainAtRe     = regexp.MustCompile(`try again at ([0-9]{1,2})(?::([0-9]{2}))?\s*(am|pm)?`)
	resetInSecondsRe = regexp.MustCompile(`(?:reset|retry)[^0-9]{0,20}in ([0-9]+) seconds?`)
	claudeResetAtRe  = regexp.MustCompile(`resets?\s+([a-z]{3,9})\s+([0-9]{1,2}),?\s+([0-9]{1,2})(?::([0-9]{2}))?\s*(am|pm)(?:\s*\(([^)]+)\))?`)
)

func parseCredentialRateLimitUntil(msg string, now time.Time) time.Time {
	if match := retryAfterRe.FindStringSubmatch(msg); len(match) == 2 {
		if seconds, err := strconv.Atoi(match[1]); err == nil && seconds > 0 {
			return now.Add(time.Duration(seconds) * time.Second)
		}
	}
	if match := resetInSecondsRe.FindStringSubmatch(msg); len(match) == 2 {
		if seconds, err := strconv.Atoi(match[1]); err == nil && seconds > 0 {
			return now.Add(time.Duration(seconds) * time.Second)
		}
	}
	if match := claudeResetAtRe.FindStringSubmatch(msg); len(match) == 7 {
		location := now.Location()
		if strings.EqualFold(strings.TrimSpace(match[6]), "utc") {
			location = time.UTC
		}
		monthName := strings.ToUpper(match[1][:1]) + match[1][1:]
		monthLayout := "January"
		if len(monthName) == 3 {
			monthLayout = "Jan"
		}
		parsedMonth, monthErr := time.Parse(monthLayout, monthName)
		day, dayErr := strconv.Atoi(match[2])
		hour, hourErr := strconv.Atoi(match[3])
		minute := 0
		var minuteErr error
		if match[4] != "" {
			minute, minuteErr = strconv.Atoi(match[4])
		}
		if monthErr == nil && dayErr == nil && hourErr == nil && minuteErr == nil && hour >= 1 && hour <= 12 && minute >= 0 && minute <= 59 {
			if hour == 12 {
				hour = 0
			}
			if strings.EqualFold(match[5], "pm") {
				hour += 12
			}
			until := time.Date(now.In(location).Year(), parsedMonth.Month(), day, hour, minute, 0, 0, location)
			if !until.After(now.In(location)) {
				until = until.AddDate(1, 0, 0)
			}
			return until
		}
	}
	if match := tryAgainOnDateRe.FindStringSubmatch(msg); len(match) == 7 {
		monthName := strings.ToUpper(match[1][:1]) + match[1][1:]
		monthLayout := "January"
		if len(monthName) == 3 {
			monthLayout = "Jan"
		}
		parsedMonth, monthErr := time.Parse(monthLayout, monthName)
		day, dayErr := strconv.Atoi(match[2])
		year, yearErr := strconv.Atoi(match[3])
		hour, hourErr := strconv.Atoi(match[4])
		minute := 0
		var minuteErr error
		if match[5] != "" {
			minute, minuteErr = strconv.Atoi(match[5])
		}
		if monthErr == nil && dayErr == nil && yearErr == nil && hourErr == nil && minuteErr == nil {
			switch match[6] {
			case "pm":
				if hour < 12 {
					hour += 12
				}
			case "am":
				if hour == 12 {
					hour = 0
				}
			}
			if day > 0 && hour >= 0 && hour <= 23 && minute >= 0 && minute <= 59 {
				candidate := time.Date(year, parsedMonth.Month(), day, hour, minute, 0, 0, now.Location())
				if candidate.After(now) && candidate.Day() == day {
					return candidate
				}
			}
		}
	}
	if match := tryAgainAtRe.FindStringSubmatch(msg); len(match) >= 2 {
		hour, err := strconv.Atoi(match[1])
		if err != nil {
			return time.Time{}
		}
		minute := 0
		if len(match) > 2 && match[2] != "" {
			parsedMinute, minuteErr := strconv.Atoi(match[2])
			if minuteErr != nil {
				return time.Time{}
			}
			minute = parsedMinute
		}
		if len(match) > 3 {
			switch match[3] {
			case "pm":
				if hour < 12 {
					hour += 12
				}
			case "am":
				if hour == 12 {
					hour = 0
				}
			}
		}
		if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
			return time.Time{}
		}
		candidate := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
		if !candidate.After(now) {
			candidate = candidate.Add(24 * time.Hour)
		}
		return candidate
	}
	return time.Time{}
}

// containerExitReason determines a granular exit reason for billing metadata
// based on the parent context state and the error returned from execution.
func containerExitReason(ctx context.Context, err error) string {
	if err == nil {
		return "completed"
	}
	// Check context first — a cancelled/timed-out context is the most
	// specific signal we have.
	if ctxErr := ctx.Err(); ctxErr != nil {
		if ctxErr == context.DeadlineExceeded {
			return "timeout"
		}
		return "cancelled"
	}
	return "failed"
}
