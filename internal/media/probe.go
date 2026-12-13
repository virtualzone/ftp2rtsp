package media

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Prober validates clips with ffprobe.
type Prober struct {
	Path    string        // ffprobe binary
	Timeout time.Duration // default 15s
}

// Validate returns nil if path is a readable file with a video stream.
func (p *Prober) Validate(path string) error {
	to := p.Timeout
	if to <= 0 {
		to = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), to)
	defer cancel()
	out, err := exec.CommandContext(ctx, p.Path,
		"-v", "error", "-protocol_whitelist", "file", "-f", "mov",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height",
		"-of", "csv=p=0", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if strings.TrimSpace(string(out)) == "" {
		return fmt.Errorf("no video stream found")
	}
	return nil
}
