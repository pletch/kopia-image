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

	out, err := exec.CommandContext(t.Context(), "powercfg", "/requests").CombinedOutput()
	if err != nil {
		t.Skipf("powercfg /requests needs an administrator: %v: %s", err, out)
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	// the SYSTEM section lists the processes that keep the system awake
	_, system, _ := strings.Cut(string(out), "SYSTEM:")
	system, _, _ = strings.Cut(system, "AWAYMODE:")

	return strings.Contains(strings.ToLower(system), strings.ToLower(filepath.Base(exe)))
}

// KeepAwake keeps the computer from idle sleep while held, also when holds
// overlap, as the whole image run's and an attempt's do.
func TestKeepAwake(t *testing.T) {
	require.False(t, holdsSystemRequest(t))

	run := disksource.KeepAwake()

	require.True(t, holdsSystemRequest(t))

	attempt := disksource.KeepAwake()

	require.True(t, holdsSystemRequest(t))

	// ending the attempt leaves the run's hold
	require.NoError(t, attempt())
	require.True(t, holdsSystemRequest(t))

	require.NoError(t, run())
	require.False(t, holdsSystemRequest(t))
}
