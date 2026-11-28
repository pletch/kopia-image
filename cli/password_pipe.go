package cli

import (
	"io"
	"regexp"

	"github.com/pkg/errors"
)

// maxPipedPassword bounds what is read from a password pipe.
const maxPipedPassword = 64 << 10

// passwordPipeNameRE is the form of the pipe names Kopia-Image creates: the
// name only, not a path, so that --password-pipe opens no other file.
var passwordPipeNameRE = regexp.MustCompile(`^kopia-image-[0-9a-f]{32}$`)

// readPasswordPipe reads the repository password that Kopia-Image writes to
// the named pipe, all of it until the pipe closes.
func readPasswordPipe(name string) (string, error) {
	if !passwordPipeNameRE.MatchString(name) {
		return "", errors.Errorf("invalid password pipe name %q", name)
	}

	r, err := openPasswordPipe(name)
	if err != nil {
		return "", errors.Wrap(err, "unable to open the password pipe")
	}
	defer r.Close() //nolint:errcheck

	b, err := readUntilClosed(io.LimitReader(r, maxPipedPassword+1))
	if err != nil {
		return "", errors.Wrap(err, "unable to read the password pipe")
	}

	if len(b) > maxPipedPassword {
		return "", errors.New("the password pipe sent too much")
	}

	return string(b), nil
}
