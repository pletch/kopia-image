package snapshotrun_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotrun"
	"github.com/kopia/kopia/snapshot/upload"
)

var (
	start = time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	end   = start.Add(time.Minute)
	docs  = snapshot.SourceInfo{Host: "pc", UserName: "tim", Path: `C:\Users\tim\Documents`}
)

func manifestWith(ds *fs.DirectorySummary, incomplete string) *snapshot.Manifest {
	newData := int64(100)

	return &snapshot.Manifest{
		Source:           docs,
		IncompleteReason: incomplete,
		RootEntry:        &snapshot.DirEntry{DirSummary: ds},
		NewDataBytes:     &newData,
	}
}

func TestNewResult(t *testing.T) {
	// failed before an upload, as when the folder is gone
	r := snapshotrun.NewResult(start, end, nil, "", errors.New("unable to create local filesystem"))
	require.Equal(t, snapshotrun.StateFailed, r.State())
	require.Equal(t, "unable to create local filesystem", r.Error)
	require.False(t, r.Unchanged)

	// saved
	r = snapshotrun.NewResult(start, end, manifestWith(&fs.DirectorySummary{TotalFileCount: 3, TotalDirCount: 2, TotalFileSize: 30}, ""), "m1", nil)
	require.Equal(t, snapshotrun.StateSucceeded, r.State())
	require.Equal(t, "m1", r.SnapshotID)
	require.Equal(t, int64(3), r.Files)
	require.Equal(t, int64(2), r.Dirs)
	require.Equal(t, int64(30), r.Bytes)
	require.Equal(t, int64(100), *r.NewDataBytes)
	require.False(t, r.Unchanged)

	// not saved because nothing changed
	r = snapshotrun.NewResult(start, end, manifestWith(&fs.DirectorySummary{}, ""), "", nil)
	require.Equal(t, snapshotrun.StateSucceeded, r.State())
	require.True(t, r.Unchanged)

	// canceled
	r = snapshotrun.NewResult(start, end, manifestWith(&fs.DirectorySummary{}, "canceled"), "m2", nil)
	require.Equal(t, snapshotrun.StateStopped, r.State())
	require.Equal(t, "canceled", r.Incomplete)

	// files that could not be read: the first ones are listed
	ds := &fs.DirectorySummary{FatalErrorCount: 30, IgnoredErrorCount: 2}
	for i := range 30 {
		ds.FailedEntries = append(ds.FailedEntries, &fs.EntryWithError{EntryPath: fmt.Sprintf("f%v", i), Error: "access denied"})
	}

	r = snapshotrun.NewResult(start, end, manifestWith(ds, ""), "m3", errors.New("Found 30 fatal error(s)"))
	require.Equal(t, snapshotrun.StateFailed, r.State())
	require.Equal(t, 30, r.FatalErrorCount)
	require.Equal(t, 2, r.IgnoredErrorCount)
	require.Len(t, r.FailedEntries, 20)
	require.Equal(t, snapshotrun.FailedEntry{Path: "f0", Error: "access denied"}, r.FailedEntries[0])

	// fatal errors fail a run even without an error, as through the server
	r = snapshotrun.NewResult(start, end, manifestWith(&fs.DirectorySummary{FatalErrorCount: 1}, ""), "m4", nil)
	require.Equal(t, snapshotrun.StateFailed, r.State())

	// a manifest without a root entry, as a failed upload may return
	r = snapshotrun.NewResult(start, end, &snapshot.Manifest{}, "", errors.New("upload error"))
	require.Equal(t, snapshotrun.StateFailed, r.State())
}

func TestLost(t *testing.T) {
	r := snapshotrun.NewRunning(docs, start, &snapshotrun.Progress{StartTime: start})
	require.False(t, r.Lost(start.Add(snapshotrun.RecordInterval)))
	require.True(t, r.Lost(start.Add(time.Hour)))

	// an ended run is never lost
	require.False(t, snapshotrun.NewEnded(docs, start, &snapshotrun.Result{}).Lost(start.Add(24*time.Hour)))
}

func TestSaveAndList(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, format.FormatVersion3)

	pictures := snapshot.SourceInfo{Host: "pc", UserName: "tim", Path: `C:\Users\tim\Pictures`}
	other := snapshot.SourceInfo{Host: "laptop", UserName: "tim", Path: `C:\Users\tim\Documents`}

	require.NoError(t, repo.WriteSession(ctx, env.Repository, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		for _, r := range []*snapshotrun.Record{
			snapshotrun.NewRunning(docs, start, &snapshotrun.Progress{StartTime: start}),
			snapshotrun.NewRunning(pictures, start, &snapshotrun.Progress{StartTime: start}),
			snapshotrun.NewEnded(other, start, &snapshotrun.Result{Error: "boom"}),
			snapshotrun.NewEnded(docs, end, &snapshotrun.Result{SnapshotID: "m1"}),
		} {
			if err := snapshotrun.Save(ctx, w, r); err != nil {
				return err
			}
		}

		return nil
	}))

	records, err := snapshotrun.List(ctx, env.Repository)
	require.NoError(t, err)
	require.Len(t, records, 3)

	// ordered by host, user and path; each source has its latest record
	require.Equal(t, other, records[0].Source())
	require.Equal(t, snapshotrun.StateFailed, records[0].State)
	require.Equal(t, docs, records[1].Source())
	require.Equal(t, snapshotrun.StateSucceeded, records[1].State)
	require.Equal(t, "m1", records[1].Result.SnapshotID)
	require.Equal(t, pictures, records[2].Source())
	require.Equal(t, snapshotrun.StateRunning, records[2].State)

	entries, err := env.Repository.FindManifests(ctx, snapshotrun.Labels(docs))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestReporter(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, format.FormatVersion3)

	counters := func() upload.Counters { return upload.Counters{TotalHashedFiles: 7} }

	var logged []string

	logf := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	require.NoError(t, repo.WriteSession(ctx, env.Repository, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		r := snapshotrun.Start(ctx, w, docs, counters, logf)

		// the running record is saved at once
		records, err := snapshotrun.List(ctx, w)
		require.NoError(t, err)
		require.Len(t, records, 1)
		require.Equal(t, snapshotrun.StateRunning, records[0].State)
		require.Equal(t, int32(7), records[0].Progress.TotalHashedFiles)
		require.False(t, r.StartTime().IsZero())

		r.Finish(ctx, snapshotrun.NewResult(r.StartTime(), end, nil, "m1", nil))
		// only the first Finish saves
		r.Finish(ctx, snapshotrun.NewResult(r.StartTime(), end, nil, "", errors.New("late")))

		return nil
	}))

	records, err := snapshotrun.List(ctx, env.Repository)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, snapshotrun.StateSucceeded, records[0].State)
	require.Equal(t, "m1", records[0].Result.SnapshotID)
	require.Empty(t, logged)

	// a source that could not be prepared has no record
	none := snapshotrun.Start(ctx, env.RepositoryWriter, snapshot.SourceInfo{}, counters, logf)
	require.Nil(t, none)
	require.True(t, none.StartTime().IsZero())
	none.Finish(ctx, &snapshotrun.Result{})
}
