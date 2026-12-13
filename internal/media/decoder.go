// Package media contains the ffmpeg/ffprobe based building blocks and the
// JPEG last-frame store.
package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/streamer"
)

// FFmpegDecoder decodes clips to raw yuv420p frames of a fixed size and rate
// using an ffmpeg child process. Frames are only produced as fast as they are
// read, so the caller controls the pace.
type FFmpegDecoder struct {
	Path string // ffmpeg binary
	// FrameTimeout aborts a clip when no frame arrives for this long
	// (default 10s).
	FrameTimeout time.Duration
	// VAAPIDevice enables VAAPI hardware decoding when set.
	VAAPIDevice string
}

// ErrFrameTimeout is returned by ReadFrame when the decoder stalls.
var ErrFrameTimeout = errors.New("decoder produced no frame in time")

// DecodeArgs returns the ffmpeg arguments used to decode path.
//
// A non-empty vaapiDevice enables VAAPI hardware decoding. Frames are copied
// back to system memory, and ffmpeg falls back to software decoding when the
// device cannot decode the clip's codec or profile.
func DecodeArgs(path string, spec streamer.Spec, vaapiDevice string) []string {
	w, h := spec.Width, spec.Height
	vf := fmt.Sprintf("fps=%d,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=yuv420p", spec.FPS, w, h, w, h)
	args := []string{"-nostdin", "-hide_banner", "-v", "error"}
	if vaapiDevice != "" {
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_device", vaapiDevice)
	}
	return append(args,
		// Clips are untrusted uploads: only accept the MP4/MOV container and
		// never follow references to other files or network locations.
		"-protocol_whitelist", "file", "-f", "mov",
		"-i", path,
		"-map", "0:v:0", "-an", "-sn",
		"-vf", vf,
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "pipe:1",
	)
}

// Open starts decoding path.
func (d *FFmpegDecoder) Open(ctx context.Context, path string, spec streamer.Spec) (streamer.FrameReader, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, d.Path, DecodeArgs(path, spec, d.VAAPIDevice)...)
	stderr := &limitedBuffer{max: 4096}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	to := d.FrameTimeout
	if to <= 0 {
		to = 10 * time.Second
	}
	r := &ffmpegReader{cmd: cmd, out: out, cancel: cancel, stderr: stderr, timeout: to}
	r.watchdog = time.AfterFunc(time.Hour, func() { r.timedOut.Store(true); cancel() })
	r.watchdog.Stop()
	return r, nil
}

type ffmpegReader struct {
	cmd    *exec.Cmd
	out    io.ReadCloser
	cancel context.CancelFunc
	stderr *limitedBuffer
	frames int

	timeout  time.Duration
	watchdog *time.Timer
	timedOut atomic.Bool

	closeOnce sync.Once
	waitErr   error
}

func (r *ffmpegReader) ReadFrame(buf []byte) error {
	r.watchdog.Reset(r.timeout)
	_, err := io.ReadFull(r.out, buf)
	r.watchdog.Stop()
	if r.timedOut.Load() {
		return ErrFrameTimeout
	}
	if err == nil {
		r.frames++
		return nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		// stream ended: find out whether ffmpeg complained
		werr := r.wait()
		if r.frames == 0 {
			msg := strings.TrimSpace(r.stderr.String())
			if msg == "" && werr != nil {
				msg = werr.Error()
			}
			if msg != "" {
				return fmt.Errorf("ffmpeg produced no frames: %s", msg)
			}
		}
		return io.EOF
	}
	return err
}

func (r *ffmpegReader) wait() error {
	r.closeOnce.Do(func() {
		r.waitErr = r.cmd.Wait()
		r.cancel()
	})
	return r.waitErr
}

func (r *ffmpegReader) Close() error {
	r.watchdog.Stop()
	r.cancel() // kills the process if it is still running
	_ = r.wait()
	return nil
}

type limitedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
