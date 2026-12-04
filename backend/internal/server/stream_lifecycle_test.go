package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/tools/remotecommand"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
)

// causeRecorder is a stream's cancel func that records every cause it is
// called with.
type causeRecorder struct {
	mu     sync.Mutex
	causes []error
}

func (c *causeRecorder) cancel(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.causes = append(c.causes, cause)
}

func (c *causeRecorder) snapshot() []error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]error(nil), c.causes...)
}

// waitForCause waits for the first recorded cause.
func (c *causeRecorder) waitForCause(t *testing.T) error {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if causes := c.snapshot(); len(causes) > 0 {
			return causes[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("stream was never cancelled")
	return nil
}

func lifecycleTestServer() *Server {
	return &Server{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func allStreamEnds(e *streamEnds) []*streamEnd {
	return []*streamEnd{
		e.clusterRemoved, e.accessRevoked, e.tokenExpired, e.signedOut, e.sessionEnded,
		e.idleTimeout, e.serverRestarting, e.recordingUnavailable, e.recordingLimit,
	}
}

func TestStreamRegistry_CancelClusterEndsOnlyThatCluster(t *testing.T) {
	reg := newStreamRegistry(flowStreamEnds)
	var a1, a2, b, gone causeRecorder
	reg.add("a", a1.cancel)
	reg.add("a", a2.cancel)
	reg.add("b", b.cancel)
	remove := reg.add("a", gone.cancel)
	remove()

	reg.CancelCluster("a")

	for name, rec := range map[string]*causeRecorder{"a1": &a1, "a2": &a2} {
		if causes := rec.snapshot(); len(causes) != 1 || causes[0] != flowStreamEnds.clusterRemoved {
			t.Errorf("%s causes = %v, want one cluster_removed", name, causes)
		}
	}
	if causes := b.snapshot(); len(causes) != 0 {
		t.Errorf("other cluster's stream was cancelled: %v", causes)
	}
	if causes := gone.snapshot(); len(causes) != 0 {
		t.Errorf("removed stream was cancelled: %v", causes)
	}
}

func TestStreamRegistry_CancelAllEndsEveryStream(t *testing.T) {
	reg := newStreamRegistry(flowStreamEnds)
	recs := make([]causeRecorder, 3)
	reg.add("a", recs[0].cancel)
	reg.add("a", recs[1].cancel)
	reg.add("b", recs[2].cancel)

	reg.CancelAll(flowStreamEnds.serverRestarting)

	for i := range recs {
		if causes := recs[i].snapshot(); len(causes) != 1 || causes[0] != flowStreamEnds.serverRestarting {
			t.Errorf("stream %d causes = %v, want one server_restarting", i, causes)
		}
	}
}

// Every registry New builds carries its ends, so eviction and shutdown can
// end each kind's streams with that kind's wording.
func TestStreamRegistry_EveryKindIsEvicted(t *testing.T) {
	regs := testServer(t).streamRegistries()
	if len(regs) != 2 {
		t.Fatalf("got %d stream registries, want flows and logs", len(regs))
	}
	for i, reg := range regs {
		if reg == nil || reg.ends == nil {
			t.Fatalf("registry %d is not built with its ends", i)
		}
	}
}

func TestWatchStream_EndsAtTokenExpiry(t *testing.T) {
	ctx, stop := context.WithCancel(context.WithValue(context.Background(), wsTokenExpiryKey{}, time.Now().Add(50*time.Millisecond)))
	defer stop()
	var rec causeRecorder

	lifecycleTestServer().watchStream(ctx, rec.cancel, flowStreamEnds, "test", time.Hour, func(context.Context) *streamEnd { return nil })

	if cause := rec.waitForCause(t); cause != flowStreamEnds.tokenExpired {
		t.Fatalf("cause = %v, want token_expired", cause)
	}
}

func TestWatchStream_ExpiryStopsWhenStreamEndsFirst(t *testing.T) {
	ctx, stop := context.WithCancel(context.WithValue(context.Background(), wsTokenExpiryKey{}, time.Now().Add(100*time.Millisecond)))
	var rec causeRecorder

	lifecycleTestServer().watchStream(ctx, rec.cancel, flowStreamEnds, "test", time.Hour, func(context.Context) *streamEnd { return nil })
	stop()
	time.Sleep(250 * time.Millisecond)

	if causes := rec.snapshot(); len(causes) != 0 {
		t.Fatalf("a stream that already ended was cancelled with %v", causes)
	}
}

func TestWatchStream_Revalidate(t *testing.T) {
	t.Run("an end cancels the stream", func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		var rec causeRecorder

		lifecycleTestServer().watchStream(ctx, rec.cancel, flowStreamEnds, "test", 10*time.Millisecond, func(context.Context) *streamEnd {
			return flowStreamEnds.accessRevoked
		})

		if cause := rec.waitForCause(t); cause != flowStreamEnds.accessRevoked {
			t.Fatalf("cause = %v, want access_revoked", cause)
		}
	})

	for name, revalidate := range map[string]func(context.Context) *streamEnd{
		"nothing leaves it running": func(context.Context) *streamEnd { return nil },
		"a panic leaves it running": func(context.Context) *streamEnd { panic("revalidate panicked") },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			var rec causeRecorder
			var mu sync.Mutex
			calls := 0

			lifecycleTestServer().watchStream(ctx, rec.cancel, flowStreamEnds, "test", 10*time.Millisecond, func(ctx context.Context) *streamEnd {
				mu.Lock()
				calls++
				mu.Unlock()
				return revalidate(ctx)
			})

			deadline := time.Now().Add(2 * time.Second)
			for {
				mu.Lock()
				n := calls
				mu.Unlock()
				if n >= 3 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("revalidate ran %d times, want at least 3", n)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if causes := rec.snapshot(); len(causes) != 0 {
				t.Fatalf("stream was cancelled with %v", causes)
			}
		})
	}
}

// The mobile client treats an error frame whose message contains "auth",
// "token" or "permission" as fatal and stops retrying, so no end may say
// any of them. Every kind's ends are built the same way; these are the
// kinds the plan adds.
func TestStreamEnds_MessagesAvoidMobileFatalWords(t *testing.T) {
	snake := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	kinds := map[string]*streamEnds{
		"flows":  flowStreamEnds,
		"logs":   logStreamEnds,
		"shells": newStreamEnds("the shell", "this shell"),
	}
	retryable := map[string]bool{"token_expired": true, "server_restarting": true}
	for kind, ends := range kinds {
		seen := map[string]bool{}
		for _, end := range append(allStreamEnds(ends), endRelayRestarted) {
			if end == nil {
				t.Fatalf("%s: an end is nil", kind)
			}
			lower := strings.ToLower(end.message)
			for _, word := range []string{"auth", "token", "permission"} {
				if strings.Contains(lower, word) {
					t.Errorf("%s %s message %q contains %q", kind, end.reason, end.message, word)
				}
			}
			if !snake.MatchString(end.reason) {
				t.Errorf("%s reason %q is not snake_case", kind, end.reason)
			}
			if seen[end.reason] {
				t.Errorf("%s reason %q is used twice", kind, end.reason)
			}
			seen[end.reason] = true
			if end != endRelayRestarted && end.retryable != retryable[end.reason] {
				t.Errorf("%s %s retryable = %v, want %v", kind, end.reason, end.retryable, retryable[end.reason])
			}
			var asEnd *streamEnd
			if !errors.As(end, &asEnd) || end.Error() != end.reason {
				t.Errorf("%s %s does not work as a cancel cause", kind, end.reason)
			}
		}
	}
}

// Flows keep the exact wording they had before the shared lifecycle.
func TestStreamEnds_FlowMessagesUnchanged(t *testing.T) {
	want := map[*streamEnd]string{
		flowStreamEnds.clusterRemoved: "the cluster was removed from k8sCenter; the flow stream ended",
		flowStreamEnds.accessRevoked:  "your access to these flows was revoked; the flow stream ended",
		flowStreamEnds.tokenExpired:   "your session needs refreshing; reconnecting",
		endRelayRestarted:             "Hubble Relay restarted; reconnecting",
	}
	for end, msg := range want {
		if end.message != msg {
			t.Errorf("%s message = %q, want %q", end.reason, end.message, msg)
		}
	}
}

func setSessionEpochRecheck(t *testing.T, d time.Duration) {
	t.Helper()
	prev := sessionEpochRecheckInterval
	sessionEpochRecheckInterval = d
	t.Cleanup(func() { sessionEpochRecheckInterval = prev })
}

// A watched stream keeps running while its session is current and the
// epoch cannot be read, and ends with sessionEnded once the epoch moves.
// Other providers are never looked up.
func TestWatchSessionEpoch(t *testing.T) {
	setSessionEpochRecheck(t, 10*time.Millisecond)
	s := lifecycleTestServer()
	src := &stubEpochs{epochs: map[string]int64{"alice": 2}}
	s.TokenValidator = auth.NewTokenValidator(auth.NewTokenManager([]byte("test-signing-key-minimum-32-bytes")), src)

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	rec := &causeRecorder{}
	stop := func(cause error) { rec.cancel(cause); cancel(cause) }
	s.watchSessionEpoch(ctx, stop, logStreamEnds.sessionEnded, &auth.User{ID: "alice", Provider: "local", SessionEpoch: 2}, "test")

	time.Sleep(60 * time.Millisecond)
	src.set("alice", 2, errors.New("connection refused"))
	s.TokenValidator.InvalidateEpoch("alice")
	time.Sleep(60 * time.Millisecond)
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("a current or unreadable session ended the stream: %v", got)
	}

	src.set("alice", 3, nil)
	s.TokenValidator.InvalidateEpoch("alice")
	if got := rec.waitForCause(t); got != logStreamEnds.sessionEnded {
		t.Fatalf("cause = %v; want sessionEnded", got)
	}

	before := src.lookups
	octx, ocancel := context.WithCancelCause(t.Context())
	defer ocancel(nil)
	s.watchSessionEpoch(octx, ocancel, logStreamEnds.sessionEnded, &auth.User{ID: "olivia", Provider: "oidc"}, "test")
	time.Sleep(50 * time.Millisecond)
	if octx.Err() != nil || src.lookups != before {
		t.Errorf("an OIDC stream was epoch-checked or ended")
	}
}

// ctxEchoExecutor is echoExecutor that also ends when its context does, as
// a real SPDY stream does.
type ctxEchoExecutor struct{}

func (e ctxEchoExecutor) Stream(o remotecommand.StreamOptions) error {
	return e.StreamWithContext(context.Background(), o)
}

func (ctxEchoExecutor) StreamWithContext(ctx context.Context, o remotecommand.StreamOptions) error {
	done := make(chan error, 1)
	go func() { done <- echoExecutor{}.StreamWithContext(ctx, o) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Covers AE10 on an open shell: within one re-check of the epoch moving,
// the shell ends with a session_ended frame.
func TestWSExec_EndsWhenSessionEpochMoves(t *testing.T) {
	setSessionEpochRecheck(t, 20*time.Millisecond)
	e := newWSExecTest(t, resources.NewAlwaysAllowAccessChecker())
	e.srv.ResourceHandler.ExecExecutor = func(_, _, _, _ string) (remotecommand.Executor, error) {
		return ctxEchoExecutor{}, nil
	}
	src := &stubEpochs{epochs: map[string]int64{"test-user": 0}}
	e.srv.TokenValidator = auth.NewTokenValidator(e.srv.TokenManager, src)
	conn := e.openShell(t)

	src.set("test-user", 1, nil)
	e.srv.TokenValidator.InvalidateEpoch("test-user")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("no session_ended frame: %v", err)
		}
		var msg map[string]any
		if json.Unmarshal(data, &msg) == nil && msg["type"] == "error" {
			if msg["reason"] != "session_ended" {
				t.Fatalf("final frame = %v; want session_ended", msg)
			}
			return
		}
	}
}

// Covers AE10 on an open local log tail.
func TestHandleWSLogs_LocalStreamEndsWhenSessionEpochMoves(t *testing.T) {
	setSessionEpochRecheck(t, 20*time.Millisecond)
	env := newLogsEnv(t, fakeLogAPI{}, true)
	src := &stubEpochs{epochs: map[string]int64{"alice": 0}}
	env.srv.TokenValidator = auth.NewTokenValidator(env.srv.TokenManager, src)
	conn := env.open(t, localToken(t, env.srv, "alice", 0), "", "local", "web-1")
	if msg := readFrame(t, conn); msg["type"] != "subscribed" {
		t.Fatalf("first frame = %v, want subscribed", msg)
	}

	src.set("alice", 1, nil)
	env.srv.TokenValidator.InvalidateEpoch("alice")
	if msg := readLogsUntilError(t, conn); msg["reason"] != "session_ended" || msg["retryable"] != nil {
		t.Fatalf("final frame = %v; want a non-retryable session_ended", msg)
	}
	waitLogStreamsDone(t)
}

// Covers AE10 on an open Loki log-search tail.
func TestHandleWSLogsSearch_TailEndsWhenSessionEpochMoves(t *testing.T) {
	setSessionEpochRecheck(t, 20*time.Millisecond)
	env := newLokiTailEnv(t, newFakeLokiTail(t, false), remoteLokiObjects()...)
	src := &stubEpochs{epochs: map[string]int64{"alice": 0}}
	env.srv.TokenValidator = auth.NewTokenValidator(env.srv.TokenManager, src)
	conn := env.dial(t, localToken(t, env.srv, "alice", 0))

	src.set("alice", 1, nil)
	env.srv.TokenValidator.InvalidateEpoch("alice")
	if msg := readLogsUntilError(t, conn); msg["reason"] != "session_ended" || msg["retryable"] != nil {
		t.Fatalf("final frame = %v; want a non-retryable session_ended", msg)
	}
	waitLokiTailsDone(t)
}
