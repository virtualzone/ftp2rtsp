package ftpsrv

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/config"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type env struct {
	srv  *Server
	dir  string
	logs *syncBuf
}

func startServer(t *testing.T, mod func(*Options)) *env {
	t.Helper()
	dir := t.TempDir()
	logs := &syncBuf{}
	o := Options{
		Cameras: []config.Camera{
			{Name: "front", FTPUser: "front-user", FTPPassword: "front-pw"},
			{Name: "back", FTPUser: "back-user", FTPPassword: "back-pw"},
		},
		DataDir:     dir,
		Listen:      "127.0.0.1:0",
		PublicIP:    "127.0.0.1",
		IdleTimeout: time.Minute,
		Log:         slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mod != nil {
		mod(&o)
	}
	srv, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Stop() })
	return &env{srv: srv, dir: dir, logs: logs}
}

// client is a minimal FTP client for tests.
type client struct {
	t    *testing.T
	conn net.Conn
	tp   *textproto.Conn
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, conn: conn, tp: textproto.NewConn(conn)}
	if _, _, err := c.tp.ReadResponse(220); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.tp.Close() })
	return c
}

func (c *client) cmd(expect int, format string, args ...any) string {
	c.t.Helper()
	code, msg, err := c.cmdRaw(format, args...)
	if err != nil || (expect != 0 && code != expect) {
		c.t.Fatalf("%q: code=%d msg=%q err=%v (want %d)", fmt.Sprintf(format, args...), code, msg, err, expect)
	}
	return msg
}

func (c *client) cmdRaw(format string, args ...any) (int, string, error) {
	id, err := c.tp.Cmd(format, args...)
	if err != nil {
		return 0, "", err
	}
	c.tp.StartResponse(id)
	defer c.tp.EndResponse(id)
	code, msg, err := c.tp.ReadResponse(0)
	if err != nil {
		if pe, ok := err.(*textproto.Error); ok {
			return pe.Code, pe.Msg, nil
		}
		return 0, "", err
	}
	return code, msg, nil
}

func (c *client) login(user, pass string) (int, string) {
	c.t.Helper()
	code, msg, err := c.cmdRaw("USER %s", user)
	if err != nil {
		c.t.Fatal(err)
	}
	if code != 331 {
		return code, msg
	}
	code, msg, err = c.cmdRaw("PASS %s", pass)
	if err != nil {
		c.t.Fatal(err)
	}
	return code, msg
}

func (c *client) pasv() net.Conn {
	c.t.Helper()
	msg := c.cmd(227, "PASV")
	i, j := strings.Index(msg, "("), strings.Index(msg, ")")
	var a, b, cc, d, p1, p2 int
	if _, err := fmt.Sscanf(msg[i+1:j], "%d,%d,%d,%d,%d,%d", &a, &b, &cc, &d, &p1, &p2); err != nil {
		c.t.Fatalf("bad PASV reply %q", msg)
	}
	dc, err := net.DialTimeout("tcp", fmt.Sprintf("%d.%d.%d.%d:%d", a, b, cc, d, p1*256+p2), 3*time.Second)
	if err != nil {
		c.t.Fatal(err)
	}
	return dc
}

func (c *client) store(path string, data []byte) {
	c.t.Helper()
	c.cmd(200, "TYPE I")
	dc := c.pasv()
	c.cmd(150, "STOR %s", path)
	_, _ = dc.Write(data)
	dc.Close()
	if _, _, err := c.tp.ReadResponse(226); err != nil {
		c.t.Fatalf("STOR %s: %v", path, err)
	}
}

func (c *client) list(path string) string {
	c.t.Helper()
	dc := c.pasv()
	c.cmd(150, "LIST %s", path)
	b, _ := io.ReadAll(dc)
	dc.Close()
	if _, _, err := c.tp.ReadResponse(226); err != nil {
		c.t.Fatal(err)
	}
	return string(b)
}

