package boxen

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	boxenconstants "github.com/carlmontanari/boxen/constants"
	boxencontainertypes "github.com/carlmontanari/boxen/container/types"
	boxenerrors "github.com/carlmontanari/boxen/errors"
	boxenutil "github.com/carlmontanari/boxen/util"
	"github.com/google/uuid"
)

const (
	buildCommitTimeout = 30 * time.Minute
	buildDockerTimeout = 30 * time.Second
)

// Build runs the build process -- this is the build process from the users perspective -- i.e. on
// their laptop.
func (b *Boxen) Build(
	ctx context.Context,
	imageRegistry,
	imageTag,
	diskImage,
	profile,
	platform string,
	vmConsole bool,
) (buildErr error) {
	b.l.Info("boxen build starting...")

	b.l.Debug(
		"starting with args",
		"registry",
		imageRegistry,
		"tag",
		imageTag,
		"disk",
		diskImage,
		"profile",
		profile,
		"platform",
		platform,
		"vmConsole",
		vmConsole,
	)

	if err := b.prepareBuild(diskImage, profile); err != nil {
		return err
	}

	builderName := fmt.Sprintf("boxen-%s-builder-%s", b.p.Name, uuid.NewString())
	builderImage := buildGetBuilderImage()

	var imageRef, reservationID string
	var retainReservation bool

	if !vmConsole {
		imageRef = buildImageReference(imageRegistry, imageTag, b.p.Name, b.p.ResolvedVersion)

		var err error
		reservationID, err = b.c.ReserveImage(ctx, builderImage, imageRef, builderName)
		if err != nil {
			b.l.Error("cannot reserve output image", "error", err.Error())

			return err
		}

		defer func() {
			if !retainReservation {
				if err := b.removeBuildContainer(ctx, reservationID); err != nil {
					buildErr = errors.Join(buildErr, err)
				}
			}
		}()
	}

	lis, err := b.getListener(ctx)
	if err != nil {
		b.l.Error("failed creating listener", "error", err.Error())

		return err
	}

	defer b.s.Stop()

	// getListener always binds a TCP listener.
	port := lis.Addr().(*net.TCPAddr).Port //nolint:forcetypeassert

	b.l.Debug(
		"starting server listener",
		"listen",
		lis.Addr().String(),
	)

	errs := make(chan error, 1)

	go func() {
		if err := b.s.Serve(lis); err != nil {
			errs <- err
		}
	}()

	ourAddr, err := b.getAddr()
	if err != nil {
		b.l.Error("failed gleaning usable address to pass to builder", "error", err.Error())

		return err
	}

	containerID, err := b.c.Run(
		ctx,
		b.l,
		&boxencontainertypes.RunConfig{
			Name:  builderName,
			Image: builderImage,
			// Platform: platform,
			Env:      buildBuilderEnv(ourAddr, port, vmConsole),
			Volumes:  buildBuilderVolumes(),
			Detached: true,
			// dont remove! we'll be committing the image to our new final image
			// once the packaging process is complete
			Remove:     false,
			Privileged: true,
		},
	)
	if err != nil {
		b.l.Error("failed running builder image", "error", err.Error())

		return err
	}

	b.l.Info("build container launched", "name", builderName, "id", containerID)

	err = b.waitForBuild(ctx, containerID, errs, vmConsole)
	if err != nil {
		b.l.Error("builder did not complete", "error", err.Error())

		return err
	}

	if vmConsole {
		return nil
	}

	retainReservation, err = b.finalizeBuild(ctx, containerID, imageRef)
	if retainReservation {
		b.l.Error("image publication could not be confirmed; keeping reservation",
			"image", imageRef, "reservation", reservationID, "error", err.Error())
	} else if err != nil {
		b.l.Error("failed finalizing image", "image", imageRef, "error", err.Error())
	}

	return err
}

func (b *Boxen) waitForBuild(
	ctx context.Context,
	containerID string,
	errs <-chan error,
	vmConsole bool,
) error {
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()

	exited := make(chan error, 1)
	go func() { exited <- b.c.Wait(waitCtx, containerID) }()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		b.l.Info("context cancelled, exiting")

		return ctx.Err()
	case <-b.agentDone:
		if vmConsole {
			return b.openVMConsole(ctx, containerID)
		}

		b.l.Info("done reported, finalizing image")

		exitCtx, cancelExit := context.WithTimeout(ctx, buildDockerTimeout)
		defer cancelExit()

		select {
		case err := <-exited:
			return err
		case <-exitCtx.Done():
			return fmt.Errorf(
				"waiting for builder %s after packaging: %w",
				containerID,
				exitCtx.Err(),
			)
		}
	case <-b.agentExited:
		return fmt.Errorf("%w: agent exited, stopping boxen", boxenerrors.ErrBoxen)
	case err := <-exited:
		if err != nil {
			return err
		}

		return fmt.Errorf(
			"%w: builder %s exited before reporting completion",
			boxenerrors.ErrBoxen,
			containerID,
		)
	}
}

