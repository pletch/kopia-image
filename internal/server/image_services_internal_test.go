package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot/image/disksource"
	"github.com/kopia/kopia/snapshot/image/imagecompare"
	"github.com/kopia/kopia/snapshot/image/schedule"
)

// imageComputersAPI summarizes the computers as KopiaUI's server ui does,
// connected to rep.
func imageComputersAPI(t *testing.T, ui *Server, rep repo.Repository) *serverapi.ImageComputersResponse {
	t.Helper()

	v, apiErr := handleImagesComputers(t.Context(), requestContext{
		req: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/images/computers", http.NoBody),
		rep: rep,
		srv: ui,
	})
	require.Nil(t, apiErr)

	resp, ok := v.(*serverapi.ImageComputersResponse)
	require.True(t, ok)

	return resp
}

// imageCompareAPI asks for a comparison as KopiaUI's server ui does,
// connected to rep.
func imageCompareAPI(t *testing.T, ui *Server, rep repo.Repository, req *serverapi.ImageCompareRequest) (*serverapi.ImageCompareJob, *apiError) {
	t.Helper()

	body, err := json.Marshal(req)
	require.NoError(t, err)

	v, apiErr := handleImagesCompare(t.Context(), requestContext{
		req:  httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/images/compare", http.NoBody),
		rep:  rep,
		srv:  ui,
		body: body,
	})
	if apiErr != nil {
		return nil, apiErr
	}

	job, ok := v.(*serverapi.ImageCompareJob)
	require.True(t, ok)

	return job, nil
}

// Through a repository server, the summary of the computers comes from the
// server: each computer's images, run and recorded schedule, with the
// scheduled volumes that no image holds overdue.
func TestImageComputers_throughRepositoryServer(t *testing.T) {
	ctx := testlogging.Context(t)
	s := startListingTestServer(ctx, t)

	pc, _ := s.open(ctx, t, "system", "pc")
	m := createImageThrough(ctx, t, pc, 1)

	now := clock.Now()

	require.NoError(t, repo.WriteSession(ctx, pc, repo.WriteSessionOptions{Purpose: "records"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		r := schedule.NewRecord(m.Source, &schedule.Settings{
			Disks: []schedule.DiskSchedule{
				{Volumes: []string{"d:"}, At: "02:00", Task: schedule.CreateTaskNameFor(0)},
				{Volumes: []string{"E:"}, At: "03:00", Task: schedule.CreateTaskNameFor(1)},
			},
			InstalledAt: now.Add(-72 * time.Hour),
		}, now)
		if err := schedule.SaveRecord(ctx, w, r); err != nil {
			return err
		}

		return disksource.SaveRunRecord(ctx, w, disksource.NewEndedRecord(m.Source, now, &disksource.RunStatus{Volumes: []string{"D:"}, Success: true}, nil))
	}))

	admin, adminUI := s.open(ctx, t, "admin", "server")
	resp := imageComputersAPI(t, adminUI, admin)

	require.Equal(t, "server", resp.LocalHost)
	require.Len(t, resp.Computers, 1)

	c := resp.Computers[0]
	require.Equal(t, "pc", c.Host)
	require.NotNil(t, c.Run)
	require.Equal(t, disksource.RunStateSucceeded, c.Run.State)
	require.NotNil(t, c.Schedule)
	require.True(t, c.Overdue)
	require.Len(t, c.Disks, 2)

	imaged, never := c.Disks[0], c.Disks[1]

	require.NotNil(t, imaged.Source)
	require.Equal(t, []string{"D:"}, imaged.Volumes)
	require.Equal(t, 1, imaged.Images)
	require.Equal(t, m.ID, imaged.LatestImageID)
	require.NotNil(t, imaged.Scheduled)
	require.NotNil(t, imaged.NextDue)
	require.False(t, imaged.Overdue, "imaged just now")

	require.Nil(t, never.Source)
	require.Equal(t, []string{"E:"}, never.Volumes)
	require.True(t, never.Overdue)

	// the server worked it out: KopiaUI's server read no image
	adminUI.imageDetails.mu.Lock()
	require.Empty(t, adminUI.imageDetails.entries)
	adminUI.imageDetails.mu.Unlock()

	// a computer that may not read pc's snapshots does not see it
	other, otherUI := s.open(ctx, t, "system", "other")
	require.Empty(t, imageComputersAPI(t, otherUI, other).Computers)
}

