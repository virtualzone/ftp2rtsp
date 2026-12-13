// Package config loads and validates the ftp2rtsp configuration from
// environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Camera describes one camera: its FTP credentials and RTSP path.
type Camera struct {
	Name        string
	FTPUser     string
	FTPPassword string
	Width       int
	Height      int
}

// Config is the complete application configuration.
type Config struct {
	Cameras []Camera

	FTPListen        string
	FTPPassivePorts  [2]int // inclusive start, end
	FTPPublicIP      string
	FTPTLSCert       string
	FTPTLSKey        string
	FTPIdleTimeout   time.Duration
	RTSPListen       string
	RTSPReadUser     string
	RTSPReadPassword string

	DataDir string

	StreamFPS    int
	IdleFPS      int
	VideoBitrate string
	X264Preset   string
	// ConstantFPS makes the stream a constant STREAM_FPS (frames are
	// duplicated while idle) instead of variable frame rate.
	ConstantFPS bool
	// VAAPIDevice is the DRM render node used for hardware encoding and
	// decoding; empty means software (libx264).
	VAAPIDevice string

	// SettleTime is how long a file must be unchanged before it is
	// considered completely uploaded.
	SettleTime time.Duration
	// RescanInterval is how often the camera directories are scanned for
	// clips whose file system events were missed.
	RescanInterval time.Duration
	// Retention is how long files that are not played (snapshots, rejected
	// clips, ...) stay on disk before they are deleted.
	Retention time.Duration
	// FrameTimeout aborts a clip when the decoder produces no frame for this long.
	FrameTimeout time.Duration

	FFmpegPath   string
	FFprobePath  string
	MediaMTXPath string

	LogLevel  string
	LogFormat string
}

var (
	cameraNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	cameraKeyRe  = regexp.MustCompile(`^CAMERA_(\d+)_([A-Z_]+)$`)
	bitrateRe    = regexp.MustCompile(`^[0-9]+[kKmM]?$`)
	presetRe     = regexp.MustCompile(`^(ultrafast|superfast|veryfast|faster|fast|medium|slow|slower|veryslow)$`)
)

// Load builds a Config from environ, a list of KEY=VALUE strings as returned
// by os.Environ. All validation problems are reported together.
func Load(environ []string) (*Config, error) {
	env := make(map[string]string, len(environ))
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			env[k] = v
		}
	}
	l := &loader{env: env}

	c := &Config{
		FTPListen:        l.str("FTP_LISTEN", ":2121"),
		FTPPublicIP:      l.str("FTP_PUBLIC_IP", ""),
		FTPTLSCert:       l.str("FTP_TLS_CERT", ""),
		FTPTLSKey:        l.str("FTP_TLS_KEY", ""),
		FTPIdleTimeout:   l.duration("FTP_IDLE_TIMEOUT", 5*time.Minute),
		RTSPListen:       l.str("RTSP_LISTEN", ":8554"),
		RTSPReadUser:     l.str("RTSP_READ_USER", ""),
		RTSPReadPassword: l.str("RTSP_READ_PASSWORD", ""),
		DataDir:          l.str("DATA_DIR", "/data"),
		StreamFPS:        l.integer("STREAM_FPS", 15, 1, 60),
		IdleFPS:          l.integer("IDLE_FPS", 5, 1, 60),
		VideoBitrate:     l.str("VIDEO_BITRATE", "4M"),
		X264Preset:       l.str("X264_PRESET", "veryfast"),
		ConstantFPS:      l.boolean("CONSTANT_FPS", false),
		SettleTime:       l.duration("SETTLE_TIME", 2*time.Second),
		RescanInterval:   l.duration("RESCAN_INTERVAL", time.Minute),
		Retention:        l.duration("RETENTION", 24*time.Hour),
		FrameTimeout:     l.duration("FRAME_TIMEOUT", 10*time.Second),
		FFmpegPath:       l.str("FFMPEG_PATH", "ffmpeg"),
		FFprobePath:      l.str("FFPROBE_PATH", "ffprobe"),
		MediaMTXPath:     l.str("MEDIAMTX_PATH", "mediamtx"),
		LogLevel:         strings.ToLower(l.str("LOG_LEVEL", "info")),
		LogFormat:        strings.ToLower(l.str("LOG_FORMAT", "text")),
	}
	switch enc := strings.ToLower(l.str("ENCODER", "libx264")); enc {
	case "libx264":
	case "vaapi":
		c.VAAPIDevice = l.str("VAAPI_DEVICE", "/dev/dri/renderD128")
		if !strings.HasPrefix(c.VAAPIDevice, "/dev/") {
			l.errf("VAAPI_DEVICE %q must be a device path below /dev/", c.VAAPIDevice)
		}
	default:
		l.errf("ENCODER %q is invalid (use libx264 or vaapi)", enc)
	}
	defW := l.integer("STREAM_WIDTH", 2560, 16, 7680)
	defH := l.integer("STREAM_HEIGHT", 1440, 16, 4320)

	ports := l.str("FTP_PASSIVE_PORTS", "30000-30009")
	if p, err := parsePortRange(ports); err != nil {
		l.errf("FTP_PASSIVE_PORTS: %v", err)
	} else {
		c.FTPPassivePorts = p
	}

	if c.Retention < time.Hour {
		l.errf("RETENTION %s must be at least 1h", c.Retention)
	}
	if c.IdleFPS > c.StreamFPS {
		l.errf("IDLE_FPS (%d) must not exceed STREAM_FPS (%d)", c.IdleFPS, c.StreamFPS)
	}
	if !bitrateRe.MatchString(c.VideoBitrate) {
		l.errf("VIDEO_BITRATE %q is invalid (examples: 4M, 3500k)", c.VideoBitrate)
	}
	if !presetRe.MatchString(c.X264Preset) {
		l.errf("X264_PRESET %q is invalid", c.X264Preset)
	}
	if c.FTPPublicIP != "" && net.ParseIP(c.FTPPublicIP) == nil {
		l.errf("FTP_PUBLIC_IP %q is not an IP address", c.FTPPublicIP)
	}
	if (c.FTPTLSCert == "") != (c.FTPTLSKey == "") {
		l.errf("FTP_TLS_CERT and FTP_TLS_KEY must be set together")
	}
	if (c.RTSPReadUser == "") != (c.RTSPReadPassword == "") {
		l.errf("RTSP_READ_USER and RTSP_READ_PASSWORD must be set together")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		l.errf("LOG_LEVEL %q is invalid (debug, info, warn, error)", c.LogLevel)
	}
	switch c.LogFormat {
	case "text", "json":
	default:
		l.errf("LOG_FORMAT %q is invalid (text, json)", c.LogFormat)
	}
	if defW%2 != 0 || defH%2 != 0 {
		l.errf("STREAM_WIDTH and STREAM_HEIGHT must be even")
	}

	c.Cameras = l.cameras(defW, defH)

	if len(l.errs) > 0 {
		return nil, errors.New("invalid configuration:\n  - " + strings.Join(l.errs, "\n  - "))
	}
	return c, nil
}

