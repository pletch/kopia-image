package cli

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// servePasswordPipe writes password to a new pipe for one reader and closes
// it, as Kopia-Image does, and returns the pipe's name.
func servePasswordPipe(t *testing.T, password string) string {
	t.Helper()

	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoError(t, err)

	name := "kopia-image-" + hex.EncodeToString(b)
	path, err := windows.UTF16PtrFromString(`\\.\pipe\` + name)
	require.NoError(t, err)

	h, err := windows.CreateNamedPipe(path, windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 0, 0, nil)
	require.NoError(t, err)

	go func() {
		defer windows.CloseHandle(h) //nolint:errcheck

		if err := windows.ConnectNamedPipe(h, nil); err != nil && err != windows.ERROR_PIPE_CONNECTED { //nolint:errorlint
			return
		}

		var n uint32

		_ = windows.WriteFile(h, []byte(password), &n, nil)
		_ = windows.FlushFileBuffers(h)
	}()

	return name
}

func TestReadPasswordPipe(t *testing.T) {
	// longer than the pipe's buffer, spaces kept
	want := " p@ss word " + strings.Repeat("x", 9000)

	got, err := readPasswordPipe(servePasswordPipe(t, want))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestReadPasswordPipe_onlyItsNames(t *testing.T) {
	for _, name := range []string{
		"",
		`..\..\Windows\win.ini`,
		`\\.\pipe\kopia-image-00000000000000000000000000000000`,
		"kopia-image-0000",
		"kopia-image-0000000000000000000000000000000G",
		"other-00000000000000000000000000000000",
	} {
		_, err := readPasswordPipe(name)
		require.ErrorContains(t, err, "invalid password pipe name", name)
	}
}

func TestPasswordFromPipeReadOnce(t *testing.T) {
	c := NewApp()
	c.passwordPipe = servePasswordPipe(t, "secret ")

	for range 2 {
		got, err := c.getPasswordFromFlags(t.Context(), false, true)
		require.NoError(t, err)
		require.Equal(t, "secret ", got)
	}
}
