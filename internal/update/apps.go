package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	assets "github.com/vpsmon/vpsagent"
)

const (
	appsUnit     = "vpsagent-apps.service"
	appsUnitPath = "/etc/systemd/system/" + appsUnit
)

// EnableApps installs and starts the separate process that reads containers and
// services. It is off until the server's owner turns it on here. Running it again
// installs this release's unit.
func EnableApps(ctx context.Context) error {
	unlock, err := lockForApps(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := trustedPath(InstallDir, true); err != nil {
		return err
	}
	binary := filepath.Join(InstallDir, "vpsagent")
	if err := trustedPath(binary, false); err != nil {
		return err
	}
	if installed, err := executableVersion(ctx, binary); err != nil || installed != Version {
		return errors.New("run the installed release binary to enable app monitoring")
	}
	unit, err := assets.Files.ReadFile("scripts/" + appsUnit)
	if err != nil {
		return err
	}
	if err := writeSetupFile(appsUnitPath, unit, 0644); err != nil {
		return err
	}
	// The remover of an older release does not know about this unit.
	remove, err := assets.Files.ReadFile("scripts/remove.sh")
	if err != nil {
		return err
	}
	if err := writeSetupFile(filepath.Join(InstallDir, "remove.sh"), remove, 0755); err != nil {
		return err
	}
	return systemctl(ctx, []string{"daemon-reload"}, []string{"enable", "--quiet", appsUnit}, []string{"restart", appsUnit})
}

// DisableApps stops the process and removes its unit.
func DisableApps(ctx context.Context) error {
	unlock, err := lockForApps(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Lstat(appsUnitPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := systemctl(ctx, []string{"disable", "--quiet", "--now", appsUnit}); err != nil {
		return err
	}
	if err := os.Remove(appsUnitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return systemctl(ctx, []string{"daemon-reload"})
}

// lockForApps waits for a running update. It could still roll back to a release
// that has no app monitoring.
func lockForApps(ctx context.Context) (func(), error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("run with sudo")
	}
	if err := ensureTrustedUpdateDirs(); err != nil {
		return nil, err
	}
	return acquireUpdateLock(ctx, ControlDir)
}

// refreshApps lets the program that is installed after a manual update replace the
// unit of an older release. The sandboxed remote updater cannot write units; there,
// the process only notices that its program was replaced.
func refreshApps(ctx context.Context) error {
	// Someone may have turned it off with systemctl. Leave it off.
	if exec.CommandContext(ctx, "systemctl", "is-enabled", "--quiet", appsUnit).Run() != nil {
		return nil
	}
	if out, err := exec.CommandContext(ctx, filepath.Join(InstallDir, "vpsagent"), "enable-apps").CombinedOutput(); err != nil {
		return fmt.Errorf("the agent is up to date, but app monitoring was not refreshed: %w: %.500s", err, out)
	}
	return nil
}

func systemctl(ctx context.Context, commands ...[]string) error {
	for _, args := range commands {
		if out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %w: %.500s", args[0], err, out)
		}
	}
	return nil
}
