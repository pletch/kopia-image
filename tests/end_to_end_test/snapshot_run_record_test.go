package endtoend_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/cli"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot/snapshotrun"
	"github.com/kopia/kopia/tests/testenv"
)

// TestSnapshotCreate_savesRunRecord checks that "snapshot create" records
// how each folder's run went in the repository, for other computers and the
// repository server, and keeps one record per folder.
func TestSnapshotCreate_savesRunRecord(t *testing.T) {
	t.Parallel()

	runner := testenv.NewInProcRunner(t)
	e := testenv.NewCLITest(t, testenv.RepoFormatNotImportant, runner)

	defer e.RunAndExpectSuccess(t, "repo", "disconnect")

	e.RunAndExpectSuccess(t, "repo", "create", "filesystem", "--path", e.RepoDir)

	dir := testutil.TempDirectory(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte("hello"), 0o600))

	record := func() *snapshotrun.Record {
		t.Helper()

		var entries []manifest.EntryMetadata

		testutil.MustParseJSONLines(t, e.RunAndExpectSuccess(t, "manifest", "list", "--filter=type:snapshot-run", "--json"), &entries)
		require.Len(t, entries, 1)

		// "manifest show" heads the payload with comment lines
		var payload []string

		for _, l := range e.RunAndExpectSuccess(t, "manifest", "show", string(entries[0].ID)) {
			if !strings.HasPrefix(strings.TrimSpace(l), "//") {
				payload = append(payload, l)
			}
		}

		var r snapshotrun.Record

		require.NoError(t, json.Unmarshal([]byte(strings.Join(payload, "\n")), &r))

		return &r
	}

	e.RunAndExpectSuccess(t, "snapshot", "create", dir)

	var snaps []cli.SnapshotManifest

	testutil.MustParseJSONLines(t, e.RunAndExpectSuccess(t, "snapshot", "list", dir, "--json"), &snaps)
	require.Len(t, snaps, 1)

	r := record()
	require.Equal(t, snapshotrun.StateSucceeded, r.State)
	require.Equal(t, string(snaps[0].ID), r.Result.SnapshotID)
	require.Equal(t, int64(1), r.Result.Files)
	require.Nil(t, r.LostAfter)

	// the next run replaces the record
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b"), []byte("world"), 0o600))
	e.RunAndExpectSuccess(t, "snapshot", "create", dir)

	r = record()
	require.Equal(t, snapshotrun.StateSucceeded, r.State)
	require.Equal(t, int64(2), r.Result.Files)
	require.NotEqual(t, string(snaps[0].ID), r.Result.SnapshotID)
}
