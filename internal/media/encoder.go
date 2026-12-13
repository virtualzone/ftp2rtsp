package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/streamer"
	"github.com/virtualzone/ftp2rtsp/internal/supervisor"
)

// ErrEncoderNotRunning is returned by WriteFrame while the encoder process is
// down (not started yet or waiting to be restarted).
var ErrEncoderNotRunning = errors.New("encoder process is not running")

// EncoderOptions configures an Encoder.
type EncoderOptions struct {
	Camera     string
	FFmpegPath string
	Spec       streamer.Spec
	Bitrate    string // e.g. "4M"
	Preset     string // x264 preset
	// Output overrides the output arguments. By default the stream is
	// published to URL via RTSP over TCP.
	Output []string
	URL    string
	Log    *slog.Logger
	// MinBackoff/MaxBackoff tune restarts (defaults apply when zero).
	MinBackoff, MaxBackoff time.Duration
}

// Encoder is a long-running ffmpeg process that reads raw frames on stdin,
// encodes them to H.264 and publishes them. It is restarted when it dies.
type Encoder struct {
	o    EncoderOptions
	proc *supervisor.Process

	mu sync.Mutex
	w  io.WriteCloser
}

// EncodeArgs returns the ffmpeg arguments for the encoder.
func EncodeArgs(o EncoderOptions) []string {
	spec := o.Spec
	gop := strconv.Itoa(spec.FPS * 2)
	args := []string{
		"-nostdin", "-hide_banner", "-v", "warning",
		"-f", "rawvideo", "-pix_fmt", "yuv420p",
		"-video_size", fmt.Sprintf("%dx%d", spec.Width, spec.Height),
		"-use_wallclock_as_timestamps", "1",
		"-i", "pipe:0",
		"-vf", fmt.Sprintf("fps=%d", spec.FPS),
		"-an",
		"-c:v", "libx264", "-preset", o.Preset, "-tune", "zerolatency",
		"-pix_fmt", "yuv420p",
		"-b:v", o.Bitrate, "-maxrate", o.Bitrate, "-bufsize", o.Bitrate,
		"-g", gop, "-keyint_min", gop, "-sc_threshold", "0", "-bf", "0",
	}
	if len(o.Output) > 0 {
		return append(args, o.Output...)
	}
	return append(args, "-f", "rtsp", "-rtsp_transport", "tcp", o.URL)
}

// NewEncoder creates an Encoder; call Run to start it.
func NewEncoder(o EncoderOptions) *Encoder {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	e := &Encoder{o: o}
	e.proc = &supervisor.Process{
		Name:       "ffmpeg-encoder-" + o.Camera,
		Build:      e.build,
		OnExit:     e.onExit,
		MinBackoff: o.MinBackoff,
		MaxBackoff: o.MaxBackoff,
		Log:        o.Log.With("component", "ffmpeg", "camera", o.Camera),
	}
	return e
}

func (e *Encoder) build() (*exec.Cmd, error) {
	cmd := exec.Command(e.o.FFmpegPath, EncodeArgs(e.o)...)
	w, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.w = w
	e.mu.Unlock()
	return cmd, nil
}

func (e *Encoder) onExit(error) {
	e.mu.Lock()
	w := e.w
	e.w = nil
	e.mu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}

// Run supervises the encoder process until ctx is cancelled.
func (e *Encoder) Run(ctx context.Context) {
	// ffmpeg blocks reading stdin and only reacts to SIGTERM between reads.
	// Closing stdin on shutdown lets it finish cleanly and quickly.
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			w := e.w
			e.mu.Unlock()
			if w != nil {
				_ = w.Close()
			}
		case <-stopped:
		}
	}()
	e.proc.Run(ctx)
}

// WriteFrame sends one raw frame to the encoder.
func (e *Encoder) WriteFrame(frame []byte) error {
	e.mu.Lock()
	w := e.w
	e.mu.Unlock()
	if w == nil {
		return ErrEncoderNotRunning
	}
	_, err := w.Write(frame)
	return err
}
