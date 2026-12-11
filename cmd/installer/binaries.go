package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func installSourceBinaries(source, destination string, update bool, logFile *os.File) (err error) {
	stage, err := os.MkdirTemp(destination, ".plex2jellyfin-install-")
	if err != nil {
		return err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			err = errors.Join(err, os.RemoveAll(stage))
		}
	}()

	binaries := []string{"plex2jellyfin", "plex2jellyfin-daemon", "plex2jellyfin-web", "plex2jellyfin-installer"}
	for _, binary := range binaries {
		packageName := binary
		if binary == "plex2jellyfin-installer" {
			packageName = "installer"
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(stage, binary), "./cmd/"+packageName)
		cmd.Dir = source
		if err := runCommand("build "+binary, cmd, logFile); err != nil {
			return err
		}
	}

	directory, err := os.Open(destination)
	if err != nil {
		return err
	}
	defer directory.Close()
	if err := syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock binary directory for installation: %w", err)
	}

	var active []string
	if update {
		for _, unit := range []string{"plex2jellyfin-daemon.service", "plex2jellyfin-web.service"} {
			err := exec.Command("systemctl", "is-active", "--quiet", unit).Run()
			var exit *exec.ExitError
			switch {
			case err == nil:
				active = append(active, unit)
			case errors.As(err, &exit) && (exit.ExitCode() == 3 || exit.ExitCode() == 4):
				// Inactive or absent.
			default:
				return fmt.Errorf("check %s status: %w", unit, err)
			}
		}
	}

	previous := make(map[string]string, len(binaries))
	for _, binary := range binaries {
		backup := filepath.Join(stage, binary+".previous")
		err := os.Link(filepath.Join(destination, binary), backup)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("back up %s: %w", binary, err)
		}
		previous[binary] = backup
	}

	restart := func() error {
		if len(active) == 0 {
			return nil
		}
		args := append([]string{"--job-mode=ignore-dependencies", "restart"}, active...)
		return runCommand("restart active services", exec.Command("systemctl", args...), logFile)
	}
	var published []string
	restartAttempted := false
	defer func() {
		if err == nil {
			return
		}
		for _, binary := range published {
			path := filepath.Join(destination, binary)
			var restoreErr error
			if backup := previous[binary]; backup != "" {
				restoreErr = os.Rename(backup, path)
			} else {
				restoreErr = os.Remove(path)
			}
			if restoreErr != nil {
				keepStage = true
				err = errors.Join(err, fmt.Errorf("restore %s (staged files in %s): %w", path, stage, restoreErr))
			}
		}
		if restartAttempted {
			err = errors.Join(err, restart())
		}
	}()

	// ponytail: each rename is atomic. Use versioned directories with a single
	// symlink switch if upgrades must survive power loss between renames.
	for _, binary := range binaries {
		if err := os.Rename(filepath.Join(stage, binary), filepath.Join(destination, binary)); err != nil {
			return fmt.Errorf("install %s: %w", binary, err)
		}
		published = append(published, binary)
	}
	restartAttempted = true
	if err := restart(); err != nil {
		return err
	}
	for _, unit := range active {
		if err := runCommand("verify "+unit, exec.Command("systemctl", "is-active", "--quiet", unit), logFile); err != nil {
			return err
		}
	}
	return nil
}
