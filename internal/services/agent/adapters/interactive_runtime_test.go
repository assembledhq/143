package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/testutil"
)

// recordingAttacher captures the Attach/Detach calls runInteractiveCommand
// makes against the InteractiveHandleAttacher installed in the context.
type recordingAttacher struct {
	attached atomic.Int32
	detached atomic.Int32
	last     atomic.Pointer[agent.InteractiveCommandHandle]
}

func (a *recordingAttacher) Attach(h agent.InteractiveCommandHandle) {
	a.attached.Add(1)
	a.last.Store(&h)
}

func (a *recordingAttacher) Detach() {
	a.detached.Add(1)
}

// TestRunInteractiveCommand_AttachesAndDetachesHandle verifies the wiring
// the orchestrator depends on: when WithInteractiveHandleAttacher installed
// an attacher in the exec context, the runtime helper Attach()es the live
// handle on start and Detach()es on exit. Regressions here would silently
// break Stop / RequestStop in production because the cancel registry would
// hold no handle to interrupt.
func TestRunInteractiveCommand_AttachesAndDetachesHandle(t *testing.T) {
	t.Parallel()

	provider := testutil.NewMockSandboxProvider()
	rec := &recordingAttacher{}
	ctx := agent.WithSandboxProvider(context.Background(), provider)
	ctx = agent.WithInteractiveHandleAttacher(ctx, rec)

	res, err := runInteractiveCommand(ctx, &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
		Cmd: "agent",
		Profile: agent.AgentRuntimeProfile{
			Cancellation:      agent.DefaultCancellationSpec,
			PreferSplitOutput: true,
		},
		OnStdout: func([]byte) {},
	})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)

	require.Equal(t, int32(1), rec.attached.Load(),
		"runInteractiveCommand must Attach the live handle so RequestStop can deliver interrupts")
	require.Equal(t, int32(1), rec.detached.Load(),
		"runInteractiveCommand must Detach on exit so the registry never holds a stale handle")
	require.NotNil(t, rec.last.Load(), "attached handle pointer should be observable")
}

// TestRunInteractiveCommand_NoAttacher_NoOp ensures unit tests that drive an
// adapter without a CancelRegistry-attached context still work — the helper
// must tolerate a missing attacher silently.
func TestRunInteractiveCommand_NoAttacher_NoOp(t *testing.T) {
	t.Parallel()

	provider := testutil.NewMockSandboxProvider()
	ctx := agent.WithSandboxProvider(context.Background(), provider)

	res, err := runInteractiveCommand(ctx, &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
		Cmd: "agent",
		Profile: agent.AgentRuntimeProfile{
			Cancellation: agent.DefaultCancellationSpec,
		},
		OnStdout: func([]byte) {},
	})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
}

// TestRunInteractiveCommand_RequiresInteractiveProvider rejects providers
// that don't implement the optional capability instead of falling back to
// ExecStream — silent fallback would mean adapters running through a
// degraded transport without the cancel registry knowing.
func TestRunInteractiveCommand_RequiresInteractiveProvider(t *testing.T) {
	t.Parallel()

	provider := &nonInteractiveProvider{}
	ctx := agent.WithSandboxProvider(context.Background(), provider)

	_, err := runInteractiveCommand(ctx, &agent.Sandbox{ID: "t", WorkDir: "/w"}, InteractiveRunSpec{
		Cmd: "agent",
		Profile: agent.AgentRuntimeProfile{
			Cancellation: agent.DefaultCancellationSpec,
		},
		OnStdout: func([]byte) {},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not support interactive commands")
}

func TestRunInteractiveCommand_ClosesHandleBeforeWaitingForStreamsAfterContextCancellation(t *testing.T) {
	t.Parallel()

	handle := newBlockingInteractiveHandle()
	provider := testutil.NewMockSandboxProvider()
	provider.StartInteractiveCommandFn = func(context.Context, *agent.Sandbox, agent.InteractiveCommandSpec) (agent.InteractiveCommandHandle, error) {
		return handle, nil
	}

	ctx, cancel := context.WithCancel(agent.WithSandboxProvider(context.Background(), provider))
	done := make(chan error, 1)
	go func() {
		_, err := runInteractiveCommand(ctx, &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
			Cmd: "agent",
			Profile: agent.AgentRuntimeProfile{
				Cancellation:      agent.DefaultCancellationSpec,
				PreferSplitOutput: true,
			},
			OnStdout: func([]byte) {},
		})
		done <- err
	}()

	cancel()

	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled, "runInteractiveCommand should return the wait cancellation error")
			return true
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond, "runInteractiveCommand should close the handle before waiting for blocked stream readers")
	require.True(t, handle.Closed(), "context cancellation should close the handle and unblock stream readers")
}

