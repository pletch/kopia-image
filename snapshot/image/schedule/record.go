package schedule

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
)

// RecordManifestType is the manifest type of image schedule records.
const RecordManifestType = snapshot.ImageScheduleManifestType

// Record is the image schedule of a computer, saved in the repository so
// that every computer and the repository server can tell when its images
// are due: Task Scheduler keeps the schedule on the computer alone. Each
// host and user has one record, which each save replaces.
type Record struct {
	Host string `json:"host"`
	User string `json:"user"`

	// Disks are the schedules of the disks, each run by its own task.
	Disks  []DiskSchedule `json:"disks"`
	Paused bool           `json:"paused,omitempty"`
	Wake   bool           `json:"wake,omitempty"`

	// UTCOffsetMinutes is the offset of the computer's time zone, in which
	// the times of day of Disks are, when the record was saved.
	UTCOffsetMinutes int `json:"utcOffsetMinutes"`

	InstalledAt  time.Time `json:"installedAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	KopiaVersion string    `json:"kopiaVersion,omitempty"`
}

// NewRecord returns the record of the schedule s of a host and user at time
// now, in the computer's time zone.
func NewRecord(src snapshot.SourceInfo, s *Settings, now time.Time) *Record {
	_, offset := now.Zone()

	return &Record{
		Host:             src.Host,
		User:             src.UserName,
		Disks:            s.Schedules(),
		Paused:           s.Paused,
		Wake:             s.Wake,
		UTCOffsetMinutes: offset / int(time.Minute/time.Second),
		InstalledAt:      s.InstalledAt,
		UpdatedAt:        now,
		KopiaVersion:     repo.BuildVersion,
	}
}

// Same reports whether r and o record the same schedule, apart from when
// they were saved.
func (r *Record) Same(o *Record) bool {
	if r == nil || o == nil {
		return r == o
	}

	return r.Host == o.Host && r.User == o.User && r.Paused == o.Paused && r.Wake == o.Wake &&
		r.UTCOffsetMinutes == o.UTCOffsetMinutes && r.InstalledAt.Equal(o.InstalledAt) &&
		slices.EqualFunc(r.Disks, o.Disks, func(x, y DiskSchedule) bool {
			return x.At == y.At && x.Task == y.Task && slices.Equal(x.Volumes, y.Volumes) && slices.Equal(x.Days, y.Days)
		})
}

// RecordLabels returns the manifest labels of the schedule record of a host
// and user. They carry the same host and user labels as snapshots, which
// repository servers check to allow access.
func RecordLabels(host, user string) map[string]string {
	return map[string]string{
		manifest.TypeLabelKey:  RecordManifestType,
		snapshot.HostnameLabel: host,
		snapshot.UsernameLabel: user,
	}
}

// SaveRecord replaces the schedule record of the record's host and user. The
// caller flushes the repository to make it visible to others.
func SaveRecord(ctx context.Context, rep repo.RepositoryWriter, r *Record) error {
	_, err := rep.ReplaceManifests(ctx, RecordLabels(r.Host, r.User), r)

	return errors.Wrap(err, "unable to save the image schedule record")
}

// DeleteRecord deletes the schedule record of a host and user: the computer
// no longer creates images on a schedule.
func DeleteRecord(ctx context.Context, rep repo.RepositoryWriter, src snapshot.SourceInfo) error {
	entries, err := rep.FindManifests(ctx, RecordLabels(src.Host, src.UserName))
	if err != nil {
		return errors.Wrap(err, "unable to find the image schedule record")
	}

	for _, e := range entries {
		if err := rep.DeleteManifest(ctx, e.ID); err != nil {
			return errors.Wrap(err, "unable to delete the image schedule record")
		}
	}

	return nil
}

// FindRecord returns the schedule record of a host and user, nil if it has
// none.
func FindRecord(ctx context.Context, rep repo.Repository, src snapshot.SourceInfo) (*Record, error) {
	records, err := listRecords(ctx, rep, RecordLabels(src.Host, src.UserName))
	if err != nil || len(records) == 0 {
		return nil, err
	}

	return records[0], nil
}

// ListRecords returns the schedule records the repository holds, the latest
// of each host and user, ordered by host and user. A record that cannot be
// read is left out.
func ListRecords(ctx context.Context, rep repo.Repository) ([]*Record, error) {
	return listRecords(ctx, rep, map[string]string{manifest.TypeLabelKey: RecordManifestType})
}

func listRecords(ctx context.Context, rep repo.Repository, labels map[string]string) ([]*Record, error) {
	entries, err := rep.FindManifests(ctx, labels)
	if err != nil {
		return nil, errors.Wrap(err, "unable to list image schedule records")
	}

	type hostUser struct{ host, user string }

	latest := map[hostUser]*manifest.EntryMetadata{}

	for _, e := range entries {
		k := hostUser{e.Labels[snapshot.HostnameLabel], e.Labels[snapshot.UsernameLabel]}
		if prev := latest[k]; prev == nil || e.ModTime.After(prev.ModTime) {
			latest[k] = e
		}
	}

	var records []*Record

	for _, e := range latest {
		var r Record

		if _, err := rep.GetManifest(ctx, e.ID, &r); err != nil {
			if ctx.Err() != nil {
				return nil, errors.Wrap(ctx.Err(), "unable to read image schedule records")
			}

			continue
		}

		// the labels are what the repository server checked
		r.Host, r.User = e.Labels[snapshot.HostnameLabel], e.Labels[snapshot.UsernameLabel]
		records = append(records, &r)
	}

	slices.SortFunc(records, func(a, b *Record) int {
		return cmp.Or(strings.Compare(a.Host, b.Host), strings.Compare(a.User, b.User))
	})

	return records, nil
}

// Occurrences returns when the schedule d of a computer whose time zone is
// offset from UTC was last due at or before now, and when it is next due
// after now; zero times when its time of day or days cannot be parsed. A
// schedule without days is due every day.
func (d DiskSchedule) Occurrences(now time.Time, offset time.Duration) (last, next time.Time) {
	at, err := time.Parse("15:04", d.At)
	if err != nil {
		return time.Time{}, time.Time{}
	}

	days := map[time.Weekday]bool{}

	for _, name := range d.Days {
		w, ok := weekdayNamed(name)
		if !ok {
			return time.Time{}, time.Time{}
		}

		days[w] = true
	}

	zone := time.FixedZone("", int(offset/time.Second))
	local := now.In(zone)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, zone)

	const week = 7

	for i := -week; i <= week; i++ {
		day := midnight.AddDate(0, 0, i)
		if len(days) > 0 && !days[day.Weekday()] {
			continue
		}

		t := day.Add(time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute)

		if !t.After(now) {
			last = t
		} else if next.IsZero() {
			next = t
		}
	}

	return last.UTC(), next.UTC()
}

func weekdayNamed(name string) (time.Weekday, bool) {
	for w := time.Sunday; w <= time.Saturday; w++ {
		if strings.EqualFold(w.String(), name) || strings.EqualFold(w.String()[:3], name) {
			return w, true
		}
	}

	return 0, false
}
