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
// services. It is off until the server's owner turns it on here.
func EnableApps(ctx context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("run with sudo")
	}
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
	if err := writeAppsUnit(); err != nil {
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
	if os.Geteuid() != 0 {
		return errors.New("run with sudo")
	}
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

// refreshApps replaces a unit written by an older release. It runs only in the
// unsandboxed manual updater and only when app monitoring is on. The process itself
// notices when an update replaces the program.
func refreshApps(ctx context.Context) error {
	if _, err := os.Lstat(appsUnitPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := writeAppsUnit(); err != nil {
		return err
	}
	return systemctl(ctx, []string{"daemon-reload"})
}

func writeAppsUnit() error {
	unit, err := assets.Files.ReadFile("scripts/" + appsUnit)
	if err != nil {
		return err
	}
	return writeSetupFile(appsUnitPath, unit, 0644)
}

func systemctl(ctx context.Context, commands ...[]string) error {
	for _, args := range commands {
		if out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %w: %.500s", args[0], err, out)
		}
	}
	return nil
}
