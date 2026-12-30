// Package input watches Linux evdev devices for keyboard and mouse activity.
package input

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/rafaelromao/suspender/internal/activity"
)

// Linux input event types (see linux/input.h).
const (
	evKey = 1 // EV_KEY
	evRel = 2 // EV_REL
	evAbs = 3 // EV_ABS
)

// deviceKind classifies an evdev device as a genuine keyboard or pointer.
// Devices that are not genuine keyboards or pointers (gamepads, joysticks,
// accelerometers, EV_SW-only devices, bare power buttons, ...) get kind 0
// and are ignored, so they can never mask a lost keyboard or mouse.
type deviceKind uint8

const (
	kindKeyboard deviceKind = 1 << iota
	kindPointer
)

// Key/button codes identifying genuine keyboards and pointers (see
// linux/input-event-codes.h).
const (
	keyA          = 30  // KEY_A
	keyEnter      = 28  // KEY_ENTER
	keySpace      = 57  // KEY_SPACE
	keyLeftShift  = 42  // KEY_LEFTSHIFT
	keyLeftCtrl   = 29  // KEY_LEFTCTRL
	btnLeft       = 272 // BTN_LEFT
	btnRight      = 273 // BTN_RIGHT
	btnTouch      = 330 // BTN_TOUCH
	btnToolFinger = 325 // BTN_TOOL_FINGER
	btnStylus     = 331 // BTN_STYLUS
	btnToolPen    = 320 // BTN_TOOL_PEN
)

var (
	keyboardKeys   = []uint{keyA, keyEnter, keySpace, keyLeftShift, keyLeftCtrl}
	pointerRelKeys = []uint{btnLeft, btnRight}
	pointerAbsKeys = []uint{btnTouch, btnToolFinger, btnStylus, btnToolPen, btnLeft}
)

const (
	eventSize      = 24              // sizeof(struct input_event) on 64-bit
	typeOffset     = 16              // offsetof(struct input_event, type)
	rescanPeriod   = 2 * time.Second // hotplug rescan interval
	selectPollUsec = 200 * 1000      // select timeout: 200ms
)

// device is one open genuine keyboard/pointer.
type device struct {
	fd   int
	kind deviceKind
}

// Monitor tracks the timestamp of the latest evdev activity event from
// genuine keyboard/pointer devices.
type Monitor struct {
	devRoot string

	// capability reports the kind of the device behind fd; 0 means the
	// device is not a genuine keyboard or pointer. Injected by tests;
	// defaults to deviceCapability in New.
	capability func(fd int) deviceKind

	mu            sync.Mutex
	files         map[string]device // open genuine device fds, keyed by path
	ignored       map[string]struct{}
	readable      int        // number of currently open genuine devices
	readableKinds deviceKind // OR of kinds currently open
	everKinds     deviceKind // OR of kinds ever opened
	lastEvent     time.Time
	baseline      time.Time // start of the window checked by Take

	wg sync.WaitGroup // one entry per reader goroutine
}

// New returns a Monitor scanning devRoot; an empty devRoot defaults to
// /dev/input.
func New(devRoot string) *Monitor {
	if devRoot == "" {
		devRoot = "/dev/input"
	}
	return &Monitor{
		devRoot:    devRoot,
		files:      make(map[string]device),
		ignored:    make(map[string]struct{}),
		capability: deviceCapability,
		baseline:   time.Now(),
	}
}

// Run blocks, scanning devRoot for event devices and recording activity
// timestamps. It rescans every rescanPeriod to pick up hotplugged devices and
// returns when ctx is done, closing every open device and waiting for all
// reader goroutines to exit.
func (m *Monitor) Run(ctx context.Context) {
	ticker := time.NewTicker(rescanPeriod)
	defer ticker.Stop()
	for {
		m.scan(ctx)
		select {
		case <-ctx.Done():
			m.closeAll()
			m.wg.Wait()
			return
		case <-ticker.C:
		}
	}
}

// scan opens every devRoot/event* device that is not open or ignored yet.
// Ignored (non-capable) paths are forgotten once they disappear from devRoot.
func (m *Monitor) scan(ctx context.Context) {
	entries, err := os.ReadDir(m.devRoot)
	if err != nil {
		return // dev root missing or unreadable: Take stays fail-safe.
	}
	present := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "event") {
			present[filepath.Join(m.devRoot, e.Name())] = struct{}{}
		}
	}
	m.mu.Lock()
	for path := range m.ignored {
		if _, ok := present[path]; !ok {
			delete(m.ignored, path)
		}
	}
	m.mu.Unlock()

	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		if !strings.HasPrefix(e.Name(), "event") {
			continue
		}
		m.open(ctx, filepath.Join(m.devRoot, e.Name()))
	}
}