func TestStreamLines_DeliversMultiMegabyteLine(t *testing.T) {
	t.Parallel()

	largeLine := strings.Repeat("x", 2*1024*1024)
	input := largeLine + "\nnext\n"
	var got []string

	err := streamLines(strings.NewReader(input), func(line []byte) {
		got = append(got, string(line))
	})

	require.NoError(t, err, "streamLines should not fail on lines larger than bufio.Scanner's token limit")
	require.Equal(t, []string{largeLine, "next"}, got, "streamLines should deliver oversized and subsequent lines intact")
}

func TestStreamLines_DeliversOversizedTrailingLineWithoutNewline(t *testing.T) {
	t.Parallel()

	largeLine := strings.Repeat("y", 2*1024*1024)
	var got []string

	err := streamLines(strings.NewReader(largeLine), func(line []byte) {
		got = append(got, string(line))
	})

	require.NoError(t, err, "streamLines should flush an oversized trailing line at EOF")
	require.Equal(t, []string{largeLine}, got, "streamLines should preserve a trailing line without a newline")
}

func TestStreamLines_DeliversLineAtRetainedLimit(t *testing.T) {
	t.Parallel()

	lineAtLimit := strings.Repeat("a", maxStreamLineBytes)
	var got []string

	err := streamLines(strings.NewReader(lineAtLimit+"\n"), func(line []byte) {
		got = append(got, string(line))
	})

	require.NoError(t, err, "streamLines should accept a line exactly at the retained limit")
	require.Equal(t, []string{lineAtLimit}, got, "streamLines should deliver a line exactly at the retained limit")
}

func TestStreamLines_DrainsAndReportsLinePastRetainedLimit(t *testing.T) {
	t.Parallel()

	input := strings.Repeat("z", maxStreamLineBytes+1024) + "\nnext\n"
	var got []string

	err := streamLines(strings.NewReader(input), func(line []byte) {
		got = append(got, string(line))
	})

	var tooLong *streamLineTooLongError
	require.ErrorAs(t, err, &tooLong, "streamLines should return a clear oversized-line error after draining the stream")
	require.Equal(t, maxStreamLineBytes, tooLong.MaxBytes, "oversized-line error should expose the retained line limit")
	require.Greater(t, tooLong.LineBytes, maxStreamLineBytes, "oversized-line error should expose the observed line size")
	require.Equal(t, []string{"next"}, got, "streamLines should keep draining and deliver later bounded lines after an oversized line")
}

func TestStreamLines_DrainsAndReportsTrailingLinePastRetainedLimit(t *testing.T) {
	t.Parallel()

	input := strings.Repeat("z", maxStreamLineBytes+1024)
	var got []string

	err := streamLines(strings.NewReader(input), func(line []byte) {
		got = append(got, string(line))
	})

	var tooLong *streamLineTooLongError
	require.ErrorAs(t, err, &tooLong, "streamLines should report an oversized trailing line at EOF")
	require.Empty(t, got, "streamLines should not deliver a line that exceeded the retained line limit")
}

// nonInteractiveProvider is a stand-alone SandboxProvider implementation
// that intentionally does NOT also implement InteractiveSandboxProvider.
// It returns trivial values for every required method.
type nonInteractiveProvider struct{}

