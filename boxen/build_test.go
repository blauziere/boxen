package boxen

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	boxenconstants "github.com/carlmontanari/boxen/constants"
	boxencontainer "github.com/carlmontanari/boxen/container"
	boxencontainertypes "github.com/carlmontanari/boxen/container/types"
	boxenprofile "github.com/carlmontanari/boxen/profile"
	boxenprotov1 "github.com/carlmontanari/boxen/proto/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestPrepareBuildRejectsInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	disk := filepath.Join(dir, "cumulus-linux-5.16.5-vx-amd64.qcow2")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	b := &Boxen{l: slog.New(slog.DiscardHandler)}
	if err := b.prepareBuild(disk, "nvidia_cumulus"); err == nil ||
		!strings.Contains(err.Error(), "nvidia_cumulus") {
		t.Fatalf("expected unknown profile rejection, got %v", err)
	}
}

func TestPrepareBuildEmbeddedCompanions(t *testing.T) {
	t.Chdir(t.TempDir())
	disk := filepath.Join(t.TempDir(), "cumulus-linux-5.16.5-vx-amd64.qcow2")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"nvidia_cumulusvx", ""} {
		b := &Boxen{l: slog.New(slog.DiscardHandler)}
		if err := b.prepareBuild(disk, profile); err != nil {
			t.Fatalf("embedded companions should resolve without host files: %v", err)
		}
		if b.p.ResolvedVersion != "5.16.5" {
			t.Fatalf("expected disk version 5.16.5, got %q", b.p.ResolvedVersion)
		}
	}
}