func TestAuthSuccessAndFailure(t *testing.T) {
	e := startServer(t, nil)
	c := dial(t, e.srv.Addr())
	if code, _ := c.login("front-user", "wrong"); code != 530 {
		t.Fatalf("wrong password: code %d", code)
	}
	c2 := dial(t, e.srv.Addr())
	if code, _ := c2.login("nobody", "front-pw"); code != 530 {
		t.Fatalf("unknown user: code %d", code)
	}
	c3 := dial(t, e.srv.Addr())
	if code, _ := c3.login("front-user", "front-pw"); code != 230 {
		t.Fatalf("valid login: code %d", code)
	}
	c3.cmd(221, "QUIT")
	time.Sleep(100 * time.Millisecond)
	logs := e.logs.String()
	for _, want := range []string{"login failed", "user=nobody", "login ok", "camera=front", "client connected", "client disconnected"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "front-pw") || strings.Contains(logs, "wrong") {
		t.Error("password leaked into logs")
	}
}

func TestUploadLandsInCameraDirectoryAndIsLogged(t *testing.T) {
	e := startServer(t, nil)
	c := dial(t, e.srv.Addr())
	c.login("front-user", "front-pw")
	c.cmd(257, "MKD 2026")
	c.cmd(257, "MKD 2026/12")
	data := bytes.Repeat([]byte("clipdata"), 1000)
	c.store("2026/12/Vorgarten_00_20261212174134.mp4", data)
	got, err := os.ReadFile(filepath.Join(e.dir, "front", "2026", "12", "Vorgarten_00_20261212174134.mp4"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file not stored correctly: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "back", "2026")); err == nil {
		t.Fatal("upload leaked into other camera directory")
	}
	if !strings.Contains(e.logs.String(), "upload finished") || !strings.Contains(e.logs.String(), "bytes=8000") {
		t.Errorf("upload not logged:\n%s", e.logs.String())
	}
}

