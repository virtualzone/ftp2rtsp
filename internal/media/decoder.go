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

	"github.com/virtualzone/ftp2rtsp/internal/streamer"
)

// FFmpegDecoder decodes clips to raw yuv420p frames of a fixed size and rate
// using an ffmpeg child process. Frames are only produced as fast as they are
// read, so the caller controls the pace.
type FFmpegDecoder struct {
	Path string // ffmpeg binary
}

// DecodeArgs returns the ffmpeg arguments used to decode path.
func DecodeArgs(path string, spec streamer.Spec) []string {
	w, h := spec.Width, spec.Height
	vf := fmt.Sprintf("fps=%d,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=yuv420p", spec.FPS, w, h, w, h)
	return []string{
		"-nostdin", "-hide_banner", "-v", "error",
		"-i", path,
		"-map", "0:v:0", "-an", "-sn",
		"-vf", vf,
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "pipe:1",
	}
}

// Open starts decoding path.
func (d *FFmpegDecoder) Open(ctx context.Context, path string, spec streamer.Spec) (streamer.FrameReader, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, d.Path, DecodeArgs(path, spec)...)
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
	return &ffmpegReader{cmd: cmd, out: out, cancel: cancel, stderr: stderr}, nil
}

type ffmpegReader struct {
	cmd    *exec.Cmd
	out    io.ReadCloser
	cancel context.CancelFunc
	stderr *limitedBuffer
	frames int

	closeOnce sync.Once
	waitErr   error
}

func (r *ffmpegReader) ReadFrame(buf []byte) error {
	_, err := io.ReadFull(r.out, buf)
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
