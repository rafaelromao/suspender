package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Runner executes external commands.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

// ExecRunner runs commands as subprocesses.
type ExecRunner struct{}

// Run executes name with args using exec.CommandContext.
func (r ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	return exec.CommandContext(ctx, name, args...).Run()
}

// RenderUnit returns the systemd user unit file for the given binary.
func RenderUnit(binary string) string {
	escaped := escapeSystemd(binary)
	return "[Unit]\n" +
		"Description=Suspend when the computer is idle for consecutive checks\n" +
		"After=graphical-session.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"ExecStart=\"" + escaped + "\" run\n" +
		"Restart=on-failure\n" +
		"RestartSec=5\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
}

func escapeSystemd(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch r {
		case '\\':
			out = append(out, '\\', '\\')
		case '"':
			out = append(out, '\\', '"')
		case '%':
			out = append(out, '%', '%')
		default:
			out = append(out, r)
		}
	}
	return string(out)
}

// defaultUnitDir returns the directory holding systemd user unit files:
// $XDG_CONFIG_HOME/systemd/user when XDG_CONFIG_HOME is set (made absolute if
// relative), otherwise ~/.config/systemd/user.
func defaultUnitDir() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		dir = filepath.Join(home, ".config")
	} else if !filepath.IsAbs(dir) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("resolve XDG_CONFIG_HOME: %w", err)
		}
		dir = abs
	}
	return filepath.Join(dir, "systemd", "user"), nil
}

// DefaultUnitPath returns the default user unit path.
func DefaultUnitPath() (string, error) {
	dir, err := defaultUnitDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "suspender.service"), nil
}

// unitNameFromPath derives the systemd unit name from the basename of
// unitPath. The basename must end with ".service" and have a non-empty name
// before the suffix.
func unitNameFromPath(unitPath string) (string, error) {
	base := filepath.Base(unitPath)
	if !strings.HasSuffix(base, ".service") {
		return "", fmt.Errorf("unit file name %q must end with .service", base)
	}
	if strings.TrimSuffix(base, ".service") == "" {
		return "", fmt.Errorf("unit file name %q has empty unit name", base)
	}
	return base, nil
}

// validateBinary rejects binary paths that systemd cannot run or that would
// corrupt the unit file.
func validateBinary(binary string) error {
	if binary == "" {
		return errors.New("binary path is empty")
	}
	if strings.ContainsAny(binary, "\n\r\x00") {
		return fmt.Errorf("binary path %q contains newline, carriage return or NUL", binary)
	}
	if !filepath.IsAbs(binary) {
		return fmt.Errorf("binary path %q is not absolute", binary)
	}
	return nil
}

// validateUnitPath rejects unit paths that are empty, not absolute, contain
// newline, carriage return or NUL, have an invalid unit name, or that do not
// resolve inside the systemd user unit directory. A custom path outside that
// directory could otherwise enable or disable an unrelated unit with the same
// basename in the real user unit directory. Existing symlink unit paths are
// rejected so they are not overwritten through their target.
func validateUnitPath(unitPath string) error {
	if unitPath == "" {
		return errors.New("unit path is empty")
	}
	if strings.ContainsAny(unitPath, "\n\r\x00") {
		return fmt.Errorf("unit path %q contains newline, carriage return or NUL", unitPath)
	}
	if !filepath.IsAbs(unitPath) {
		return fmt.Errorf("unit path %q is not absolute", unitPath)
	}
	if unitPath != filepath.Clean(unitPath) {
		return fmt.Errorf("unit path %q is not canonical; pass the cleaned path", unitPath)
	}
	if _, err := unitNameFromPath(unitPath); err != nil {
		return err
	}
	allowed, err := defaultUnitDir()
	if err != nil {
		return err
	}
	if dir := filepath.Dir(filepath.Clean(unitPath)); dir != allowed {
		return fmt.Errorf("custom unit path must be inside the systemd user unit directory %s", allowed)
	}
	if info, err := os.Lstat(unitPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unit path %q must not be a symlink", unitPath)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat unit path: %w", err)
	}
	return nil
}

// Install writes the unit file and reloads systemd. When enable is set the
// unit is enabled; when now is set it is enabled and started immediately.
// The unit name passed to systemctl is derived from the basename of unitPath.
func Install(ctx context.Context, binary, unitPath string, enable, now bool, run Runner) error {
	if err := validateBinary(binary); err != nil {
		return fmt.Errorf("invalid binary: %w", err)
	}
	if err := validateUnitPath(unitPath); err != nil {
		return fmt.Errorf("invalid unit path %q: %w", unitPath, err)
	}
	unitName, err := unitNameFromPath(unitPath)
	if err != nil {
		return fmt.Errorf("invalid unit path %q: %w", unitPath, err)
	}
	if run == nil {
		run = ExecRunner{}
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return fmt.Errorf("create unit directory: %w", err)
	}
	if err := os.WriteFile(unitPath, []byte(RenderUnit(binary)), 0o644); err != nil {
		return fmt.Errorf("write unit file: %w", err)
	}
	if err := run.Run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	if enable || now {
		args := []string{"--user", "enable"}
		if now {
			args = append(args, "--now")
		}
		args = append(args, unitName)
		if err := run.Run(ctx, "systemctl", args...); err != nil {
			return fmt.Errorf("enable %s: %w", unitName, err)
		}
	}
	return nil
}

// Uninstall disables and removes the unit, then reloads systemd. When the
// unit file is missing the uninstall succeeds idempotently with only a
// daemon-reload. A failed disable or removal leaves the unit file in place so
// the operation can be retried.
func Uninstall(ctx context.Context, unitPath string, run Runner) error {
	if err := validateUnitPath(unitPath); err != nil {
		return fmt.Errorf("invalid unit path %q: %w", unitPath, err)
	}
	unitName, err := unitNameFromPath(unitPath)
	if err != nil {
		return fmt.Errorf("invalid unit path %q: %w", unitPath, err)
	}
	if run == nil {
		run = ExecRunner{}
	}
	if _, statErr := os.Stat(unitPath); statErr == nil {
		if err := run.Run(ctx, "systemctl", "--user", "disable", "--now", unitName); err != nil {
			return fmt.Errorf("disable %s: %w", unitName, err)
		}
		if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove unit file: %w", err)
		}
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("stat unit file: %w", statErr)
	}
	if err := run.Run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	return nil
}
