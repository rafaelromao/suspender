package input

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// synthEvent builds a 24-byte Linux input_event record whose type
// (little-endian uint16 at offset 16) is evType.
func synthEvent(evType uint16) []byte {
	buf := make([]byte, 24)
	buf[16] = byte(evType & 0xff)
	return buf
}

// setBit sets bit n (an evdev capability bit number) in bitmap b.
func setBit(b []byte, n uint) {
	i := int(n / 8)
	if i < len(b) {
		b[i] |= 1 << (n % 8)
	}
}

// typesBitmap returns an 8-byte EVIOCGBIT(0, 8) bitmap with the given event
// types set.
func typesBitmap(evTypes ...uint) []byte {
	b := make([]byte, 8)
	for _, ev := range evTypes {
		setBit(b, ev)
	}
	return b
}

// keyBitmap returns a 96-byte EVIOCGBIT(EV_KEY, 96) bitmap with the given key
// codes set.
func keyBitmap(keys ...uint) []byte {
	b := make([]byte, 96)
	for _, key := range keys {
		setBit(b, key)
	}
	return b
}

// waitFor polls cond until it holds or timeout elapses (test failure).
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// lastEventOf snapshots m.lastEvent under the monitor mutex.
func lastEventOf(m *Monitor) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastEvent
}

// readableOf snapshots the open genuine device count.
func readableOf(m *Monitor) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readable
}

// readableKindsOf snapshots the OR of kinds currently open.
func readableKindsOf(m *Monitor) deviceKind {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readableKinds
}

// kindByPath returns a capability hook mapping the device behind fd to its
// kind via /proc/self/fd; paths not listed classify as 0 (non-genuine, e.g.
// a gamepad).
func kindByPath(kinds map[string]deviceKind) func(int) deviceKind {
	return func(fd int) deviceKind {
		target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		if err != nil {
			return 0
		}
		return kinds[target]
	}
}

// mkfifo creates a FIFO at path.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIsActivityEvent(t *testing.T) {
	for _, ev := range []uint16{1 /* EV_KEY */, 2 /* EV_REL */, 3 /* EV_ABS */} {
		if !isActivityEvent(synthEvent(ev)) {
			t.Errorf("event type %d should count as activity", ev)
		}
	}
	for _, ev := range []uint16{0 /* EV_SYN */, 4 /* EV_MSC */, 5 /* EV_SW */} {
		if isActivityEvent(synthEvent(ev)) {
			t.Errorf("event type %d should not count as activity", ev)
		}
	}
	if isActivityEvent(make([]byte, 16)) {
		t.Error("short buffer should not count as activity")
	}
}

func TestNewDefaults(t *testing.T) {
	if m := New(""); m.devRoot != "/dev/input" {
		t.Errorf("New(\"\").devRoot = %q, want /dev/input", m.devRoot)
	}
	if m := New("/dev/custom"); m.devRoot != "/dev/custom" {
		t.Errorf("New custom devRoot = %q, want /dev/custom", m.devRoot)
	}
	if m := New(""); m.capability == nil {
		t.Error("New must default the capability hook")
	}
}

const (
	noDeviceDetail   = "input monitor unavailable: no readable keyboard/mouse/touch device under /dev/input (is user in input group?)"
	lostDeviceDetail = "input monitor unavailable: keyboard/mouse monitoring lost"
)

func TestTakeNoDeviceFailsSafe(t *testing.T) {
	m := New(t.TempDir()) // dev root with no event* files
	got := m.Take(time.Now())
	if !got.Active {
		t.Fatal("Take with no readable devices must fail safe to Active")
	}
	if got.Detail != noDeviceDetail {
		t.Errorf("Detail = %q, want %q", got.Detail, noDeviceDetail)
	}
}

func TestTakeActivityAndBaselineReset(t *testing.T) {
	m := New(t.TempDir())
	m.readable = 1                           // simulate an open genuine device
	m.everKinds = kindKeyboard | kindPointer // ... and it covers both categories
	m.readableKinds = m.everKinds
	base := time.Now().Add(time.Second) // guaranteed after the creation-time baseline

	m.record(base)
	if got := m.Take(base.Add(time.Second)); !got.Active || got.Detail != "keyboard/mouse activity" {
		t.Fatalf("first Take = %+v, want active with keyboard/mouse activity", got)
	}

	// An event older than the new baseline must not retrigger.
	m.record(base.Add(500 * time.Millisecond))
	if got := m.Take(base.Add(2 * time.Second)); got.Active {
		t.Fatalf("Take after baseline reset = %+v, want inactive", got)
	}

	// A newer event triggers again.
	m.record(base.Add(3 * time.Second))
	if got := m.Take(base.Add(4 * time.Second)); !got.Active {
		t.Fatalf("Take after newer event = %+v, want active", got)
	}
}

