package config

import (
	"strings"
	"testing"
	"time"
)

func base() []string {
	return []string{
		"CAMERA_1_NAME=vorgarten",
		"CAMERA_1_FTP_USER=vorgarten",
		"CAMERA_1_FTP_PASSWORD=p:a,ss",
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(base())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Cameras) != 1 {
		t.Fatalf("cameras = %d", len(c.Cameras))
	}
	cam := c.Cameras[0]
	if cam.Name != "vorgarten" || cam.FTPPassword != "p:a,ss" || cam.Width != 2560 || cam.Height != 1440 {
		t.Fatalf("camera = %+v", cam)
	}
	if c.FTPListen != ":2121" || c.RTSPListen != ":8554" || c.DataDir != "/data" {
		t.Fatalf("defaults wrong: %+v", c)
	}
	if c.FTPPassivePorts != [2]int{30000, 30009} {
		t.Fatalf("ports = %v", c.FTPPassivePorts)
	}
	if c.StreamFPS != 15 || c.IdleFPS != 5 || c.VideoBitrate != "4M" || c.SettleTime != 2*time.Second {
		t.Fatalf("defaults wrong: %+v", c)
	}
	if c.RescanInterval != time.Minute || c.Retention != 24*time.Hour || c.FrameTimeout != 10*time.Second {
		t.Fatalf("new defaults wrong: %+v", c)
	}
	if c.ConstantFPS || c.VAAPIDevice != "" {
		t.Fatalf("encoder defaults wrong: %+v", c)
	}
	if got, ok := c.CameraByName("vorgarten"); !ok || got.Name != "vorgarten" {
		t.Fatal("CameraByName failed")
	}
	if _, ok := c.CameraByName("nope"); ok {
		t.Fatal("unexpected camera")
	}
}

