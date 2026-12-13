// Package streamer turns uploaded clips into a continuous raw video feed: the
// newest clip is played in real time and the last frame is repeated while
// nothing is playing.
package streamer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Spec is the fixed raw video format of a stream (yuv420p).
type Spec struct {
	Width, Height int
	FPS           int
}

// FrameSize is the size of one raw yuv420p frame in bytes.
func (s Spec) FrameSize() int { return s.Width * s.Height * 3 / 2 }

// FrameReader yields decoded frames of one clip. ReadFrame fills buf (of
// Spec.FrameSize bytes) and returns io.EOF after the last frame.
type FrameReader interface {
	ReadFrame(buf []byte) error
	Close() error
}

// Decoder opens clips.
type Decoder interface {
	Open(ctx context.Context, path string, spec Spec) (FrameReader, error)
}

// Sink receives the continuous raw frame feed (the encoder).
type Sink interface {
	WriteFrame(frame []byte) error
}

// Store persists the last frame across restarts. Load returns (nil, nil) if
// nothing usable is stored.
type Store interface {
	Load(spec Spec) ([]byte, error)
	Save(spec Spec, frame []byte) error
}

// Options configures a Streamer.
type Options struct {
	Camera  string
	Spec    Spec
	IdleFPS int
	Decoder Decoder
	Sink    Sink
	Store   Store
	// Remove deletes a clip; defaults to os.Remove.
	Remove func(path string) error
	Log    *slog.Logger
}

// Streamer drives one camera's feed.
type Streamer struct {
	o   Options
	log *slog.Logger

	mu      sync.Mutex
	pending string
	wake    chan struct{}

	// owned by the Run goroutine
	cur, next []byte
	reader    FrameReader
	clip      string
	frames    int
	started   time.Time
	hasStored bool

	// asynchronous persistence of the last frame
	saveMu  sync.Mutex
	saveSeq atomic.Uint64
	saveWG  sync.WaitGroup

	stateMu sync.Mutex
	playing bool
	sinkErr sinkErrState
}

// New creates a Streamer. Call Init, then Run.
func New(o Options) *Streamer {
	if o.Remove == nil {
		o.Remove = os.Remove
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.IdleFPS <= 0 || o.IdleFPS > o.Spec.FPS {
		o.IdleFPS = o.Spec.FPS
	}
	return &Streamer{
		o:    o,
		log:  o.Log.With("component", "streamer", "camera", o.Camera),
		wake: make(chan struct{}, 1),
		cur:  blackFrame(o.Spec),
		next: make([]byte, o.Spec.FrameSize()),
	}
}

func blackFrame(spec Spec) []byte {
	f := make([]byte, spec.FrameSize())
	y := spec.Width * spec.Height
	for i := 0; i < y; i++ {
		f[i] = 16
	}
	for i := y; i < len(f); i++ {
		f[i] = 128
	}
	return f
}

// Playing reports whether a clip is currently being played.
func (s *Streamer) Playing() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.playing
}

func (s *Streamer) setPlaying(v bool) {
	s.stateMu.Lock()
	s.playing = v
	s.stateMu.Unlock()
}

// Submit announces a completely uploaded clip. A clip that has not started
// playing yet is replaced (and deleted); a clip that is playing is pre-empted.
func (s *Streamer) Submit(path string) {
	s.mu.Lock()
	old := s.pending
	s.pending = path
	s.mu.Unlock()
	if old != "" && old != path {
		s.log.Info("clip skipped, newer clip arrived", "file", old)
		s.removeClip(old)
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Streamer) takePending() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	s.pending = ""
	return p
}

// Init loads the stored last frame and handles clips that were left on disk
// by a previous run (oldest first): if no stored frame exists, the last frame
// of the newest readable clip is used. All given clips are deleted afterwards.
func (s *Streamer) Init(ctx context.Context, existing []string) {
	if f, err := s.o.Store.Load(s.o.Spec); err != nil {
		s.log.Warn("cannot load stored last frame", "err", err)
	} else if f != nil {
		s.cur = f
		s.hasStored = true
		s.log.Info("restored last frame from disk")
	}
	for i := len(existing) - 1; i >= 0 && !s.hasStored; i-- {
		f, err := s.lastFrameOf(ctx, existing[i])
		if err != nil {
			s.log.Warn("cannot extract last frame from existing clip", "file", existing[i], "err", err)
			continue
		}
		s.cur = f
		s.hasStored = true
		if err := s.o.Store.Save(s.o.Spec, f); err != nil {
			s.log.Warn("cannot store last frame", "err", err)
		}
		s.log.Info("last frame recovered from existing clip", "file", existing[i])
	}
	for _, p := range existing {
		s.removeClip(p)
	}
	if !s.hasStored {
		s.log.Info("no previous frame available, serving black frame")
	}
}