// open opens path once with a nonblocking fd, checks its capability and starts
// a reader goroutine for genuine keyboards and pointers. Non-genuine devices
// (gamepads, joysticks, ...) are closed and remembered in the ignored set
// until they disappear.
func (m *Monitor) open(ctx context.Context, path string) {
	if ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	_, already := m.files[path]
	_, ignored := m.ignored[path]
	m.mu.Unlock()
	if already || ignored {
		return
	}

	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}

	kind := m.capability(fd)
	if kind == 0 {
		syscall.Close(fd)
		m.mu.Lock()
		if m.ignored == nil {
			m.ignored = make(map[string]struct{})
		}
		m.ignored[path] = struct{}{}
		m.mu.Unlock()
		return
	}

	m.mu.Lock()
	if _, ok := m.files[path]; ok { // re-check under the lock
		m.mu.Unlock()
		syscall.Close(fd)
		return
	}
	m.files[path] = device{fd: fd, kind: kind}
	m.readable++
	m.readableKinds |= kind
	m.everKinds |= kind
	m.wg.Add(1)
	m.mu.Unlock()

	go m.read(ctx, path, fd)
}

// read consumes complete 24-byte input_event records from the nonblocking fd
// fd until the device is removed, errors, or ctx is cancelled. It polls with
// a bounded syscall.Select so it never blocks forever.
func (m *Monitor) read(ctx context.Context, path string, fd int) {
	defer m.wg.Done()

	buf := make([]byte, 0, 4*eventSize)
	chunk := make([]byte, eventSize)
	for {
		if ctx.Err() != nil {
			m.remove(path)
			return
		}
		var rf syscall.FdSet
		rf.Bits[fd/64] = 1 << (fd % 64)
		tv := syscall.Timeval{Usec: selectPollUsec}
		n, err := syscall.Select(fd+1, &rf, nil, nil, &tv)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			m.remove(path)
			return
		}
		if n == 0 {
			continue // timeout; loop rechecks ctx
		}
		for {
			nr, rerr := syscall.Read(fd, chunk)
			if rerr == syscall.EAGAIN || rerr == syscall.EWOULDBLOCK {
				break // drained; wait for more data
			}
			if nr <= 0 {
				// EOF or read error: the device is gone.
				m.remove(path)
				return
			}
			buf = append(buf, chunk[:nr]...)
			for len(buf) >= eventSize {
				if isActivityEvent(buf[:eventSize]) {
					m.record(time.Now())
				}
				copy(buf, buf[eventSize:])
				buf = buf[:len(buf)-eventSize]
			}
		}
	}
}

// record updates the last activity timestamp to t if t is more recent.
func (m *Monitor) record(t time.Time) {
	m.mu.Lock()
	if t.After(m.lastEvent) {
		m.lastEvent = t
	}
	m.mu.Unlock()
}

// remove drops path from the open set and closes its fd only when still
// present in the map, so it can never double-close against closeAll.
func (m *Monitor) remove(path string) {
	m.mu.Lock()
	if dev, ok := m.files[path]; ok {
		delete(m.files, path)
		syscall.Close(dev.fd)
		m.readable--
		m.recomputeReadableKinds()
	}
	m.mu.Unlock()
}

// recomputeReadableKinds rebuilds readableKinds from the still-open devices.
// The files map is tiny, so iterating it is cheaper than tracking removals.
func (m *Monitor) recomputeReadableKinds() {
	kinds := deviceKind(0)
	for _, dev := range m.files {
		kinds |= dev.kind
	}
	m.readableKinds = kinds
}

// closeAll closes every open device fd and forgets it. Readers exit via the
// closed fds and their own ctx checks; Run waits for them afterwards.
func (m *Monitor) closeAll() {
	m.mu.Lock()
	for path, dev := range m.files {
		syscall.Close(dev.fd)
		delete(m.files, path)
		m.readable--
	}
	m.readableKinds = 0
	m.mu.Unlock()
}