func TestTakeLostDevicesFailsSafe(t *testing.T) {
	m := New(t.TempDir())
	m.everKinds = kindKeyboard | kindPointer // genuine devices were open at some point
	m.readable = 0                           // ... but none is open now
	got := m.Take(time.Now())
	if !got.Active {
		t.Fatal("Take with lost devices must fail safe to Active")
	}
	if got.Detail != lostDeviceDetail {
		t.Errorf("Detail = %q, want %q", got.Detail, lostDeviceDetail)
	}
}

// TestTakePartialCategoryLossFailsSafe proves that losing one genuine
// category (keyboard) while another (pointer) stays readable still fails
// safe: a gamepad-only setup must never mask the loss.
func TestTakePartialCategoryLossFailsSafe(t *testing.T) {
	m := New(t.TempDir())
	m.everKinds = kindKeyboard | kindPointer
	m.readable = 1
	m.readableKinds = kindPointer // keyboard category lost, pointer still open
	got := m.Take(time.Now())
	if !got.Active {
		t.Fatal("Take after losing a genuine category must fail safe to Active")
	}
	if got.Detail != lostDeviceDetail {
		t.Errorf("Detail = %q, want %q", got.Detail, lostDeviceDetail)
	}
}

// TestTakeAllCategoriesOpenIsNormal proves the partial-loss check does not
// fire while every previously seen genuine category stays readable.
func TestTakeAllCategoriesOpenIsNormal(t *testing.T) {
	m := New(t.TempDir())
	m.everKinds = kindKeyboard | kindPointer
	m.readable = 2
	m.readableKinds = m.everKinds
	if got := m.Take(time.Now()); got.Active {
		t.Fatalf("Take with both categories open and no events = %+v, want inactive", got)
	}
}

func TestClassifyCapability(t *testing.T) {
	tests := []struct {
		name  string
		types []byte
		keys  []byte
		want  deviceKind
	}{
		{"keyboard: EV_KEY + KEY_A", typesBitmap(evKey), keyBitmap(30), kindKeyboard},
		{"keyboard: EV_KEY + KEY_ENTER", typesBitmap(evKey), keyBitmap(28), kindKeyboard},
		{"keyboard: EV_KEY + KEY_SPACE", typesBitmap(evKey), keyBitmap(57), kindKeyboard},
		{"keyboard: EV_KEY + KEY_LEFTSHIFT", typesBitmap(evKey), keyBitmap(42), kindKeyboard},
		{"keyboard: EV_KEY + KEY_LEFTCTRL", typesBitmap(evKey), keyBitmap(29), kindKeyboard},
		{"keyboard only: EV_KEY with KEY_POWER only", typesBitmap(evKey), keyBitmap(116), 0},
		{"EV_SW only (headphone jack)", typesBitmap(5), nil, 0},
		{"EV_SW + power button", typesBitmap(5), keyBitmap(116), 0},
		{"pointer: EV_REL + BTN_LEFT", typesBitmap(evKey, evRel), keyBitmap(272), kindPointer},
		{"pointer: EV_REL + BTN_RIGHT", typesBitmap(evKey, evRel), keyBitmap(273), kindPointer},
		{"pointer: EV_REL without mouse buttons", typesBitmap(evRel), keyBitmap(304), 0},
		{"pointer: EV_ABS + BTN_TOUCH", typesBitmap(evAbs), keyBitmap(330), kindPointer},
		{"pointer: EV_ABS + BTN_TOOL_FINGER", typesBitmap(evAbs), keyBitmap(325), kindPointer},
		{"pointer: EV_ABS + BTN_STYLUS", typesBitmap(evAbs), keyBitmap(331), kindPointer},
		{"pointer: EV_ABS + BTN_TOOL_PEN", typesBitmap(evAbs), keyBitmap(320), kindPointer},
		{"gamepad: EV_ABS + BTN_GAMEPAD only", typesBitmap(evKey, evAbs), keyBitmap(304), 0},
		{"gamepad: EV_ABS + BTN_SOUTH/BTN_GAMEPAD", typesBitmap(evAbs), keyBitmap(304, 315, 316, 317), 0},
		{"gamepad: EV_ABS with no keys", typesBitmap(evAbs), nil, 0},
		{"gamepad: EV_REL + axis-only buttons", typesBitmap(evKey, evRel), keyBitmap(1, 0), 0},
		{"keyboard+pointer: EV_KEY + EV_REL + buttons", typesBitmap(evKey, evRel, evAbs), keyBitmap(30, 272), kindKeyboard | kindPointer},
		{"no types", nil, nil, 0},
		{"EV_SYN only", typesBitmap(0), nil, 0},
		{"types too short for any bit", make([]byte, 0), nil, 0},
		{"types too short for EV_KEY", make([]byte, 0), keyBitmap(30), 0},
		{"EV_KEY set but key bitmap truncated", typesBitmap(evKey), make([]byte, 4), 0},
		{"EV_KEY set but empty key bitmap", typesBitmap(evKey), nil, 0},
		{"EV_REL set but empty key bitmap", typesBitmap(evRel), nil, 0},
		{"EV_ABS set but empty key bitmap", typesBitmap(evAbs), nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyCapability(tt.types, tt.keys); got != tt.want {
				t.Errorf("classifyCapability(types=%v, keys=%v) = %v, want %v",
					tt.types, tt.keys, got, tt.want)
			}
		})
	}
}

