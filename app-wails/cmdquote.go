package main

import (
	"errors"
	"fmt"
	"strings"
)

// errUnsafeForCmd is returned for an argument cmd.exe would change.
var errUnsafeForCmd = errors.New("holds a character that cannot be passed safely to an administrator console (%, !, \" or a line break)")

// quoteForCmdLine quotes an argument of a program started through
// "cmd.exe /k", which runs as administrator. Every argument is quoted, so
// that cmd takes & | < > ^ ( ) in it literally, and the program reads it as
// one argument by the C runtime's rules. cmd expands %VAR% and, with
// delayed expansion, !VAR! even inside quotes, and neither can be escaped
// there, so arguments holding % or ! are refused, as are quotes and line
// breaks.
func quoteForCmdLine(a string) (string, error) {
	if strings.ContainsAny(a, "%!\"\r\n\x00") {
		return "", fmt.Errorf("%q %w", a, errUnsafeForCmd)
	}

	// backslashes before the closing quote are doubled, so that it ends
	// the argument
	trailing := len(a) - len(strings.TrimRight(a, `\`))

	return `"` + a + strings.Repeat(`\`, trailing) + `"`, nil
}

// cmdLineFor returns the command line that "cmd.exe /k" runs exe with args.
func cmdLineFor(exe string, args []string) (string, error) {
	parts := make([]string, 0, len(args)+1)

	for _, a := range append([]string{exe}, args...) {
		q, err := quoteForCmdLine(a)
		if err != nil {
			return "", err
		}

		parts = append(parts, q)
	}

	// cmd /k removes the outermost quotes of the command it is given
	return `/k "` + strings.Join(parts, " ") + `"`, nil
}
