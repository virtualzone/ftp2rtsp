package cleanup

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func touch(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestSweepRemovesOnlyOldFilesAndEmptyOldDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cam")
	oldJpg := filepath.Join(root, "2026", "12", "01", "snap.jpg")
	oldClip := filepath.Join(root, "2026", "12", "01", "rejected.mp4")
	newClip := filepath.Join(root, "2026", "12", "13", "fresh.mp4")
	keepDirFile := filepath.Join(root, "2026", "12", "02", "recent.jpg")
	touch(t, oldJpg, 48*time.Hour)
	touch(t, oldClip, 30*time.Hour)
	touch(t, newClip, time.Minute)
	touch(t, keepDirFile, time.Hour)
	// directories get an old mtime where they should be removable
	for _, d := range []string{"2026/12/01", "2026/12/02", "2026/12/13", "2026/12", "2026"} {
		old := time.Now().Add(-72 * time.Hour)
		if d == "2026/12/13" || d == "2026/12/02" {
			continue
		}
		_ = os.Chtimes(filepath.Join(root, d), old, old)
	}
	s := &Sweeper{Roots: []string{root}, MaxAge: 24 * time.Hour, Log: quiet()}
	// first pass removes old files; their directory mtimes were just updated, so the
	// directory is only removed once it has been empty for MaxAge
	files, dirs := s.Sweep()
	if files != 2 || exists(oldJpg) || exists(oldClip) {
		t.Fatalf("files=%d: old files must go", files)
	}
	if !exists(newClip) || !exists(keepDirFile) {
		t.Fatal("recent files must stay")
	}
	if dirs != 0 {
		t.Fatalf("dirs=%d: freshly emptied directory must stay", dirs)
	}
	// later the emptied directory is old enough
	s.Now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	// (recent files are now old too, so everything goes except the root)
	files, dirs = s.Sweep()
	if files != 2 || dirs == 0 {
		t.Fatalf("second sweep: files=%d dirs=%d", files, dirs)
	}
	if !exists(root) {
		t.Fatal("camera root must never be removed")
	}
	if exists(filepath.Join(root, "2026")) {
		t.Fatal("empty old directory tree should be gone")
	}
}

func TestSweepKeepsNonEmptyDirsAndSkipsSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "cam")
	outside := filepath.Join(base, "outside.txt")
	touch(t, outside, 100*time.Hour)
	touch(t, filepath.Join(root, "sub", "new.mp4"), time.Minute)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-100 * time.Hour)
	_ = os.Chtimes(filepath.Join(root, "sub"), old, old)
	s := &Sweeper{Roots: []string{root}, MaxAge: time.Hour, Log: quiet()}
	files, dirs := s.Sweep()
	if files != 0 || dirs != 0 {
		t.Fatalf("files=%d dirs=%d", files, dirs)
	}
	if !exists(outside) || !exists(filepath.Join(root, "link")) || !exists(filepath.Join(root, "sub", "new.mp4")) {
		t.Fatal("symlink target, symlink or non-empty directory was removed")
	}
}

func TestSweepIgnoresMissingRoot(t *testing.T) {
	s := &Sweeper{Roots: []string{filepath.Join(t.TempDir(), "nope")}, MaxAge: time.Hour}
	if f, d := s.Sweep(); f != 0 || d != 0 {
		t.Fatalf("%d %d", f, d)
	}
}

func TestRunSweepsAtStartAndStops(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cam")
	p := filepath.Join(root, "old.jpg")
	touch(t, p, 48*time.Hour)
	s := &Sweeper{Roots: []string{root}, MaxAge: time.Hour, Interval: 20 * time.Millisecond, Log: quiet()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for exists(p) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if exists(p) {
		t.Fatal("old file not removed by Run")
	}
	// a file that becomes old later is removed by the periodic sweep
	q := filepath.Join(root, "later.jpg")
	touch(t, q, 48*time.Hour)
	for exists(q) && time.Now().Before(deadline.Add(3*time.Second)) {
		time.Sleep(5 * time.Millisecond)
	}
	if exists(q) {
		t.Fatal("periodic sweep did not run")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