// startRun launches m.Run(ctx) and returns a channel closed when it returns.
func startRun(t *testing.T, m *Monitor, ctx context.Context) chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	return done
}

// waitDone fails the test if done does not fire within timeout.
func waitDone(t *testing.T, done chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("Run did not return within %v after %s", timeout, what)
	}
}

// TestRunGamepadIgnoredAndNoCoverage proves a gamepad (EV_ABS axes, no
// pointer buttons) is parked in the ignored set, never opened, and never
// counts as coverage: with only a gamepad present Take fails safe with the
// no-device detail.
func TestRunGamepadIgnoredAndNoCoverage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	mkfifo(t, path)
	m := New(dir)
	m.capability = func(fd int) deviceKind { return 0 } // e.g. gamepad

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.ignored) == 1
	})
	m.mu.Lock()
	if _, ok := m.ignored[path]; !ok {
		m.mu.Unlock()
		t.Fatalf("ignored set does not contain %q", path)
	}
	open := len(m.files)
	kinds := m.readableKinds
	ever := m.everKinds
	m.mu.Unlock()
	if open != 0 {
		t.Errorf("%d files open after ignoring gamepad, want 0", open)
	}
	if kinds != 0 || ever != 0 {
		t.Errorf("gamepad must not contribute coverage: readableKinds=%v everKinds=%v", kinds, ever)
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")

	got := m.Take(time.Now())
	if !got.Active || got.Detail != noDeviceDetail {
		t.Fatalf("Take = %+v, want fail-safe with %q", got, noDeviceDetail)
	}
}

func TestRunKeyboardDeviceActivityAndReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	mkfifo(t, path)
	m := New(dir)
	m.capability = func(fd int) deviceKind { return kindKeyboard }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool {
		return readableOf(m) == 1 && readableKindsOf(m) == kindKeyboard
	})

	// Write KEY, REL and ABS events; the reader must consume and record them.
	w, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	events := append(synthEvent(evKey), synthEvent(evRel)...)
	events = append(events, synthEvent(evAbs)...)
	if _, err := w.Write(events); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 2*time.Second, func() bool { return !lastEventOf(m).IsZero() })

	now := time.Now()
	if got := m.Take(now.Add(time.Second)); !got.Active || got.Detail != "keyboard/mouse activity" {
		t.Fatalf("Take after events = %+v, want active", got)
	}
	if got := m.Take(now.Add(2 * time.Second)); got.Active {
		t.Fatalf("Take after baseline reset = %+v, want inactive", got)
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")
	m.mu.Lock()
	open := len(m.files)
	m.mu.Unlock()
	if open != 0 {
		t.Errorf("%d device files still open after Run returned", open)
	}
}

// TestRunSingleGenuineDeviceIdleNotActive proves a single keyboard-only or
// pointer-only device with no events keeps normal (inactive) behavior.
func TestRunSingleGenuineDeviceIdleNotActive(t *testing.T) {
	for _, kind := range []deviceKind{kindKeyboard, kindPointer} {
		t.Run(fmt.Sprintf("kind=%d", kind), func(t *testing.T) {
			dir := t.TempDir()
			mkfifo(t, filepath.Join(dir, "event0"))
			m := New(dir)
			m.capability = func(fd int) deviceKind { return kind }

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := startRun(t, m, ctx)

			waitFor(t, 2*time.Second, func() bool {
				return readableOf(m) == 1 && readableKindsOf(m) == kind
			})
			if got := m.Take(time.Now()); got.Active {
				t.Fatalf("idle genuine device: Take = %+v, want inactive", got)
			}

			cancel()
			waitDone(t, done, 2*time.Second, "context cancellation")
		})
	}
}