func (p *nonInteractiveProvider) Name() string { return "non-interactive" }
func (p *nonInteractiveProvider) Create(context.Context, agent.SandboxConfig) (*agent.Sandbox, error) {
	return &agent.Sandbox{}, nil
}
func (p *nonInteractiveProvider) CloneRepo(context.Context, *agent.Sandbox, string, string, string) error {
	return nil
}
func (p *nonInteractiveProvider) Exec(context.Context, *agent.Sandbox, string, io.Writer, io.Writer) (int, error) {
	return 0, nil
}
func (p *nonInteractiveProvider) ExecStream(context.Context, *agent.Sandbox, string, func([]byte), io.Writer) (int, error) {
	return 0, nil
}
func (p *nonInteractiveProvider) ReadFile(context.Context, *agent.Sandbox, string) ([]byte, error) {
	return nil, nil
}
func (p *nonInteractiveProvider) WriteFile(context.Context, *agent.Sandbox, string, []byte) error {
	return nil
}
func (p *nonInteractiveProvider) Destroy(context.Context, *agent.Sandbox) error { return nil }
func (p *nonInteractiveProvider) IsAlive(context.Context, *agent.Sandbox) (bool, error) {
	return false, nil
}
func (p *nonInteractiveProvider) ConnectionInfo(context.Context, *agent.Sandbox) (*agent.SandboxConnectionInfo, error) {
	return nil, nil
}
func (p *nonInteractiveProvider) Snapshot(context.Context, *agent.Sandbox) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (p *nonInteractiveProvider) Restore(context.Context, *agent.Sandbox, io.Reader) error {
	return nil
}

var _ agent.SandboxProvider = (*nonInteractiveProvider)(nil)

type blockingInteractiveHandle struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter
	closed  chan struct{}
	once    sync.Once
}

func newBlockingInteractiveHandle() *blockingInteractiveHandle {
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	return &blockingInteractiveHandle{
		stdoutR: stdoutR,
		stdoutW: stdoutW,
		stderrR: stderrR,
		stderrW: stderrW,
		closed:  make(chan struct{}),
	}
}

func (h *blockingInteractiveHandle) ID() string                               { return "blocking" }
func (h *blockingInteractiveHandle) Stdout() io.Reader                        { return h.stdoutR }
func (h *blockingInteractiveHandle) Stderr() io.Reader                        { return h.stderrR }
func (h *blockingInteractiveHandle) WriteInput(context.Context, []byte) error { return nil }
func (h *blockingInteractiveHandle) CloseInput(context.Context) error         { return nil }
func (h *blockingInteractiveHandle) Interrupt(context.Context, agent.CancellationSpec) error {
	return nil
}
func (h *blockingInteractiveHandle) Kill(context.Context) error {
	return h.Close()
}
func (h *blockingInteractiveHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	case <-h.closed:
		return 0, nil
	}
}
func (h *blockingInteractiveHandle) Close() error {
	h.once.Do(func() {
		_ = h.stdoutW.Close()
		_ = h.stderrW.Close()
		close(h.closed)
	})
	return nil
}
func (h *blockingInteractiveHandle) Closed() bool {
	select {
	case <-h.closed:
		return true
	default:
		return false
	}
}

var _ agent.InteractiveCommandHandle = (*blockingInteractiveHandle)(nil)

// scriptedInteractiveHandle writes scripted output, then behaves like a CLI
// stuck retrying: it keeps running until interrupted (when it honors
// interrupts), force-stopped, or told to finish on its own.
type scriptedInteractiveHandle struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter

	honorInterrupt bool
	// interruptErr is returned by Interrupt, which then delivers nothing.
	interruptErr error
	// interruptBlocks makes Interrupt wait for its context, like a signal
	// helper whose connection stalled.
	interruptBlocks bool
	// waitErr is returned by Wait once the command ends, like a provider that
	// cannot confirm the exec stopped.
	waitErr error
	// stillRunningUntilKilled makes Wait report the exec still running until
	// Kill is called, like output that closed before the process exited.
	stillRunningUntilKilled bool
	// killErr is returned by Kill after it closes the streams, like a
	// force-stop whose signal failed but whose connection still closed.
	killErr error

	mu         sync.Mutex
	interrupts int
	killed     bool
	exitCode   int
	done       chan struct{}
	once       sync.Once
}

