package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/config"
)

// TestEndToEndRTSP runs the complete pipeline with the real MediaMTX and
// ffmpeg. It only runs when FTP2RTSP_E2E_MEDIAMTX points to a mediamtx binary.
func TestEndToEndRTSP(t *testing.T) {
	mtx := os.Getenv("FTP2RTSP_E2E_MEDIAMTX")
	if mtx == "" {
		t.Skip("FTP2RTSP_E2E_MEDIAMTX not set")
	}
	needTools(t)
	data := t.TempDir()
	rtspPort, ftpPort := freePort(t), freePort(t)
	cfg, err := config.Load([]string{
		"DATA_DIR=" + data, "CAMERA_1_NAME=cam", "CAMERA_1_FTP_USER=u", "CAMERA_1_FTP_PASSWORD=p",
		"STREAM_WIDTH=160", "STREAM_HEIGHT=120", "STREAM_FPS=15", "IDLE_FPS=5", "SETTLE_TIME=200ms",
		"X264_PRESET=ultrafast", "VIDEO_BITRATE=1M", "MEDIAMTX_PATH=" + mtx,
		"RTSP_LISTEN=127.0.0.1:" + strconv.Itoa(rtspPort), "FTP_LISTEN=127.0.0.1:" + strconv.Itoa(ftpPort),
		"FTP_PASSIVE_PORTS=" + strconv.Itoa(freePort(t)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	defer func() { cancel(); <-done }()

	url := "rtsp://127.0.0.1:" + strconv.Itoa(rtspPort) + "/cam"
	grab := func() []byte {
		out, err := exec.Command("ffmpeg", "-v", "error", "-rtsp_transport", "tcp", "-i", url,
			"-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1").Output()
		if err != nil {
			return nil
		}
		return out
	}
	var before []byte
	eventually(t, "stream available", func() bool { before = grab(); return len(before) == 160*120 })
	dark := 0
	for _, v := range before {
		if v < 24 {
			dark++
		}
	}
	if dark < len(before)*9/10 {
		t.Errorf("idle stream should start black, only %d of %d pixels are dark", dark, len(before))
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-rtsp_transport", "tcp", "-show_entries", "stream=codec_name,width,height",
		"-of", "csv=p=0", url).Output()
	if err != nil || !strings.Contains(string(probe), "h264,160,120") {
		t.Fatalf("probe = %q err=%v", probe, err)
	}

	clip := filepath.Join(data, "cam", "2026", "12", "12", "x_00_1.mp4")
	_ = os.MkdirAll(filepath.Dir(clip), 0o755)
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=15:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", clip).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	eventually(t, "clip consumed", func() bool { _, err := os.Stat(clip); return os.IsNotExist(err) })
	time.Sleep(1500 * time.Millisecond)
	after := grab()
	if len(after) != 160*120 || bytes.Equal(after, before) {
		t.Fatalf("stream did not change to the clip's last frame")
	}
	again := grab()
	if d := meanAbsDiff(after, again); d > 3 {
		t.Fatalf("held frame is not static: mean diff %.2f", d)
	}
}

func meanAbsDiff(a, b []byte) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 255
	}
	var s int
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		s += d
	}
	return float64(s) / float64(len(a))
}
