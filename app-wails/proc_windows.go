//go:build windows

package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const createNoWindow = 0x08000000

// hideConsoleWindow prevents kopia.exe (a console program) from opening a
// console window when started from this GUI process.
func hideConsoleWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

// electronKopiaUIRunning reports whether the Electron KopiaUI (KopiaUI.exe) is running.
func electronKopiaUIRunning() bool {
	// the tool from the Windows system folder, not one of that name on PATH
	system32, err := windows.GetSystemDirectory()
	if err != nil {
		return false
	}

	cmd := exec.Command(filepath.Join(system32, "tasklist.exe"), "/FI", "IMAGENAME eq KopiaUI.exe", "/NH", "/FO", "CSV") //nolint:gosec
	hideConsoleWindow(cmd)

	out, err := cmd.Output()
	if err != nil {
		return false
	}

	return strings.Contains(strings.ToLower(string(out)), `"kopiaui.exe"`)
}

// runElevatedConsole runs a console program as an administrator, after the
// UAC prompt, in a console window that stays open when it ends so that its
// output can be read. owner is the window the prompt belongs to, or 0.
func runElevatedConsole(owner uintptr, exe string, args []string) error {
	system32, err := windows.GetSystemDirectory()
	if err != nil {
		return err //nolint:wrapcheck
	}

	parts := []string{syscall.EscapeArg(exe)}
	for _, a := range args {
		parts = append(parts, syscall.EscapeArg(a))
	}

	// cmd /k removes the outermost quotes of the command it is given
	params := `/k "` + strings.Join(parts, " ") + `"`

	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(filepath.Join(system32, "cmd.exe"))
	cmdArgs, _ := windows.UTF16PtrFromString(params)
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))

	err = windows.ShellExecute(windows.Handle(owner), verb, file, cmdArgs, dir, windows.SW_SHOWNORMAL)
	if errors.Is(err, windows.ERROR_CANCELLED) { //nolint:misspell // the Windows API name
		return errElevationCanceled
	}

	return err //nolint:wrapcheck
}

var procShellExecuteExW = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// shellExecuteInfo is SHELLEXECUTEINFOW.
type shellExecuteInfo struct {
	cbSize        uint32
	fMask         uint32
	hwnd          windows.HWND
	verb          *uint16
	file          *uint16
	parameters    *uint16
	directory     *uint16
	show          int32
	instApp       windows.Handle
	idList        uintptr
	class         *uint16
	keyClass      windows.Handle
	hotKey        uint32
	iconOrMonitor windows.Handle
	process       windows.Handle
}

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskNoAsync        = 0x00000100
)

// runElevatedHidden runs a program as an administrator, after the UAC
// prompt, without a window, and returns its exit code. It waits at most
// timeout for the program to end once it started, and then ends it. owner is
// the window the prompt belongs to, or 0: without it Windows may only flash
// the prompt in the taskbar, leaving the page waiting on a prompt nobody
// sees. A secret other than "" is handed to the program through a pipe
// named by --password-pipe; started is called once the prompt was approved.
func runElevatedHidden(owner uintptr, exe string, args []string, secret string, started func(), timeout time.Duration) (uint32, error) {
	pipe, args, err := withSecretPipe(args, secret)
	if err != nil {
		return 0, err
	}

	if pipe != nil {
		defer pipe.close()
	}

	process, err := shellRunas(owner, exe, args, true)
	if err != nil {
		return 0, err
	}

	defer windows.CloseHandle(process) //nolint:errcheck

	if started != nil {
		started()
	}

	served := make(chan error, 1)

	if pipe != nil {
		go func() { served <- pipe.serve(process, secret, timeout) }()
	} else {
		served <- nil
	}

	ev, err := windows.WaitForSingleObject(process, uint32(min(timeout.Milliseconds(), windows.INFINITE-1))) //nolint:gosec // clamped
	if err != nil {
		return 0, fmt.Errorf("unable to wait for %v: %w", filepath.Base(exe), err)
	}

	if ev != windows.WAIT_OBJECT_0 {
		// left running, it would wait unseen, e.g. for a password
		if terr := windows.TerminateProcess(process, 1); terr != nil {
			slog.Warn("unable to end the program started as administrator", "exe", filepath.Base(exe), "err", terr)
		}

		<-served

		return 0, fmt.Errorf("%v did not end within %v", filepath.Base(exe), timeout)
	}

	if err := <-served; err != nil {
		slog.Warn("password pipe", "err", err)
	}

	var code uint32
	if err := windows.GetExitCodeProcess(process, &code); err != nil {
		return 0, fmt.Errorf("unable to read the exit code of %v: %w", filepath.Base(exe), err)
	}

	return code, nil
}