func TestLoadOverrides(t *testing.T) {
	env := append(base(),
		"CAMERA_2_NAME=garage", "CAMERA_2_FTP_USER=g", "CAMERA_2_FTP_PASSWORD=x",
		"CAMERA_2_WIDTH=1280", "CAMERA_2_HEIGHT=720",
		"STREAM_FPS=10", "IDLE_FPS=2", "STREAM_WIDTH=1920", "STREAM_HEIGHT=1080",
		"FTP_PASSIVE_PORTS=40000-40002", "FTP_PUBLIC_IP=192.0.2.1",
		"LOG_LEVEL=DEBUG", "LOG_FORMAT=json", "SETTLE_TIME=500ms",
		"RTSP_READ_USER=u", "RTSP_READ_PASSWORD=p",
		"FTP_TLS_CERT=/c", "FTP_TLS_KEY=/k",
		"RETENTION=48h", "RESCAN_INTERVAL=30s", "FRAME_TIMEOUT=3s",
	)
	c, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Cameras) != 2 || c.Cameras[0].Name != "vorgarten" || c.Cameras[1].Name != "garage" {
		t.Fatalf("cameras = %+v", c.Cameras)
	}
	if c.Cameras[0].Width != 1920 || c.Cameras[1].Width != 1280 || c.Cameras[1].Height != 720 {
		t.Fatalf("dims = %+v", c.Cameras)
	}
	if c.StreamFPS != 10 || c.IdleFPS != 2 || c.FTPPassivePorts != [2]int{40000, 40002} {
		t.Fatalf("cfg = %+v", c)
	}
	if c.Retention != 48*time.Hour || c.RescanInterval != 30*time.Second || c.FrameTimeout != 3*time.Second {
		t.Fatalf("cfg = %+v", c)
	}
	if c.LogLevel != "debug" || c.LogFormat != "json" || c.SettleTime != 500*time.Millisecond {
		t.Fatalf("cfg = %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := []struct {
		name string
		env  []string
		want string
	}{
		{"no camera", nil, "no camera configured"},
		{"bad name", []string{"CAMERA_1_NAME=Bad Name", "CAMERA_1_FTP_USER=u", "CAMERA_1_FTP_PASSWORD=p"}, "NAME"},
		{"missing user", []string{"CAMERA_1_NAME=a", "CAMERA_1_FTP_PASSWORD=p"}, "FTP_USER is required"},
		{"missing pw", []string{"CAMERA_1_NAME=a", "CAMERA_1_FTP_USER=u"}, "FTP_PASSWORD is required"},
		{"dup name", append(base(), "CAMERA_2_NAME=vorgarten", "CAMERA_2_FTP_USER=b", "CAMERA_2_FTP_PASSWORD=x"), "camera name"},
		{"dup user", append(base(), "CAMERA_2_NAME=b", "CAMERA_2_FTP_USER=vorgarten", "CAMERA_2_FTP_PASSWORD=x"), "FTP user"},
		{"unknown key", append(base(), "CAMERA_1_FOO=1"), "unknown setting CAMERA_1_FOO"},
		{"odd width", append(base(), "CAMERA_1_WIDTH=1281"), "WIDTH"},
		{"bad fps", append(base(), "STREAM_FPS=abc"), "STREAM_FPS"},
		{"idle > stream", append(base(), "STREAM_FPS=5", "IDLE_FPS=10"), "IDLE_FPS"},
		{"bad ports", append(base(), "FTP_PASSIVE_PORTS=9-1"), "FTP_PASSIVE_PORTS"},
		{"bad ip", append(base(), "FTP_PUBLIC_IP=nope"), "FTP_PUBLIC_IP"},
		{"tls half", append(base(), "FTP_TLS_CERT=/c"), "FTP_TLS_CERT"},
		{"rtsp auth half", append(base(), "RTSP_READ_USER=u"), "RTSP_READ_USER"},
		{"bad level", append(base(), "LOG_LEVEL=loud"), "LOG_LEVEL"},
		{"bad format", append(base(), "LOG_FORMAT=xml"), "LOG_FORMAT"},
		{"bad bitrate", append(base(), "VIDEO_BITRATE=fast"), "VIDEO_BITRATE"},
		{"bad preset", append(base(), "X264_PRESET=turbo"), "X264_PRESET"},
		{"bad duration", append(base(), "SETTLE_TIME=-1s"), "SETTLE_TIME"},
		{"short retention", append(base(), "RETENTION=30m"), "RETENTION"},
		{"bad rescan", append(base(), "RESCAN_INTERVAL=often"), "RESCAN_INTERVAL"},
		{"bad frame timeout", append(base(), "FRAME_TIMEOUT=0s"), "FRAME_TIMEOUT"},
		{"bad encoder", append(base(), "ENCODER=nvenc"), "ENCODER"},
		{"bad vaapi device", append(base(), "ENCODER=vaapi", "VAAPI_DEVICE=/etc/passwd"), "VAAPI_DEVICE"},
		{"bad constant fps", append(base(), "CONSTANT_FPS=maybe"), "CONSTANT_FPS"},
		{"odd stream dim", append(base(), "STREAM_WIDTH=1281"), "even"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(tc.env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestErrorsDoNotLeakPassword(t *testing.T) {
	_, err := Load([]string{"CAMERA_1_NAME=BAD", "CAMERA_1_FTP_USER=u", "CAMERA_1_FTP_PASSWORD=sekrit"})
	if err == nil || strings.Contains(err.Error(), "sekrit") {
		t.Fatalf("err = %v", err)
	}
}

func TestParsePortRange(t *testing.T) {
	if p, err := parsePortRange("5000"); err != nil || p != [2]int{5000, 5000} {
		t.Fatalf("%v %v", p, err)
	}
	for _, bad := range []string{"", "a-b", "0-5", "10-70000", "20-10"} {
		if _, err := parsePortRange(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestLoadHardwareEncoder(t *testing.T) {
	c, err := Load(append(base(), "ENCODER=vaapi", "CONSTANT_FPS=true"))
	if err != nil {
		t.Fatal(err)
	}
	if c.VAAPIDevice != "/dev/dri/renderD128" || !c.ConstantFPS {
		t.Fatalf("got %+v", c)
	}
	c, err = Load(append(base(), "ENCODER=VAAPI", "VAAPI_DEVICE=/dev/dri/renderD129"))
	if err != nil || c.VAAPIDevice != "/dev/dri/renderD129" {
		t.Fatalf("got %+v, %v", c, err)
	}
	// VAAPI_DEVICE is ignored (and not required) for the software encoder
	c, err = Load(append(base(), "ENCODER=libx264", "VAAPI_DEVICE=/dev/dri/renderD129"))
	if err != nil || c.VAAPIDevice != "" {
		t.Fatalf("got %+v, %v", c, err)
	}
}
