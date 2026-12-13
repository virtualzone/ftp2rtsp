package ftpsrv

import (
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"github.com/spf13/afero"
)

// cameraFs is the file system a camera sees: its own directory, write-only.
// Cameras can create directories, upload, rename and delete, and list
// directories, but they cannot download files.
type cameraFs struct {
	afero.Fs
	camera string
	log    *slog.Logger
}

func newCameraFs(camera, dir string, log *slog.Logger) *cameraFs {
	return &cameraFs{
		Fs:     afero.NewBasePathFs(afero.NewOsFs(), dir),
		camera: camera,
		log:    log.With("camera", camera),
	}
}

func isWrite(flag int) bool {
	return flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0
}

// Open is used for reads (RETR, directory listings): only directories are allowed.
func (c *cameraFs) Open(name string) (afero.File, error) {
	return c.OpenFile(name, os.O_RDONLY, 0)
}

func (c *cameraFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if !isWrite(flag) {
		info, err := c.Fs.Stat(name)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			c.log.Warn("download denied", "path", name)
			return nil, os.ErrPermission
		}
		return c.Fs.OpenFile(name, flag, perm)
	}
	f, err := c.Fs.OpenFile(name, flag, perm)
	if err != nil {
		c.log.Warn("cannot open file for upload", "path", name, "err", err)
		return nil, err
	}
	c.log.Info("upload started", "path", name)
	return &uploadFile{File: f, name: name, log: c.log, start: time.Now()}, nil
}

func (c *cameraFs) Create(name string) (afero.File, error) {
	return c.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
}

type uploadFile struct {
	afero.File
	name  string
	log   *slog.Logger
	start time.Time
	n     atomic.Int64
}

func (u *uploadFile) Write(p []byte) (int, error) {
	n, err := u.File.Write(p)
	u.n.Add(int64(n))
	return n, err
}

func (u *uploadFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := u.File.WriteAt(p, off)
	u.n.Add(int64(n))
	return n, err
}

func (u *uploadFile) WriteString(s string) (int, error) { return u.Write([]byte(s)) }

func (u *uploadFile) Close() error {
	err := u.File.Close()
	if err != nil {
		u.log.Error("upload failed on close", "path", u.name, "err", err)
		return err
	}
	u.log.Info("upload finished", "path", u.name, "bytes", u.n.Load(), "duration", time.Since(u.start).Round(time.Millisecond))
	return nil
}