// detachedSecretTimeout bounds how long a program started by
// runElevatedDetached has to read its secret.
const detachedSecretTimeout = 2 * time.Minute

// runElevatedDetached starts a program as an administrator, after the UAC
// prompt, without a window, and does not wait for it: for long jobs that
// report their progress elsewhere, such as an image run. owner and secret
// are as for runElevatedHidden.
func runElevatedDetached(owner uintptr, exe string, args []string, secret string) error {
	pipe, args, err := withSecretPipe(args, secret)
	if err != nil {
		return err
	}

	process, err := shellRunas(owner, exe, args, pipe != nil)
	if err != nil {
		if pipe != nil {
			pipe.close()
		}

		return err
	}

	if pipe != nil {
		go func() {
			defer windows.CloseHandle(process) //nolint:errcheck
			defer pipe.close()

			if err := pipe.serve(process, secret, detachedSecretTimeout); err != nil {
				slog.Warn("password pipe", "err", err)
			}
		}()
	}

	return nil
}

// withSecretPipe creates the pipe for secret and names it in args, or does
// nothing when secret is "".
func withSecretPipe(args []string, secret string) (*secretPipe, []string, error) {
	if secret == "" {
		return nil, args, nil
	}

	pipe, err := newSecretPipe()
	if err != nil {
		return nil, nil, err
	}

	return pipe, append(slices.Clone(args), "--password-pipe", pipe.name), nil
}

// shellRunas starts exe as an administrator, after the UAC prompt owned by
// the window owner, without a window. With follow it returns the process,
// for the caller to close.
func shellRunas(owner uintptr, exe string, args []string, follow bool) (windows.Handle, error) {
	parts := make([]string, 0, len(args))
	for _, a := range args {
		parts = append(parts, syscall.EscapeArg(a))
	}

	verb, _ := windows.UTF16PtrFromString("runas")

	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err //nolint:wrapcheck
	}

	params, err := windows.UTF16PtrFromString(strings.Join(parts, " "))
	if err != nil {
		return 0, err //nolint:wrapcheck
	}

	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))

	mask := uint32(seeMaskNoAsync)
	if follow {
		mask |= seeMaskNoCloseProcess
	}

	info := &shellExecuteInfo{
		fMask:      mask,
		hwnd:       windows.HWND(owner),
		verb:       verb,
		file:       file,
		parameters: params,
		directory:  dir,
		show:       windows.SW_HIDE,
	}
	info.cbSize = uint32(unsafe.Sizeof(*info))

	if ok, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(info))); ok == 0 {
		if errors.Is(callErr, windows.ERROR_CANCELLED) { //nolint:misspell // the Windows API name
			return 0, errElevationCanceled
		}

		return 0, fmt.Errorf("unable to start %v: %w", filepath.Base(exe), callErr)
	}

	if follow && info.process == 0 {
		return 0, fmt.Errorf("unable to follow %v", filepath.Base(exe))
	}

	return info.process, nil
}

// kopiaStateDir returns ProgramData\kopia, where kopia image records what
// it did, readable by every user.
func kopiaStateDir() (string, error) {
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", fmt.Errorf("unable to find ProgramData: %w", err)
	}

	return filepath.Join(pd, "kopia"), nil
}

// showMessage shows a message box, for a process that has no window of its own.
func showMessage(title, text string) {
	t, err1 := windows.UTF16PtrFromString(title)
	m, err2 := windows.UTF16PtrFromString(text)

	if err1 != nil || err2 != nil {
		return
	}

	_, _ = windows.MessageBox(0, m, t, windows.MB_OK|windows.MB_ICONINFORMATION)
}
