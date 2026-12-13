// Package ftpsrv implements the FTP server the cameras upload to. Every
// camera has its own account that is confined to its own directory.
package ftpsrv

import (
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	ftpserver "github.com/fclairamb/ftpserverlib"
	"github.com/spf13/afero"

	"github.com/virtualzone/ftp2rtsp/internal/config"
)

// Options configures the FTP server.
type Options struct {
	Cameras      []config.Camera
	DataDir      string
	Listen       string
	PassivePorts [2]int // 0,0 = let the OS choose
	PublicIP     string
	TLSCert      string
	TLSKey       string
	IdleTimeout  time.Duration
	Log          *slog.Logger
}

// Server is the FTP server.
type Server struct {
	ftp *ftpserver.FtpServer
	drv *driver
}

// CameraDir returns the upload directory of a camera.
func CameraDir(dataDir, camera string) string { return filepath.Join(dataDir, camera) }

// New builds the server and creates the camera directories.
func New(o Options) (*Server, error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	log := o.Log.With("component", "ftp")
	d := &driver{o: o, log: log}
	for _, c := range o.Cameras {
		dir := CameraDir(o.DataDir, c.Name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("camera %s: %w", c.Name, err)
		}
		d.accounts = append(d.accounts, account{
			camera: c.Name, dir: dir,
			user: sha256.Sum256([]byte(c.FTPUser)), pass: sha256.Sum256([]byte(c.FTPPassword)),
		})
	}
	if o.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(o.TLSCert, o.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("FTP TLS certificate: %w", err)
		}
		d.tls = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	srv := ftpserver.NewFtpServer(d)
	srv.Logger = log.With("lib", "ftpserverlib")
	return &Server{ftp: srv, drv: d}, nil
}

// Listen opens the control port.
func (s *Server) Listen() error { return s.ftp.Listen() }

// Addr returns the address the server listens on (after Listen).
func (s *Server) Addr() string { return s.ftp.Addr() }

// Serve accepts clients until Stop is called.
func (s *Server) Serve() error { return s.ftp.Serve() }

// Stop shuts the server down.
func (s *Server) Stop() error { return s.ftp.Stop() }

type account struct {
	camera string
	dir    string
	user   [32]byte
	pass   [32]byte
}

type driver struct {
	o        Options
	log      *slog.Logger
	accounts []account
	tls      *tls.Config
	sessions atomic.Int64
}

func (d *driver) GetSettings() (*ftpserver.Settings, error) {
	s := &ftpserver.Settings{
		ListenAddr:  d.o.Listen,
		PublicHost:  d.o.PublicIP,
		IdleTimeout: int(d.o.IdleTimeout.Seconds()),
		Banner:      "ftp2rtsp",
		DisableSite: true,
		TLSRequired: ftpserver.ClearOrEncrypted,
	}
	if d.o.PassivePorts[0] > 0 {
		s.PassiveTransferPortRange = &ftpserver.PortRange{Start: d.o.PassivePorts[0], End: d.o.PassivePorts[1]}
	}
	return s, nil
}

func (d *driver) ClientConnected(cc ftpserver.ClientContext) (string, error) {
	n := d.sessions.Add(1)
	d.log.Info("client connected", "id", cc.ID(), "remote", cc.RemoteAddr().String(), "sessions", n)
	return "ftp2rtsp ready", nil
}

func (d *driver) ClientDisconnected(cc ftpserver.ClientContext) {
	n := d.sessions.Add(-1)
	d.log.Info("client disconnected", "id", cc.ID(), "remote", cc.RemoteAddr().String(), "sessions", n)
}

func (d *driver) GetTLSConfig() (*tls.Config, error) {
	return d.tls, nil // nil means TLS is not available
}

// AuthUser authenticates a camera. All accounts are compared in constant time.
func (d *driver) AuthUser(cc ftpserver.ClientContext, user, pass string) (ftpserver.ClientDriver, error) {
	uh, ph := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
	var match *account
	for i := range d.accounts {
		a := &d.accounts[i]
		ok := subtle.ConstantTimeCompare(uh[:], a.user[:]) & subtle.ConstantTimeCompare(ph[:], a.pass[:])
		if ok == 1 {
			match = a
		}
	}
	if match == nil {
		d.log.Warn("login failed", "id", cc.ID(), "remote", cc.RemoteAddr().String(), "user", user)
		return nil, errors.New("invalid credentials")
	}
	d.log.Info("login ok", "id", cc.ID(), "remote", cc.RemoteAddr().String(), "camera", match.camera)
	return newCameraFs(match.camera, match.dir, d.log), nil
}

var _ ftpserver.MainDriver = (*driver)(nil)
var _ afero.Fs = (*cameraFs)(nil)
