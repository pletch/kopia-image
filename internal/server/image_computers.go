package server

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
	"github.com/kopia/kopia/snapshot/image/disksource"
	"github.com/kopia/kopia/snapshot/image/schedule"
)

const (
	// imageDueGrace is how long after its scheduled time an image may still
	// be missing before it is overdue: the task may wait for the computer
	// to wake or for a run before it, and retries after a failure.
	imageDueGrace = 3 * time.Hour

	// imageEarlyStart is how much earlier than its scheduled time an image
	// may have started and still count for it, as when the computer's
	// clock or time zone shifted.
	imageEarlyStart = time.Hour
)

// buildImageComputers works out the summary of the computers that create the
// images of rep at time now, from what readable allows reading (all of it
// when nil): their images, run records and schedule records. The latest
// image of each disk is described from the image listing, which the server
// keeps.
func buildImageComputers(ctx context.Context, srv imageListingHost, rep repo.Repository, readable func(labels map[string]string) bool, now time.Time) (*serverapi.ImageComputersResponse, error) {
	mans, err := image.ListSnapshotsWhere(ctx, rep, readable)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	runs, err := disksource.ListRunRecords(ctx, rep)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	schedules, err := schedule.ListRecords(ctx, rep)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	resp := &serverapi.ImageComputersResponse{Computers: []*serverapi.ImageComputer{}, ServerTime: now}

	for _, r := range runs {
		if readable == nil || readable(disksource.RunRecordLabels(r.Host, r.User)) {
			computerOf(resp, r.Host, r.User).Run = &serverapi.ImageRun{RunRecord: *r, Lost: r.Lost(now)}
		}
	}

	for _, r := range schedules {
		if readable == nil || readable(schedule.RecordLabels(r.Host, r.User)) {
			computerOf(resp, r.Host, r.User).Schedule = r
		}
	}

	latest, counts := latestImages(mans)
	listing := listImages(ctx, srv, rep, latest, nil)

	for _, m := range latest {
		c := computerOf(resp, m.Source.Host, m.Source.UserName)
		c.Disks = append(c.Disks, imagedDisk(m, counts[m.Source], listing.Images[m.ID]))
	}

	for _, c := range resp.Computers {
		summarizeComputerSchedule(c, now)

		slices.SortFunc(c.Disks, func(a, b *serverapi.ImageComputerDisk) int {
			return strings.Compare(strings.Join(a.Volumes, ","), strings.Join(b.Volumes, ","))
		})
	}

	slices.SortFunc(resp.Computers, func(a, b *serverapi.ImageComputer) int {
		if c := strings.Compare(strings.ToLower(a.Host), strings.ToLower(b.Host)); c != 0 {
			return c
		}

		return strings.Compare(a.User, b.User)
	})

	return resp, nil
}

// computerOf returns the summary of the computer host and user in resp,
// added if it is not there yet. Host names are compared without case, as
// Windows does.
func computerOf(resp *serverapi.ImageComputersResponse, host, user string) *serverapi.ImageComputer {
	for _, c := range resp.Computers {
		if strings.EqualFold(c.Host, host) && c.User == user {
			return c
		}
	}

	c := &serverapi.ImageComputer{Host: host, User: user, Disks: []*serverapi.ImageComputerDisk{}}
	resp.Computers = append(resp.Computers, c)

	return c
}

// latestImages returns the latest of the images of each disk, and how many
// images each disk has.
func latestImages(mans []*snapshot.Manifest) ([]*snapshot.Manifest, map[snapshot.SourceInfo]int) {
	latest := map[snapshot.SourceInfo]*snapshot.Manifest{}
	counts := map[snapshot.SourceInfo]int{}

	var out []*snapshot.Manifest

	for _, m := range mans {
		counts[m.Source]++

		if prev := latest[m.Source]; prev == nil || m.StartTime.After(prev.StartTime) {
			latest[m.Source] = m
		}
	}

	for _, m := range latest {
		out = append(out, m)
	}

	return out, counts
}