// Take reports whether any input activity happened since the previous Take
// call, then resets the baseline to now. If no genuine keyboard or pointer is
// open, it fails safe and reports Active, distinguishing a monitor that was
// never available from one that lost its devices. It also fails safe when a
// previously seen genuine category is lost while another remains (e.g. the
// keyboard was unplugged but the mouse is still readable).
func (m *Monitor) Take(now time.Time) activity.DetectorResult {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.readable == 0 {
		detail := "input monitor unavailable: no readable keyboard/mouse/touch device under /dev/input (is user in input group?)"
		if m.everKinds != 0 {
			detail = "input monitor unavailable: keyboard/mouse monitoring lost"
		}
		return activity.DetectorResult{Active: true, Detail: detail}
	}
	if m.everKinds != 0 && m.readableKinds != m.everKinds {
		return activity.DetectorResult{Active: true, Detail: "input monitor unavailable: keyboard/mouse monitoring lost"}
	}

	active := m.lastEvent.After(m.baseline)
	m.baseline = now
	if active {
		return activity.DetectorResult{Active: true, Detail: "keyboard/mouse activity"}
	}
	return activity.DetectorResult{}
}

// eviocgbitReq builds the EVIOCGBIT ioctl request for the given event type
// and bitmap size: (IOC_READ<<30) | (len<<16) | ('E'<<8) | (0x20+ev).
func eviocgbitReq(ev, size uint) uintptr {
	return (2 << 30) | (uintptr(size) << 16) | ('E' << 8) | (0x20 + uintptr(ev))
}

// deviceCapability reports the kind of the evdev device behind fd:
// kindKeyboard, kindPointer, or both, or 0 when the device is not a genuine
// keyboard or pointer (e.g. a gamepad). It returns 0 on ioctl error.
func deviceCapability(fd int) deviceKind {
	var types [8]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd),
		eviocgbitReq(0, uint(len(types))), uintptr(unsafe.Pointer(&types[0]))); errno != 0 {
		return 0
	}
	if hasType(types[:], evKey) {
		var keys [96]byte
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd),
			eviocgbitReq(evKey, uint(len(keys))), uintptr(unsafe.Pointer(&keys[0]))); errno != 0 {
			return 0
		}
		return classifyCapability(types[:], keys[:])
	}
	return classifyCapability(types[:], nil)
}

// classifyCapability reports the kind of device described by the EVIOCGBIT
// bitmaps: a device is a keyboard when EV_KEY is set and its key bitmap
// contains at least one common keyboard key, and a pointer when EV_REL with
// BTN_LEFT/BTN_RIGHT or EV_ABS with touch/stylus/button keys is present.
// Gamepads, joysticks and other devices exposing only EV_ABS/EV_REL axes
// without pointer buttons, EV_SW-only devices and malformed or too-short
// bitmaps classify as 0.
func classifyCapability(types, keys []byte) deviceKind {
	var kind deviceKind
	if hasType(types, evKey) && bitmapHasAny(keys, keyboardKeys...) {
		kind |= kindKeyboard
	}
	if (hasType(types, evRel) && bitmapHasAny(keys, pointerRelKeys...)) ||
		(hasType(types, evAbs) && bitmapHasAny(keys, pointerAbsKeys...)) {
		kind |= kindPointer
	}
	return kind
}

// bitmapHasAny reports whether any of the given key/button codes is set in
// the key bitmap. Codes beyond a short or empty bitmap are simply skipped, so
// malformed bitmaps never match.
func bitmapHasAny(keys []byte, codes ...uint) bool {
	for _, code := range codes {
		i := int(code / 8)
		if i >= len(keys) {
			continue
		}
		if keys[i]&(1<<(code%8)) != 0 {
			return true
		}
	}
	return false
}

// hasType reports whether bit ev is set in the evdev capability bitmap.
func hasType(types []byte, ev uint) bool {
	i := int(ev / 8)
	if i >= len(types) {
		return false
	}
	return types[i]&(1<<(ev%8)) != 0
}

// isActivityEvent reports whether buf holds one input_event record whose type
// is EV_KEY, EV_REL or EV_ABS (the type is a little-endian uint16 at offset
// 16 on 64-bit systems).
func isActivityEvent(buf []byte) bool {
	if len(buf) < typeOffset+2 {
		return false
	}
	switch binary.LittleEndian.Uint16(buf[typeOffset : typeOffset+2]) {
	case evKey, evRel, evAbs:
		return true
	}
	return false
}
