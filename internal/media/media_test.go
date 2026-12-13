package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/streamer"
)

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, b := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

// makeClip generates a small test clip with testsrc (video) and a sine
// (audio), like the Reolink clips (video + audio).
func makeClip(t *testing.T, name, codec string, w, h, fps, seconds int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=" + itoa(w) + "x" + itoa(h) + ":rate=" + itoa(fps) + ":duration=" + itoa(seconds),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=" + itoa(seconds),
		"-c:v", codec, "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest"}
	if codec == "libx265" {
		args = append(args, "-tag:v", "hvc1", "-x265-params", "log-level=none")
	}
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("cannot generate %s clip: %v %s", codec, err, out)
	}
	return path
}

func itoa(n int) string { return strconv.Itoa(n) }

func readAll(t *testing.T, r streamer.FrameReader, spec streamer.Spec) (n int, last []byte, err error) {
	t.Helper()
	buf := make([]byte, spec.FrameSize())
	for {
		err = r.ReadFrame(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return n, last, err
		}
		n++
		last = append(last[:0], buf...)
	}
}

func TestDecodeArgs(t *testing.T) {
	a := DecodeArgs("/x/y.mp4", streamer.Spec{Width: 2560, Height: 1440, FPS: 15}, "")
	j := strings.Join(a, " ")
	for _, want := range []string{"-i /x/y.mp4", "-an", "fps=15", "scale=2560:1440", "pad=2560:1440", "-f rawvideo", "pipe:1"} {
		if !strings.Contains(j, want) {
			t.Errorf("args lack %q: %s", want, j)
		}
	}
}

