// Package adapters runtime helper. interactive_runtime.go owns the shared
// flow that turns an adapter's runtime profile into a live command handle,
// streams its output through line-oriented parser callbacks, registers the
// handle for cancellation, and tears everything down on exit.
//
// Adapters keep ownership of:
//
//   - prompt construction
//   - CLI argv assembly
//   - per-line parsing
//   - agent-specific result shaping (Diff, Summary, ...)
//
// Everything below — transport selection, cancellation registration, stream
// fanout, exit waiting, resource cleanup — is in this file so adapters never
// hand-roll wrapper scripts or pidfile mechanics.
package adapters

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/assembledhq/143/internal/services/agent"
)

// LineHandler processes a single non-empty line of output from the agent CLI.
// onStdout fires for stdout lines; onStderr fires for stderr lines on
// transports that keep them separated.
type LineHandler func(line []byte)

// InteractiveRunSpec describes the inputs to runInteractiveCommand. It is
// the adapter-facing layer over agent.InteractiveCommandSpec — it carries
// the parser callbacks and a few convenience knobs that keep adapters out
// of the transport business.
type InteractiveRunSpec struct {
	// Cmd is the fully-formed shell command line for the agent CLI. Must
	// not include any pidfile / PTY / interrupt scaffolding — that is the
	// runtime's job.
	Cmd string

	// Profile declares the runtime requirements (TTY, open stdin,
	// cancellation method).
	Profile agent.AgentRuntimeProfile

	// WorkingDir overrides the sandbox WorkDir. Empty means "sandbox default".
	WorkingDir string

	// OnStdout is invoked once per non-empty stdout line.
	OnStdout LineHandler

	// OnStderr is invoked once per non-empty stderr line on split-output
	// transports. Optional — when nil, stderr bytes are buffered and
	// returned via InteractiveRunResult.Stderr so adapters can surface
	// them in error messages.
	OnStderr LineHandler

	// Abort lets the adapter's own line handlers stop the command early,
	// for example when the CLI is stuck retrying a throttled credential.
	// Closing the channel delivers the profile's graceful interrupt and
	// force-stops the command if it is still running after AbortGrace.
	// runInteractiveCommand still waits for the provider to report the exit,
	// and returns an error when the provider cannot confirm it. Nil disables
	// early abort.
	Abort <-chan struct{}

	// AbortGrace bounds how long an aborted command may take to exit after
	// the graceful interrupt. Zero uses defaultAbortGrace.
	AbortGrace time.Duration
}

// InteractiveRunResult is the shared outcome of an interactive agent run.
type InteractiveRunResult struct {
	ExitCode int
	// Stderr is the buffered stderr stream when the caller did not pass
	// OnStderr. Bounded only by what the CLI emits — adapters should treat
	// it as best-effort diagnostic context, not raw user input.
	Stderr []byte
	// Aborted reports that InteractiveRunSpec.Abort fired before the
	// command exited on its own.
	Aborted bool
	// AbortErr is the interrupt or force-stop failure observed while
	// aborting, kept as diagnostic context.
	AbortErr error
	// ForceStopFailed reports that the abort escalated to a force-stop and
	// the force-stop returned an error. The provider may still have confirmed
	// the exit; adapters treat it as an unclean stop and must not let the
	// caller re-run the turn in the same sandbox.
	ForceStopFailed bool
	// SandboxDestroyed reports that the runtime destroyed the sandbox because
	// the provider could not confirm an aborted command exited. The next turn
	// finds the container gone and starts from the last snapshot.
	SandboxDestroyed bool
	// DestroyErr is the error from that destroy, if it failed.
	DestroyErr error
}

// withSandboxRetirement adds the outcome of an unconfirmed-stop sandbox
// destroy to err.
func (r InteractiveRunResult) withSandboxRetirement(err error) error {
	switch {
	case r.DestroyErr != nil:
		return errors.Join(err, fmt.Errorf("destroy sandbox after unconfirmed stop: %w", r.DestroyErr))
	case r.SandboxDestroyed:
		return fmt.Errorf("%w (sandbox destroyed so it cannot be reused)", err)
	default:
		return err
	}
}

const (
	defaultAbortGrace  = 10 * time.Second
	abortSignalTimeout = 30 * time.Second
)

const maxStreamLineBytes = 16 * 1024 * 1024

type streamLineTooLongError struct {
	LineBytes int
	MaxBytes  int
}

func (e *streamLineTooLongError) Error() string {
	return fmt.Sprintf("agent output line exceeded retained limit: line_bytes=%d max_bytes=%d", e.LineBytes, e.MaxBytes)
}