func TestPrepareBuildCustomCompanions(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(t.TempDir())
	disk := filepath.Join(t.TempDir(), "cumulus-linux-5.16.5-vx-amd64.qcow2")
	profile := filepath.Join(dir, "profile.yaml")
	module := filepath.Join(dir, "nvidia_cumulusvx_breakout.star")
	template := filepath.Join(dir, "nvidia_cumulusvx_breakout.sh.tmpl")
	if err := os.WriteFile(profile, []byte(`name: custom_cumulus
extraFiles:
  - nvidia_cumulusvx_breakout.star
  - nvidia_cumulusvx_breakout.sh.tmpl
virtualMachine:
  memory: 1024
  serialPortCount: 1
  nicType: virtio-net-pci
packaging: {}
run: {}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{disk, module} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := &Boxen{l: slog.New(slog.DiscardHandler)}
	if err := b.prepareBuild(disk, profile); !errors.Is(err, os.ErrNotExist) ||
		!strings.Contains(err.Error(), filepath.Base(template)) {
		t.Fatalf("expected missing second companion, got %v", err)
	}
	if err := os.Mkdir(template, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := b.prepareBuild(disk, profile); err == nil ||
		!strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected directory rejection, got %v", err)
	}
	if err := os.Remove(template); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(template, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.prepareBuild(disk, profile); err != nil {
		t.Fatalf("custom companions beside profile should resolve: %v", err)
	}
}

func TestBuildBuilderEnv(t *testing.T) {
	host := "127.0.0.1"

	env := buildBuilderEnv(host, 41231, false)

	expectedServerHost := fmt.Sprintf("%s=%s", boxenconstants.EnvServerHost, host)
	if !slices.Contains(env, expectedServerHost) {
		t.Fatalf("builder env missing server host, got %v, want %q", env, expectedServerHost)
	}

	if !slices.Contains(env, boxenconstants.EnvServerPort+"=41231") {
		t.Fatalf("builder env missing server port: %v", env)
	}

	vmConsole := fmt.Sprintf("%s=true", boxenconstants.EnvVMConsole)
	if slices.Contains(env, vmConsole) {
		t.Fatalf("builder env unexpectedly contains vm-console signal, got %v", env)
	}
}

func TestBuildBuilderEnvVMConsole(t *testing.T) {
	host := "127.0.0.1"

	env := buildBuilderEnv(host, 41231, true)

	expectedServerHost := fmt.Sprintf("%s=%s", boxenconstants.EnvServerHost, host)
	if !slices.Contains(env, expectedServerHost) {
		t.Fatalf("builder env missing server host, got %v, want %q", env, expectedServerHost)
	}

	vmConsole := fmt.Sprintf("%s=true", boxenconstants.EnvVMConsole)
	if !slices.Contains(env, vmConsole) {
		t.Fatalf("builder env missing vm-console signal, got %v, want %q", env, vmConsole)
	}
}

func TestBuildBuilderVolumes(t *testing.T) {
	volumes := buildBuilderVolumes()

	for _, volume := range []string{
		"/boot:/boot:ro",
		"/lib/modules:/lib/modules:ro",
	} {
		if !slices.Contains(volumes, volume) {
			t.Fatalf("builder volumes missing mount, got %v, want %q", volumes, volume)
		}
	}
}

func TestBuildConsoleAttachCommand(t *testing.T) {
	actual := buildOpenConsoleCommand("container-id")
	expected := "docker exec -i -t container-id telnet 127.0.0.1 5001"

	if actual != expected {
		t.Fatalf("attach command incorrect, got %q, want %q", actual, expected)
	}
}

func TestConcurrentBuilds(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_first_%t", cancelFirst), func(t *testing.T) {
			t.Setenv(boxenconstants.EnvListenHost, "127.0.0.1")
			t.Setenv(boxenconstants.EnvListenPort, "0")

			disk := filepath.Join(t.TempDir(), "cumulus-linux-5.16.5-vx-amd64.qcow2")
			if err := os.WriteFile(disk, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			first := startTestBuild(ctx, t, disk, "first", &testBuild{})
			second := startTestBuild(ctx, t, disk, "second", &testBuild{})
			if first.name == second.name || first.port == second.port {
				t.Fatalf("builders share a name or port: %s:%s and %s:%s",
					first.name, first.port, second.name, second.port)
			}

			if cancelFirst {
				first.cancel()
				if err := <-first.done; !errors.Is(err, context.Canceled) {
					t.Fatalf("first build: got %v; want cancellation", err)
				}
				if first.committed != "" ||
					!slices.Equal(first.removed, []string{first.reservation}) {
					t.Fatal(
						"canceled build committed an image or failed to release its reservation",
					)
				}
			} else {
				first.complete(ctx, t)
				first.checkResult(t, "first")
			}

			second.complete(ctx, t)
			second.checkResult(t, "second")
		})
	}
}

func TestBuildFailureReleasesReservationUnlessPublicationIsUncertain(t *testing.T) {
	t.Setenv(boxenconstants.EnvListenHost, "127.0.0.1")
	t.Setenv(boxenconstants.EnvListenPort, "0")
	disk := filepath.Join(t.TempDir(), "cumulus-linux-5.16.5-vx-amd64.qcow2")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("builder exits before RPC", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		r := startTestBuild(ctx, t, disk, "first", &testBuild{})
		r.exited <- nil
		if err := <-r.done; err == nil ||
			!strings.Contains(err.Error(), "exited before reporting completion") {
			t.Fatalf("got %v; want premature builder exit", err)
		}
		if r.committed != "" || !slices.Equal(r.removed, []string{r.reservation}) {
			t.Fatalf("premature exit: committed %q, removed %v", r.committed, r.removed)
		}
	})

	t.Run("cancel during untagged commit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		r := startTestBuild(ctx, t, disk, "first", &testBuild{commitStarted: make(chan struct{})})
		r.complete(ctx, t)
		select {
		case <-r.commitStarted:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		r.cancel()

		if err := <-r.done; !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v; want cancellation", err)
		}
		if r.tagged != "" || !slices.Equal(r.removed, []string{r.reservation}) {
			t.Fatalf("canceled commit: tagged %q, removed %v", r.tagged, r.removed)
		}
	})

	t.Run("tag request times out", func(t *testing.T) {
		r := startTestBuild(
			t.Context(),
			t,
			disk,
			"first",
			&testBuild{tagErr: context.DeadlineExceeded},
		)
		r.complete(t.Context(), t)

		if err := <-r.done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v; want tag timeout", err)
		}
		if r.tagged == "" || !r.tagHasDeadline || len(r.removed) != 0 {
			t.Fatalf(
				"tag attempted %q with deadline %t; removed %v",
				r.tagged,
				r.tagHasDeadline,
				r.removed,
			)
		}
	})

	t.Run("tag command never starts", func(t *testing.T) {
		r := startTestBuild(
			t.Context(), t, disk, "first",
			&testBuild{tagErr: os.ErrNotExist, tagNotStarted: true},
		)
		r.complete(t.Context(), t)

		if err := <-r.done; !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("got %v; want Docker launch error", err)
		}
		if !slices.Equal(r.removed, []string{r.reservation}) {
			t.Fatalf("removed %v; want only the reservation removed", r.removed)
		}
	})
}

type testBuild struct {
	boxencontainer.Runtime

	started        chan *boxencontainertypes.RunConfig
	done           chan error
	exited         chan error
	cancel         context.CancelFunc
	commitStarted  chan struct{}
	tagErr         error
	tagHasDeadline bool
	tagNotStarted  bool
	name, port     string
	reservation    string
	committed      string
	tagged         string
	removed        []string
}

func startTestBuild(ctx context.Context, t *testing.T, disk, tag string, r *testBuild) *testBuild {
	t.Helper()

	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)

	r.started = make(chan *boxencontainertypes.RunConfig, 1)
	r.done = make(chan error, 1)
	r.exited = make(chan error, 1)
	r.cancel = cancel
	b, err := NewBoxen(slog.LevelError, boxencontainer.RuntimeKindDocker)
	if err != nil {
		t.Fatal(err)
	}
	b.c = r

	go func() { r.done <- b.Build(ctx, "", tag, disk, "nvidia_cumulusvx", "", false) }()

	select {
	case cfg := <-r.started:
		r.name = cfg.Name
		for _, env := range cfg.Env {
			if port, ok := strings.CutPrefix(env, boxenconstants.EnvServerPort+"="); ok {
				r.port = port
			}
		}
		if r.port == "" || r.port == "0" {
			t.Fatalf("builder missing bound port: %v", cfg.Env)
		}
	case err := <-r.done:
		t.Fatalf("build returned before launching: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	return r
}

func (r *testBuild) ReserveImage(_ context.Context, _, _, builderName string) (string, error) {
	r.reservation = builderName + "-reservation"

	return r.reservation, nil
}

func (r *testBuild) Run(
	_ context.Context, _ *slog.Logger, cfg *boxencontainertypes.RunConfig,
) (string, error) {
	r.started <- cfg

	return cfg.Name + "-id", nil
}

func (r *testBuild) Wait(ctx context.Context, _ string) error {
	select {
	case err := <-r.exited:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *testBuild) Commit(
	ctx context.Context, _ *slog.Logger, containerID string, _ []boxenprofile.NatPort,
) (string, error) {
	r.committed = containerID
	if r.commitStarted != nil {
		close(r.commitStarted)
		<-ctx.Done()

		return "", ctx.Err()
	}

	return containerID + "-image", nil
}

func (r *testBuild) Tag(ctx context.Context, imageID, imageRef string) (bool, error) {
	r.tagged = imageID + " " + imageRef
	_, r.tagHasDeadline = ctx.Deadline()

	return !r.tagNotStarted, r.tagErr
}

func (r *testBuild) Rm(_ context.Context, _ *slog.Logger, containerID string) error {
	r.removed = append(r.removed, containerID)

	return nil
}

func (r *testBuild) complete(ctx context.Context, t *testing.T) {
	t.Helper()

	conn, err := grpc.NewClient(net.JoinHostPort("127.0.0.1", r.port),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	_, err = boxenprotov1.NewBoxenServiceClient(conn).Builder(ctx, &boxenprotov1.BuilderRequest{
		Request: &boxenprotov1.BuilderRequest_PackageCompleteRequest{
			PackageCompleteRequest: &boxenprotov1.PackageCompleteRequest{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	r.exited <- nil
}

func (r *testBuild) checkResult(t *testing.T, tag string) {
	t.Helper()

	if err := <-r.done; err != nil {
		t.Fatal(err)
	}
	id := r.name + "-id"
	if r.committed != id || r.tagged != id+"-image boxen-nvidia_cumulusvx:"+tag ||
		!slices.Equal(r.removed, []string{id, r.reservation}) {
		t.Fatalf("unexpected commit/tag/removal: %q, %q, %v", r.committed, r.tagged, r.removed)
	}
}