func TestSummarizeComputerSchedule(t *testing.T) {
	// 12:00 UTC; the computer is at UTC
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	at := func(h int) *time.Time {
		v := now.Add(time.Duration(h) * time.Hour)
		return &v
	}

	summary := func(imagedAt *time.Time, rec *schedule.Record, run *serverapi.ImageRun) *serverapi.ImageComputer {
		c := &serverapi.ImageComputer{Schedule: rec, Run: run, Disks: []*serverapi.ImageComputerDisk{{Volumes: []string{"C:"}, LatestImageTime: imagedAt}}}
		summarizeComputerSchedule(c, now)

		return c
	}

	rec := func(at string) *schedule.Record {
		return &schedule.Record{Disks: []schedule.DiskSchedule{{Volumes: []string{"C:"}, At: at}}, InstalledAt: now.Add(-30 * 24 * time.Hour)}
	}

	// due at 02:00, imaged at 02:05: fine
	require.False(t, summary(at(-10), rec("02:00"), nil).Overdue)

	// due at 02:00, last imaged yesterday: overdue
	c := summary(at(-34), rec("02:00"), nil)
	require.True(t, c.Overdue)
	require.Equal(t, time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC), *c.Disks[0].LastDue)

	// due at 10:00, two hours ago: still within the grace, yesterday's counts
	require.False(t, summary(at(-25), rec("10:00"), nil).Overdue)

	// paused: never overdue
	paused := rec("02:00")
	paused.Paused = true
	require.False(t, summary(at(-34), paused, nil).Overdue)

	// installed after it was due
	fresh := rec("02:00")
	fresh.InstalledAt = now.Add(-time.Hour)
	require.False(t, summary(at(-34), fresh, nil).Overdue)

	// a run imaging the disk now
	running := &serverapi.ImageRun{}
	running.State = disksource.RunStateRunning
	running.Progress = &disksource.RunProgress{Volumes: []string{"c:"}}
	require.False(t, summary(at(-34), rec("02:00"), running).Overdue)

	// a run imaging another disk does not count
	running.Progress.Volumes = []string{"D:"}
	require.True(t, summary(at(-34), rec("02:00"), running).Overdue)
}

// Through a repository server, the server compares the images, once for
// all of its clients, which can read both images.
func TestImageCompare_throughRepositoryServer(t *testing.T) {
	ctx := testlogging.Context(t)
	s := startListingTestServer(ctx, t)

	pc, pcUI := s.open(ctx, t, "system", "pc")
	older := createImageThrough(ctx, t, pc, 1)
	newer := createImageThrough(ctx, t, pc, 2)

	admin, adminUI := s.open(ctx, t, "admin", "server")

	// newer first: the server puts them in order
	req := &serverapi.ImageCompareRequest{Older: newer.ID, Newer: older.ID, Sample: 10}

	job, apiErr := imageCompareAPI(t, adminUI, admin, req)
	require.Nil(t, apiErr)
	require.Equal(t, serverapi.ImageCompareNone, job.State)

	req.Start = true

	require.Eventually(t, func() bool {
		job, apiErr = imageCompareAPI(t, adminUI, admin, req)
		require.Nil(t, apiErr)
		require.NotEqual(t, serverapi.ImageCompareFailed, job.State, job.Error)

		return job.State == serverapi.ImageCompareDone
	}, 30*time.Second, 20*time.Millisecond)

	require.Equal(t, older.ID, job.Older)
	require.Equal(t, newer.ID, job.Newer)
	require.NotNil(t, job.Result)
	require.Len(t, job.Result.Volumes, 1)
	require.Positive(t, job.Result.Volumes[0].NewChunks)

	// the client's own server compared nothing
	adminUI.imageCompares.mu.Lock()
	require.Empty(t, adminUI.imageCompares.jobs)
	adminUI.imageCompares.mu.Unlock()

	// another client gets the same comparison without starting it
	again, apiErr := imageCompareAPI(t, pcUI, pc, &serverapi.ImageCompareRequest{Older: older.ID, Newer: newer.ID, Sample: 10})
	require.Nil(t, apiErr)
	require.Equal(t, serverapi.ImageCompareDone, again.State)
	require.Equal(t, job.Result.Seed, again.Result.Seed)

	// a computer that may not read the images cannot compare them
	other, otherUI := s.open(ctx, t, "system", "other")
	_, apiErr = imageCompareAPI(t, otherUI, other, req)
	require.NotNil(t, apiErr)

	// images of different disks, or the same image twice
	_, apiErr = imageCompareAPI(t, adminUI, admin, &serverapi.ImageCompareRequest{Older: older.ID, Newer: older.ID})
	require.NotNil(t, apiErr)
}

// A comparison worked out is kept across server restarts.
func TestImageCompareJobs_survivesRestart(t *testing.T) {
	ctx := testlogging.Context(t)
	file := t.TempDir() + "/compares.json"

	finished := clock.Now()
	key := imageCompareKey(&serverapi.ImageCompareRequest{Older: "a", Newer: "b", Sample: 5})

	var first imageCompareJobs

	first.setFile(func() string { return file })
	first.mu.Lock()
	first.loadLocked(ctx)
	first.jobs[key] = &serverapi.ImageCompareJob{Older: "a", Newer: "b", Sample: 5, State: serverapi.ImageCompareDone, FinishedAt: &finished, Result: &imagecompare.Result{Seed: 7}}
	first.mu.Unlock()
	first.save(ctx)

	var second imageCompareJobs

	second.setFile(func() string { return file })

	j := second.get(ctx, key)
	require.NotNil(t, j)
	require.Equal(t, serverapi.ImageCompareDone, j.State)
	require.Equal(t, uint64(7), j.Result.Seed)
}