func TestRunDeviceLostAfterActivityFailsSafe(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	mkfifo(t, path)
	m := New(dir)
	m.capability = func(fd int) deviceKind { return kindKeyboard }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 1 })

	w, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(synthEvent(evKey)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return !lastEventOf(m).IsZero() })

	if got := m.Take(time.Now().Add(time.Second)); !got.Active {
		t.Fatalf("Take after event = %+v, want active", got)
	}

	// Closing the write end delivers EOF: the device must be dropped and
	// Take must fail safe with the monitoring-lost detail.
	w.Close()
	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 0 })

	got := m.Take(time.Now())
	if !got.Active || got.Detail != lostDeviceDetail {
		t.Fatalf("Take after device lost = %+v, want fail-safe with %q", got, lostDeviceDetail)
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")
}

// TestRunTwoDevicesOneLost keeps the two-device behavior: with two genuine
// devices (plus an ignored gamepad) losing one leaves the other fully normal.
func TestRunTwoDevicesOneLost(t *testing.T) {
	dir := t.TempDir()
	p0 := filepath.Join(dir, "event0")
	p1 := filepath.Join(dir, "event1")
	p2 := filepath.Join(dir, "event2")
	for _, p := range []string{p0, p1, p2} {
		mkfifo(t, p)
	}
	m := New(dir)
	m.capability = kindByPath(map[string]deviceKind{
		p0: kindKeyboard,
		p1: kindKeyboard,
		p2: 0, // gamepad
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 2 })
	waitFor(t, 2*time.Second, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		_, ok := m.ignored[p2]
		return ok
	})

	w0, err := os.OpenFile(p0, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w0.Write(synthEvent(evKey)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return !lastEventOf(m).IsZero() })
	if got := m.Take(time.Now()); !got.Active {
		t.Fatalf("Take after event on device 0 = %+v, want active", got)
	}

	// Device 0 disconnects; device 1 must keep normal operation.
	w0.Close()
	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 1 })
	if got := m.Take(time.Now()); got.Active {
		t.Fatalf("Take with one idle genuine device left = %+v, want inactive", got)
	}

	w1, err := os.OpenFile(p1, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w1.Close()
	before := time.Now()
	if _, err := w1.Write(synthEvent(evRel)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return lastEventOf(m).After(before) })
	if got := m.Take(time.Now()); !got.Active || got.Detail != "keyboard/mouse activity" {
		t.Fatalf("Take after event on remaining device = %+v, want active", got)
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")
}

