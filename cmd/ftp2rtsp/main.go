// Command ftp2rtsp receives camera clips via FTP and republishes them as RTSP streams.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/virtualzone/ftp2rtsp/internal/app"
	"github.com/virtualzone/ftp2rtsp/internal/config"
	"github.com/virtualzone/ftp2rtsp/internal/logging"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Environ(), os.Stderr)
	stop()
	os.Exit(code)
}

// run returns the process exit code: 0 on clean shutdown, 1 on a runtime
// failure and 2 on invalid configuration.
func run(ctx context.Context, environ []string, stderr io.Writer) int {
	cfg, err := config.Load(environ)
	if err != nil {
		fmt.Fprintln(stderr, "ftp2rtsp:", err)
		return 2
	}
	log, err := logging.New(stderr, cfg.LogLevel, cfg.LogFormat)
	if err != nil {
		fmt.Fprintln(stderr, "ftp2rtsp:", err)
		return 2
	}
	log.Info("ftp2rtsp starting", "version", version, "cameras", len(cfg.Cameras), "data_dir", cfg.DataDir)

	if err := app.Run(ctx, cfg, log); err != nil {
		log.Error("fatal", "err", err)
		return 1
	}
	return 0
}
