package watcher

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type harness struct {
	w      *Watcher
	out    chan Event
	cancel context.CancelFunc
	done   chan struct{}
	roots  map[string]string
}

func start(t *testing.T, o Options, cams ...string) *harness {
	t.Helper()
	base := t.TempDir()
	roots := map[string]string{}
	for _, c := range cams {
		roots[c] = filepath.Join(base, c)
		if err := os.MkdirAll(roots[c], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	o.Roots = roots
	if o.Settle == 0 {
		o.Settle = 40 * time.Millisecond
	}
	o.Log = quiet()
	w, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{w: w, out: make(chan Event, 10), done: make(chan struct{}), roots: roots}
	var ctx context.Context
	ctx, h.cancel = context.WithCancel(context.Background())
	go func() { w.Run(ctx, h.out); close(h.done) }()
	t.Cleanup(func() { h.cancel(); <-h.done })
	return h
}

func (h *harness) expect(t *testing.T, path string) Event {
	t.Helper()
	select {
	case ev := <-h.out:
		if ev.Path != path {
			t.Fatalf("event path = %s, want %s", ev.Path, path)
		}
		return ev
	case <-time.After(3 * time.Second):
		t.Fatalf("no event for %s", path)
	}
	return Event{}
}

func (h *harness) expectNone(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case ev := <-h.out:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(d):
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectsClipInNestedNewDirectories(t *testing.T) {
	h := start(t, Options{}, "front", "back")
	p := filepath.Join(h.roots["front"], "2026", "12", "12", "Cam_00_20261212174134.mp4")
	write(t, p, "video-data")
	ev := h.expect(t, p)
	if ev.Camera != "front" {
		t.Fatalf("camera = %s", ev.Camera)
	}
	p2 := filepath.Join(h.roots["back"], "x.MP4")
	write(t, p2, "data")
	if ev := h.expect(t, p2); ev.Camera != "back" {
		t.Fatalf("camera = %s", ev.Camera)
	}
}

func TestIgnoresNonClipsAndEmptyFiles(t *testing.T) {
	h := start(t, Options{}, "front")
	write(t, filepath.Join(h.roots["front"], "snap.jpg"), "jpg")
	write(t, filepath.Join(h.roots["front"], "a.mp4.tmp"), "tmp")
	write(t, filepath.Join(h.roots["front"], "empty.mp4"), "")
	h.expectNone(t, 300*time.Millisecond)
}

func TestWaitsUntilUploadStops(t *testing.T) {
	h := start(t, Options{Settle: 80 * time.Millisecond}, "front")
	p := filepath.Join(h.roots["front"], "slow.mp4")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		_, _ = f.WriteString("chunk")
		time.Sleep(30 * time.Millisecond) // shorter than Settle: still uploading
	}
	h.expectNone(t, 20*time.Millisecond)
	f.Close()
	h.expect(t, p)
	h.expectNone(t, 300*time.Millisecond) // exactly one event
}

func TestRenameIntoPlaceIsDetected(t *testing.T) {
	h := start(t, Options{}, "front")
	tmp := filepath.Join(h.roots["front"], "upload.tmp")
	final := filepath.Join(h.roots["front"], "final.mp4")
	write(t, tmp, "payload")
	if err := os.Rename(tmp, final); err != nil {
		t.Fatal(err)
	}
	h.expect(t, final)
}

func TestValidationRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	h := start(t, Options{
		Validate: func(string) error {
			if calls.Add(1) < 3 {
				return errors.New("moov atom missing")
			}
			return nil
		},
		RetryDelay: 20 * time.Millisecond,
	}, "front")
	p := filepath.Join(h.roots["front"], "v.mp4")
	write(t, p, "data")
	h.expect(t, p)
	if calls.Load() != 3 {
		t.Fatalf("validate calls = %d", calls.Load())
	}
}

func TestValidationGivesUp(t *testing.T) {
	var calls atomic.Int32
	h := start(t, Options{
		Validate:        func(string) error { calls.Add(1); return errors.New("broken") },
		ValidateRetries: 2,
		RetryDelay:      15 * time.Millisecond,
	}, "front")
	write(t, filepath.Join(h.roots["front"], "bad.mp4"), "data")
	h.expectNone(t, 500*time.Millisecond)
	if calls.Load() != 3 { // first try + 2 retries
		t.Fatalf("validate calls = %d", calls.Load())
	}
}

func TestFileDeletedBeforeSettled(t *testing.T) {
	h := start(t, Options{Settle: 100 * time.Millisecond}, "front")
	p := filepath.Join(h.roots["front"], "gone.mp4")
	write(t, p, "x")
	time.Sleep(20 * time.Millisecond)
	_ = os.Remove(p)
	h.expectNone(t, 400*time.Millisecond)
}

func TestNoDuplicateEventForSameUnchangedFile(t *testing.T) {
	h := start(t, Options{}, "front")
	p := filepath.Join(h.roots["front"], "dup.mp4")
	write(t, p, "data")
	h.expect(t, p)
	// a late event for the unchanged file (e.g. attribute touch via write of same size/mtime)
	h.w.schedule(p)
	h.expectNone(t, 300*time.Millisecond)
	// after deletion and re-upload it is a new clip again
	_ = os.Remove(p)
	time.Sleep(100 * time.Millisecond)
	write(t, p, "data2")
	h.expect(t, p)
}

func TestExistingSortedByModTime(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "front")
	a := filepath.Join(root, "2026", "a.mp4")
	b := filepath.Join(root, "b.mp4")
	c := filepath.Join(root, "c.mp4")
	write(t, a, "1")
	write(t, b, "2")
	write(t, c, "3")
	write(t, filepath.Join(root, "x.jpg"), "4")
	now := time.Now()
	_ = os.Chtimes(b, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(a, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(c, now.Add(-1*time.Hour), now.Add(-1*time.Hour))
	w, err := New(Options{Roots: map[string]string{"front": root}, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer w.fsw.Close()
	got := w.Existing()
	if len(got) != 3 || got[0].Path != b || got[1].Path != a || got[2].Path != c || got[0].Camera != "front" {
		t.Fatalf("existing = %+v", got)
	}
}

func TestNewCreatesMissingRootsAndFailsOnBadRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "new", "cam")
	w, err := New(Options{Roots: map[string]string{"cam": root}, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	w.fsw.Close()
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		t.Fatal("root not created")
	}
	file := filepath.Join(base, "file")
	_ = os.WriteFile(file, []byte("x"), 0o644)
	if _, err := New(Options{Roots: map[string]string{"cam": filepath.Join(file, "sub")}, Log: quiet()}); err == nil {
		t.Fatal("expected error for unusable root")
	}
}

func TestCameraOfPicksMatchingRoot(t *testing.T) {
	w := &Watcher{o: Options{Roots: map[string]string{"a": "/data/a", "ab": "/data/ab"}}}
	if c, ok := w.cameraOf("/data/ab/x.mp4"); !ok || c != "ab" {
		t.Fatalf("%s %v", c, ok)
	}
	if c, ok := w.cameraOf("/data/a/2026/x.mp4"); !ok || c != "a" {
		t.Fatalf("%s %v", c, ok)
	}
	if _, ok := w.cameraOf("/data/other/x.mp4"); ok {
		t.Fatal("unexpected match")
	}
	if _, ok := w.cameraOf("/data/a/../x.mp4"); ok {
		t.Fatal("unexpected match for escaped path")
	}
}

func TestStopsOnContextCancel(t *testing.T) {
	h := start(t, Options{}, "front")
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestRescanPicksUpClipsWithoutEvents(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "front")
	p := filepath.Join(root, "2026", "missed.mp4")
	write(t, p, "data") // exists before the watcher: no event will ever arrive
	w, err := New(Options{Roots: map[string]string{"front": root}, Settle: 30 * time.Millisecond, RescanInterval: 60 * time.Millisecond, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan Event, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx, out); close(done) }()
	defer func() { cancel(); <-done }()
	select {
	case ev := <-out:
		if ev.Path != p || ev.Camera != "front" {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rescan did not find the clip")
	}
	// already emitted and unchanged: no duplicates from later rescans
	select {
	case ev := <-out:
		t.Fatalf("duplicate event %+v", ev)
	case <-time.After(400 * time.Millisecond):
	}
}

func TestRescanDoesNotRetryRejectedClipUntilItChanges(t *testing.T) {
	var calls atomic.Int32
	h := start(t, Options{
		Validate:        func(string) error { calls.Add(1); return errors.New("broken") },
		ValidateRetries: 1,
		RetryDelay:      10 * time.Millisecond,
		RescanInterval:  50 * time.Millisecond,
	}, "front")
	p := filepath.Join(h.roots["front"], "bad.mp4")
	write(t, p, "data")
	time.Sleep(600 * time.Millisecond)
	first := calls.Load()
	if first != 2 { // first try + 1 retry, then rejected; rescans must not retry
		t.Fatalf("validate calls = %d, want 2", first)
	}
	// a changed file is validated again
	write(t, p, "different content")
	time.Sleep(600 * time.Millisecond)
	if calls.Load() <= first {
		t.Fatal("changed file was not re-validated")
	}
	h.expectNone(t, 10*time.Millisecond)
}

func TestRescanOnDemandWatchesNewDirectories(t *testing.T) {
	h := start(t, Options{}, "front")
	dir := filepath.Join(h.roots["front"], "late")
	_ = os.MkdirAll(dir, 0o755)
	h.w.Rescan() // must not panic and must register the directory
	p := filepath.Join(dir, "x.mp4")
	write(t, p, "data")
	h.expect(t, p)
}