func TestCamerasAreIsolated(t *testing.T) {
	e := startServer(t, nil)
	_ = os.WriteFile(filepath.Join(e.dir, "back", "secret.txt"), []byte("secret"), 0o644)
	c := dial(t, e.srv.Addr())
	c.login("front-user", "front-pw")
	if out := c.list("/"); strings.Contains(out, "secret.txt") {
		t.Fatalf("front sees back's files: %s", out)
	}
	// path traversal attempts stay inside the camera directory
	code, _, _ := c.cmdRaw("CWD ../back")
	if code == 250 {
		pwd := c.cmd(257, "PWD")
		if !strings.Contains(pwd, `"/"`) && !strings.Contains(pwd, `"/back"`) {
			t.Fatalf("escaped: %s", pwd)
		}
	}
	c.cmd(200, "TYPE I")
	dc := c.pasv()
	defer dc.Close()
	// "../back/evil.mp4" is resolved below the camera root, where "back" does not exist
	if code, _, _ := c.cmdRaw("STOR ../back/evil.mp4"); code < 400 {
		t.Fatalf("STOR through a nonexistent directory succeeded: %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "back", "evil.mp4")); err == nil {
		t.Fatal("traversal write reached other camera directory")
	}
}

func TestDownloadsAreDenied(t *testing.T) {
	e := startServer(t, nil)
	c := dial(t, e.srv.Addr())
	c.login("front-user", "front-pw")
	c.store("a.mp4", []byte("data"))
	c.cmd(200, "TYPE I")
	dc := c.pasv()
	defer dc.Close()
	code, _, err := c.cmdRaw("RETR a.mp4")
	if err != nil || code < 400 {
		t.Fatalf("RETR code = %d err=%v", code, err)
	}
	if !strings.Contains(e.logs.String(), "download denied") {
		t.Errorf("download denial not logged:\n%s", e.logs.String())
	}
	// directory listing still works
	if out := c.list("/"); !strings.Contains(out, "a.mp4") {
		t.Fatalf("listing: %q", out)
	}
}

func TestRenameAndDeleteWork(t *testing.T) {
	e := startServer(t, nil)
	c := dial(t, e.srv.Addr())
	c.login("back-user", "back-pw")
	c.store("up.tmp", []byte("data"))
	c.cmd(350, "RNFR up.tmp")
	c.cmd(250, "RNTO final.mp4")
	if _, err := os.Stat(filepath.Join(e.dir, "back", "final.mp4")); err != nil {
		t.Fatal(err)
	}
	c.cmd(250, "DELE final.mp4")
	if _, err := os.Stat(filepath.Join(e.dir, "back", "final.mp4")); err == nil {
		t.Fatal("file not deleted")
	}
}

func TestPassivePortRangeAndPublicIP(t *testing.T) {
	// pick a free port range of 1
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	e := startServer(t, func(o *Options) { o.PassivePorts = [2]int{port, port}; o.PublicIP = "127.0.0.1" })
	c := dial(t, e.srv.Addr())
	c.login("front-user", "front-pw")
	msg := c.cmd(227, "PASV")
	want := fmt.Sprintf("127,0,0,1,%d,%d", port/256, port%256)
	if !strings.Contains(msg, want) {
		t.Fatalf("PASV reply %q lacks %q", msg, want)
	}
}

func TestExplicitFTPS(t *testing.T) {
	certFile, keyFile := selfSigned(t)
	e := startServer(t, func(o *Options) { o.TLSCert, o.TLSKey = certFile, keyFile })
	conn, err := net.Dial("tcp", e.srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tp := textproto.NewConn(conn)
	if _, _, err := tp.ReadResponse(220); err != nil {
		t.Fatal(err)
	}
	id, _ := tp.Cmd("AUTH TLS")
	tp.StartResponse(id)
	if _, _, err := tp.ReadResponse(234); err != nil {
		t.Fatalf("AUTH TLS: %v", err)
	}
	tp.EndResponse(id)
	tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	tp2 := textproto.NewConn(tc)
	id, _ = tp2.Cmd("USER front-user")
	tp2.StartResponse(id)
	if _, _, err := tp2.ReadResponse(331); err != nil {
		t.Fatal(err)
	}
	tp2.EndResponse(id)
	id, _ = tp2.Cmd("PASS front-pw")
	tp2.StartResponse(id)
	if _, _, err := tp2.ReadResponse(230); err != nil {
		t.Fatal(err)
	}
	tp2.EndResponse(id)
}

func TestPlainFTPRejectsAuthTLSWithoutCertificate(t *testing.T) {
	e := startServer(t, nil)
	c := dial(t, e.srv.Addr())
	code, _, _ := c.cmdRaw("AUTH TLS")
	if code == 234 {
		t.Fatal("TLS must not be offered without certificate")
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New(Options{DataDir: "/proc/nonexistent/x", Cameras: []config.Camera{{Name: "a", FTPUser: "u", FTPPassword: "p"}}}); err == nil {
		t.Error("expected error for unusable data dir")
	}
	if _, err := New(Options{DataDir: t.TempDir(), TLSCert: "/nonexistent.pem", TLSKey: "/nonexistent.key"}); err == nil {
		t.Error("expected error for missing certificate")
	}
}

func TestCameraDir(t *testing.T) {
	if CameraDir("/data", "front") != "/data/front" {
		t.Fatal("CameraDir")
	}
}

func selfSigned(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return
}

func TestCameraFsWrappers(t *testing.T) {
	dir := t.TempDir()
	logs := &syncBuf{}
	fs := newCameraFs("cam", dir, slog.New(slog.NewTextHandler(logs, nil)))

	f, err := fs.Create("a.mp4") // Create goes through the upload wrapper
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("hello "); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.(*uploadFile).WriteAt([]byte("W"), 6); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a.mp4"))
	if string(got) != "hello World" {
		t.Fatalf("content = %q", got)
	}
	if !strings.Contains(logs.String(), "upload finished") || !strings.Contains(logs.String(), "bytes=12") {
		t.Fatalf("log: %s", logs.String())
	}
	// reading a file is denied, opening a missing file reports not-exist, directories open
	if _, err := fs.Open("a.mp4"); !os.IsPermission(err) {
		t.Fatalf("read of file: %v", err)
	}
	if _, err := fs.Open("missing"); !os.IsNotExist(err) {
		t.Fatalf("missing: %v", err)
	}
	d, err := fs.Open("/")
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	// failing upload (target directory does not exist)
	if _, err := fs.Create("nodir/x.mp4"); err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(logs.String(), "cannot open file for upload") {
		t.Fatalf("failure not logged: %s", logs.String())
	}
}

func TestUploadFileCloseErrorIsReported(t *testing.T) {
	dir := t.TempDir()
	fs := newCameraFs("cam", dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f, err := fs.Create("a.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err == nil { // double close fails and must be reported
		t.Fatal("expected error on second close")
	}
}