func newScriptedInteractiveHandle(stdout, stderr []string, honorInterrupt bool, exitAfterWrite *int) *scriptedInteractiveHandle {
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	h := &scriptedInteractiveHandle{
		stdoutR:        stdoutR,
		stdoutW:        stdoutW,
		stderrR:        stderrR,
		stderrW:        stderrW,
		honorInterrupt: honorInterrupt,
		done:           make(chan struct{}),
	}
	// Stderr is written before stdout so a stdout line that triggers an
	// abort cannot close the pipes before the stderr script is delivered.
	// Pipe writes return once the runtime has read them.
	go func() {
		writeScriptedLines(stderrW, stderr)
		writeScriptedLines(stdoutW, stdout)
		if exitAfterWrite != nil {
			h.finish(*exitAfterWrite)
		}
	}()
	return h
}

func writeScriptedLines(w *io.PipeWriter, lines []string) {
	for _, line := range lines {
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return
		}
	}
}

func (h *scriptedInteractiveHandle) finish(exitCode int) {
	h.once.Do(func() {
		h.mu.Lock()
		h.exitCode = exitCode
		h.mu.Unlock()
		_ = h.stdoutW.Close()
		_ = h.stderrW.Close()
		close(h.done)
	})
}

func (h *scriptedInteractiveHandle) ID() string                               { return "scripted" }
func (h *scriptedInteractiveHandle) Stdout() io.Reader                        { return h.stdoutR }
func (h *scriptedInteractiveHandle) Stderr() io.Reader                        { return h.stderrR }
func (h *scriptedInteractiveHandle) WriteInput(context.Context, []byte) error { return nil }
func (h *scriptedInteractiveHandle) CloseInput(context.Context) error         { return nil }
func (h *scriptedInteractiveHandle) Interrupt(ctx context.Context, _ agent.CancellationSpec) error {
	h.mu.Lock()
	h.interrupts++
	h.mu.Unlock()
	if h.interruptBlocks {
		<-ctx.Done()
		return ctx.Err()
	}
	if h.interruptErr != nil {
		return h.interruptErr
	}
	if h.honorInterrupt {
		h.finish(130)
	}
	return nil
}
func (h *scriptedInteractiveHandle) Kill(context.Context) error {
	h.mu.Lock()
	h.killed = true
	h.mu.Unlock()
	h.finish(137)
	return h.killErr
}
func (h *scriptedInteractiveHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	case <-h.done:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waitErr != nil {
		return -1, h.waitErr
	}
	if h.stillRunningUntilKilled && !h.killed {
		return -1, agent.ErrInteractiveExecStillRunning
	}
	return h.exitCode, nil
}
func (h *scriptedInteractiveHandle) Close() error {
	h.finish(-1)
	return nil
}
func (h *scriptedInteractiveHandle) stopCalls() (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.interrupts, h.killed
}

var _ agent.InteractiveCommandHandle = (*scriptedInteractiveHandle)(nil)

func TestRunInteractiveCommand_AbortStopsCommandAndWaitsForExit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		honorInterrupt bool
		wantExit       int
		wantKilled     bool
	}{
		{name: "graceful interrupt ends the command", honorInterrupt: true, wantExit: 130, wantKilled: false},
		{name: "ignored interrupt escalates to force-stop", honorInterrupt: false, wantExit: 137, wantKilled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handle := newScriptedInteractiveHandle([]string{"retrying", "stuck"}, []string{"diagnostic"}, tt.honorInterrupt, nil)
			provider := testutil.NewMockSandboxProvider()
			provider.StartInteractiveCommandFn = func(context.Context, *agent.Sandbox, agent.InteractiveCommandSpec) (agent.InteractiveCommandHandle, error) {
				return handle, nil
			}
			abort := make(chan struct{})
			var abortOnce sync.Once
			res, err := runInteractiveCommand(agent.WithSandboxProvider(context.Background(), provider), &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
				Cmd:     "agent",
				Profile: agent.AgentRuntimeProfile{Cancellation: agent.DefaultCancellationSpec, PreferSplitOutput: true},
				OnStdout: func(line []byte) {
					if string(line) == "stuck" {
						abortOnce.Do(func() { close(abort) })
					}
				},
				Abort:      abort,
				AbortGrace: 20 * time.Millisecond,
			})
			require.NoError(t, err, "an aborted command that exits should not be reported as a transport failure")
			require.True(t, res.Aborted, "the result should record that the adapter aborted the command")
			require.NoError(t, res.AbortErr, "interrupt and force-stop should both succeed against the test handle")
			require.Equal(t, tt.wantExit, res.ExitCode, "the result should carry the exit code of the stopped command")
			interrupts, killed := handle.stopCalls()
			require.Equal(t, 1, interrupts, "abort should deliver exactly one graceful interrupt")
			require.Equal(t, tt.wantKilled, killed, "force-stop should only follow an ignored interrupt")
			require.Equal(t, "diagnostic\n", string(res.Stderr), "stderr written before the abort should stay buffered")
		})
	}
}

