package supervisor

import (
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func testLog(buf *syncBuf) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestRestartsWithBackoffAndLogsTail(t *testing.T) {
	var buf syncBuf
	var starts, exits atomic.Int32
	p := &Process{
		Name: "failer",
		Build: func() (*exec.Cmd, error) {
			return exec.Command("sh", "-c", "echo boom >&2; exit 3"), nil
		},
		OnStart:    func() { starts.Add(1) },
		OnExit:     func(error) { exits.Add(1) },
		MinBackoff: 10 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
		Log:        testLog(&buf),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	if starts.Load() < 3 || exits.Load() < 3 {
		t.Fatalf("starts=%d exits=%d", starts.Load(), exits.Load())
	}
	out := buf.String()
	for _, want := range []string{"process started", "process terminated", "last_output=boom", "restarting", "process=failer"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestStopsOnCancelAndTerminatesChild(t *testing.T) {
	var buf syncBuf
	started := make(chan struct{}, 1)
	p := &Process{
		Name:        "sleeper",
		Build:       func() (*exec.Cmd, error) { return exec.Command("sleep", "30"), nil },
		OnStart:     func() { started <- struct{}{} },
		StopTimeout: time.Second,
		Log:         testLog(&buf),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if !strings.Contains(buf.String(), "process stopped") {
		t.Fatalf("log: %s", buf.String())
	}
}

func TestKillsChildIgnoringSIGTERM(t *testing.T) {
	var buf syncBuf
	started := make(chan struct{}, 1)
	p := &Process{
		Name: "stubborn",
		Build: func() (*exec.Cmd, error) {
			return exec.Command("sh", "-c", "trap '' TERM; echo ready >&2; while true; do sleep 1; done"), nil
		},
		OnStart:     func() { started <- struct{}{} },
		StopTimeout: 200 * time.Millisecond,
		Log:         testLog(&buf),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	<-started
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return; child not killed")
	}
}

func TestBuildAndStartErrorsRetry(t *testing.T) {
	var buf syncBuf
	var builds atomic.Int32
	p := &Process{
		Name: "broken",
		Build: func() (*exec.Cmd, error) {
			if builds.Add(1)%2 == 1 {
				return nil, context.DeadlineExceeded
			}
			return exec.Command("/nonexistent/binary"), nil
		},
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
		Log:        testLog(&buf),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	out := buf.String()
	if builds.Load() < 3 || !strings.Contains(out, "cannot build command") || !strings.Contains(out, "cannot start process") {
		t.Fatalf("builds=%d log=%s", builds.Load(), out)
	}
}

func TestTailBufferKeepsLastLines(t *testing.T) {
	tb := &tailBuffer{max: 2}
	for _, l := range []string{"a", "b", "c"} {
		tb.add(l)
	}
	if tb.String() != "b | c" {
		t.Fatalf("tail = %q", tb.String())
	}
}

func TestCapturesStdoutToo(t *testing.T) {
	var buf syncBuf
	p := &Process{
		Name:       "talker",
		Build:      func() (*exec.Cmd, error) { return exec.Command("sh", "-c", "echo to-stdout; exit 1"), nil },
		MinBackoff: time.Hour,
		Log:        testLog(&buf),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	if !strings.Contains(buf.String(), "to-stdout") {
		t.Fatalf("stdout not captured:\n%s", buf.String())
	}
}
