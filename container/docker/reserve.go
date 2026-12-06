package docker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	boxenerrors "github.com/carlmontanari/boxen/errors"
	"github.com/distribution/reference"
)

const reservationRecoveryTimeout = 10 * time.Second

// ReserveImage uses Docker's atomic container naming to reserve an output tag on this daemon.
func (r *Runtime) ReserveImage(
	ctx context.Context, builderImage, imageRef, builderName string,
) (string, error) {
	ref, err := reference.ParseNormalizedNamed(imageRef)
	if err != nil {
		return "", fmt.Errorf("invalid output image %q: %w", imageRef, err)
	}
	if _, digested := ref.(reference.Digested); digested {
		return "", fmt.Errorf("%w: output image %q must be a tag, not a digest reference",
			boxenerrors.ErrBoxen, imageRef)
	}

	key := sha256.Sum256([]byte(ref.String()))
	name := fmt.Sprintf("boxen-tag-lock-%x", key)
	cmd := exec.CommandContext(ctx, docker, "create", //nolint:gosec
		"--name", name,
		"--label", "boxen.build.output="+ref.String(),
		"--label", "boxen.build.builder="+builderName,
		"--network", "none",
		"--entrypoint", "/bin/true",
		builderImage,
	)

	output, err := cmd.Output()
	if err != nil {
		conflict, recoveryErr := recoverReservation(ctx, name, builderName)
		if conflict && ctx.Err() == nil {
			return "", fmt.Errorf(
				"%w: another build has reserved %s (%s); choose a different --tag",
				boxenerrors.ErrBoxen, imageRef, name,
			)
		}

		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}

		return "", fmt.Errorf(
			"creating reservation %s: %w",
			name,
			errors.Join(err, ctx.Err(), recoveryErr),
		)
	}

	return strings.TrimSpace(string(output)), nil
}

func recoverReservation(ctx context.Context, name, builderName string) (conflict bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reservationRecoveryTimeout)
	defer cancel()

	// Docker may have created the container even though the client never got its ID.
	// An exact-name listing distinguishes a missing reservation from an unavailable daemon.
	//nolint:gosec // The name filter uses a prefix and the hash of a validated image reference.
	list := exec.CommandContext(
		ctx,
		docker,
		"container",
		"ls",
		"--all",
		"--no-trunc",
		"--filter",
		"name=^/"+name+"$",
		"--format",
		`{{.ID}} {{.Label "boxen.build.builder"}}`,
	)
	output, err := list.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}

		return false, fmt.Errorf("could not verify cleanup of reservation %s: %w", name, err)
	}

	match := strings.TrimSpace(string(output))
	if match == "" {
		return false, nil
	}

	id, owner, _ := strings.Cut(match, " ")
	if owner != builderName {
		return true, nil
	}

	// Use the ID so cleanup cannot delete a different reservation reusing the name.
	rm := exec.CommandContext(ctx, docker, "container", "rm", id) //nolint:gosec
	output, err = rm.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("removing our reservation %s: %w: %s", id, err, output)
	}

	return false, nil
}