func (b *Boxen) finalizeBuild(
	ctx context.Context, containerID, imageRef string,
) (retainReservation bool, err error) {
	natPorts := b.p.VirtualMachine.GetNatPorts()
	if b.p.VirtualMachine.ManagementPassthrough {
		natPorts = nil
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}

	commitCtx, cancelCommit := context.WithTimeout(ctx, buildCommitTimeout)
	imageID, err := b.c.Commit(commitCtx, b.l, containerID, natPorts)
	commitErr := commitCtx.Err()
	cancelCommit()
	if err != nil {
		return false, errors.Join(err, commitErr)
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}

	// The untagged commit cannot change the output tag. Once tagging starts, allow
	// a bounded wait for Docker's reply and retain the reservation if it is lost.
	tagCtx, cancelTag := context.WithTimeout(context.WithoutCancel(ctx), buildDockerTimeout)
	started, err := b.c.Tag(tagCtx, imageID, imageRef)
	cancelTag()
	if err != nil {
		return started, err
	}

	return false, b.removeBuildContainer(ctx, containerID)
}

func (b *Boxen) removeBuildContainer(ctx context.Context, containerID string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildDockerTimeout)
	defer cancel()

	return b.c.Rm(cleanupCtx, b.l, containerID)
}

func buildImageReference(registry, tag, profile, resolvedVersion string) string {
	var imageID strings.Builder

	if registry != "" {
		imageID.WriteString(registry)
		imageID.WriteString("/")
	}

	if tag == "latest" && resolvedVersion != "" {
		tag = resolvedVersion
	}

	fmt.Fprintf(&imageID, "boxen-%s:%s", profile, tag)

	return imageID.String()
}

func (b *Boxen) prepareBuild(diskImage, profile string) error {
	b.disk = boxenutil.MustExpandPath(diskImage)

	diskInfo, err := os.Stat(b.disk)
	if err != nil {
		b.l.Error("failed resolving disk image", "disk", b.disk, "error", err.Error())

		return fmt.Errorf("%w: disk image %q not found: %w", boxenerrors.ErrBoxen, b.disk, err)
	}

	if diskInfo.IsDir() {
		b.l.Error("disk image path is a directory", "disk", b.disk)

		return fmt.Errorf("%w: disk image %q is a directory", boxenerrors.ErrBoxen, b.disk)
	}

	b.p, err = b.resolveProfile(profile)
	if err != nil {
		b.l.Error("failed resolving profile", "error", err.Error())

		return err
	}

	for _, filename := range b.p.ExtraFiles {
		f, err := openFile(b.disk, filename)
		if err != nil {
			b.l.Error("failed resolving profile extra file", "file", filename, "error", err.Error())

			return fmt.Errorf("%w: profile %q extra file %q: %w",
				boxenerrors.ErrBoxen, b.p.Name, filename, err)
		}
		_ = f.Close()
	}

	// We'll emit a warning log if we cant compile the pattern.
	_ = b.resolveVersion()

	return nil
}

func buildBuilderEnv(host string, port int, vmConsole bool) []string {
	env := []string{
		fmt.Sprintf("%s=%s", boxenconstants.EnvServerHost, host),
		fmt.Sprintf("%s=%d", boxenconstants.EnvServerPort, port),
	}

	if vmConsole {
		env = append(env, fmt.Sprintf("%s=true", boxenconstants.EnvVMConsole))
	}

	return env
}

func buildBuilderVolumes() []string {
	return []string{
		// boot and modules are required for virt-sparsify to work
		"/boot:/boot:ro",
		"/lib/modules:/lib/modules:ro",
	}
}

func (b *Boxen) openVMConsole(ctx context.Context, containerID string) error {
	command := buildOpenConsoleCommand(containerID)

	b.l.Info("vm started; attaching to console", "command", command)

	err := b.c.Exec(
		ctx,
		b.l,
		&boxencontainertypes.ExecConfig{
			ContainerID: containerID,
			Command: []string{
				"telnet",
				boxenconstants.ConsoleHost,
				fmt.Sprint(boxenconstants.ConsolePort),
			},
			Interactive: true,
			TTY:         true,
		},
	)
	if err != nil {
		b.l.Error("failed attaching to console", "command", command, "error", err.Error())
		b.l.Info("connect to the console manually", "command", command)

		return nil
	}

	b.l.Info("console detached; reconnect manually if needed", "command", command)

	return nil
}

func buildOpenConsoleCommand(containerID string) string {
	return fmt.Sprintf(
		"docker exec -i -t %s telnet %s %d",
		containerID,
		boxenconstants.ConsoleHost,
		boxenconstants.ConsolePort,
	)
}

func buildGetBuilderImage() string {
	defaultImage := fmt.Sprintf("ghcr.io/carlmontanari/boxen:%s", boxenconstants.Version)

	return boxenutil.GetEnvStrOrDefault(boxenconstants.EnvBuilderImage, defaultImage)
}