func TestRunInteractiveCommand_ExitReleasesStalledInterrupt(t *testing.T) {
	t.Parallel()

	exitCode := 0
	handle := newScriptedInteractiveHandle([]string{"stuck"}, nil, false, nil)
	handle.interruptBlocks = true
	provider := testutil.NewMockSandboxProvider()
	provider.StartInteractiveCommandFn = func(context.Context, *agent.Sandbox, agent.InteractiveCommandSpec) (agent.InteractiveCommandHandle, error) {
		return handle, nil
	}
	abort := make(chan struct{})
	var abortOnce sync.Once
	started := time.Now()
	res, err := runInteractiveCommand(agent.WithSandboxProvider(context.Background(), provider), &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
		Cmd:     "agent",
		Profile: agent.AgentRuntimeProfile{Cancellation: agent.DefaultCancellationSpec, PreferSplitOutput: true},
		OnStdout: func(line []byte) {
			if string(line) != "stuck" {
				return
			}
			abortOnce.Do(func() {
				close(abort)
				// The command exits on its own while the interrupt is stuck.
				go func() {
					time.Sleep(20 * time.Millisecond)
					handle.finish(exitCode)
				}()
			})
		},
		Abort:      abort,
		AbortGrace: time.Minute,
	})
	require.NoError(t, err, "a command that exits on its own should not report a transport failure")
	require.Less(t, time.Since(started), 5*time.Second, "the caller should not wait out the signal timeout once the command has exited")
	require.True(t, res.Aborted, "the result should still record the abort")
	require.False(t, res.ForceStopFailed, "a command that exited needs no force-stop")
	_, killed := handle.stopCalls()
	require.False(t, killed, "a command that exited should not be force-stopped")
}

func TestRunInteractiveCommand_UnconfirmedAbortDestroysSandbox(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		killErr       error
		waitErr       error
		wantDestroyed bool
	}{
		{name: "confirmed force-stop keeps the sandbox"},
		{name: "failed force-stop with a confirmed exit keeps the sandbox", killErr: errors.New("inspect signal helper: exec failed")},
		{name: "exec still reported running destroys the sandbox", waitErr: fmt.Errorf("%w: deadline exceeded", agent.ErrInteractiveExecStillRunning), wantDestroyed: true},
		{name: "inconclusive inspection keeps the sandbox", waitErr: errors.New("inspect interactive exec: daemon unavailable")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handle := newScriptedInteractiveHandle([]string{"stuck"}, nil, false, nil)
			handle.killErr = tt.killErr
			handle.waitErr = tt.waitErr
			provider := testutil.NewMockSandboxProvider()
			provider.StartInteractiveCommandFn = func(context.Context, *agent.Sandbox, agent.InteractiveCommandSpec) (agent.InteractiveCommandHandle, error) {
				return handle, nil
			}
			abort := make(chan struct{})
			var abortOnce sync.Once
			res, _ := runInteractiveCommand(agent.WithSandboxProvider(context.Background(), provider), &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
				Cmd:        "agent",
				Profile:    agent.AgentRuntimeProfile{Cancellation: agent.DefaultCancellationSpec, PreferSplitOutput: true},
				OnStdout:   func([]byte) { abortOnce.Do(func() { close(abort) }) },
				Abort:      abort,
				AbortGrace: 10 * time.Millisecond,
			})
			require.True(t, res.Aborted, "the command should have been aborted")
			wantCalls := 0
			if tt.wantDestroyed {
				wantCalls = 1
			}
			require.Equal(t, wantCalls, provider.GetDestroyCalls(), "only an unconfirmed stop should destroy the sandbox")
			require.Equal(t, tt.wantDestroyed, res.SandboxDestroyed, "the result should report the destroy")
		})
	}
}

