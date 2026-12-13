package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunRejectsInvalidConfig(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(context.Background(), nil, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "no camera configured") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunReportsRuntimeFailure(t *testing.T) {
	env := []string{
		"CAMERA_1_NAME=a", "CAMERA_1_FTP_USER=u", "CAMERA_1_FTP_PASSWORD=p",
		"DATA_DIR=" + t.TempDir(), "LOG_FORMAT=json",
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // shut down immediately: startup is aborted and reported
	var stderr bytes.Buffer
	if code := run(ctx, env, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1\n%s", code, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"msg":"ftp2rtsp starting"`) || !strings.Contains(out, `"msg":"fatal"`) {
		t.Fatalf("stderr = %q", out)
	}
}
