package server_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/apiclient"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotrun"
)

// The snapshots the server takes record how each run went, which the web
// UI lists, also when the folder is gone.
func TestSnapshotRuns(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	srvInfo := servertesting.StartServer(t, env, false)

	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL:  srvInfo.BaseURL,
		Username: servertesting.TestUIUsername,
		Password: servertesting.TestUIPassword,
	})
	require.NoError(t, err)
	require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))

	resp, err := serverapi.SnapshotRuns(ctx, cli)
	require.NoError(t, err)
	require.NotNil(t, resp.Runs)
	require.Empty(t, resp.Runs)

	dir := testutil.TempDirectory(t)
	si := env.LocalPathSourceInfo(dir)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o600))

	mustCreateSource(t, cli, dir, &policy.Policy{})

	runOf := func(want snapshotrun.State) *serverapi.SnapshotRun {
		t.Helper()

		var run *serverapi.SnapshotRun

		require.Eventually(t, func() bool {
			resp, err := serverapi.SnapshotRuns(ctx, cli)
			if err != nil || len(resp.Runs) != 1 || resp.Runs[0].State != want {
				return false
			}

			run = resp.Runs[0]

			return true
		}, 30*time.Second, 100*time.Millisecond)

		return run
	}

	_, err = serverapi.UploadSnapshots(ctx, cli, &si)
	require.NoError(t, err)

	run := runOf(snapshotrun.StateSucceeded)
	require.Equal(t, si, run.Source())
	require.NotEmpty(t, run.Result.SnapshotID)
	require.Equal(t, int64(1), run.Result.Files)
	require.Empty(t, run.Result.Error)
	require.False(t, run.Lost)

	snaps, err := serverapi.ListSnapshots(ctx, cli, si, true)
	require.NoError(t, err)
	require.Len(t, snaps.Snapshots, 1)
	require.Equal(t, string(snaps.Snapshots[0].ID), run.Result.SnapshotID)

	// the folder is gone: the run fails before its upload
	require.NoError(t, os.RemoveAll(dir))

	_, err = serverapi.UploadSnapshots(ctx, cli, &si)
	require.NoError(t, err)

	run = runOf(snapshotrun.StateFailed)
	require.NotEmpty(t, run.Result.Error)
	require.Empty(t, run.Result.SnapshotID)
}
