package mediamtx

import (
	"os"
	"strings"
	"testing"

	"github.com/virtualzone/ftp2rtsp/internal/config"
)

func testCfg(t *testing.T, extra ...string) *config.Config {
	t.Helper()
	env := append([]string{
		"CAMERA_1_NAME=front", "CAMERA_1_FTP_USER=a", "CAMERA_1_FTP_PASSWORD=b",
		"CAMERA_2_NAME=back", "CAMERA_2_FTP_USER=c", "CAMERA_2_FTP_PASSWORD=d",
	}, extra...)
	c, err := config.Load(env)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRenderOpenRead(t *testing.T) {
	out := string(Render(testCfg(t)))
	for _, want := range []string{
		`rtspAddress: ":8554"`, "rtsp: yes", "hls: no", "webrtc: no", "srt: no", "moq: no", "rtmp: no", "api: no",
		`"front":`, `"back":`, "source: publisher", "ips: ['127.0.0.1', '::1']", "- action: publish", "- action: read",
		"logLevel: info",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("config lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "- user: any") != 2 {
		t.Errorf("expected two 'any' users:\n%s", out)
	}
}

func TestRenderReadAuthQuoting(t *testing.T) {
	out := string(Render(testCfg(t, "RTSP_READ_USER=frigate", `RTSP_READ_PASSWORD=p"w: #1`, "LOG_LEVEL=debug")))
	if !strings.Contains(out, `- user: "frigate"`) || !strings.Contains(out, `pass: "p\"w: #1"`) {
		t.Fatalf("auth rendering wrong:\n%s", out)
	}
	if strings.Count(out, "- user: any") != 1 {
		t.Errorf("only the publish user should be 'any':\n%s", out)
	}
	if !strings.Contains(out, "logLevel: debug") {
		t.Errorf("log level missing:\n%s", out)
	}
}

func TestMediamtxLevel(t *testing.T) {
	for in, want := range map[string]string{"debug": "debug", "info": "info", "warn": "warn", "error": "error", "x": "info"} {
		if got := mediamtxLevel(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestWriteConfigPermissions(t *testing.T) {
	path, err := WriteConfig(testCfg(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("stat: %v %v", st, err)
	}
	if _, err := WriteConfig(testCfg(t), "/nonexistent/dir"); err == nil {
		t.Fatal("expected error")
	}
}

func TestURLsAndCommand(t *testing.T) {
	c := testCfg(t, "RTSP_LISTEN=0.0.0.0:9554", "MEDIAMTX_PATH=/opt/mtx")
	u, err := PublishURL(c, "front")
	if err != nil || u != "rtsp://127.0.0.1:9554/front" {
		t.Fatalf("%q %v", u, err)
	}
	a, err := LocalAddr(c)
	if err != nil || a != "127.0.0.1:9554" {
		t.Fatalf("%q %v", a, err)
	}
	cmd := Command(c, "/x.yml")
	if cmd.Path != "/opt/mtx" || cmd.Args[1] != "/x.yml" || cmd.Dir != "/" {
		t.Fatalf("cmd = %v", cmd.Args)
	}
	c.RTSPListen = "bogus"
	if _, err := PublishURL(c, "a"); err == nil {
		t.Fatal("expected error")
	}
	if _, err := LocalAddr(c); err == nil {
		t.Fatal("expected error")
	}
}
