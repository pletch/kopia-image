package cli

import (
	"bytes"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/windows"
)

func openPasswordPipe(name string) (io.ReadCloser, error) {
	return os.Open(`\\.\pipe\` + name) //nolint:wrapcheck
}

// readUntilClosed reads r to its end: a pipe whose server closed it after
// writing reports ERROR_BROKEN_PIPE rather than EOF.
func readUntilClosed(r io.Reader) ([]byte, error) {
	var buf bytes.Buffer

	_, err := buf.ReadFrom(r)
	if err != nil && !errors.Is(err, windows.ERROR_BROKEN_PIPE) {
		return nil, err //nolint:wrapcheck
	}

	return buf.Bytes(), nil
}
