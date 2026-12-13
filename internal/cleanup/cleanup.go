// Package cleanup removes files that are never played (snapshots, rejected
// clips, leftovers) once they are older than the retention period, so that
// the upload directories cannot grow without bound.
package cleanup

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Sweeper deletes old files and empty directories below its roots.
type Sweeper struct {
	Roots    []string      // camera upload directories (never deleted themselves)
	MaxAge   time.Duration // files/directories not modified for this long are removed
	Interval time.Duration // time between sweeps (default 10m)
	Log      *slog.Logger
	// Now is overridable for tests.
	Now func() time.Time
}

// Run sweeps once at start and then every Interval until ctx is cancelled.
func (s *Sweeper) Run(ctx context.Context) {
	iv := s.Interval
	if iv <= 0 {
		iv = 10 * time.Minute
	}
	s.Sweep()
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

// Sweep performs one cleanup pass and returns the number of removed files
// and directories.
func (s *Sweeper) Sweep() (files, dirs int) {
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("component", "cleanup")
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	cutoff := now().Add(-s.MaxAge)

	for _, root := range s.Roots {
		var emptyCandidates []string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != root {
					emptyCandidates = append(emptyCandidates, p)
				}
				return nil
			}
			if !d.Type().IsRegular() { // never follow or delete symlinks and special files
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.ModTime().Before(cutoff) {
				return nil
			}
			if err := os.Remove(p); err != nil {
				log.Warn("cannot delete old file", "file", p, "err", err)
				return nil
			}
			files++
			log.Info("deleted old file", "file", p, "age", now().Sub(info.ModTime()).Round(time.Minute))
			return nil
		})
		// deepest directories first; os.Remove only succeeds on empty ones
		for i := len(emptyCandidates) - 1; i >= 0; i-- {
			p := emptyCandidates[i]
			info, err := os.Lstat(p)
			if err != nil || !info.IsDir() || !info.ModTime().Before(cutoff) {
				continue
			}
			if os.Remove(p) == nil {
				dirs++
				log.Debug("deleted empty directory", "dir", p)
			}
		}
	}
	return files, dirs
}
