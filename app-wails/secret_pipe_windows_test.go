package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// secretPipeChildEnv makes the test binary act as kopia reading the pipe.
const secretPipeChildEnv = "KOPIA_IMAGE_TEST_SECRET_PIPE"

func init() {
	testChildren = append(testChildren, func() bool {
		switch name := os.Getenv(secretPipeChildEnv); name {
		case "":
			return false
		case "sleep":
			time.Sleep(time.Minute)
			os.Exit(0)
		default:
			os.Exit(readSecretPipeChild(name))
		}

		return true
	})
}

// readSecretPipeChild prints what the pipe sends, as kopia's
// --password-pipe reads it.
func readSecretPipeChild(name string) int {
	f, err := os.Open(`\\.\pipe\` + name)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defer f.Close() //nolint:errcheck

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil && !errors.Is(err, windows.ERROR_BROKEN_PIPE) {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}

	fmt.Print(buf.String())

	return 0
}

func skipUnlessElevated(t *testing.T) {
	t.Helper()

	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("the password pipe opens only for administrators")
	}
}

// startPipeReader starts the test binary reading the pipe and returns it with
// a handle the pipe can check it against.
func startPipeReader(t *testing.T, name string) (*exec.Cmd, *bytes.Buffer, windows.Handle) {
	t.Helper()

	var out bytes.Buffer

	cmd := exec.Command(os.Args[0]) //nolint:gosec
	cmd.Env = append(os.Environ(), secretPipeChildEnv+"="+name)
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid)) //nolint:gosec
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = windows.CloseHandle(h) })

	return cmd, &out, h
}

func TestSecretPipeHandsSecretToItsProcess(t *testing.T) {
	skipUnlessElevated(t)

	pipe, err := newSecretPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.close()

	// longer than the pipe's buffer, with spaces kept
	secret := " p@ss " + strings.Repeat("x", 10000)

	cmd, out, h := startPipeReader(t, pipe.name)

	if err := pipe.serve(h, secret, time.Minute); err != nil {
		t.Fatal(err)
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	if out.String() != secret {
		t.Fatalf("read %v bytes, want %v", out.Len(), len(secret))
	}
}

func TestSecretPipeRefusesOtherProcess(t *testing.T) {
	skipUnlessElevated(t)

	pipe, err := newSecretPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.close()

	// the process KopiaUI started does not open the pipe; another one does
	started := exec.Command(os.Args[0]) //nolint:gosec
	started.Env = append(os.Environ(), secretPipeChildEnv+"=sleep")

	if err := started.Start(); err != nil {
		t.Fatal(err)
	}

	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(started.Process.Pid)) //nolint:gosec
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	// keep the started process alive until the other has connected
	other, out, _ := startPipeReader(t, pipe.name)

	err = pipe.serve(h, "secret", time.Minute)

	_ = started.Process.Kill()
	_ = started.Wait()

	if err == nil || !strings.Contains(err.Error(), "not the kopia started") {
		t.Fatalf("serve: %v", err)
	}

	pipe.close()
	_ = other.Wait()

	if strings.Contains(out.String(), "secret") {
		t.Fatalf("the other process read the secret: %s", out)
	}
}

func TestSecretPipeGivesUpWhenProcessEnds(t *testing.T) {
	pipe, err := newSecretPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.close()

	cmd := exec.Command(os.Args[0], "-test.run=^$") //nolint:gosec

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid)) //nolint:gosec
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	_ = cmd.Wait()

	if err := pipe.serve(h, "secret", time.Minute); err == nil || !strings.Contains(err.Error(), "ended without reading") {
		t.Fatalf("serve: %v", err)
	}
}

func TestSecretPipeNameMatchesKopia(t *testing.T) {
	pipe, err := newSecretPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.close()

	// cli.passwordPipeNameRE
	if len(pipe.name) != len("kopia-image-")+32 || !strings.HasPrefix(pipe.name, "kopia-image-") {
		t.Fatalf("name %q", pipe.name)
	}

	// a second instance cannot be created under the same name
	path, _ := windows.UTF16PtrFromString(`\\.\pipe\` + pipe.name)

	h, err := windows.CreateNamedPipe(path, windows.PIPE_ACCESS_OUTBOUND, windows.PIPE_TYPE_BYTE, 1, 0, 0, 0, nil)
	if err == nil {
		_ = windows.CloseHandle(h)
		t.Fatal("created a second instance")
	}
}