func TestDecoderDecodesH264AndScales(t *testing.T) {
	needFFmpeg(t)
	clip := makeClip(t, "a.mp4", "libx264", 64, 48, 10, 2)
	spec := streamer.Spec{Width: 32, Height: 32, FPS: 5}
	d := &FFmpegDecoder{Path: "ffmpeg"}
	r, err := d.Open(context.Background(), clip, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	n, last, err := readAll(t, r, spec)
	if err != nil {
		t.Fatal(err)
	}
	if n < 9 || n > 11 { // 2 s at 5 fps
		t.Fatalf("frames = %d, want ~10", n)
	}
	if len(last) != spec.FrameSize() {
		t.Fatal("bad frame size")
	}
	// 64x48 into 32x32 keeps aspect ratio: letterbox bars on top/bottom are black (Y=16)
	if last[0] != 16 {
		t.Errorf("expected letterboxing, first luma = %d", last[0])
	}
}

func TestDecoderDecodesHEVC(t *testing.T) {
	needFFmpeg(t)
	clip := makeClip(t, "h.mp4", "libx265", 64, 48, 15, 1)
	spec := streamer.Spec{Width: 64, Height: 48, FPS: 15}
	r, err := (&FFmpegDecoder{Path: "ffmpeg"}).Open(context.Background(), clip, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	n, _, err := readAll(t, r, spec)
	if err != nil || n < 14 || n > 16 {
		t.Fatalf("frames=%d err=%v", n, err)
	}
}

func TestDecoderReportsBrokenFile(t *testing.T) {
	needFFmpeg(t)
	bad := filepath.Join(t.TempDir(), "bad.mp4")
	if err := os.WriteFile(bad, []byte("this is not a video"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := streamer.Spec{Width: 32, Height: 32, FPS: 5}
	r, err := (&FFmpegDecoder{Path: "ffmpeg"}).Open(context.Background(), bad, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, _, err = readAll(t, r, spec)
	if err == nil || !strings.Contains(err.Error(), "no frames") {
		t.Fatalf("err = %v", err)
	}
}

func TestDecoderCloseStopsProcessEarly(t *testing.T) {
	needFFmpeg(t)
	clip := makeClip(t, "long.mp4", "libx264", 64, 48, 10, 20)
	spec := streamer.Spec{Width: 64, Height: 48, FPS: 10}
	r, err := (&FFmpegDecoder{Path: "ffmpeg"}).Open(context.Background(), clip, spec)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, spec.FrameSize())
	if err := r.ReadFrame(buf); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { r.Close(); r.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked")
	}
}

func TestDecoderOpenFailsWithoutBinary(t *testing.T) {
	_, err := (&FFmpegDecoder{Path: "/nonexistent/ffmpeg"}).Open(context.Background(), "x", streamer.Spec{Width: 2, Height: 2, FPS: 1})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestProber(t *testing.T) {
	needFFmpeg(t)
	good := makeClip(t, "g.mp4", "libx264", 64, 48, 10, 1)
	p := &Prober{Path: "ffprobe"}
	if err := p.Validate(good); err != nil {
		t.Fatalf("good clip rejected: %v", err)
	}
	// truncated file: moov atom missing/incomplete
	data, _ := os.ReadFile(good)
	trunc := filepath.Join(t.TempDir(), "t.mp4")
	_ = os.WriteFile(trunc, data[:len(data)/3], 0o644)
	if err := p.Validate(trunc); err == nil {
		t.Error("truncated clip accepted")
	}
	if err := p.Validate(filepath.Join(t.TempDir(), "missing.mp4")); err == nil {
		t.Error("missing file accepted")
	}
	// audio only: no video stream
	audio := filepath.Join(t.TempDir(), "a.m4a")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=1", "-c:a", "aac", audio).CombinedOutput(); err == nil {
		if err := p.Validate(audio); err == nil {
			t.Error("audio-only accepted")
		}
	} else {
		t.Logf("audio gen: %s", out)
	}
	if err := (&Prober{Path: "/nonexistent/ffprobe"}).Validate(good); err == nil {
		t.Error("missing binary should error")
	}
}

func TestEncodeArgs(t *testing.T) {
	o := EncoderOptions{Camera: "c", Spec: streamer.Spec{Width: 2560, Height: 1440, FPS: 15}, Bitrate: "4M", Preset: "veryfast", URL: "rtsp://127.0.0.1:8554/c"}
	a := EncodeArgs(o)
	j := strings.Join(a, " ")
	for _, want := range []string{"-video_size 2560x1440", "-use_wallclock_as_timestamps 1", "-i pipe:0", "-fps_mode passthrough", "-c:v libx264", "-preset veryfast",
		"-g 30", "-force_key_frames expr:gte(t,n_forced*2)", "-bf 0", "-b:v 4M", "-an", "-f rtsp -rtsp_transport tcp rtsp://127.0.0.1:8554/c"} {
		if !strings.Contains(j, want) {
			t.Errorf("args lack %q:\n%s", want, j)
		}
	}
	if strings.Contains(j, "fps=") || strings.Contains(j, "vaapi") {
		t.Errorf("default args must be variable-rate software: %s", j)
	}
	o.Output = []string{"-f", "null", "-"}
	a = EncodeArgs(o)
	if !slices.Equal(a[len(a)-3:], o.Output) || strings.Contains(strings.Join(a, " "), "rtsp") {
		t.Errorf("Output override ignored: %v", a)
	}
}

func TestEncoderWritesBeforeStartFails(t *testing.T) {
	e := NewEncoder(EncoderOptions{Camera: "c", FFmpegPath: "ffmpeg", Spec: streamer.Spec{Width: 2, Height: 2, FPS: 1}})
	if err := e.WriteFrame(make([]byte, 6)); !errors.Is(err, ErrEncoderNotRunning) {
		t.Fatalf("err = %v", err)
	}
}

func TestEncoderEncodesFrames(t *testing.T) {
	needFFmpeg(t)
	spec := streamer.Spec{Width: 64, Height: 48, FPS: 10}
	out := filepath.Join(t.TempDir(), "out.mp4")
	e := NewEncoder(EncoderOptions{
		Camera: "c", FFmpegPath: "ffmpeg", Spec: spec, Bitrate: "500k", Preset: "ultrafast",
		Output:     []string{"-movflags", "+faststart", "-f", "mp4", out},
		MinBackoff: time.Hour, // do not restart after we finish
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	frame := bytes.Repeat([]byte{100}, spec.FrameSize())
	deadline := time.Now().Add(10 * time.Second)
	for e.WriteFrame(frame) != nil {
		if time.Now().After(deadline) {
			t.Fatal("encoder never became writable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 20; i++ {
		if err := e.WriteFrame(frame); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// finalize the file by stopping the encoder gracefully (SIGTERM -> ffmpeg writes trailer)
	cancel()
	<-done
	if err := (&Prober{Path: "ffprobe"}).Validate(out); err != nil {
		t.Fatalf("encoded output invalid: %v", err)
	}
	if err := e.WriteFrame(frame); !errors.Is(err, ErrEncoderNotRunning) {
		t.Fatalf("after stop err = %v", err)
	}
}

func TestJPEGStoreRoundTrip(t *testing.T) {
	spec := streamer.Spec{Width: 16, Height: 8, FPS: 5}
	frame := make([]byte, spec.FrameSize())
	for i := range frame[:spec.Width*spec.Height] {
		frame[i] = byte(40 + i%100)
	}
	for i := spec.Width * spec.Height; i < len(frame); i++ {
		frame[i] = 128
	}
	s := &JPEGStore{Path: filepath.Join(t.TempDir(), "sub", "last.jpg")}
	if f, err := s.Load(spec); f != nil || err != nil {
		t.Fatalf("empty store: %v %v", f, err)
	}
	if err := s.Save(spec, frame); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
	got, err := s.Load(spec)
	if err != nil || len(got) != len(frame) {
		t.Fatalf("load: %v len=%d", err, len(got))
	}
	var diff, max int
	for i := 0; i < spec.Width*spec.Height; i++ {
		d := int(got[i]) - int(frame[i])
		if d < 0 {
			d = -d
		}
		diff += d
		if d > max {
			max = d
		}
	}
	if avg := diff / (spec.Width * spec.Height); avg > 12 {
		t.Fatalf("luma differs too much after JPEG: avg=%d max=%d", avg, max)
	}
}

func TestJPEGStoreRejectsBadInput(t *testing.T) {
	spec := streamer.Spec{Width: 16, Height: 8, FPS: 5}
	dir := t.TempDir()
	s := &JPEGStore{Path: filepath.Join(dir, "last.jpg")}
	if err := s.Save(spec, make([]byte, 5)); err == nil {
		t.Error("wrong frame size accepted")
	}
	if err := os.WriteFile(s.Path, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(spec); err == nil {
		t.Error("garbage JPEG accepted")
	}
	// size mismatch -> ignored without error
	if err := s.Save(spec, make([]byte, spec.FrameSize())); err != nil {
		t.Fatal(err)
	}
	if f, err := s.Load(streamer.Spec{Width: 32, Height: 16, FPS: 5}); f != nil || err != nil {
		t.Errorf("mismatch: %v %v", f != nil, err)
	}
	bad := &JPEGStore{Path: filepath.Join(dir, "file", "x", "last.jpg")}
	_ = os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644)
	if err := bad.Save(spec, make([]byte, spec.FrameSize())); err == nil {
		t.Error("unwritable path accepted")
	}
}

func TestJPEGStoreLoadsGrayJPEGViaGenericPath(t *testing.T) {
	spec := streamer.Spec{Width: 8, Height: 8, FPS: 5}
	g := image.NewGray(image.Rect(0, 0, 8, 8))
	for i := range g.Pix {
		g.Pix[i] = 200
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, g, nil); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "last.jpg")
	_ = os.WriteFile(p, buf.Bytes(), 0o644)
	got, err := (&JPEGStore{Path: p}).Load(spec)
	if err != nil || len(got) != spec.FrameSize() {
		t.Fatalf("%v %d", err, len(got))
	}
	if d := int(got[0]) - 200; d < -3 || d > 3 {
		t.Errorf("luma = %d", got[0])
	}
	if got[64] < 120 || got[64] > 136 {
		t.Errorf("chroma = %d, want ~128", got[64])
	}
}

func TestLimitedBuffer(t *testing.T) {
	l := &limitedBuffer{max: 5}
	_, _ = l.Write([]byte("abc"))
	n, _ := l.Write([]byte("defgh"))
	if n != 5 || l.String() != "abcde" {
		t.Fatalf("%d %q", n, l.String())
	}
	_, _ = l.Write([]byte("zzz"))
	if l.String() != "abcde" {
		t.Fatal("exceeded max")
	}
}

func TestDisguisedFilesAreRejected(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	real := makeClip(t, "real.mp4", "libx264", 64, 48, 10, 1)
	data, _ := os.ReadFile(real)
	if err := os.WriteFile(filepath.Join(dir, "real.mp4"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	// a concat script and an HLS playlist pretending to be MP4 files
	concat := filepath.Join(dir, "evil_concat.mp4")
	hls := filepath.Join(dir, "evil_hls.mp4")
	_ = os.WriteFile(concat, []byte("ffconcat version 1.0\nfile real.mp4\n"), 0o644)
	_ = os.WriteFile(hls, []byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nfile://"+filepath.Join(dir, "real.mp4")+"\n#EXT-X-ENDLIST\n"), 0o644)

	p := &Prober{Path: "ffprobe"}
	if err := p.Validate(filepath.Join(dir, "real.mp4")); err != nil {
		t.Fatalf("real clip rejected: %v", err)
	}
	spec := streamer.Spec{Width: 64, Height: 48, FPS: 10}
	for _, evil := range []string{concat, hls} {
		if err := p.Validate(evil); err == nil {
			t.Errorf("prober accepted %s", filepath.Base(evil))
		}
		r, err := (&FFmpegDecoder{Path: "ffmpeg"}).Open(context.Background(), evil, spec)
		if err != nil {
			continue
		}
		n, _, rerr := readAll(t, r, spec)
		r.Close()
		if n != 0 || rerr == nil {
			t.Errorf("decoder decoded %s: frames=%d err=%v", filepath.Base(evil), n, rerr)
		}
	}
}

func TestDecodeArgsRestrictContainerAndProtocols(t *testing.T) {
	j := strings.Join(DecodeArgs("/x.mp4", streamer.Spec{Width: 2, Height: 2, FPS: 1}, ""), " ")
	if !strings.Contains(j, "-protocol_whitelist file -f mov -i /x.mp4") {
		t.Fatalf("args: %s", j)
	}
}

func TestDecoderFrameTimeout(t *testing.T) {
	// a fake "ffmpeg" that hangs without producing output
	script := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := streamer.Spec{Width: 8, Height: 8, FPS: 5}
	r, err := (&FFmpegDecoder{Path: script, FrameTimeout: 200 * time.Millisecond}).Open(context.Background(), "x.mp4", spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	start := time.Now()
	err = r.ReadFrame(make([]byte, spec.FrameSize()))
	if !errors.Is(err, ErrFrameTimeout) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("timeout took %s", d)
	}
}

func TestEncodeArgsConstantFPS(t *testing.T) {
	o := EncoderOptions{Camera: "c", Spec: streamer.Spec{Width: 64, Height: 48, FPS: 15}, Bitrate: "1M", Preset: "veryfast", URL: "u", ConstantFPS: true}
	j := strings.Join(EncodeArgs(o), " ")
	if !strings.Contains(j, "-vf fps=15") || strings.Contains(j, "passthrough") {
		t.Fatalf("args: %s", j)
	}
}

func TestEncodeArgsVAAPI(t *testing.T) {
	o := EncoderOptions{Camera: "c", Spec: streamer.Spec{Width: 2560, Height: 1440, FPS: 15}, Bitrate: "4M", Preset: "veryfast", URL: "u", VAAPIDevice: "/dev/dri/renderD128"}
	j := strings.Join(EncodeArgs(o), " ")
	for _, want := range []string{"-vaapi_device /dev/dri/renderD128", "-vf format=nv12,hwupload", "-c:v h264_vaapi", "-profile:v high",
		"-fps_mode passthrough", "-b:v 4M", "-g 30", "-bf 0"} {
		if !strings.Contains(j, want) {
			t.Errorf("args lack %q:\n%s", want, j)
		}
	}
	if strings.Contains(j, "libx264") || strings.Contains(j, "-preset") {
		t.Errorf("software options leaked into VAAPI args: %s", j)
	}
	// the device must be declared before it is used by the filter graph
	if strings.Index(j, "-vaapi_device") > strings.Index(j, "-i pipe:0") {
		t.Errorf("-vaapi_device must precede -i: %s", j)
	}
	o.ConstantFPS = true
	j = strings.Join(EncodeArgs(o), " ")
	if !strings.Contains(j, "-vf fps=15,format=nv12,hwupload") {
		t.Errorf("constant fps + vaapi: %s", j)
	}
}

func TestDecodeArgsVAAPI(t *testing.T) {
	j := strings.Join(DecodeArgs("/x.mp4", streamer.Spec{Width: 2, Height: 2, FPS: 1}, "/dev/dri/renderD128"), " ")
	if !strings.Contains(j, "-hwaccel vaapi -hwaccel_device /dev/dri/renderD128") {
		t.Fatalf("args: %s", j)
	}
	// hardware options must come before the input
	if strings.Index(j, "-hwaccel") > strings.Index(j, "-i /x.mp4") {
		t.Fatalf("-hwaccel after -i: %s", j)
	}
	if strings.Contains(strings.Join(DecodeArgs("/x.mp4", streamer.Spec{Width: 2, Height: 2, FPS: 1}, ""), " "), "hwaccel") {
		t.Fatal("hwaccel without device")
	}
}

// encodedFrames runs the encoder with the given options, writes `frames`
// frames 100 ms apart and returns how many frames ended up in the output.
func encodedFrames(t *testing.T, constant bool, frames int) int {
	t.Helper()
	spec := streamer.Spec{Width: 64, Height: 48, FPS: 20}
	out := filepath.Join(t.TempDir(), "out.mkv")
	e := NewEncoder(EncoderOptions{
		Camera: "c", FFmpegPath: "ffmpeg", Spec: spec, Bitrate: "500k", Preset: "ultrafast", ConstantFPS: constant,
		Output: []string{"-f", "matroska", out}, MinBackoff: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	frame := bytes.Repeat([]byte{100}, spec.FrameSize())
	deadline := time.Now().Add(10 * time.Second)
	for e.WriteFrame(frame) != nil {
		if time.Now().After(deadline) {
			t.Fatal("encoder never became writable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 1; i < frames; i++ {
		time.Sleep(100 * time.Millisecond)
		if err := e.WriteFrame(frame); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	<-done
	b, err := exec.Command("ffprobe", "-v", "error", "-count_frames", "-select_streams", "v:0",
		"-show_entries", "stream=nb_read_frames", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("frame count %q: %v", b, err)
	}
	return n
}

func TestEncoderIdleFramesAreNotDuplicated(t *testing.T) {
	needFFmpeg(t)
	// 10 frames, 100 ms apart, with a 20 fps stream spec: the variable-rate
	// encoder emits exactly the frames it was given, the constant-rate one
	// fills the gaps (about twice as many).
	if n := encodedFrames(t, false, 10); n != 10 {
		t.Errorf("variable frame rate: %d frames, want 10", n)
	}
	if n := encodedFrames(t, true, 10); n < 15 {
		t.Errorf("constant frame rate: %d frames, want >= 15 (duplicated)", n)
	}
}