func TestRunInteractiveCommand_ForceStopsBeforeRetiringStillRunningExec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		killStops     bool
		wantDestroyed bool
	}{
		{name: "force-stop that ends the exec keeps the sandbox", killStops: true},
		{name: "exec still running after force-stop retires the sandbox", killStops: false, wantDestroyed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The output closes right after the abort, while the interrupt grace
			// period is still running and Docker still reports the exec.
			exitCode := 0
			handle := newScriptedInteractiveHandle([]string{"stuck"}, nil, false, &exitCode)
			if tt.killStops {
				handle.stillRunningUntilKilled = true
			} else {
				handle.waitErr = fmt.Errorf("%w: deadline exceeded", agent.ErrInteractiveExecStillRunning)
			}
			provider := testutil.NewMockSandboxProvider()
			provider.StartInteractiveCommandFn = func(context.Context, *agent.Sandbox, agent.InteractiveCommandSpec) (agent.InteractiveCommandHandle, error) {
				return handle, nil
			}
			abort := make(chan struct{})
			var abortOnce sync.Once
			res, _ := runInteractiveCommand(agent.WithSandboxProvider(context.Background(), provider), &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
				Cmd:        "agent",
				Profile:    agent.AgentRuntimeProfile{Cancellation: agent.DefaultCancellationSpec, PreferSplitOutput: true},
				OnStdout:   func([]byte) { abortOnce.Do(func() { close(abort) }) },
				Abort:      abort,
				AbortGrace: 50 * time.Millisecond,
			})
			_, killed := handle.stopCalls()
			require.True(t, killed, "the abort should escalate to a force-stop before any sandbox retirement")
			wantCalls := 0
			if tt.wantDestroyed {
				wantCalls = 1
			}
			require.Equal(t, wantCalls, provider.GetDestroyCalls(), "the sandbox should be retired only if the exec survives the force-stop")
			require.Equal(t, tt.wantDestroyed, res.SandboxDestroyed, "the result should report the retirement")
		})
	}
}

func TestRunInteractiveCommand_UnusedAbortLeavesCommandAlone(t *testing.T) {
	t.Parallel()

	exitCode := 0
	handle := newScriptedInteractiveHandle([]string{"done"}, nil, true, &exitCode)
	provider := testutil.NewMockSandboxProvider()
	provider.StartInteractiveCommandFn = func(context.Context, *agent.Sandbox, agent.InteractiveCommandSpec) (agent.InteractiveCommandHandle, error) {
		return handle, nil
	}
	res, err := runInteractiveCommand(agent.WithSandboxProvider(context.Background(), provider), &agent.Sandbox{ID: "t", WorkDir: "/w", HomeDir: "/h"}, InteractiveRunSpec{
		Cmd:      "agent",
		Profile:  agent.AgentRuntimeProfile{Cancellation: agent.DefaultCancellationSpec, PreferSplitOutput: true},
		OnStdout: func([]byte) {},
		Abort:    make(chan struct{}),
	})
	require.NoError(t, err, "a command that exits on its own should complete normally")
	require.False(t, res.Aborted, "an abort channel that never closes should not mark the run aborted")
	require.Equal(t, 0, res.ExitCode, "the command's own exit code should be preserved")
	interrupts, killed := handle.stopCalls()
	require.Equal(t, 0, interrupts, "no interrupt should be sent without an abort")
	require.False(t, killed, "no force-stop should be sent without an abort")
}
