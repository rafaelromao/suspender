package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeRunner struct {
	calls [][]string
	err   error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, append([]string{name}, args...))
	return f.err
}

// userUnitDir returns the user systemd unit directory for the test, pointing
// XDG_CONFIG_HOME and HOME at temp dirs so the directory is a temp path. The
// directory is created so tests can place unit files in it directly.
func userUnitDir(t *testing.T) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))
	dir := filepath.Join(xdg, "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// unitPathInUserDir returns a unit path inside the test's user unit directory.
func unitPathInUserDir(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(userUnitDir(t), name)
}

func TestRenderUnitNormal(t *testing.T) {
	got := RenderUnit("/home/romao/.local/bin/suspender")
	want := "[Unit]\n" +
		"Description=Suspend when the computer is idle for consecutive checks\n" +
		"After=graphical-session.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"ExecStart=\"/home/romao/.local/bin/suspender\" run\n" +
		"Restart=on-failure\n" +
		"RestartSec=5\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	if got != want {
		t.Errorf("RenderUnit mismatch:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

func TestRenderUnitEscapesSpecials(t *testing.T) {
	got := RenderUnit(`/opt/my dir/bin/sus"pend\er`)
	if !strings.Contains(got, `ExecStart="/opt/my dir/bin/sus\"pend\\er" run`) {
		t.Errorf("escaping mismatch, got line: %q", got)
	}
}

func TestInstallEnable(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", unitPath, true, false, f)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "suspender.service"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	checkFile(t, unitPath, "/bin/suspender", 0o644)
}

func TestInstallEnableNow(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", unitPath, true, true, f)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", "suspender.service"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestInstallNowOnly(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", unitPath, false, true, f)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", "suspender.service"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestInstallNoEnableNoNow(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", unitPath, false, false, f)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	checkFile(t, unitPath, "/bin/suspender", 0o644)
}

func TestInstallDaemonReloadError(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	boom := errors.New("boom")
	f := &fakeRunner{err: boom}
	err := Install(context.Background(), "/bin/suspender", unitPath, true, true, f)
	if err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("Install err = %v, want daemon-reload error", err)
	}
	// Only one call: enable must not run after daemon-reload failed.
	if len(f.calls) != 1 {
		t.Errorf("calls = %v, want exactly 1", f.calls)
	}
}

func TestUninstallRemovesFile(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	if err := os.WriteFile(unitPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	err := Uninstall(context.Background(), unitPath, f)
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "disable", "--now", "suspender.service"},
		{"systemctl", "--user", "daemon-reload"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Errorf("unit file still exists")
	}
}

func TestUninstallMissingFile(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	if err := Uninstall(context.Background(), unitPath, f); err != nil {
		t.Fatalf("Uninstall missing file: %v", err)
	}
	// Missing unit: only daemon-reload runs, no disable, no remove.
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestUninstallDisableErrorPropagates(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	if err := os.WriteFile(unitPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	f := &fakeRunner{err: boom}
	err := Uninstall(context.Background(), unitPath, f)
	if err == nil || !strings.Contains(err.Error(), "disable") {
		t.Fatalf("Uninstall err = %v, want disable error", err)
	}
	// Unit file must remain intact so the uninstall can be retried.
	if _, statErr := os.Stat(unitPath); statErr != nil {
		t.Errorf("unit file should remain after failed disable: %v", statErr)
	}
	// No daemon-reload after the disable failed.
	if len(f.calls) != 1 {
		t.Errorf("calls = %v, want exactly 1", f.calls)
	}
}

func TestUninstallRemoveErrorPropagates(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	if err := os.WriteFile(unitPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Disable succeeds; make removal impossible by replacing the file
	// with a non-empty directory at the unit path.
	if err := os.Remove(unitPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(unitPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitPath, "junk"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	err := Uninstall(context.Background(), unitPath, f)
	if err == nil || !strings.Contains(err.Error(), "remove unit file") {
		t.Fatalf("Uninstall err = %v, want remove unit file error", err)
	}
	// No daemon-reload after removal failed.
	if len(f.calls) != 1 {
		t.Errorf("calls = %v, want exactly 1", f.calls)
	}
}

func TestUninstallCustomUnitName(t *testing.T) {
	unitPath := unitPathInUserDir(t, "custom-name.service")
	if err := os.WriteFile(unitPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	if err := Uninstall(context.Background(), unitPath, f); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "disable", "--now", "custom-name.service"},
		{"systemctl", "--user", "daemon-reload"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestUninstallDaemonReloadErrorPropagates(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	boom := errors.New("boom")
	f := &fakeRunner{err: boom}
	err := Uninstall(context.Background(), unitPath, f)
	if err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("Uninstall err = %v, want daemon-reload error", err)
	}
}

func TestRenderUnitEscapesPercent(t *testing.T) {
	got := RenderUnit("/opt/50%/bin/sus")
	if !strings.Contains(got, `ExecStart="/opt/50%%/bin/sus" run`) {
		t.Errorf("percent escaping mismatch, got line: %q", got)
	}
}

func TestInstallRejectsEmptyBinary(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "", unitPath, true, true, f)
	if err == nil {
		t.Fatal("Install with empty binary should fail")
	}
	if _, statErr := os.Stat(unitPath); !os.IsNotExist(statErr) {
		t.Errorf("unit file should not be written: %v", statErr)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
}

func TestInstallRejectsRelativeBinary(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "suspender", unitPath, true, true, f)
	if err == nil {
		t.Fatal("Install with relative binary should fail")
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
}

func TestInstallRejectsBinaryWithNewline(t *testing.T) {
	unitPath := unitPathInUserDir(t, "suspender.service")
	for _, binary := range []string{"/bin/sus\npender", "/bin/sus\rpender", "/bin/sus\x00pender"} {
		f := &fakeRunner{}
		err := Install(context.Background(), binary, unitPath, true, true, f)
		if err == nil {
			t.Fatalf("Install with %q should fail", binary)
		}
		if len(f.calls) != 0 {
			t.Errorf("calls = %v, want none", f.calls)
		}
	}
}

func TestInstallRejectsInvalidUnitPath(t *testing.T) {
	dir := userUnitDir(t)
	for _, base := range []string{
		"not-a-service.txt",
		".service",
		"suspender",
	} {
		f := &fakeRunner{}
		err := Install(context.Background(), "/bin/suspender", filepath.Join(dir, base), true, true, f)
		if err == nil {
			t.Fatalf("Install with unit path %q should fail", filepath.Join(dir, base))
		}
		if len(f.calls) != 0 {
			t.Errorf("calls = %v, want none", f.calls)
		}
	}
}

func TestUninstallRejectsInvalidUnitPath(t *testing.T) {
	dir := userUnitDir(t)
	unitPath := filepath.Join(dir, "not-a-service.txt")
	f := &fakeRunner{}
	err := Uninstall(context.Background(), unitPath, f)
	if err == nil {
		t.Fatal("Uninstall with invalid unit path should fail")
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
}

func TestInstallCustomUnitName(t *testing.T) {
	unitPath := unitPathInUserDir(t, "custom-name.service")
	f := &fakeRunner{}
	if err := Install(context.Background(), "/bin/suspender", unitPath, true, true, f); err != nil {
		t.Fatalf("Install: %v", err)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", "custom-name.service"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	checkFile(t, unitPath, "/bin/suspender", 0o644)
}

func TestInstallEnableErrorPropagates(t *testing.T) {
	unitPath := unitPathInUserDir(t, "custom-name.service")
	boom := errors.New("boom")
	f := &selectiveRunner{failPrefix: "enable", err: boom}
	err := Install(context.Background(), "/bin/suspender", unitPath, true, true, f)
	if err == nil || !strings.Contains(err.Error(), "enable") || !strings.Contains(err.Error(), "custom-name.service") {
		t.Fatalf("Install err = %v, want enable error mentioning unit name", err)
	}
}

type selectiveRunner struct {
	failPrefix string
	err        error
	calls      [][]string
}

func (r *selectiveRunner) Run(_ context.Context, name string, args ...string) error {
	r.calls = append(r.calls, append([]string{name}, args...))
	for _, a := range args {
		if a == r.failPrefix {
			return r.err
		}
	}
	return nil
}

func TestInstallRejectsUnitPathOutsideUserUnitDir(t *testing.T) {
	userDir := userUnitDir(t)
	// A same-named decoy unit exists in the real user unit directory; a
	// custom path outside it must not be allowed to act on it.
	decoy := filepath.Join(userDir, "custom.service")
	if err := os.WriteFile(decoy, []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}
	externalDir := t.TempDir()
	external := filepath.Join(externalDir, "sub", "custom.service")
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", external, true, true, f)
	if err == nil || !strings.Contains(err.Error(), "invalid unit path") {
		t.Fatalf("Install err = %v, want invalid unit path error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
	if _, statErr := os.Stat(external); !os.IsNotExist(statErr) {
		t.Errorf("external file should not be written: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(externalDir, "sub")); !os.IsNotExist(statErr) {
		t.Errorf("directory outside the user unit dir should not be created: %v", statErr)
	}
	data, readErr := os.ReadFile(decoy)
	if readErr != nil || string(data) != "decoy" {
		t.Errorf("decoy unit must be untouched: read err = %v, data = %q", readErr, data)
	}
}

func TestUninstallRejectsUnitPathOutsideUserUnitDir(t *testing.T) {
	external := filepath.Join(t.TempDir(), "custom.service")
	if err := os.WriteFile(external, []byte("external"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	err := Uninstall(context.Background(), external, f)
	if err == nil || !strings.Contains(err.Error(), "invalid unit path") {
		t.Fatalf("Uninstall err = %v, want invalid unit path error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
	data, readErr := os.ReadFile(external)
	if readErr != nil || string(data) != "external" {
		t.Errorf("external file must remain: read err = %v, data = %q", readErr, data)
	}
}

func TestInstallRejectsRelativeUnitPath(t *testing.T) {
	userUnitDir(t)
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", "systemd/user/suspender.service", true, true, f)
	if err == nil {
		t.Fatal("Install with relative unit path should fail")
	}
	if !strings.Contains(err.Error(), "invalid unit path") {
		t.Errorf("err = %v, want invalid unit path error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
}

func TestUninstallRejectsRelativeUnitPath(t *testing.T) {
	userUnitDir(t)
	f := &fakeRunner{}
	err := Uninstall(context.Background(), "suspender.service", f)
	if err == nil {
		t.Fatal("Uninstall with relative unit path should fail")
	}
	if !strings.Contains(err.Error(), "invalid unit path") {
		t.Errorf("err = %v, want invalid unit path error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
}

func TestInstallRejectsSymlinkUnitPath(t *testing.T) {
	userDir := userUnitDir(t)
	target := filepath.Join(userDir, "target.service")
	if err := os.WriteFile(target, []byte("target"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(userDir, "link.service")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", link, true, true, f)
	if err == nil {
		t.Fatal("Install with symlink unit path should fail")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("err = %v, want symlink error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
	// The symlink target must be untouched and the link must still exist.
	data, readErr := os.ReadFile(target)
	if readErr != nil || string(data) != "target" {
		t.Errorf("symlink target must be untouched: read err = %v, data = %q", readErr, data)
	}
	if _, lstatErr := os.Lstat(link); lstatErr != nil {
		t.Errorf("symlink should still exist: %v", lstatErr)
	}
}

func TestUninstallRejectsSymlinkUnitPath(t *testing.T) {
	userDir := userUnitDir(t)
	target := filepath.Join(userDir, "target.service")
	if err := os.WriteFile(target, []byte("target"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(userDir, "link.service")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	err := Uninstall(context.Background(), link, f)
	if err == nil {
		t.Fatal("Uninstall with symlink unit path should fail")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("err = %v, want symlink error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
	if _, statErr := os.Stat(target); statErr != nil {
		t.Errorf("symlink target must remain: %v", statErr)
	}
	if _, lstatErr := os.Lstat(link); lstatErr != nil {
		t.Errorf("symlink should still exist: %v", lstatErr)
	}
}

// symlinkTraversalPath builds <userDir>/link/../custom.service, which is
// lexically inside userDir after cleaning but resolves through the link
// symlink to an outside directory. The path is assembled by concatenation so
// it is not cleaned by filepath.Join.
func symlinkTraversalPath(t *testing.T) (unitPath, resolvedOutside string) {
	t.Helper()
	userDir := userUnitDir(t)
	outside := t.TempDir()
	outsideSub := filepath.Join(outside, "sub")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSub, filepath.Join(userDir, "link")); err != nil {
		t.Fatal(err)
	}
	// userDir/link resolves to outsideSub, so userDir/link/.. resolves to
	// outside: the parent of the symlink target.
	return userDir + "/link/../custom.service", filepath.Join(outside, "custom.service")
}

func TestInstallRejectsSymlinkTraversalUnitPath(t *testing.T) {
	unitPath, resolved := symlinkTraversalPath(t)
	f := &fakeRunner{}
	err := Install(context.Background(), "/bin/suspender", unitPath, true, true, f)
	if err == nil {
		t.Fatal("Install with symlink traversal unit path should fail")
	}
	if !strings.Contains(err.Error(), "invalid unit path") {
		t.Errorf("err = %v, want invalid unit path error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
	if _, statErr := os.Stat(resolved); !os.IsNotExist(statErr) {
		t.Errorf("file resolved outside the user unit dir must not be written: %v", statErr)
	}
}

func TestUninstallRejectsSymlinkTraversalUnitPath(t *testing.T) {
	unitPath, resolved := symlinkTraversalPath(t)
	// A decoy unit sits where the traversal resolves; it must stay untouched.
	if err := os.WriteFile(resolved, []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{}
	err := Uninstall(context.Background(), unitPath, f)
	if err == nil {
		t.Fatal("Uninstall with symlink traversal unit path should fail")
	}
	if !strings.Contains(err.Error(), "invalid unit path") {
		t.Errorf("err = %v, want invalid unit path error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want none", f.calls)
	}
	data, readErr := os.ReadFile(resolved)
	if readErr != nil || string(data) != "decoy" {
		t.Errorf("resolved decoy must remain untouched: read err = %v, data = %q", readErr, data)
	}
}

func TestRejectsNonCanonicalUnitPath(t *testing.T) {
	userDir := userUnitDir(t)
	clean := filepath.Join(userDir, "custom.service")
	nonCanonical := []string{
		userDir + "//custom.service",
		userDir + "/./custom.service",
		userDir + "/././custom.service",
	}
	for _, unitPath := range nonCanonical {
		f := &fakeRunner{}
		err := Install(context.Background(), "/bin/suspender", unitPath, true, true, f)
		if err == nil {
			t.Fatalf("Install with non-canonical unit path %q should fail", unitPath)
		}
		if !strings.Contains(err.Error(), "invalid unit path") {
			t.Errorf("Install err = %v, want invalid unit path error", err)
		}
		if len(f.calls) != 0 {
			t.Errorf("calls = %v, want none", f.calls)
		}
		f2 := &fakeRunner{}
		err = Uninstall(context.Background(), unitPath, f2)
		if err == nil {
			t.Fatalf("Uninstall with non-canonical unit path %q should fail", unitPath)
		}
		if !strings.Contains(err.Error(), "invalid unit path") {
			t.Errorf("Uninstall err = %v, want invalid unit path error", err)
		}
		if len(f2.calls) != 0 {
			t.Errorf("calls = %v, want none", f2.calls)
		}
	}
	if _, statErr := os.Stat(clean); !os.IsNotExist(statErr) {
		t.Errorf("no unit file should be written: %v", statErr)
	}
}

func TestDefaultUnitPathXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))
	got, err := DefaultUnitPath()
	if err != nil {
		t.Fatalf("DefaultUnitPath: %v", err)
	}
	want := filepath.Join(xdg, "systemd", "user", "suspender.service")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDefaultUnitPathHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.Unsetenv("XDG_CONFIG_HOME")
	got, err := DefaultUnitPath()
	if err != nil {
		t.Fatalf("DefaultUnitPath: %v", err)
	}
	want := filepath.Join(home, ".config", "systemd", "user", "suspender.service")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDefaultUnitPathRelativeXDG(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "relcfg")
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DefaultUnitPath()
	if err != nil {
		t.Fatalf("DefaultUnitPath: %v", err)
	}
	want := filepath.Join(wd, "relcfg", "systemd", "user", "suspender.service")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func checkFile(t *testing.T, path, binary string, wantMode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if string(data) != RenderUnit(binary) {
		t.Errorf("unit content mismatch:\n%s", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat unit: %v", err)
	}
	if info.Mode().Perm() != wantMode {
		t.Errorf("mode = %v, want %v", info.Mode().Perm(), wantMode)
	}
}
