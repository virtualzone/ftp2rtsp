package streamer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var testSpec = Spec{Width: 4, Height: 2, FPS: 200}

// ---- fakes ----

type fakeReader struct {
	frames [][]byte
	pos    int
	err    error // returned instead of EOF after frames
	closed bool
	gate   chan struct{} // if non-nil, each ReadFrame waits for a token
}

func (r *fakeReader) ReadFrame(buf []byte) error {
	if r.gate != nil {
		<-r.gate
	}
	if r.pos >= len(r.frames) {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	copy(buf, r.frames[r.pos])
	r.pos++
	return nil
}
func (r *fakeReader) Close() error { r.closed = true; return nil }

type fakeDecoder struct {
	mu      sync.Mutex
	readers map[string]*fakeReader
	openErr map[string]error
	opened  []string
}

func (d *fakeDecoder) Open(_ context.Context, path string, _ Spec) (FrameReader, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opened = append(d.opened, path)
	if err := d.openErr[path]; err != nil {
		return nil, err
	}
	r, ok := d.readers[path]
	if !ok {
		return nil, errors.New("unknown clip")
	}
	return r, nil
}

func (d *fakeDecoder) openedList() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.opened...)
}

type fakeSink struct {
	mu     sync.Mutex
	frames [][]byte
	err    error
}

func (s *fakeSink) WriteFrame(f []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.frames = append(s.frames, append([]byte(nil), f...))
	return nil
}
func (s *fakeSink) snapshot() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.frames...)
}
func (s *fakeSink) setErr(err error) { s.mu.Lock(); s.err = err; s.mu.Unlock() }

type fakeStore struct {
	mu       sync.Mutex
	frame    []byte
	loadErr  error
	saveErr  error
	saves    int
	lastSave []byte
}

func (s *fakeStore) Load(Spec) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame, s.loadErr
}
func (s *fakeStore) Save(_ Spec, f []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	s.lastSave = append([]byte(nil), f...)
	return s.saveErr
}
func (s *fakeStore) savedFrame() ([]byte, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSave, s.saves
}

type removals struct {
	mu   sync.Mutex
	list []string
	err  error
}

func (r *removals) Remove(p string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, p)
	return r.err
}
func (r *removals) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.list...)
}

func frame(v byte) []byte { return bytes.Repeat([]byte{v}, testSpec.FrameSize()) }

func newReader(vals ...byte) *fakeReader {
	r := &fakeReader{}
	for _, v := range vals {
		r.frames = append(r.frames, frame(v))
	}
	return r
}

type rig struct {
	s    *Streamer
	dec  *fakeDecoder
	sink *fakeSink
	st   *fakeStore
	rm   *removals
}

