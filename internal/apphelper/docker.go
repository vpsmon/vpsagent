package apphelper

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/vpsmon/vpsmonlib/apps"
)

// stoppableDocker does not wake Docker up. On Debian and Ubuntu, systemd listens on
// Docker's socket and starts Docker for whoever connects, which would undo an
// administrator's "systemctl stop docker" within seconds.
type stoppableDocker struct{ *apps.Docker }

func (d stoppableDocker) Apps(ctx context.Context) ([]apps.App, error) {
	if err := dockerStopped(ctx); err != nil {
		return nil, err
	}
	return d.Docker.Apps(ctx)
}

func (d stoppableDocker) Watch(ctx context.Context, since time.Time, report func(apps.Event)) (time.Time, error) {
	if err := dockerStopped(ctx); err != nil {
		return since, err
	}
	return d.Docker.Watch(ctx, since, report)
}

func (d stoppableDocker) Logs(ctx context.Context, containerID string) (string, error) {
	if err := dockerStopped(ctx); err != nil {
		return "", err
	}
	return d.Docker.Logs(ctx, containerID)
}

func dockerStopped(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// "running" once Docker has the socket, "dead" where systemd does not hold it.
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=SubState", "--value", "docker.socket").Output()
	if err != nil {
		return fmt.Errorf("%w: state of docker.socket: %w", apps.ErrUnavailable, err)
	}
	if strings.TrimSpace(string(out)) == "listening" {
		return fmt.Errorf("%w: it is stopped", apps.ErrUnavailable)
	}
	return nil
}
