//go:build !windows

package cli

import (
	"io"

	"github.com/pkg/errors"
)

func openPasswordPipe(string) (io.ReadCloser, error) {
	return nil, errors.New("password pipes are used only on Windows")
}

func readUntilClosed(r io.Reader) ([]byte, error) {
	return io.ReadAll(r) //nolint:wrapcheck
}
