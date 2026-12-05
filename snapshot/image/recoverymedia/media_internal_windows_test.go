package recoverymedia

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckDiskpartPath(t *testing.T) {
	require.NoError(t, checkDiskpartPath(`C:\Users\A&B\media (1).vhdx`))

	for _, bad := range []string{
		"C:\a\nselect disk 0\nclean\nx.vhdx",
		"C:\a\rclean.vhdx",
		`C:\a" b.vhdx`,
		"C:\a\x00.vhdx",
	} {
		require.Error(t, checkDiskpartPath(bad), "%q", bad)
	}
}

func TestWriteVHDX_refusesLineBreaks(t *testing.T) {
	err := WriteVHDX(t.Context(), t.TempDir(), t.TempDir()+"\a\nclean\nx.vhdx", t.TempDir())
	require.ErrorContains(t, err, "cannot be passed to diskpart")
}