// runInteractiveCommand starts the agent CLI inside the sandbox via the
// provider's interactive capability, drives stdout/stderr through the
// supplied line handlers, registers the handle with the cancel registry
// (via the InteractiveHandleAttacher in ctx), waits for exit, and tears
// everything down. Adapters get back the exit code and any buffered stderr.
//
// The caller must do NO transport work itself — no pidfile pathing, no
// shell wrapping, no PTY allocation. If the command needs a TTY (e.g. Pi),
// declare it via Profile.RequiresTTY and the runtime will arrange it.
func runInteractiveCommand(ctx context.Context, sandbox *agent.Sandbox, spec InteractiveRunSpec) (InteractiveRunResult, error) {
	provider := agent.SandboxProviderFromContext(ctx)
	if provider == nil {
		return InteractiveRunResult{}, fmt.Errorf("sandbox provider not found in context")
	}
	interactive, ok := provider.(agent.InteractiveSandboxProvider)
	if !ok {
		return InteractiveRunResult{}, fmt.Errorf("sandbox provider %q does not support interactive commands", provider.Name())
	}

	cancelSpec := spec.Profile.Cancellation
	if cancelSpec.Method == "" {
		cancelSpec = agent.DefaultCancellationSpec
	}

	cmdSpec := agent.InteractiveCommandSpec{
		Cmd:              spec.Cmd,
		WorkingDir:       spec.WorkingDir,
		TTY:              spec.Profile.RequiresTTY,
		OpenStdin:        spec.Profile.RequiresOpenStdin,
		SplitOutput:      spec.Profile.PreferSplitOutput,
		CancellationSpec: cancelSpec,
	}

	handle, err := interactive.StartInteractiveCommand(ctx, sandbox, cmdSpec)
	if err != nil {
		return InteractiveRunResult{}, fmt.Errorf("start interactive command: %w", err)
	}

	var closeHandle sync.Once
	closeHandleFunc := func() {
		closeHandle.Do(func() {
			_ = handle.Close()
		})
	}

	// Defer order matters here. Defers run LIFO, so on return:
	//
	//   1. handle.Close() — releases the hijacked connection first so the
	//      demux goroutine exits and any in-flight Interrupt/Kill on the
	//      handle becomes a no-op.
	//   2. attacher.Detach() — only after the handle is dead, so the cancel
	//      registry never sees a "detached but still attempting work"
	//      handle.
	//
	// Reordering would let RequestStop call Interrupt on a closed handle
	// briefly, which is safe but noisy in logs.
	if attacher := agent.InteractiveHandleAttacherFromContext(ctx); attacher != nil {
		attacher.Attach(handle)
		defer attacher.Detach()
	}
	defer closeHandleFunc()

	var (
		stderrBuf     bytes.Buffer
		stdoutScanErr error
		stderrScanErr error
		stdoutScanMu  sync.Mutex
		stderrScanMu  sync.Mutex
		wg            sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := streamLines(handle.Stdout(), spec.OnStdout); err != nil {
			stdoutScanMu.Lock()
			stdoutScanErr = err
			stdoutScanMu.Unlock()
		}
	}()

	if !spec.Profile.RequiresTTY {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if spec.OnStderr != nil {
				if err := streamLines(handle.Stderr(), spec.OnStderr); err != nil {
					stderrScanMu.Lock()
					stderrScanErr = err
					stderrScanMu.Unlock()
				}
				return
			}
			_, _ = io.Copy(&stderrBuf, handle.Stderr())
		}()
	}

	exited := make(chan struct{})
	var (
		abortWg         sync.WaitGroup
		aborted         bool
		abortErr        error
		forceStopFailed bool
	)
	if spec.Abort != nil {
		abortWg.Add(1)
		go func() {
			defer abortWg.Done()
			select {
			case <-spec.Abort:
				aborted = true
				forceStopFailed, abortErr = abortInteractiveCommand(ctx, handle, cancelSpec, spec.AbortGrace, exited)
			case <-exited:
			}
		}()
	}

	exitCode, waitErr := handle.Wait(ctx)
	if errors.Is(waitErr, agent.ErrInteractiveExecStillRunning) && ctx.Err() == nil && spec.Abort != nil {
		// The output closed but the exec still runs. Once the output handlers
		// have seen every line, any abort they requested is visible; let it
		// escalate to a force-stop with the handle still open (rather than end
		// in its interrupt grace period), then check the exit again.
		wg.Wait()
		if abortRequested(spec.Abort) {
			abortWg.Wait()
			exitCode, waitErr = handle.Wait(ctx)
		}
	}
	close(exited)
	if waitErr != nil {
		closeHandleFunc()
	}
	// Wait returns when the connection drops; the streaming goroutines
	// finish draining trailing bytes shortly after. We must wait on them
	// before returning so callers see the full stderr buffer and any
	// scanner error.
	wg.Wait()
	abortWg.Wait()

	result := InteractiveRunResult{ExitCode: exitCode, Stderr: stderrBuf.Bytes(), Aborted: aborted, AbortErr: abortErr, ForceStopFailed: forceStopFailed}
	// An aborted command the provider still reports running may keep writing
	// to the workspace. Destroy the sandbox so no later turn reuses it. A
	// confirmed exit (even after a signal helper error) or an inconclusive
	// inspection leaves the sandbox to the usual holder-aware cleanup, and a
	// Wait error after the caller's own cancellation is left to its cancel
	// handling.
	if aborted && errors.Is(waitErr, agent.ErrInteractiveExecStillRunning) && ctx.Err() == nil {
		destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortSignalTimeout)
		result.DestroyErr = provider.Destroy(destroyCtx, sandbox)
		cancel()
		result.SandboxDestroyed = result.DestroyErr == nil
	}
	switch {
	case waitErr != nil:
		return result, waitErr
	case stdoutScanErr != nil:
		return result, fmt.Errorf("read agent stdout: %w", stdoutScanErr)
	case stderrScanErr != nil:
		return result, fmt.Errorf("read agent stderr: %w", stderrScanErr)
	}
	return result, nil
}

