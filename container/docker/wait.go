package docker

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	boxenerrors "github.com/carlmontanari/boxen/errors"
)

// Wait waits for a container to stop and reports a nonzero container exit status.
func (r *Runtime) Wait(ctx context.Context, containerID string) error {
	cmd := exec.CommandContext(ctx, docker, "wait", containerID) //nolint:gosec
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("waiting for builder %s: %w: %s", containerID, err, stderr.String())
	}

	status := strings.TrimSpace(string(output))
	if status != "0" {
		return fmt.Errorf(
			"%w: builder %s exited with status %s",
			boxenerrors.ErrBoxen,
			containerID,
			status,
		)
	}

	return nil
}
