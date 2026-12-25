package cmd

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

// Format runs in the output directory, including when dir is relative.
func Format(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gofmt", "-w", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("format %s: %w: %s", dir, err, out)
	}
	return nil
}
