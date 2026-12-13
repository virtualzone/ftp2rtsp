package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/config"
)

func needTools(t *testing.T) {
	t.Helper()
	for _, b := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// stubTools writes a fake mediamtx (sleeps) and an ffmpeg wrapper that swallows
// the encoder's stdin but delegates decoding to the real ffmpeg.
func stubTools(t *testing.T) (mediamtx, ffmpeg string) {
	t.Helper()
	dir := t.TempDir()
	mediamtx = filepath.Join(dir, "mediamtx")
	ffmpeg = filepath.Join(dir, "ffmpeg")
	real, _ := exec.LookPath("ffmpeg")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(mediamtx, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755))
	must(os.WriteFile(ffmpeg, []byte("#!/bin/sh\ncase \"$*\" in *pipe:0*) exec cat >/dev/null;; esac\nexec "+real+" \"$@\"\n"), 0o755))
	return
}

func makeClip(t *testing.T, path string) {
	t.Helper()
	must := os.MkdirAll(filepath.Dir(path), 0o755)
	if must != nil {
		t.Fatal(must)
	}
	out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=size=64x48:rate=10:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
}

type fixture struct {
	cfg    *config.Config
	data   string
	rtsp   net.Listener
	ftp    int
	logs   *syncBuf
	cancel context.CancelFunc
	done   chan error
}

func newFixture(t *testing.T, withRTSP bool) *fixture {
	t.Helper()
	needTools(t)
	mtx, ff := stubTools(t)
	f := &fixture{data: t.TempDir(), logs: &syncBuf{}}
	rtspPort, ftpPort := freePort(t), freePort(t)
	f.ftp = ftpPort
	if withRTSP {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(rtspPort))
		if err != nil {
			t.Fatal(err)
		}
		f.rtsp = l
		t.Cleanup(func() { l.Close() })
	}
	cfg, err := config.Load([]string{
		"DATA_DIR=" + f.data, "CAMERA_1_NAME=front", "CAMERA_1_FTP_USER=u", "CAMERA_1_FTP_PASSWORD=p",
		"CAMERA_2_NAME=back", "CAMERA_2_FTP_USER=u2", "CAMERA_2_FTP_PASSWORD=p2",
		"STREAM_WIDTH=64", "STREAM_HEIGHT=48", "STREAM_FPS=20", "IDLE_FPS=10",
		"SETTLE_TIME=100ms", "FFMPEG_PATH=" + ff, "MEDIAMTX_PATH=" + mtx,
		"RTSP_LISTEN=127.0.0.1:" + strconv.Itoa(rtspPort), "FTP_LISTEN=127.0.0.1:" + strconv.Itoa(ftpPort),
		"FTP_PASSIVE_PORTS=" + strconv.Itoa(freePort(t)),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = cfg
	return f
}

func (f *fixture) start(t *testing.T) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	f.done = make(chan error, 1)
	go func() { f.done <- Run(ctx, f.cfg, log) }()
	t.Cleanup(func() { cancel(); <-f.done })
}

func (f *fixture) stop(t *testing.T) {
	t.Helper()
	f.cancel()
	select {
	case err := <-f.done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
		f.done <- nil
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestRunProcessesUploadedClipAndShutsDown(t *testing.T) {
	f := newFixture(t, true)
	f.start(t)
	eventually(t, "FTP up", func() bool {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(f.ftp), time.Second)
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		b := make([]byte, 16)
		n, _ := c.Read(b)
		return strings.HasPrefix(string(b[:n]), "220")
	})
	clip := filepath.Join(f.data, "front", "2026", "12", "12", "c_00_1.mp4")
	makeClip(t, clip)
	last := filepath.Join(f.data, ".state", "front", "last.jpg")
	eventually(t, "clip played and deleted", func() bool { return !exists(clip) && exists(last) })
	if exists(filepath.Join(f.data, ".state", "back", "last.jpg")) {
		t.Error("other camera must not get a last frame")
	}
	f.stop(t)
	logs := f.logs.String()
	for _, want := range []string{"RTSP server ready", "camera configured", "FTP server listening", "clip ready", "playback started", "playback ended", "shutdown complete"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q", want)
		}
	}
}

func TestRunRecoversLastFrameFromLeftoverClip(t *testing.T) {
	f := newFixture(t, true)
	clip := filepath.Join(f.data, "back", "old_00_1.mp4")
	makeClip(t, clip)
	f.start(t)
	last := filepath.Join(f.data, ".state", "back", "last.jpg")
	eventually(t, "last frame recovered", func() bool { return exists(last) && !exists(clip) })
	if !strings.Contains(f.logs.String(), "recovered from existing clip") {
		t.Errorf("missing recovery log:\n%s", f.logs.String())
	}
}

func TestRunFailsWhenRTSPServerNeverStarts(t *testing.T) {
	f := newFixture(t, false)
	old := rtspReadyTimeout
	rtspReadyTimeout = 600 * time.Millisecond
	defer func() { rtspReadyTimeout = old }()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := Run(context.Background(), f.cfg, log)
	if err == nil || !strings.Contains(err.Error(), "RTSP server did not become ready") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunFailsOnUnusableDataDir(t *testing.T) {
	f := newFixture(t, true)
	file := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(file, nil, 0o644)
	f.cfg.DataDir = filepath.Join(file, "sub")
	err := Run(context.Background(), f.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "data dir") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunFailsWhenFTPPortBusy(t *testing.T) {
	f := newFixture(t, true)
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.ftp))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = Run(ctx, f.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "ftp listen") {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitForPortHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForPort(ctx, "127.0.0.1:1", time.Minute); err == nil {
		t.Fatal("expected error")
	}
}

func TestRunFailsWhenVAAPIDeviceMissing(t *testing.T) {
	f := newFixture(t, true)
	f.cfg.VAAPIDevice = filepath.Join(t.TempDir(), "renderD128")
	err := Run(context.Background(), f.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "ENCODER=vaapi") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunAnnouncesVAAPI(t *testing.T) {
	f := newFixture(t, true)
	dev := filepath.Join(t.TempDir(), "renderD128")
	if err := os.WriteFile(dev, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.cfg.VAAPIDevice = dev
	f.start(t)
	eventually(t, "VAAPI log line", func() bool {
		return strings.Contains(f.logs.String(), "hardware video acceleration enabled")
	})
}
