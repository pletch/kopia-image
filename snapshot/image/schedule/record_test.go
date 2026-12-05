package schedule_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image/schedule"
)

func TestDiskSchedule_occurrences(t *testing.T) {
	plus2 := 2 * time.Hour // the computer's clock is 2 hours ahead of UTC

	// Wednesday 2026-12-02 10:00 UTC is 12:00 on the computer
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	daily := schedule.DiskSchedule{At: "02:00"}
	last, next := daily.Occurrences(now, plus2)
	require.Equal(t, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), last)
	require.Equal(t, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), next)

	weekly := schedule.DiskSchedule{At: "21:30", Days: []string{"Monday", "Friday"}}
	last, next = weekly.Occurrences(now, plus2)
	require.Equal(t, time.Date(2026, 11, 30, 19, 30, 0, 0, time.UTC), last)
	require.Equal(t, time.Date(2026, 12, 4, 19, 30, 0, 0, time.UTC), next)

	// due exactly now is the last time it was due
	last, _ = daily.Occurrences(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), plus2)
	require.Equal(t, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), last)

	for _, bad := range []schedule.DiskSchedule{{At: "2am"}, {At: "02:00", Days: []string{"Someday"}}} {
		last, next = bad.Occurrences(now, 0)
		require.True(t, last.IsZero())
		require.True(t, next.IsZero())
	}
}

func TestRecord_saveListDelete(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	src := snapshot.SourceInfo{Host: "pc", UserName: "system"}
	installed := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	s := &schedule.Settings{
		Disks:       []schedule.DiskSchedule{{Volumes: []string{"C:"}, At: "02:00", Task: schedule.CreateTaskNameFor(0)}},
		InstalledAt: installed,
	}

	r := schedule.NewRecord(src, s, time.Date(2026, 12, 2, 10, 0, 0, 0, time.FixedZone("", 3600)))
	require.Equal(t, 60, r.UTCOffsetMinutes)
	require.NoError(t, schedule.SaveRecord(ctx, env.RepositoryWriter, r))

	// saving again replaces it
	r2 := *r
	r2.Paused = true
	require.False(t, r.Same(&r2))
	require.NoError(t, schedule.SaveRecord(ctx, env.RepositoryWriter, &r2))

	records, err := schedule.ListRecords(ctx, env.RepositoryWriter)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.True(t, records[0].Paused)
	require.True(t, records[0].Same(&r2))

	got, err := schedule.FindRecord(ctx, env.RepositoryWriter, src)
	require.NoError(t, err)
	require.Equal(t, "pc", got.Host)

	require.NoError(t, schedule.DeleteRecord(ctx, env.RepositoryWriter, src))

	got, err = schedule.FindRecord(ctx, env.RepositoryWriter, src)
	require.NoError(t, err)
	require.Nil(t, got)
}
