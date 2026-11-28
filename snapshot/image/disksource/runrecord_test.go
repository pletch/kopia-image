package disksource_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image/disksource"
)

func TestRunRecords(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, format.FormatVersion3)

	now := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	pcA := snapshot.SourceInfo{Host: "pc-a", UserName: "system"}
	pcB := snapshot.SourceInfo{Host: "pc-b", UserName: "system"}

	save := func(r *disksource.RunRecord) {
		t.Helper()
		require.NoError(t, repo.WriteSession(ctx, env.Repository, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
			return disksource.SaveRunRecord(ctx, w, r)
		}))
	}

	save(disksource.NewRunningRecord(pcB, now, &disksource.RunProgress{Volumes: []string{"C:"}, Disk: 1, Disks: 1}, nil))
	save(disksource.NewRunningRecord(pcA, now, &disksource.RunProgress{Volumes: []string{"C:"}}, nil))
	save(disksource.NewEndedRecord(pcA, now.Add(time.Hour), &disksource.RunStatus{Volumes: []string{"C:"}, Error: "unable to image disk 0: boom"}, []string{"ERROR boom"}))

	records, err := disksource.ListRunRecords(ctx, env.Repository)
	require.NoError(t, err)
	require.Len(t, records, 2)

	// each save replaced the host's previous record
	a, b := records[0], records[1]
	require.Equal(t, "pc-a", a.Host)
	require.Equal(t, disksource.RunStateFailed, a.State)
	require.Equal(t, "unable to image disk 0: boom", a.Result.Error)
	require.Equal(t, []string{"ERROR boom"}, a.Log)
	require.Nil(t, a.Progress)
	require.False(t, a.Lost(now.Add(48*time.Hour)))

	require.Equal(t, "pc-b", b.Host)
	require.Equal(t, disksource.RunStateRunning, b.State)
	require.Equal(t, 1, b.Progress.Disks)
	require.False(t, b.Lost(now.Add(disksource.RunRecordInterval)))
	require.True(t, b.Lost(now.Add(time.Hour)))

	entries, err := env.Repository.FindManifests(ctx, disksource.RunRecordLabels("pc-a", "system"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestNewEndedRecordState(t *testing.T) {
	src := snapshot.SourceInfo{Host: "pc", UserName: "system"}
	now := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)

	require.Equal(t, disksource.RunStateSucceeded, disksource.NewEndedRecord(src, now, &disksource.RunStatus{Success: true}, nil).State)
	require.Equal(t, disksource.RunStateStopped, disksource.NewEndedRecord(src, now, &disksource.RunStatus{Stopped: true}, nil).State)
	require.Equal(t, disksource.RunStateFailed, disksource.NewEndedRecord(src, now, &disksource.RunStatus{Error: "x"}, nil).State)
}