func abortRequested(abort <-chan struct{}) bool {
	select {
	case <-abort:
		return true
	default:
		return false
	}
}

// abortInteractiveCommand delivers the graceful interrupt, then force-stops
// the command if it has not exited within grace. Signals use a context that
// survives the caller's cancellation so an abort racing shutdown still lands.
// forceStopFailed reports a force-stop that returned an error.
func abortInteractiveCommand(ctx context.Context, handle agent.InteractiveCommandHandle, spec agent.CancellationSpec, grace time.Duration, exited <-chan struct{}) (forceStopFailed bool, err error) {
	signalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortSignalTimeout)
	defer cancel()
	// The interrupt is moot once the command exits, so a slow signal helper
	// must not hold up the caller after Wait returns.
	go func() {
		select {
		case <-exited:
			cancel()
		case <-signalCtx.Done():
		}
	}()
	interruptErr := handle.Interrupt(signalCtx, spec)
	if errors.Is(interruptErr, agent.ErrUnsupportedInterruptMethod) && spec.Method != agent.CancellationMethodCtrlC {
		interruptErr = handle.Interrupt(signalCtx, agent.DefaultCancellationSpec)
	}
	if interruptErr == nil {
		if grace <= 0 {
			grace = defaultAbortGrace
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-exited:
			return false, nil
		case <-timer.C:
		}
	}
	select {
	case <-exited:
		return false, interruptErr
	default:
	}
	killCtx, killCancel := context.WithTimeout(context.WithoutCancel(ctx), abortSignalTimeout)
	defer killCancel()
	if err := handle.Kill(killCtx); err != nil {
		return true, errors.Join(interruptErr, fmt.Errorf("force-stop aborted command: %w", err))
	}
	if interruptErr != nil {
		return false, fmt.Errorf("interrupt aborted command: %w", interruptErr)
	}
	return false, nil
}

// streamLines reads from r and invokes handler for each newline-delimited
// line. Empty lines are skipped. The trailing partial line (no newline) is
// flushed once the reader hits EOF.
//
// Some agent CLIs emit one JSONL event per tool completion, with the entire
// command output embedded in that one line. Those lines can be many megabytes
// long, so this must not use bufio.Scanner: Scanner has a fixed token ceiling
// and stops reading once a line exceeds it, which can backpressure the Docker
// exec stream and wedge the agent. ReadSlice lets us keep draining fixed-size
// chunks while only assembling the current logical line. Lines above
// maxStreamLineBytes are drained but not retained, and a clear error is
// returned after the stream reaches EOF.
func streamLines(r io.Reader, handler LineHandler) error {
	if r == nil {
		return nil
	}
	if handler == nil {
		// Drain so the writer end can EOF.
		_, err := io.Copy(io.Discard, r)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			return err
		}
		return nil
	}

	reader := bufio.NewReaderSize(r, 64*1024)
	var line bytes.Buffer
	lineBytes := 0
	discardingLine := false
	var retainedErr error
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			content := fragment
			if err == nil {
				content = trimLineEnding(content)
			}
			lineBytes += len(content)
			if !discardingLine {
				if line.Len()+len(content) <= maxStreamLineBytes {
					if _, writeErr := line.Write(content); writeErr != nil {
						return writeErr
					}
				} else {
					discardingLine = true
					line = bytes.Buffer{}
				}
			}
		}
		switch {
		case err == nil:
			if lineErr := finishStreamLine(&line, handler, lineBytes, discardingLine); lineErr != nil && retainedErr == nil {
				retainedErr = lineErr
			}
			lineBytes = 0
			discardingLine = false
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if lineBytes > 0 || line.Len() > 0 {
				if lineErr := finishStreamLine(&line, handler, lineBytes, discardingLine); lineErr != nil && retainedErr == nil {
					retainedErr = lineErr
				}
			}
			return retainedErr
		default:
			return err
		}
	}
}

func finishStreamLine(line *bytes.Buffer, handler LineHandler, lineBytes int, discarding bool) error {
	if discarding {
		*line = bytes.Buffer{}
		return &streamLineTooLongError{LineBytes: lineBytes, MaxBytes: maxStreamLineBytes}
	}
	raw := line.Bytes()
	raw = bytes.TrimSuffix(raw, []byte("\r"))
	defer func() { *line = bytes.Buffer{} }()
	if len(raw) == 0 {
		return nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	buf := make([]byte, len(raw))
	copy(buf, raw)
	handler(buf)
	return nil
}

func trimLineEnding(fragment []byte) []byte {
	fragment = bytes.TrimSuffix(fragment, []byte("\n"))
	fragment = bytes.TrimSuffix(fragment, []byte("\r"))
	return fragment
}
