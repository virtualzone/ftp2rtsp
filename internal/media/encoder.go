package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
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
	Preset     string // x264 preset (software encoder only)
	// VAAPIDevice, when set (e.g. /dev/dri/renderD128), selects the hardware
	// h264_vaapi encoder instead of libx264.
	VAAPIDevice string
	// ConstantFPS forces a constant Spec.FPS output by duplicating frames.
	// By default frames are encoded as they arrive (variable frame rate), so
	// an idle camera is only encoded at the idle rate.
	ConstantFPS bool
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
	hw := o.VAAPIDevice != ""
	args := []string{"-nostdin", "-hide_banner", "-v", "warning"}
	if hw {
		args = append(args, "-vaapi_device", o.VAAPIDevice)
	}
	args = append(args,
		"-f", "rawvideo", "-pix_fmt", "yuv420p",
		"-video_size", fmt.Sprintf("%dx%d", spec.Width, spec.Height),
		"-use_wallclock_as_timestamps", "1",
		"-i", "pipe:0",
	)
	var vf []string
	if o.ConstantFPS {
		vf = append(vf, fmt.Sprintf("fps=%d", spec.FPS))
	} else {
		// Keep the frames' own timestamps instead of resampling them.
		args = append(args, "-fps_mode", "passthrough")
	}
	if hw {
		vf = append(vf, "format=nv12", "hwupload")
	}
	if len(vf) > 0 {
		args = append(args, "-vf", strings.Join(vf, ","))
	}
	args = append(args, "-an")
	if hw {
		args = append(args, "-c:v", "h264_vaapi", "-profile:v", "high")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", o.Preset, "-tune", "zerolatency", "-pix_fmt", "yuv420p", "-sc_threshold", "0")
	}
	args = append(args,
		"-b:v", o.Bitrate, "-maxrate", o.Bitrate, "-bufsize", o.Bitrate,
		// A keyframe at least every 2 seconds of wall-clock time, whatever
		// the current frame rate is (Frigate and players join on keyframes).
		"-g", gop, "-force_key_frames", "expr:gte(t,n_forced*2)", "-bf", "0",
	)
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
