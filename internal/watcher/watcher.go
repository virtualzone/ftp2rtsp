// Package watcher detects completely uploaded clips below the per-camera FTP
// directories.
package watcher

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Event announces a clip that finished uploading and passed validation.
type Event struct {
	Camera string
	Path   string
}

// Options configures a Watcher.
type Options struct {
	// Roots maps camera name to the directory the camera uploads into.
	Roots map[string]string
	// Settle is how long a file must stay unchanged before it is checked.
	Settle time.Duration
	// Validate decides whether a settled file is a complete, playable clip.
	// Nil accepts every file.
	Validate func(path string) error
	// ValidateRetries is how often a failed validation is retried (default 5).
	ValidateRetries int
	// RetryDelay is the wait between validation retries (default Settle).
	RetryDelay time.Duration
	Log        *slog.Logger
}

type pendingFile struct {
	timer *time.Timer
	size  int64
	tries int
}

type sig struct {
	size  int64
	mtime time.Time
}

// Watcher watches the camera directories recursively.
type Watcher struct {
	o   Options
	log *slog.Logger
	fsw *fsnotify.Watcher

	mu      sync.Mutex
	pending map[string]*pendingFile
	emitted map[string]sig
	out     chan<- Event
	ctx     context.Context
}

// New creates a Watcher and registers watches for all existing directories.
func New(o Options) (*Watcher, error) {
	if o.Settle <= 0 {
		o.Settle = 2 * time.Second
	}
	if o.ValidateRetries <= 0 {
		o.ValidateRetries = 5
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = o.Settle
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{
		o:       o,
		log:     o.Log.With("component", "watcher"),
		fsw:     fsw,
		pending: map[string]*pendingFile{},
		emitted: map[string]sig{},
	}
	for cam, root := range o.Roots {
		if err := os.MkdirAll(root, 0o755); err != nil {
			fsw.Close()
			return nil, fmt.Errorf("camera %s: %w", cam, err)
		}
		if err := w.addTree(root); err != nil {
			fsw.Close()
			return nil, fmt.Errorf("camera %s: %w", cam, err)
		}
	}
	return w, nil
}

func isClip(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".mp4")
}

// Existing lists the clips that are already on disk, oldest first. Call it
// before Run to handle leftovers of a previous run.
func (w *Watcher) Existing() []Event {
	type item struct {
		Event
		mt time.Time
	}
	var items []item
	for cam, root := range w.o.Roots {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !isClip(p) {
				return nil
			}
			if info, err := d.Info(); err == nil {
				items = append(items, item{Event{cam, p}, info.ModTime()})
			}
			return nil
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].mt.Equal(items[j].mt) {
			return items[i].mt.Before(items[j].mt)
		}
		return items[i].Path < items[j].Path
	})
	evs := make([]Event, len(items))
	for i, it := range items {
		evs[i] = it.Event
	}
	return evs
}

func (w *Watcher) addTree(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil // vanished while walking
		}
		if d.IsDir() {
			if err := w.fsw.Add(p); err != nil {
				return fmt.Errorf("watch %s: %w", p, err)
			}
		}
		return nil
	})
}

func (w *Watcher) cameraOf(path string) (string, bool) {
	best, bestLen := "", -1
	for cam, root := range w.o.Roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(root) > bestLen {
			best, bestLen = cam, len(root)
		}
	}
	return best, bestLen >= 0
}

// Run processes file system events and sends settled clips to out until ctx
// is cancelled. It closes the underlying watcher on return.
func (w *Watcher) Run(ctx context.Context, out chan<- Event) {
	w.mu.Lock()
	w.out, w.ctx = out, ctx
	w.mu.Unlock()
	defer func() {
		w.fsw.Close()
		w.mu.Lock()
		for _, p := range w.pending {
			p.timer.Stop()
		}
		w.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case err, ok := <-w.fsw.Errors:
			if !ok {
				return
			}
			w.log.Error("file system watcher error", "err", err)
		case ev, ok := <-w.fsw.Events:
			if !ok {
				return
			}
			w.handle(ev)
		}
	}
}

func (w *Watcher) handle(ev fsnotify.Event) {
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		w.mu.Lock()
		delete(w.emitted, ev.Name)
		w.mu.Unlock()
		return
	}
	if !ev.Has(fsnotify.Create) && !ev.Has(fsnotify.Write) {
		return
	}
	info, err := os.Stat(ev.Name)
	if err != nil {
		return
	}
	if info.IsDir() {
		if !ev.Has(fsnotify.Create) {
			return
		}
		if err := w.addTree(ev.Name); err != nil {
			w.log.Warn("cannot watch new directory", "dir", ev.Name, "err", err)
		}
		// files may have arrived before the watch was in place
		_ = filepath.WalkDir(ev.Name, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && isClip(p) {
				w.schedule(p)
			}
			return nil
		})
		return
	}
	if isClip(ev.Name) {
		w.schedule(ev.Name)
	}
}

func (w *Watcher) schedule(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p, ok := w.pending[path]; ok {
		p.timer.Reset(w.o.Settle)
		return
	}
	p := &pendingFile{size: -1}
	p.timer = time.AfterFunc(w.o.Settle, func() { w.check(path) })
	w.pending[path] = p
	w.log.Debug("upload detected", "file", path)
}

func (w *Watcher) drop(path string) {
	w.mu.Lock()
	delete(w.pending, path)
	w.mu.Unlock()
}

func (w *Watcher) check(path string) {
	w.mu.Lock()
	p, ok := w.pending[path]
	var lastSize int64
	if ok {
		lastSize = p.size
	}
	w.mu.Unlock()
	if !ok {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			w.log.Debug("file disappeared before it settled", "file", path)
		} else {
			w.log.Warn("cannot stat file", "file", path, "err", err)
		}
		w.drop(path)
		return
	}
	size := info.Size()
	if size == 0 || size != lastSize {
		w.mu.Lock()
		p.size = size
		p.timer.Reset(w.o.Settle)
		w.mu.Unlock()
		return
	}
	w.mu.Lock()
	if s, seen := w.emitted[path]; seen && s.size == size && s.mtime.Equal(info.ModTime()) {
		delete(w.pending, path)
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()
	if w.o.Validate != nil {
		if err := w.o.Validate(path); err != nil {
			w.mu.Lock()
			p.tries++
			tries := p.tries
			w.mu.Unlock()
			if tries > w.o.ValidateRetries {
				w.log.Error("clip rejected, giving up", "file", path, "err", err, "attempts", tries)
				w.drop(path)
				return
			}
			w.log.Warn("clip not valid yet, retrying", "file", path, "err", err, "attempt", tries)
			w.mu.Lock()
			p.timer.Reset(w.o.RetryDelay)
			w.mu.Unlock()
			return
		}
	}
	cam, ok := w.cameraOf(path)
	if !ok {
		w.log.Warn("clip outside of camera directories ignored", "file", path)
		w.drop(path)
		return
	}
	w.mu.Lock()
	w.emitted[path] = sig{size, info.ModTime()}
	delete(w.pending, path)
	out, ctx := w.out, w.ctx
	w.mu.Unlock()
	w.log.Info("clip ready", "camera", cam, "file", path, "bytes", size)
	select {
	case out <- Event{Camera: cam, Path: path}:
	case <-ctx.Done():
	}
}