// CameraByName returns the camera with the given name.
func (c *Config) CameraByName(name string) (Camera, bool) {
	for _, cam := range c.Cameras {
		if cam.Name == name {
			return cam, true
		}
	}
	return Camera{}, false
}

type loader struct {
	env  map[string]string
	errs []string
}

func (l *loader) errf(format string, args ...any) {
	l.errs = append(l.errs, fmt.Sprintf(format, args...))
}

func (l *loader) str(key, def string) string {
	if v, ok := l.env[key]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func (l *loader) integer(key string, def, min, max int) int {
	v, ok := l.env[key]
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < min || n > max {
		l.errf("%s %q must be an integer between %d and %d", key, v, min, max)
		return def
	}
	return n
}

func (l *loader) boolean(key string, def bool) bool {
	v := strings.TrimSpace(l.env[key])
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.errf("%s %q is not a boolean (true/false)", key, v)
		return def
	}
	return b
}

func (l *loader) duration(key string, def time.Duration) time.Duration {
	v, ok := l.env[key]
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		l.errf("%s %q must be a positive duration such as 2s", key, v)
		return def
	}
	return d
}

func (l *loader) cameras(defW, defH int) []Camera {
	byIdx := map[int]map[string]string{}
	for k, v := range l.env {
		m := cameraKeyRe.FindStringSubmatch(k)
		if m == nil {
			continue
		}
		idx, _ := strconv.Atoi(m[1])
		if byIdx[idx] == nil {
			byIdx[idx] = map[string]string{}
		}
		byIdx[idx][m[2]] = v
	}
	idxs := make([]int, 0, len(byIdx))
	for i := range byIdx {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)

	var cams []Camera
	names := map[string]int{}
	users := map[string]int{}
	for _, i := range idxs {
		f := byIdx[i]
		p := fmt.Sprintf("CAMERA_%d_", i)
		for k := range f {
			switch k {
			case "NAME", "FTP_USER", "FTP_PASSWORD", "WIDTH", "HEIGHT":
			default:
				l.errf("unknown setting %s%s", p, k)
			}
		}
		cam := Camera{
			Name:        strings.TrimSpace(f["NAME"]),
			FTPUser:     f["FTP_USER"],
			FTPPassword: f["FTP_PASSWORD"],
			Width:       defW,
			Height:      defH,
		}
		if !cameraNameRe.MatchString(cam.Name) {
			l.errf("%sNAME %q is invalid: use 1-64 characters of a-z, 0-9, '-' and '_'", p, cam.Name)
		}
		if cam.FTPUser == "" {
			l.errf("%sFTP_USER is required", p)
		}
		if cam.FTPPassword == "" {
			l.errf("%sFTP_PASSWORD is required", p)
		}
		if v := f["WIDTH"]; v != "" {
			cam.Width = l.dim(p+"WIDTH", v)
		}
		if v := f["HEIGHT"]; v != "" {
			cam.Height = l.dim(p+"HEIGHT", v)
		}
		if prev, dup := names[cam.Name]; dup && cam.Name != "" {
			l.errf("camera name %q used by CAMERA_%d and CAMERA_%d", cam.Name, prev, i)
		}
		names[cam.Name] = i
		if prev, dup := users[cam.FTPUser]; dup && cam.FTPUser != "" {
			l.errf("FTP user %q used by CAMERA_%d and CAMERA_%d", cam.FTPUser, prev, i)
		}
		users[cam.FTPUser] = i
		cams = append(cams, cam)
	}
	if len(cams) == 0 {
		l.errf("no camera configured: set CAMERA_1_NAME, CAMERA_1_FTP_USER and CAMERA_1_FTP_PASSWORD")
	}
	return cams
}

func (l *loader) dim(key, v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 16 || n > 7680 || n%2 != 0 {
		l.errf("%s %q must be an even integer between 16 and 7680", key, v)
		return 0
	}
	return n
}

func parsePortRange(s string) ([2]int, error) {
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		b = a
	}
	start, err1 := strconv.Atoi(strings.TrimSpace(a))
	end, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || start < 1 || end > 65535 || start > end {
		return [2]int{}, fmt.Errorf("%q must look like 30000-30009", s)
	}
	return [2]int{start, end}, nil
}
