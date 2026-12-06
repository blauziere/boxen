package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"

	boxenprofile "github.com/carlmontanari/boxen/profile"
)

// Commit saves the build container as an untagged image.
func (r *Runtime) Commit(
	ctx context.Context,
	l *slog.Logger,
	containerID string,
	natPorts []boxenprofile.NatPort,
) (string, error) {
	args := []string{ //nolint: prealloc
		"commit",
		"--change",
		`ENTRYPOINT ["/boxen/boxen", "run"]`,
	}

	for idx := range natPorts {
		args = append(
			args,
			"--change",
			fmt.Sprintf(
				`EXPOSE %d/%s`,
				natPorts[idx].LocalPort,
				strings.ToUpper(string(natPorts[idx].Type)),
			),
		)
	}

	args = append(args, containerID)

	l.Info("committing container", "command", docker, "with args", args)

	cmd := exec.CommandContext(ctx, docker, args...)

	output, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			l.Error(
				"committing container failed",
				"output",
				string(exit.Stderr),
				"error",
				err.Error(),
			)
		}

		return "", err
	}

	return strings.TrimSpace(string(output)), nil
}

// Tag publishes an image ID and reports whether the Docker command started.
func (r *Runtime) Tag(ctx context.Context, imageID, imageRef string) (bool, error) {
	cmd := exec.CommandContext(ctx, docker, "image", "tag", imageID, imageRef) //nolint:gosec
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("starting Docker to tag %s as %s: %w", imageID, imageRef, err)
	}

	err := cmd.Wait()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}

		return true, fmt.Errorf("tagging %s as %s: %w: %s", imageID, imageRef, err, output.String())
	}

	return true, nil
}