// imagedDisk is the summary of a disk whose latest image is m, described by
// li, of count images.
func imagedDisk(m *snapshot.Manifest, count int, li *listedImage) *serverapi.ImageComputerDisk {
	src := m.Source
	t := m.StartTime.ToTime()
	d := &serverapi.ImageComputerDisk{
		Source:          &src,
		Volumes:         []string{},
		Images:          count,
		LatestImageID:   m.ID,
		LatestImageTime: &t,
		LatestBytesRead: m.ImageBytesRead,
		Description:     m.Description,
	}

	if li != nil && li.Metadata != nil {
		for i := range li.Metadata.Volumes {
			if l := volumeEntryLetter(li.Metadata.Volumes[i].EntryName); l != "" {
				d.Volumes = append(d.Volumes, l)
			}
		}
	}

	return d
}

// summarizeComputerSchedule matches the disk schedules of c to its disks, by
// the volumes of their latest images, adds the scheduled volumes no image
// holds, and works out which images are overdue at time now.
func summarizeComputerSchedule(c *serverapi.ImageComputer, now time.Time) {
	if c.Schedule == nil {
		return
	}

	offset := time.Duration(c.Schedule.UTCOffsetMinutes) * time.Minute

	for i := range c.Schedule.Disks {
		ds := c.Schedule.Disks[i]

		var matched []*serverapi.ImageComputerDisk

		for _, d := range c.Disks {
			if d.Scheduled == nil && sharesVolume(d.Volumes, ds.Volumes) {
				matched = append(matched, d)
			}
		}

		if len(matched) == 0 {
			d := &serverapi.ImageComputerDisk{Volumes: normalizedVolumes(ds.Volumes)}
			c.Disks = append(c.Disks, d)
			matched = append(matched, d)
		}

		// the time it was due that the grace has passed for
		lastDue, _ := ds.Occurrences(now.Add(-imageDueGrace), offset)
		_, nextDue := ds.Occurrences(now, offset)

		for _, d := range matched {
			d.Scheduled = &ds

			if !nextDue.IsZero() {
				d.NextDue = &nextDue
			}

			if lastDue.IsZero() || c.Schedule.Paused {
				continue
			}

			d.LastDue = &lastDue
			d.Overdue = isImageOverdue(c, d, lastDue, now)
			c.Overdue = c.Overdue || d.Overdue
		}
	}
}

// isImageOverdue reports whether disk d of c has no image for the time
// lastDue: none started since, none is being created, and the schedule was
// installed before.
func isImageOverdue(c *serverapi.ImageComputer, d *serverapi.ImageComputerDisk, lastDue, now time.Time) bool {
	if c.Schedule.InstalledAt.After(lastDue) {
		return false
	}

	if d.LatestImageTime != nil && !d.LatestImageTime.Before(lastDue.Add(-imageEarlyStart)) {
		return false
	}

	// a run going images the disks of its volumes
	if r := c.Run; r != nil && r.State == disksource.RunStateRunning && !r.RunRecord.Lost(now) {
		var volumes []string
		if r.Progress != nil {
			volumes = r.Progress.Volumes
		}

		if len(volumes) == 0 || sharesVolume(d.Volumes, volumes) {
			return false
		}
	}

	return true
}

// volumeEntryPattern matches the entry name of a volume image, such as
// "p3-C.img" for partition 3 holding drive C.
var volumeEntryPattern = regexp.MustCompile(`^p\d+-([A-Za-z])(?:\.img)?$`)

// volumeEntryLetter returns the drive letter of a volume image's entry name,
// such as "C:", or "" for a volume without one.
func volumeEntryLetter(entryName string) string {
	m := volumeEntryPattern.FindStringSubmatch(entryName)
	if m == nil {
		return ""
	}

	return strings.ToUpper(m[1]) + ":"
}

// normalizedVolumes returns volumes as drive letters such as "C:", where they
// are ones; a volume mounted in a folder stays as it is.
func normalizedVolumes(volumes []string) []string {
	out := make([]string, 0, len(volumes))

	for _, v := range volumes {
		t := strings.TrimRight(strings.TrimSpace(v), `\/`)
		if len(t) == 1 || (len(t) == 2 && t[1] == ':') {
			t = strings.ToUpper(t[:1]) + ":"
		}

		out = append(out, t)
	}

	return out
}

// sharesVolume reports whether two lists of volumes have one in common.
func sharesVolume(a, b []string) bool {
	nb := normalizedVolumes(b)

	for _, v := range normalizedVolumes(a) {
		if slices.ContainsFunc(nb, func(w string) bool { return strings.EqualFold(v, w) }) {
			return true
		}
	}

	return false
}