func (s *Streamer) lastFrameOf(ctx context.Context, path string) ([]byte, error) {
	r, err := s.o.Decoder.Open(ctx, path, s.o.Spec)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	buf := make([]byte, s.o.Spec.FrameSize())
	last := make([]byte, len(buf))
	n := 0
	for {
		err := r.ReadFrame(buf)
		if err != nil {
			if n > 0 && isEOF(err) {
				return last, nil
			}
			if n == 0 && isEOF(err) {
				return nil, errors.New("clip contains no frames")
			}
			return nil, err
		}
		n++
		copy(last, buf)
	}
}

func isEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Run feeds the sink until ctx is cancelled. It blocks.
func (s *Streamer) Run(ctx context.Context) {
	defer s.stop("shutdown")
	next := time.Now()
	for {
		period := time.Second / time.Duration(s.o.IdleFPS)
		if s.reader != nil {
			period = time.Second / time.Duration(s.o.Spec.FPS)
		}
		next = next.Add(period)
		if now := time.Now(); next.Before(now.Add(-period)) {
			next = now // fell behind, do not burst
		}
		wait := time.Until(next)
		if wait > 0 {
			t := time.NewTimer(wait)
			// While playing, a new clip is picked up at the next frame tick.
			var wake <-chan struct{}
			if s.reader == nil {
				wake = s.wake
			}
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-wake:
				t.Stop()
				// a clip arrived while idle: start immediately
				next = time.Now()
			case <-t.C:
			}
		} else if ctx.Err() != nil {
			return
		}
		s.step(ctx)
	}
}

func (s *Streamer) step(ctx context.Context) {
	if p := s.takePending(); p != "" {
		s.start(ctx, p)
	}
	if s.reader != nil {
		err := s.reader.ReadFrame(s.next)
		switch {
		case err == nil:
			s.cur, s.next = s.next, s.cur
			s.frames++
		case isEOF(err):
			s.finish("completed", nil)
		default:
			s.finish("failed", err)
		}
	}
	if err := s.o.Sink.WriteFrame(s.cur); err != nil {
		s.noteSinkError(err)
	} else {
		s.noteSinkOK()
	}
}

func (s *Streamer) start(ctx context.Context, path string) {
	if s.reader != nil {
		s.finish("pre-empted by newer clip", nil)
	}
	r, err := s.o.Decoder.Open(ctx, path, s.o.Spec)
	if err != nil {
		s.log.Error("cannot open clip, discarding", "file", path, "err", err)
		s.removeClip(path)
		return
	}
	s.reader, s.clip, s.frames, s.started = r, path, 0, time.Now()
	s.setPlaying(true)
	s.log.Info("playback started", "file", path)
}

func (s *Streamer) finish(reason string, err error) {
	if s.reader == nil {
		return
	}
	_ = s.reader.Close()
	s.reader = nil
	s.setPlaying(false)
	attrs := []any{"file", s.clip, "reason", reason, "frames", s.frames, "duration", time.Since(s.started).Round(time.Millisecond)}
	if err != nil {
		s.log.Error("playback ended with error", append(attrs, "err", err)...)
	} else {
		s.log.Info("playback ended", attrs...)
	}
	if s.frames > 0 {
		s.hasStored = true
		s.saveAsync(s.cur)
	}
	s.removeClip(s.clip)
	s.clip = ""
}

func (s *Streamer) stop(reason string) {
	s.finish(reason, nil)
	if p := s.takePending(); p != "" {
		s.removeClip(p)
	}
	s.saveWG.Wait()
}

// saveAsync persists frame in the background so that encoding the JPEG does
// not stall the frame feed. Saves are serialised and a newer save supersedes
// an older one that has not started yet.
func (s *Streamer) saveAsync(frame []byte) {
	cp := append([]byte(nil), frame...) // the pump reuses its buffers
	seq := s.saveSeq.Add(1)
	s.saveWG.Add(1)
	go func() {
		defer s.saveWG.Done()
		s.saveMu.Lock()
		defer s.saveMu.Unlock()
		if seq != s.saveSeq.Load() {
			return // superseded by a newer frame
		}
		if err := s.o.Store.Save(s.o.Spec, cp); err != nil {
			s.log.Warn("cannot store last frame", "err", err)
		}
	}()
}

func (s *Streamer) removeClip(path string) {
	if err := s.o.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("cannot delete clip", "file", path, "err", err)
		return
	}
	s.log.Debug("clip deleted", "file", path)
}

// sinkErrState rate-limits sink error logging.
type sinkErrState struct {
	failing   bool
	dropped   int
	lastLogAt time.Time
}

func (s *Streamer) noteSinkError(err error) {
	st := &s.sinkErr
	st.dropped++
	if !st.failing || time.Since(st.lastLogAt) > 10*time.Second {
		s.log.Warn("cannot write frame to encoder, dropping frames", "err", err, "dropped", st.dropped)
		st.lastLogAt = time.Now()
	}
	st.failing = true
}

func (s *Streamer) noteSinkOK() {
	st := &s.sinkErr
	if st.failing {
		s.log.Info("encoder accepts frames again", "dropped", st.dropped)
		*st = sinkErrState{}
	}
}
