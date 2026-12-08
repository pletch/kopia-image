package disksource_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/snapshot/image/disksource"
)

// holdsSystemRequest reports whether "powercfg /requests" lists this process
// among those that keep the system from sleeping. Other processes may keep
// it awake too, so the process itself is looked for.
func holdsSystemRequest(t *testing.T) bool {
	t.Helper()

	return holdsRequest(t, "SYSTEM:", "AWAYMODE:")
}

// holdsExecutionRequest reports whether this process is listed among those
// that ask to keep running, also in modern standby.
func holdsExecutionRequest(t *testing.T) bool {
	t.Helper()

	return holdsRequest(t, "EXECUTION:", "PERFBOOST:")
}

// holdsRequest reports whether this process is listed in the section of
// "powercfg /requests" that starts with section and ends with next.
func holdsRequest(t *testing.T, section, next string) bool {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "powercfg", "/requests").CombinedOutput()
	if err != nil {
		t.Skipf("powercfg /requests needs an administrator: %v: %s", err, out)
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	_, list, _ := strings.Cut(string(out), section)
	list, _, _ = strings.Cut(list, next)

	return strings.Contains(strings.ToLower(list), strings.ToLower(filepath.Base(exe)))
}

// KeepAwake keeps the computer from idle sleep while held, also when holds
// overlap, as the whole image run's and an attempt's do.
func TestKeepAwake(t *testing.T) {
	require.False(t, holdsSystemRequest(t))

	run := disksource.KeepAwake(nil)

	require.True(t, holdsSystemRequest(t))
	require.True(t, holdsExecutionRequest(t), "a modern standby laptop must keep running the image")

	attempt := disksource.KeepAwake(nil)

	require.True(t, holdsSystemRequest(t))

	// ending the attempt leaves the run's hold
	require.NoError(t, attempt())
	require.True(t, holdsSystemRequest(t))

	require.NoError(t, run())
	require.False(t, holdsSystemRequest(t))
	require.False(t, holdsExecutionRequest(t))
}
