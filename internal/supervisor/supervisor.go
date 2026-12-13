// Package supervisor runs external processes and restarts them when they exit.
package supervisor

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Process describes a supervised child process.
type Process struct {
	// Name identifies the process in log lines.
	Name string
	// Build returns a fresh, not yet started command for every attempt. It
	// must not set Stderr; the supervisor captures it (and stdout, unless set). The supervisor
	// terminates the process (SIGTERM, then SIGKILL) when Run's context ends.
	Build func() (*exec.Cmd, error)
	// OnStart is called after the process started (optional).
	OnStart func()
	// OnExit is called after the process exited, with the Wait result (optional).
	OnExit func(err error)

	MinBackoff time.Duration // default 500ms
	MaxBackoff time.Duration // default 10s
	// StableAfter is how long a process must run before the backoff resets (default 10s).
	StableAfter time.Duration
	// StopTimeout is how long a process gets between SIGTERM and SIGKILL (default 5s).
	StopTimeout time.Duration

	Log *slog.Logger
}

// Run starts the process and restarts it until ctx is cancelled. It blocks.
func (p *Process) Run(ctx context.Context) {
	minB, maxB := p.MinBackoff, p.MaxBackoff
	if minB <= 0 {
		minB = 500 * time.Millisecond
	}
	if maxB <= 0 {
		maxB = 10 * time.Second
	}
	stable := p.StableAfter
	if stable <= 0 {
		stable = 10 * time.Second
	}
	stop := p.StopTimeout
	if stop <= 0 {
		stop = 5 * time.Second
	}
	log := p.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("process", p.Name)

	backoff := minB
	for attempt := 1; ctx.Err() == nil; attempt++ {
		started := time.Now()
		err := p.runOnce(ctx, log, stop, attempt)
		if ctx.Err() != nil {
			log.Info("process stopped")
			return
		}
		if time.Since(started) >= stable {
			backoff = minB
		}
		log.Warn("process exited, restarting", "err", err, "restart_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxB)
	}
}

func (p *Process) runOnce(ctx context.Context, log *slog.Logger, stop time.Duration, attempt int) error {
	cmd, err := p.Build()
	if err != nil {
		log.Error("cannot build command", "err", err)
		return err
	}
	// Bound the wait for output pipes held open by grandchildren.
	cmd.WaitDelay = stop
	tail := &tailBuffer{max: 20}
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	if cmd.Stdout == nil {
		cmd.Stdout = pw
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			tail.add(line)
			log.Debug("output", "line", line)
		}
	}()

	if err := cmd.Start(); err != nil {
		pw.Close()
		wg.Wait()
		log.Error("cannot start process", "err", err)
		return err
	}
	log.Info("process started", "pid", cmd.Process.Pid, "attempt", attempt)
	if p.OnStart != nil {
		p.OnStart()
	}

	// Wait for exit or cancellation.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case waitErr = <-done:
		case <-time.After(stop):
			_ = cmd.Process.Kill()
			waitErr = <-done
		}
	}
	pw.Close()
	wg.Wait()
	if p.OnExit != nil {
		p.OnExit(waitErr)
	}
	if ctx.Err() == nil {
		log.Error("process terminated", "err", waitErr, "last_output", tail.String())
	}
	return waitErr
}

type tailBuffer struct {
	mu    sync.Mutex
	max   int
	lines []string
}

func (t *tailBuffer) add(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, s)
	if len(t.lines) > t.max {
		t.lines = t.lines[len(t.lines)-t.max:]
	}
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, " | ")
}