// TestRunGamepadDoesNotMaskLostRealDevices is the regression for the blind
// review: a keyboard, a mouse and a gamepad are all present; when both real
// devices disconnect the monitor must fail safe even though the (ignored)
// gamepad path still exists under devRoot.
func TestRunGamepadDoesNotMaskLostRealDevices(t *testing.T) {
	dir := t.TempDir()
	p0 := filepath.Join(dir, "event0") // keyboard
	p1 := filepath.Join(dir, "event1") // mouse
	p2 := filepath.Join(dir, "event2") // gamepad
	for _, p := range []string{p0, p1, p2} {
		mkfifo(t, p)
	}
	m := New(dir)
	m.capability = kindByPath(map[string]deviceKind{
		p0: kindKeyboard,
		p1: kindPointer,
		p2: 0, // gamepad: never opened, never coverage
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool {
		return readableOf(m) == 2 && readableKindsOf(m) == kindKeyboard|kindPointer
	})
	m.mu.Lock()
	ever := m.everKinds
	_, ignored := m.ignored[p2]
	m.mu.Unlock()
	if ever != kindKeyboard|kindPointer {
		t.Errorf("everKinds = %v, want %v (gamepad must not contribute)", ever, kindKeyboard|kindPointer)
	}
	if !ignored {
		t.Errorf("gamepad path %q not in ignored set", p2)
	}

	// Drive both real devices so their readers are live, then disconnect both
	// by closing the write ends (EOF).
	w0, err := os.OpenFile(p0, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w0.Write(synthEvent(evKey)); err != nil {
		t.Fatal(err)
	}
	w1, err := os.OpenFile(p1, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w1.Write(synthEvent(evRel)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return !lastEventOf(m).IsZero() })

	w0.Close()
	w1.Close()
	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 0 })

	got := m.Take(time.Now())
	if !got.Active {
		t.Fatalf("Take with only a gamepad left on disk = %+v, want fail-safe Active", got)
	}
	if got.Detail != lostDeviceDetail {
		t.Errorf("Detail = %q, want %q", got.Detail, lostDeviceDetail)
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")
	m.mu.Lock()
	open := len(m.files)
	m.mu.Unlock()
	if open != 0 {
		t.Errorf("%d device files still open after Run returned", open)
	}
}

// TestRunPartialCategoryLossFailsSafe proves that unplugging the keyboard
// while the mouse stays readable still fails safe.
func TestRunPartialCategoryLossFailsSafe(t *testing.T) {
	dir := t.TempDir()
	p0 := filepath.Join(dir, "event0") // keyboard
	p1 := filepath.Join(dir, "event1") // mouse
	for _, p := range []string{p0, p1} {
		mkfifo(t, p)
	}
	m := New(dir)
	m.capability = kindByPath(map[string]deviceKind{
		p0: kindKeyboard,
		p1: kindPointer,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool {
		return readableOf(m) == 2 && readableKindsOf(m) == kindKeyboard|kindPointer
	})

	w0, err := os.OpenFile(p0, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	w1, err := os.OpenFile(p1, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w1.Close()

	// Disconnect the keyboard only.
	w0.Close()
	waitFor(t, 2*time.Second, func() bool {
		return readableOf(m) == 1 && readableKindsOf(m) == kindPointer
	})

	got := m.Take(time.Now())
	if !got.Active {
		t.Fatalf("Take with keyboard lost and pointer readable = %+v, want fail-safe Active", got)
	}
	if got.Detail != lostDeviceDetail {
		t.Errorf("Detail = %q, want %q", got.Detail, lostDeviceDetail)
	}

	m.mu.Lock()
	_, pointerStillOpen := m.files[p1]
	m.mu.Unlock()
	if !pointerStillOpen {
		t.Error("pointer device must stay open after keyboard disconnect")
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")
}

// TestRunCancellationBeforeAnyData proves the bounded-wait reader loop exits
// when the reader is genuinely blocked on a FIFO with no data ever written.
func TestRunCancellationBeforeAnyData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	mkfifo(t, path)
	m := New(dir)
	m.capability = func(fd int) deviceKind { return kindKeyboard }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 1 })
	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation with a blocked reader")

	m.mu.Lock()
	open := len(m.files)
	m.mu.Unlock()
	if open != 0 {
		t.Errorf("%d device files still open after Run returned", open)
	}
}

// TestRunCancellationWhileReaderBlockedAfterEvent writes one event through a
// FIFO so the reader is genuinely blocked waiting for the next one, then
// asserts Run returns promptly after cancellation (readers exit, WaitGroup
// joins).
func TestRunCancellationWhileReaderBlockedAfterEvent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	mkfifo(t, path)
	m := New(dir)
	m.capability = func(fd int) deviceKind { return kindKeyboard }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 1 })

	w, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(synthEvent(evKey)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return !lastEventOf(m).IsZero() })
	w.Close()

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation with a blocked reader")
}

// TestRunRegularFileEOF keeps the regular-file scenario: the reader consumes
// the buffered event, hits EOF, drops the device, and Take fails safe.
func TestRunRegularFileEOF(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event0")
	if err := os.WriteFile(path, synthEvent(evKey), 0o644); err != nil {
		t.Fatal(err)
	}
	m := New(dir)
	m.capability = func(fd int) deviceKind { return kindKeyboard }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(t, m, ctx)

	// The event is recorded, then EOF drops the device.
	waitFor(t, 2*time.Second, func() bool { return !lastEventOf(m).IsZero() })
	waitFor(t, 2*time.Second, func() bool { return readableOf(m) == 0 })

	got := m.Take(time.Now())
	if !got.Active || got.Detail != lostDeviceDetail {
		t.Fatalf("Take after EOF = %+v, want fail-safe with %q", got, lostDeviceDetail)
	}

	cancel()
	waitDone(t, done, 2*time.Second, "context cancellation")
	m.mu.Lock()
	open := len(m.files)
	m.mu.Unlock()
	if open != 0 {
		t.Errorf("%d device files still open after Run returned", open)
	}
}
