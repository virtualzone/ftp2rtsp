package logging

import (
	"bytes"
	"strings"
	"testing"
)

func TestNewLevels(t *testing.T) {
	var buf bytes.Buffer
	l, err := New(&buf, "warn", "text")
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hidden")
	l.Warn("shown", "k", "v")
	out := buf.String()
	if strings.Contains(out, "hidden") || !strings.Contains(out, "shown") || !strings.Contains(out, "k=v") {
		t.Fatalf("out = %q", out)
	}
}

func TestNewJSON(t *testing.T) {
	var buf bytes.Buffer
	l, err := New(&buf, "debug", "json")
	if err != nil {
		t.Fatal(err)
	}
	l.Debug("hello", "camera", "a")
	if !strings.Contains(buf.String(), `"camera":"a"`) || !strings.HasPrefix(buf.String(), "{") {
		t.Fatalf("out = %q", buf.String())
	}
}

func TestNewDefaultsAndErrors(t *testing.T) {
	for _, lvl := range []string{"", "info", "error", "WARNING"} {
		if _, err := New(&bytes.Buffer{}, lvl, ""); err != nil {
			t.Errorf("level %q: %v", lvl, err)
		}
	}
	if _, err := New(&bytes.Buffer{}, "loud", "text"); err == nil {
		t.Error("expected level error")
	}
	if _, err := New(&bytes.Buffer{}, "info", "xml"); err == nil {
		t.Error("expected format error")
	}
}