func newRig(t *testing.T, idleFPS int) *rig {
	t.Helper()
	r := &rig{
		dec:  &fakeDecoder{readers: map[string]*fakeReader{}, openErr: map[string]error{}},
		sink: &fakeSink{},
		st:   &fakeStore{},
		rm:   &removals{},
	}
	r.s = New(Options{
		Camera: "cam", Spec: testSpec, IdleFPS: idleFPS,
		Decoder: r.dec, Sink: r.sink, Store: r.st, Remove: r.rm.Remove,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return r
}

func (r *rig) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.s.Run(ctx); close(done) }()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Run did not stop")
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func contains(frames [][]byte, v byte) bool {
	for _, f := range frames {
		if f[0] == v {
			return true
		}
	}
	return false
}

// ---- tests ----

func TestSpecFrameSize(t *testing.T) {
	if (Spec{Width: 2560, Height: 1440}).FrameSize() != 2560*1440*3/2 {
		t.Fatal("frame size")
	}
}

func TestIdleServesBlackFrame(t *testing.T) {
	r := newRig(t, 100)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	eventually(t, "idle frames", func() bool { return len(r.sink.snapshot()) >= 3 })
	f := r.sink.snapshot()[0]
	if f[0] != 16 || f[testSpec.Width*testSpec.Height] != 128 {
		t.Fatalf("not black: %v", f[:4])
	}
	if r.s.Playing() {
		t.Fatal("must be idle")
	}
}

func TestInitRestoresStoredFrame(t *testing.T) {
	r := newRig(t, 100)
	r.st.frame = frame(77)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	eventually(t, "frames", func() bool { return len(r.sink.snapshot()) >= 1 })
	if r.sink.snapshot()[0][0] != 77 {
		t.Fatal("stored frame not served")
	}
}

func TestInitStoreLoadErrorFallsBackToBlack(t *testing.T) {
	r := newRig(t, 100)
	r.st.loadErr = errors.New("corrupt")
	r.s.Init(context.Background(), nil)
	if r.s.cur[0] != 16 {
		t.Fatal("expected black frame")
	}
}

func TestInitRecoversFromNewestClipAndDeletesAll(t *testing.T) {
	r := newRig(t, 100)
	r.dec.readers["old.mp4"] = newReader(1, 2)
	r.dec.openErr["broken.mp4"] = errors.New("moov atom not found")
	r.dec.readers["empty.mp4"] = newReader()
	r.dec.readers["new.mp4"] = newReader(8, 9)
	// order: oldest first; newest "new.mp4" wins
	r.s.Init(context.Background(), []string{"old.mp4", "broken.mp4", "new.mp4"})
	if r.s.cur[0] != 9 {
		t.Fatalf("cur = %d, want 9", r.s.cur[0])
	}
	if f, n := r.st.savedFrame(); n != 1 || f[0] != 9 {
		t.Fatalf("saved %d times, frame %v", n, f)
	}
	if got := r.rm.snapshot(); len(got) != 3 {
		t.Fatalf("removed %v", got)
	}
	if opened := r.dec.openedList(); len(opened) != 1 || opened[0] != "new.mp4" {
		t.Fatalf("only the newest clip should be opened, got %v", opened)
	}
}

func TestInitSkipsUnreadableAndEmptyClips(t *testing.T) {
	r := newRig(t, 100)
	r.dec.readers["good.mp4"] = newReader(5)
	r.dec.readers["empty.mp4"] = newReader()
	r.dec.openErr["bad.mp4"] = errors.New("bad")
	rd := newReader(1)
	rd.err = errors.New("decode failure")
	r.dec.readers["err.mp4"] = rd
	r.s.Init(context.Background(), []string{"good.mp4", "err.mp4", "empty.mp4", "bad.mp4"})
	if r.s.cur[0] != 5 {
		t.Fatalf("cur = %d", r.s.cur[0])
	}
}

func TestInitDoesNotRecoverWhenStoredFrameExists(t *testing.T) {
	r := newRig(t, 100)
	r.st.frame = frame(42)
	r.dec.readers["c.mp4"] = newReader(1)
	r.s.Init(context.Background(), []string{"c.mp4"})
	if r.s.cur[0] != 42 || len(r.dec.openedList()) != 0 {
		t.Fatal("must keep stored frame and not decode")
	}
	if len(r.rm.snapshot()) != 1 {
		t.Fatal("leftover clip must be deleted")
	}
}

func TestPlayClipThenHoldLastFrameAndDelete(t *testing.T) {
	r := newRig(t, 100)
	r.dec.readers["a.mp4"] = newReader(1, 2, 3)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	eventually(t, "clip deleted", func() bool { return len(r.rm.snapshot()) == 1 })
	eventually(t, "idle repeats last frame", func() bool {
		fr := r.sink.snapshot()
		n := 0
		for _, f := range fr {
			if f[0] == 3 {
				n++
			}
		}
		return n >= 3
	})
	fr := r.sink.snapshot()
	// order of distinct values must be black(16)?, 1, 2, 3
	var seq []byte
	for _, f := range fr {
		if len(seq) == 0 || seq[len(seq)-1] != f[0] {
			seq = append(seq, f[0])
		}
	}
	want := []byte{16, 1, 2, 3}
	if !bytes.Equal(seq, want) && !bytes.Equal(seq, want[1:]) {
		t.Fatalf("sequence = %v, want %v", seq, want)
	}
	eventually(t, "last frame stored", func() bool { f, n := r.st.savedFrame(); return n == 1 && f[0] == 3 })
	if got := r.rm.snapshot(); got[0] != "a.mp4" {
		t.Fatalf("removed %v", got)
	}
	if r.s.Playing() {
		t.Fatal("must be idle after clip")
	}
}

func TestPreemptNewerClipWhilePlaying(t *testing.T) {
	r := newRig(t, 100)
	gate := make(chan struct{}, 100)
	a := newReader(1, 2, 3, 4, 5, 6, 7, 8)
	a.gate = gate
	r.dec.readers["a.mp4"] = a
	r.dec.readers["b.mp4"] = newReader(50, 51)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	gate <- struct{}{}
	gate <- struct{}{}
	eventually(t, "a playing", func() bool { return contains(r.sink.snapshot(), 2) })
	r.s.Submit("b.mp4")
	// a is blocked in ReadFrame only if the gate is empty; release one token so the loop can proceed
	gate <- struct{}{}
	eventually(t, "b finished", func() bool { return contains(r.sink.snapshot(), 51) })
	if !a.closed {
		t.Fatal("pre-empted reader must be closed")
	}
	if a.pos > 3 {
		t.Fatalf("clip a kept playing: pos=%d", a.pos)
	}
	eventually(t, "both deleted", func() bool { return len(r.rm.snapshot()) == 2 })
	rem := r.rm.snapshot()
	if rem[0] != "a.mp4" || rem[1] != "b.mp4" {
		t.Fatalf("removed %v", rem)
	}
	eventually(t, "last stored frame is from b", func() bool { f, _ := r.st.savedFrame(); return len(f) > 0 && f[0] == 51 })
}

func TestPendingClipReplacedBeforeStart(t *testing.T) {
	r := newRig(t, 100)
	r.dec.readers["b.mp4"] = newReader(9)
	r.s.Submit("a.mp4")
	r.s.Submit("b.mp4")
	r.s.Submit("b.mp4") // same path again must not delete it
	if got := r.rm.snapshot(); len(got) != 1 || got[0] != "a.mp4" {
		t.Fatalf("removed %v", got)
	}
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	eventually(t, "b played", func() bool { return contains(r.sink.snapshot(), 9) })
	if ops := r.dec.openedList(); len(ops) != 1 || ops[0] != "b.mp4" {
		t.Fatalf("opened %v", ops)
	}
}

func TestOpenErrorDiscardsClip(t *testing.T) {
	r := newRig(t, 100)
	r.dec.openErr["x.mp4"] = errors.New("bad data")
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("x.mp4")
	eventually(t, "removed", func() bool { return len(r.rm.snapshot()) == 1 })
	if r.s.Playing() {
		t.Fatal("must stay idle")
	}
	if _, n := r.st.savedFrame(); n != 0 {
		t.Fatal("nothing should be stored")
	}
}

func TestDecodeErrorMidClipKeepsLastFrame(t *testing.T) {
	r := newRig(t, 100)
	rd := newReader(4, 5)
	rd.err = errors.New("corrupt nal")
	r.dec.readers["a.mp4"] = rd
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	eventually(t, "deleted", func() bool { return len(r.rm.snapshot()) == 1 })
	eventually(t, "frame stored", func() bool { f, n := r.st.savedFrame(); return n == 1 && f[0] == 5 })
}

func TestTruncatedClipCountsAsEnd(t *testing.T) {
	r := newRig(t, 100)
	rd := newReader(4)
	rd.err = io.ErrUnexpectedEOF
	r.dec.readers["a.mp4"] = rd
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	eventually(t, "stored", func() bool { _, n := r.st.savedFrame(); return n == 1 })
}

func TestEmptyClipDoesNotOverwriteStoredFrame(t *testing.T) {
	r := newRig(t, 100)
	r.dec.readers["a.mp4"] = newReader()
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	eventually(t, "deleted", func() bool { return len(r.rm.snapshot()) == 1 })
	if _, n := r.st.savedFrame(); n != 0 {
		t.Fatal("must not store a frame for an empty clip")
	}
}

func TestSinkErrorsAreTolerated(t *testing.T) {
	r := newRig(t, 100)
	r.sink.setErr(errors.New("encoder down"))
	r.dec.readers["a.mp4"] = newReader(1, 2)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	eventually(t, "clip consumed despite sink errors", func() bool { return len(r.rm.snapshot()) == 1 })
	r.sink.setErr(nil)
	eventually(t, "frames flow again", func() bool { return len(r.sink.snapshot()) > 0 })
}

func TestStoreAndRemoveErrorsAreNonFatal(t *testing.T) {
	r := newRig(t, 100)
	r.st.saveErr = errors.New("disk full")
	r.rm.err = errors.New("permission denied")
	r.dec.readers["a.mp4"] = newReader(1)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	defer stop()
	r.s.Submit("a.mp4")
	eventually(t, "removal attempted", func() bool { return len(r.rm.snapshot()) == 1 })
	eventually(t, "keeps streaming", func() bool { return contains(r.sink.snapshot(), 1) })
}

func TestMissingFileOnRemoveIsIgnored(t *testing.T) {
	r := newRig(t, 100)
	r.rm.err = os.ErrNotExist
	r.s.removeClip("gone.mp4") // must not panic or log an error path
}

func TestShutdownDeletesPlayingAndPendingClips(t *testing.T) {
	r := newRig(t, 100)
	gate := make(chan struct{}, 10)
	a := newReader(1, 2, 3)
	a.gate = gate
	r.dec.readers["a.mp4"] = a
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	r.s.Submit("a.mp4")
	gate <- struct{}{}
	eventually(t, "playing", func() bool { return r.s.Playing() })
	gate <- struct{}{}
	gate <- struct{}{}
	gate <- struct{}{}
	stop()
	if got := r.rm.snapshot(); len(got) == 0 {
		t.Fatal("playing clip must be cleaned up on shutdown")
	}
	// pending at shutdown
	r2 := newRig(t, 100)
	r2.s.pending = "late.mp4"
	r2.s.stop("shutdown")
	if got := r2.rm.snapshot(); len(got) != 1 || got[0] != "late.mp4" {
		t.Fatalf("removed %v", got)
	}
}

func TestIdleFPSDefaultsAndRealRemove(t *testing.T) {
	s := New(Options{Spec: testSpec, IdleFPS: 0})
	if s.o.IdleFPS != testSpec.FPS || s.o.Remove == nil || s.o.Log == nil {
		t.Fatal("defaults not applied")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "c.mp4")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.removeClip(p)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("file should be gone")
	}
}

