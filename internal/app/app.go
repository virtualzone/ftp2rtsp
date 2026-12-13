// Package app wires all components together.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/virtualzone/ftp2rtsp/internal/cleanup"
	"github.com/virtualzone/ftp2rtsp/internal/config"
	"github.com/virtualzone/ftp2rtsp/internal/ftpsrv"
	"github.com/virtualzone/ftp2rtsp/internal/media"
	"github.com/virtualzone/ftp2rtsp/internal/mediamtx"
	"github.com/virtualzone/ftp2rtsp/internal/streamer"
	"github.com/virtualzone/ftp2rtsp/internal/supervisor"
	"github.com/virtualzone/ftp2rtsp/internal/watcher"
)

var rtspReadyTimeout = 20 * time.Second

// Run starts all components and blocks until ctx is cancelled.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, ".state"), 0o755); err != nil {
		return fmt.Errorf("data dir: %w", err)
	}
	if cfg.VAAPIDevice != "" {
		f, err := os.OpenFile(cfg.VAAPIDevice, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("ENCODER=vaapi: cannot open %s (is /dev/dri passed to the container and is the user in the render group?): %w", cfg.VAAPIDevice, err)
		}
		_ = f.Close()
		log.Info("hardware video acceleration enabled", "encoder", "h264_vaapi", "device", cfg.VAAPIDevice)
	}
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		wg.Wait()
		log.Info("shutdown complete")
	}()
	spawn := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}

	// 1. RTSP server
	confPath, err := mediamtx.WriteConfig(cfg, "")
	if err != nil {
		return fmt.Errorf("mediamtx config: %w", err)
	}
	defer os.RemoveAll(filepath.Dir(confPath))
	mtx := &supervisor.Process{
		Name:  "mediamtx",
		Build: func() (*exec.Cmd, error) { return mediamtx.Command(cfg, confPath), nil },
		Log:   log.With("component", "mediamtx"),
	}
	spawn(func() { mtx.Run(ctx) })
	addr, err := mediamtx.LocalAddr(cfg)
	if err != nil {
		return err
	}
	if err := waitForPort(ctx, addr, rtspReadyTimeout); err != nil {
		return fmt.Errorf("RTSP server did not become ready: %w", err)
	}
	log.Info("RTSP server ready", "listen", cfg.RTSPListen)

	// 2. watcher
	roots := map[string]string{}
	for _, c := range cfg.Cameras {
		roots[c.Name] = ftpsrv.CameraDir(cfg.DataDir, c.Name)
	}
	prober := &media.Prober{Path: cfg.FFprobePath}
	w, err := watcher.New(watcher.Options{Roots: roots, Settle: cfg.SettleTime, Validate: prober.Validate, RescanInterval: cfg.RescanInterval, Log: log})
	if err != nil {
		return fmt.Errorf("watcher: %w", err)
	}
	existing := map[string][]string{}
	for _, ev := range w.Existing() {
		existing[ev.Camera] = append(existing[ev.Camera], ev.Path)
	}

	// 3. per camera streamer + encoder
	streamers := map[string]*streamer.Streamer{}
	decoder := &media.FFmpegDecoder{Path: cfg.FFmpegPath, FrameTimeout: cfg.FrameTimeout, VAAPIDevice: cfg.VAAPIDevice}
	for _, c := range cfg.Cameras {
		spec := streamer.Spec{Width: c.Width, Height: c.Height, FPS: cfg.StreamFPS}
		url, err := mediamtx.PublishURL(cfg, c.Name)
		if err != nil {
			return err
		}
		enc := media.NewEncoder(media.EncoderOptions{
			Camera: c.Name, FFmpegPath: cfg.FFmpegPath, Spec: spec,
			Bitrate: cfg.VideoBitrate, Preset: cfg.X264Preset, VAAPIDevice: cfg.VAAPIDevice, ConstantFPS: cfg.ConstantFPS, URL: url, Log: log,
		})
		s := streamer.New(streamer.Options{
			Camera: c.Name, Spec: spec, IdleFPS: cfg.IdleFPS,
			Decoder: decoder, Sink: enc,
			Store: &media.JPEGStore{Path: filepath.Join(cfg.DataDir, ".state", c.Name, "last.jpg")},
			Log:   log,
		})
		s.Init(ctx, existing[c.Name])
		streamers[c.Name] = s
		log.Info("camera configured", "camera", c.Name, "width", c.Width, "height", c.Height, "fps", cfg.StreamFPS,
			"rtsp_path", "/"+c.Name, "ftp_user", c.FTPUser, "dir", roots[c.Name])
		spawn(func() { enc.Run(ctx) })
		spawn(func() { s.Run(ctx) })
	}

	// 3b. retention sweeper for files that are never played
	rootList := make([]string, 0, len(roots))
	for _, r := range roots {
		rootList = append(rootList, r)
	}
	sweeper := &cleanup.Sweeper{Roots: rootList, MaxAge: cfg.Retention, Log: log}
	spawn(func() { sweeper.Run(ctx) })

	// 4. dispatch events
	events := make(chan watcher.Event, 16)
	spawn(func() { w.Run(ctx, events) })
	spawn(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-events:
				if s, ok := streamers[ev.Camera]; ok {
					s.Submit(ev.Path)
				}
			}
		}
	})

	// 5. FTP server
	ftp, err := ftpsrv.New(ftpsrv.Options{
		Cameras: cfg.Cameras, DataDir: cfg.DataDir, Listen: cfg.FTPListen,
		PassivePorts: cfg.FTPPassivePorts, PublicIP: cfg.FTPPublicIP,
		TLSCert: cfg.FTPTLSCert, TLSKey: cfg.FTPTLSKey, IdleTimeout: cfg.FTPIdleTimeout, Log: log,
	})
	if err != nil {
		return fmt.Errorf("ftp: %w", err)
	}
	if err := ftp.Listen(); err != nil {
		return fmt.Errorf("ftp listen: %w", err)
	}
	log.Info("FTP server listening", "addr", ftp.Addr(), "tls", cfg.FTPTLSCert != "", "cameras", len(cfg.Cameras))
	serveErr := make(chan error, 1)
	go func() { serveErr <- ftp.Serve() }()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		_ = ftp.Stop()
		return nil
	case err := <-serveErr:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("ftp server: %w", err)
		}
		return nil
	}
}

func waitForPort(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
