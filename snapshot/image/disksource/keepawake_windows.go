package disksource

import (
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001

	// POWER_REQUEST_TYPE values.
	powerRequestSystemRequired    = 1
	powerRequestExecutionRequired = 3

	powerRequestContextVersion      = 0
	powerRequestContextSimpleString = 0x1

	keepAwakeReason = "Kopia-Image is imaging this computer's disks"
)

var (
	kernel32                    = windows.NewLazySystemDLL("kernel32.dll")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
	procPowerCreateRequest      = kernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest         = kernel32.NewProc("PowerSetRequest")
	procPowerClearRequest       = kernel32.NewProc("PowerClearRequest")
)

// reasonContext is REASON_CONTEXT with a simple reason string; the padding
// covers the larger member of its union.
type reasonContext struct {
	Version      uint32
	Flags        uint32
	SimpleReason *uint16
	_            [16]byte
}

// KeepAwake keeps the computer from sleeping until the returned function is
// called, and logs to logf, when not nil, whether Windows took the request and
// when the computer slept or stood by anyway.
//
// It holds a power request that requires the system and the process's
// execution, and the older thread execution state. On a computer with modern
// standby, a power request taken after the computer woke for the run, as a
// scheduled run does with the lid closed, keeps it out of standby while on AC
// power; closing the lid or choosing Sleep during the run still ends it.
// Holds may overlap. It is best effort.
func KeepAwake(logf func(string, ...any)) func() error {
	if logf == nil {
		logf = func(string, ...any) {}
	}

	stop := make(chan struct{})
	done := make(chan struct{})

	release := powerRequest(logf)

	go func() {
		// the execution state belongs to a thread
		runtime.LockOSThread()

		defer runtime.UnlockOSThread()
		defer close(done)

		procSetThreadExecutionState.Call(esContinuous | esSystemRequired) //nolint:errcheck

		watchForPauses(stop, pauseCheckInterval, pauseGap, logf)

		procSetThreadExecutionState.Call(esContinuous) //nolint:errcheck
	}()

	return func() error {
		close(stop)
		<-done
		release()

		return nil
	}
}

// powerRequest takes a power request that requires the system and the
// process's execution, and returns the function that releases it.
func powerRequest(logf func(string, ...any)) func() {
	reason, err := windows.UTF16PtrFromString(keepAwakeReason)
	if err != nil {
		return func() {}
	}

	ctx := reasonContext{Version: powerRequestContextVersion, Flags: powerRequestContextSimpleString, SimpleReason: reason}

	r, _, err := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&ctx))) //nolint:gosec // REASON_CONTEXT for a Windows API call

	runtime.KeepAlive(reason)

	h := windows.Handle(r)
	if h == windows.InvalidHandle || h == 0 {
		logf("Unable to ask Windows to keep the computer awake: %v", err)

		return func() {}
	}

	var held []uintptr

	for _, typ := range []uintptr{powerRequestSystemRequired, powerRequestExecutionRequired} {
		if ok, _, err := procPowerSetRequest.Call(uintptr(h), typ); ok == 0 {
			logf("Windows refused to keep the computer awake (request type %v): %v", typ, err)
			continue
		}

		held = append(held, typ)
	}

	if len(held) > 0 {
		logf("Asked Windows to keep the computer awake and the run going until the run ends.")
	}

	return func() {
		for _, typ := range held {
			procPowerClearRequest.Call(uintptr(h), typ) //nolint:errcheck
		}

		windows.CloseHandle(h) //nolint:errcheck
	}
}

// pauseCheckInterval and pauseGap: a check that comes this much later than
// due means the process did not run, because the computer slept or stood by.
const (
	pauseCheckInterval = 15 * time.Second
	pauseGap           = 2 * time.Minute
)
