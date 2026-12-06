package docker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoverReservationAfterCancellation(t *testing.T) {
	writeTestDocker(t, `
case "$2" in
  ls) printf 'reservation-id %s\n' "$TEST_OWNER" ;;
  rm) printf '%s\n' "$3" > "$TEST_REMOVED" ;;
  *) exit 1 ;;
esac`)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, owner := range []string{"our-builder", "other-builder"} {
		t.Run(owner, func(t *testing.T) {
			removed := filepath.Join(t.TempDir(), "removed")
			t.Setenv("TEST_OWNER", owner)
			t.Setenv("TEST_REMOVED", removed)

			conflict, err := recoverReservation(ctx, "reservation-name", "our-builder")
			if err != nil || conflict != (owner != "our-builder") {
				t.Fatalf("owner %s: conflict = %t, error = %v", owner, conflict, err)
			}
			//nolint:gosec // The path is in the test's temp directory.
			output, err := os.ReadFile(removed)
			if owner == "our-builder" {
				if err != nil || strings.TrimSpace(string(output)) != "reservation-id" {
					t.Fatalf("expected removal by ID, got %q, %v", output, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("another builder's reservation was touched: %q, %v", output, err)
			}
		})
	}
}

func TestRecoverReservationDistinguishesMissingFromUnavailable(t *testing.T) {
	writeTestDocker(t, "exit 0")
	if conflict, err := recoverReservation(
		t.Context(),
		"reservation-name",
		"our-builder",
	); conflict ||
		err != nil {
		t.Fatalf("missing reservation: conflict = %t, error = %v", conflict, err)
	}

	writeTestDocker(t, `echo 'daemon unavailable' >&2; exit 1`)
	_, err := recoverReservation(t.Context(), "reservation-name", "our-builder")
	if err == nil ||
		!strings.Contains(
			err.Error(),
			"could not verify cleanup of reservation reservation-name",
		) ||
		!strings.Contains(err.Error(), "daemon unavailable") {
		t.Fatalf("expected cleanup diagnostic for unavailable daemon, got %v", err)
	}
}

func TestReserveImageRejectsDigestBeforeCallingDocker(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	ref := "boxen-example:v1@sha256:" + strings.Repeat("a", 64)
	_, err := NewRuntime().ReserveImage(t.Context(), "builder", ref, "our-builder")
	if err == nil || !strings.Contains(err.Error(), "must be a tag, not a digest reference") {
		t.Fatalf("expected validation error before invoking Docker, got %v", err)
	}
}

func TestWaitSeparatesStatusFromWarnings(t *testing.T) {
	r := NewRuntime()

	writeTestDocker(t, `echo 'Docker warning' >&2; echo 0`)
	if err := r.Wait(t.Context(), "builder"); err != nil {
		t.Fatalf("successful builder with a warning: %v", err)
	}

	writeTestDocker(t, `echo 'Docker warning' >&2; echo 3`)
	if err := r.Wait(
		t.Context(),
		"builder",
	); err == nil ||
		!strings.HasSuffix(err.Error(), "status 3") {
		t.Fatalf("expected builder exit status 3, got %v", err)
	}

	writeTestDocker(t, `echo 'cannot reach daemon' >&2; exit 1`)
	if err := r.Wait(
		t.Context(),
		"builder",
	); err == nil ||
		!strings.Contains(err.Error(), "cannot reach daemon") {
		t.Fatalf("expected Docker diagnostic, got %v", err)
	}
}

func TestTagReportsWhetherDockerStarted(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	r := NewRuntime()
	started, err := r.Tag(t.Context(), "sha256:example", "boxen-example:latest")
	if started || !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing Docker: started = %t, error = %v", started, err)
	}

	writeTestDocker(t, "exit 1")
	started, err = r.Tag(t.Context(), "sha256:example", "boxen-example:latest")
	if !started || err == nil {
		t.Fatalf("Docker exited with an error: started = %t, error = %v", started, err)
	}
}

func writeTestDocker(t *testing.T, body string) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile( //nolint:gosec // The fake Docker CLI must be executable.
		filepath.Join(dir, "docker"),
		[]byte("#!/bin/sh\n"+body+"\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
}
