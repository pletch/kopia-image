package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// secretPipeSDDL lets only elevated administrators open the pipe: KopiaUI's
// other processes run without administrator rights. The OWNER RIGHTS entry
// takes away the owner's implicit right to change who may open it.
const secretPipeSDDL = "D:P(A;;GA;;;BA)(A;;RC;;;OW)"

// secretPipe hands a secret, the repository password, to one kopia started as
// administrator, which reads it with --password-pipe. When another account
// approves the administrator prompt, that kopia runs as that account and
// cannot read this account's saved password. The pipe has a random name, one
// instance, refuses remote clients, and gives the secret only to the process
// KopiaUI started.
type secretPipe struct {
	name      string
	h         windows.Handle
	closeOnce sync.Once
}

func newSecretPipe() (*secretPipe, error) {
	b := make([]byte, 16) //nolint:mnd
	if _, err := rand.Read(b); err != nil {
		return nil, err //nolint:wrapcheck
	}

	name := "kopia-image-" + hex.EncodeToString(b)

	sd, err := windows.SecurityDescriptorFromString(secretPipeSDDL)
	if err != nil {
		return nil, fmt.Errorf("unable to secure the password pipe: %w", err)
	}

	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))

	path, err := windows.UTF16PtrFromString(`\\.\pipe\` + name)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	h, err := windows.CreateNamedPipe(path,
		windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, 4096, 0, 0, sa) //nolint:mnd
	if err != nil {
		return nil, fmt.Errorf("unable to create the password pipe: %w", err)
	}

	return &secretPipe{name: name, h: h}, nil
}

// close closes the pipe, ending what kopia reads; it may be called again.
func (p *secretPipe) close() {
	p.closeOnce.Do(func() { _ = windows.CloseHandle(p.h) })
}

// serve waits for process to open the pipe and writes secret to it. It gives
// up when the process ends first, or after timeout. It closes the pipe once
// the secret was read.
func (p *secretPipe) serve(process windows.Handle, secret string, timeout time.Duration) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err //nolint:wrapcheck
	}
	defer windows.CloseHandle(ev) //nolint:errcheck

	deadline := time.Now().Add(timeout)

	ov := &windows.Overlapped{HEvent: ev}

	err = windows.ConnectNamedPipe(p.h, ov)
	switch {
	case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED):
	case errors.Is(err, windows.ERROR_IO_PENDING):
		if err := p.wait(ov, process, deadline); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unable to wait for kopia to open the password pipe: %w", err)
	}

	var client uint32
	if err := windows.GetNamedPipeClientProcessId(p.h, &client); err != nil {
		return fmt.Errorf("unable to tell who opened the password pipe: %w", err)
	}

	want, err := windows.GetProcessId(process)
	if err != nil {
		return fmt.Errorf("unable to identify the kopia started as administrator: %w", err)
	}

	if client != want {
		return fmt.Errorf("process %v, not the kopia started as administrator, opened the password pipe", client)
	}

	if err := windows.ResetEvent(ev); err != nil {
		return err //nolint:wrapcheck
	}

	data := []byte(secret)
	ov = &windows.Overlapped{HEvent: ev}

	var n uint32

	err = windows.WriteFile(p.h, data, &n, ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		err = p.wait(ov, process, deadline)
		if err == nil {
			err = windows.GetOverlappedResult(p.h, ov, &n, false)
		}
	}

	if err != nil {
		return fmt.Errorf("unable to write the password pipe: %w", err)
	}

	if int(n) != len(data) {
		return errors.New("the password was not written whole")
	}

	// returns once kopia has read it all; closing sooner would discard it
	if err := windows.FlushFileBuffers(p.h); err != nil {
		return fmt.Errorf("kopia did not read the password: %w", err)
	}

	// kopia reads until the pipe closes: DisconnectNamedPipe would end its
	// read with an error rather than with the end of the password
	p.close()

	return nil
}

// wait waits for the pending operation ov, cancelling it when process ends or
// the deadline passes.
func (p *secretPipe) wait(ov *windows.Overlapped, process windows.Handle, deadline time.Time) error {
	ms := uint32(max(0, min(time.Until(deadline).Milliseconds(), windows.INFINITE-1))) //nolint:gosec // clamped

	ev, err := windows.WaitForMultipleObjects([]windows.Handle{ov.HEvent, process}, false, ms)
	if err != nil {
		return err //nolint:wrapcheck
	}

	var done uint32

	if ev == windows.WAIT_OBJECT_0 {
		return windows.GetOverlappedResult(p.h, ov, &done, false) //nolint:wrapcheck
	}

	_ = windows.CancelIoEx(p.h, ov)
	_ = windows.GetOverlappedResult(p.h, ov, &done, true)

	if ev == windows.WAIT_OBJECT_0+1 {
		return errors.New("kopia ended without reading the password")
	}

	return errors.New("kopia did not read the password in time")
}
