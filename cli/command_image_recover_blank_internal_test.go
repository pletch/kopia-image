package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/snapshot/image/imagerestore"
)

// Unattended test media erase only a blank disk: one with no volume Windows
// lists and zeros where partition tables are.
func TestDiskIsBlank(t *testing.T) {
	dir := t.TempDir()
	disk := &imagerestore.DiskInfo{Size: 1 << 20, SectorSize: 512}

	zeros := filepath.Join(dir, "zeros")
	require.NoError(t, os.WriteFile(zeros, make([]byte, 1<<20), 0o600))
	require.True(t, diskIsBlank(disk, zeros))

	// an MBR or other partition table Windows lists no volume for
	mbr := make([]byte, 1<<20)
	mbr[510], mbr[511] = 0x55, 0xAA
	partitioned := filepath.Join(dir, "partitioned")
	require.NoError(t, os.WriteFile(partitioned, mbr, 0o600))
	require.False(t, diskIsBlank(disk, partitioned))

	// a backup GPT at the end
	end := make([]byte, 1<<20)
	end[len(end)-512] = 'E'
	backup := filepath.Join(dir, "backup")
	require.NoError(t, os.WriteFile(backup, end, 0o600))
	require.False(t, diskIsBlank(disk, backup))

	// volumes, or a disk that cannot be read
	require.False(t, diskIsBlank(&imagerestore.DiskInfo{Size: 1 << 20, SectorSize: 512, Volumes: []imagerestore.DiskVolume{{}}}, zeros))
	require.False(t, diskIsBlank(disk, filepath.Join(dir, "missing")))
}
