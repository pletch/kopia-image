package disksource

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

const (
	// RunRecordManifestType is the manifest type of image run records.
	RunRecordManifestType = snapshot.ImageRunManifestType

	// RunRecordInterval is how often a running "kopia image create" saves
	// its record to the repository.
	RunRecordInterval = 5 * time.Minute

	// runRecordMissedUpdates is how many updates a run may miss, to a slow
	// flush or a reconnection, before its record counts as lost.
	runRecordMissedUpdates = 3
)

// RunState is the state of an image run in its record.
type RunState string

// The states of an image run.
const (
	RunStateRunning   RunState = "running"
	RunStateSucceeded RunState = "succeeded"
	RunStateFailed    RunState = "failed"
	RunStateStopped   RunState = "stopped"
)

// RunRecord is what "kopia image create" saves to the repository while it
// runs and when it ends, so that other computers and the repository server
// can see that a computer is imaging, and why its last run failed. Each
// host and user has one record, which every save replaces.
type RunRecord struct {
	Host  string   `json:"host"`
	User  string   `json:"user"`
	State RunState `json:"state"`

	// UpdatedAt is when the record was saved; while the run is going,
	// LostAfter is when a reader should take it as ended without saying
	// so, as when the computer lost power or its connection.
	UpdatedAt time.Time  `json:"updatedAt"`
	LostAfter *time.Time `json:"lostAfter,omitempty"`

	// Progress is set while the run is going, and Result once it ended.
	Progress *RunProgress `json:"progress,omitempty"`
	Result   *RunStatus   `json:"result,omitempty"`

	// Log is the end of the run's log, warnings and errors included.
	Log []string `json:"log,omitempty"`

	// Version is the version of kopia that ran.
	Version string `json:"version,omitempty"`
}

// Lost reports whether a record of a going run is older than its updates
// allow at time now.
func (r *RunRecord) Lost(now time.Time) bool {
	return r.State == RunStateRunning && r.LostAfter != nil && now.After(*r.LostAfter)
}

// NewRunningRecord returns the record of a run that is going.
func NewRunningRecord(src snapshot.SourceInfo, now time.Time, p *RunProgress, log []string) *RunRecord {
	lost := now.Add(runRecordMissedUpdates * RunRecordInterval)

	return &RunRecord{
		Host:      src.Host,
		User:      src.UserName,
		State:     RunStateRunning,
		UpdatedAt: now,
		LostAfter: &lost,
		Progress:  p,
		Log:       log,
		Version:   repo.BuildVersion,
	}
}

// NewEndedRecord returns the record of a run that ended with status s.
func NewEndedRecord(src snapshot.SourceInfo, now time.Time, s *RunStatus, log []string) *RunRecord {
	state := RunStateFailed

	switch {
	case s.Stopped:
		state = RunStateStopped
	case s.Success:
		state = RunStateSucceeded
	}

	return &RunRecord{
		Host:      src.Host,
		User:      src.UserName,
		State:     state,
		UpdatedAt: now,
		Result:    s,
		Log:       log,
		Version:   repo.BuildVersion,
	}
}

// RunRecordLabels returns the manifest labels of the run record of a host
// and user. They carry the same host and user labels as snapshots, which
// repository servers check to allow access.
func RunRecordLabels(host, user string) map[string]string {
	return map[string]string{
		manifest.TypeLabelKey:  RunRecordManifestType,
		snapshot.HostnameLabel: host,
		snapshot.UsernameLabel: user,
	}
}

// SaveRunRecord replaces the run record of the record's host and user. The
// caller flushes the repository to make it visible to others.
func SaveRunRecord(ctx context.Context, rep repo.RepositoryWriter, r *RunRecord) error {
	_, err := rep.ReplaceManifests(ctx, RunRecordLabels(r.Host, r.User), r)

	return errors.Wrap(err, "unable to save the image run record")
}

// ListRunRecords returns the run records the repository holds, the latest
// of each host and user, ordered by host and user. A record that cannot be
// read is left out.
func ListRunRecords(ctx context.Context, rep repo.Repository) ([]*RunRecord, error) {
	entries, err := rep.FindManifests(ctx, map[string]string{manifest.TypeLabelKey: RunRecordManifestType})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list image run records")
	}

	type hostUser struct{ host, user string }

	latest := map[hostUser]*manifest.EntryMetadata{}

	for _, e := range entries {
		k := hostUser{e.Labels[snapshot.HostnameLabel], e.Labels[snapshot.UsernameLabel]}
		if prev := latest[k]; prev == nil || e.ModTime.After(prev.ModTime) {
			latest[k] = e
		}
	}

	var records []*RunRecord

	for _, e := range latest {
		var r RunRecord

		if _, err := rep.GetManifest(ctx, e.ID, &r); err != nil {
			if ctx.Err() != nil {
				return nil, errors.Wrap(ctx.Err(), "unable to read image run records")
			}

			continue
		}

		// the labels are what the repository server checked
		r.Host, r.User = e.Labels[snapshot.HostnameLabel], e.Labels[snapshot.UsernameLabel]
		records = append(records, &r)
	}

	slices.SortFunc(records, func(a, b *RunRecord) int {
		return cmp.Or(strings.Compare(a.Host, b.Host), strings.Compare(a.User, b.User))
	})

	return records, nil
}