func TestNoteSinkErrorRateLimit(t *testing.T) {
	r := newRig(t, 100)
	for i := 0; i < 5; i++ {
		r.s.noteSinkError(errors.New("x"))
	}
	if r.s.sinkErr.dropped != 5 || !r.s.sinkErr.failing {
		t.Fatalf("%+v", r.s.sinkErr)
	}
	r.s.noteSinkOK()
	if r.s.sinkErr.failing || r.s.sinkErr.dropped != 0 {
		t.Fatalf("%+v", r.s.sinkErr)
	}
}

// blockingStore blocks Save until released, to prove that persistence does not
// stall the frame feed.
type blockingStore struct {
	fakeStore
	release chan struct{}
	started chan struct{}
}

func (b *blockingStore) Save(spec Spec, f []byte) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	return b.fakeStore.Save(spec, f)
}

func TestSlowStoreDoesNotStallFrameFeed(t *testing.T) {
	r := newRig(t, 100)
	bs := &blockingStore{release: make(chan struct{}), started: make(chan struct{}, 4)}
	r.s.o.Store = bs
	r.dec.readers["a.mp4"] = newReader(1, 2)
	r.dec.readers["b.mp4"] = newReader(3)
	r.s.Init(context.Background(), nil)
	stop := r.run(t)
	r.s.Submit("a.mp4")
	eventually(t, "a deleted", func() bool { return len(r.rm.snapshot()) == 1 })
	<-bs.started // save of a's last frame is now blocked
	n := len(r.sink.snapshot())
	eventually(t, "frames keep flowing while the save is blocked", func() bool { return len(r.sink.snapshot()) > n+3 })
	// a second clip finishing supersedes the pending (not yet started) save
	r.s.Submit("b.mp4")
	eventually(t, "b deleted", func() bool { return len(r.rm.snapshot()) == 2 })
	close(bs.release)
	stop() // waits for background saves
	f, n2 := bs.savedFrame()
	if n2 == 0 || f[0] != 3 {
		t.Fatalf("saves=%d last=%v; the newest frame must win", n2, f)
	}
}
