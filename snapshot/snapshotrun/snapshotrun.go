// Package snapshotrun records the runs of folder snapshots in the repository,
// so that other computers and the repository server can see that a computer
// is snapshotting a folder, and how its last snapshot went.
package snapshotrun

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/upload"
)

const (
	// ManifestType is the manifest type of snapshot run records.
	ManifestType = snapshot.SnapshotRunManifestType

	// RecordInterval is how often a running snapshot saves its record.
	RecordInterval = 5 * time.Minute

	// missedUpdates is how many updates a run may miss, to a slow flush or a
	// reconnection, before its record counts as lost.
	missedUpdates = 3

	// maxFailedEntries is how many of the entries that could not be read a
	// record lists.
	maxFailedEntries = 20

	// saveTimeout bounds saving a record, so that a slow or broken
	// connection does not hold up the snapshot.
	saveTimeout = time.Minute
)

// State is the state of a snapshot run in its record.
type State string

// The states of a snapshot run.
const (
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
	StateStopped   State = "stopped"
)

// Progress is how far a running snapshot got.
type Progress struct {
	StartTime time.Time `json:"startTime"`

	upload.Counters
}

// FailedEntry is a file or folder that a snapshot could not read.
type FailedEntry struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// Result is how a snapshot run ended.
type Result struct {
	StartTime time.Time `json:"startTime"`
	EndTime   time.Time `json:"endTime"`

	// SnapshotID is the snapshot saved, empty when none was: the run failed,
	// or nothing changed and the policy keeps no identical snapshots, which
	// Unchanged tells.
	SnapshotID string `json:"snapshotId,omitempty"`
	Unchanged  bool   `json:"unchanged,omitempty"`

	// Incomplete is why the snapshot is incomplete, such as "canceled".
	Incomplete string `json:"incomplete,omitempty"`

	// Error is why the run failed.
	Error string `json:"error,omitempty"`

	Files int64 `json:"files,omitempty"`
	Dirs  int64 `json:"dirs,omitempty"`
	Bytes int64 `json:"bytes,omitempty"`

	FatalErrorCount   int `json:"errors,omitempty"`
	IgnoredErrorCount int `json:"ignoredErrors,omitempty"`

	// FailedEntries are the first entries that could not be read.
	FailedEntries []FailedEntry `json:"failedEntries,omitempty"`

	NewDataBytes  *int64 `json:"newDataBytes,omitempty"`
	UploadedBytes *int64 `json:"uploadedBytes,omitempty"`
}

// Record is what a folder snapshot saves to the repository while it runs and
// when it ends. Each folder of each host and user has one record, which
// every save replaces.
type Record struct {
	Host  string `json:"host"`
	User  string `json:"user"`
	Path  string `json:"path"`
	State State  `json:"state"`

	// UpdatedAt is when the record was saved; while the run is going,
	// LostAfter is when a reader should take it as ended without saying so.
	UpdatedAt time.Time  `json:"updatedAt"`
	LostAfter *time.Time `json:"lostAfter,omitempty"`

	// Progress is set while the run is going, and Result once it ended.
	Progress *Progress `json:"progress,omitempty"`
	Result   *Result   `json:"result,omitempty"`

	// Version is the version of kopia that ran.
	Version string `json:"version,omitempty"`
}

// Source returns the snapshot source of the record.
func (r *Record) Source() snapshot.SourceInfo {
	return snapshot.SourceInfo{Host: r.Host, UserName: r.User, Path: r.Path}
}

// Lost reports whether a record of a going run is older than its updates
// allow at time now.
func (r *Record) Lost(now time.Time) bool {
	return r.State == StateRunning && r.LostAfter != nil && now.After(*r.LostAfter)
}

// NewRunning returns the record of a run that is going.
func NewRunning(src snapshot.SourceInfo, now time.Time, p *Progress) *Record {
	lost := now.Add(missedUpdates * RecordInterval)

	return &Record{
		Host:      src.Host,
		User:      src.UserName,
		Path:      src.Path,
		State:     StateRunning,
		UpdatedAt: now,
		LostAfter: &lost,
		Progress:  p,
		Version:   repo.BuildVersion,
	}
}

// NewEnded returns the record of a run that ended with res.
func NewEnded(src snapshot.SourceInfo, now time.Time, res *Result) *Record {
	return &Record{
		Host:      src.Host,
		User:      src.UserName,
		Path:      src.Path,
		State:     res.State(),
		UpdatedAt: now,
		Result:    res,
		Version:   repo.BuildVersion,
	}
}

// State returns the state a run that ended with r is in.
func (r *Result) State() State {
	switch {
	case r.Error != "" || r.FatalErrorCount > 0:
		return StateFailed
	case r.Incomplete != "":
		return StateStopped
	default:
		return StateSucceeded
	}
}

// NewResult returns the result of a run that started at start and ended
// now with the snapshot man, saved as id or not saved when id is empty, and
// the error runErr. man is nil when the run failed before it had one.
func NewResult(start, now time.Time, man *snapshot.Manifest, id manifest.ID, runErr error) *Result {
	res := &Result{StartTime: start, EndTime: now, SnapshotID: string(id)}

	if runErr != nil {
		res.Error = runErr.Error()
	}

	if man == nil {
		return res
	}

	res.Incomplete = man.IncompleteReason
	res.Unchanged = id == "" && runErr == nil && man.IncompleteReason == ""
	res.NewDataBytes = man.NewDataBytes
	res.UploadedBytes = man.UploadedBytes

	if man.RootEntry != nil && man.RootEntry.DirSummary != nil {
		ds := man.RootEntry.DirSummary
		res.Files = ds.TotalFileCount
		res.Dirs = ds.TotalDirCount
		res.Bytes = ds.TotalFileSize
		res.FatalErrorCount = ds.FatalErrorCount
		res.IgnoredErrorCount = ds.IgnoredErrorCount

		for _, e := range ds.FailedEntries[:min(len(ds.FailedEntries), maxFailedEntries)] {
			res.FailedEntries = append(res.FailedEntries, FailedEntry{Path: e.EntryPath, Error: e.Error})
		}
	}

	return res
}

// Labels returns the manifest labels of the run record of a source. They
// are the labels of the source's snapshots, which repository servers check
// to allow access.
func Labels(src snapshot.SourceInfo) map[string]string {
	return map[string]string{
		manifest.TypeLabelKey:  ManifestType,
		snapshot.HostnameLabel: src.Host,
		snapshot.UsernameLabel: src.UserName,
		snapshot.PathLabel:     src.Path,
	}
}

// Save replaces the run record of the record's source. The caller flushes
// the repository to make it visible to others.
func Save(ctx context.Context, rep repo.RepositoryWriter, r *Record) error {
	_, err := rep.ReplaceManifests(ctx, Labels(r.Source()), r)

	return errors.Wrap(err, "unable to save the snapshot run record")
}

// List returns the run records the repository holds, the latest of each
// source, ordered by host, user and path. A record that cannot be read is
// left out.
func List(ctx context.Context, rep repo.Repository) ([]*Record, error) {
	entries, err := rep.FindManifests(ctx, map[string]string{manifest.TypeLabelKey: ManifestType})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list snapshot run records")
	}

	latest := map[snapshot.SourceInfo]*manifest.EntryMetadata{}

	for _, e := range entries {
		src := snapshot.SourceInfo{Host: e.Labels[snapshot.HostnameLabel], UserName: e.Labels[snapshot.UsernameLabel], Path: e.Labels[snapshot.PathLabel]}
		if prev := latest[src]; prev == nil || e.ModTime.After(prev.ModTime) {
			latest[src] = e
		}
	}

	var records []*Record

	for src, e := range latest {
		var r Record

		if _, err := rep.GetManifest(ctx, e.ID, &r); err != nil {
			if ctx.Err() != nil {
				return nil, errors.Wrap(ctx.Err(), "unable to read snapshot run records")
			}

			continue
		}

		// the labels are what the repository server checked
		r.Host, r.User, r.Path = src.Host, src.UserName, src.Path
		records = append(records, &r)
	}

	slices.SortFunc(records, func(a, b *Record) int {
		return cmp.Or(strings.Compare(a.Host, b.Host), strings.Compare(a.User, b.User), strings.Compare(a.Path, b.Path))
	})

	return records, nil
}

// Reporter saves the record of one snapshot run: when it starts, every
// RecordInterval while it goes, and when it ends. A record that cannot be
// saved is only logged: a repository server that does not allow records
// refuses them, and the snapshot goes on.
type Reporter struct {
	rep      repo.RepositoryWriter
	src      snapshot.SourceInfo
	start    time.Time
	progress func() upload.Counters
	logf     func(string, ...any)

	done chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

// Start saves the record of a run of src that is starting, and saves it again
// with progress every RecordInterval, flushing it so that other connections
// see it. The first record is not flushed: most snapshots end within the
// interval, and the record of their end is flushed with them. A source
// without a path, which could not be prepared, has no record: Start returns
// a nil Reporter, whose methods do nothing.
func Start(ctx context.Context, rep repo.RepositoryWriter, src snapshot.SourceInfo, progress func() upload.Counters, logf func(string, ...any)) *Reporter {
	if src.Path == "" {
		return nil
	}

	r := &Reporter{
		rep:      rep,
		src:      src,
		start:    clock.Now(),
		progress: progress,
		logf:     logf,
		done:     make(chan struct{}),
	}

	r.saveRunning(ctx, false)

	r.wg.Go(func() {
		t := time.NewTicker(RecordInterval)
		defer t.Stop()

		for {
			select {
			case <-r.done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				r.saveRunning(ctx, true)
			}
		}
	})

	return r
}

// StartTime returns when the run started.
func (r *Reporter) StartTime() time.Time {
	if r == nil {
		return time.Time{}
	}

	return r.start
}

func (r *Reporter) saveRunning(ctx context.Context, flush bool) {
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()

	rec := NewRunning(r.src, clock.Now(), &Progress{StartTime: r.start, Counters: r.progress()})

	err := Save(ctx, r.rep, rec)
	if err == nil && flush {
		err = errors.Wrap(r.rep.Flush(ctx), "unable to flush the snapshot run record")
	}

	if err != nil {
		r.logf("unable to save the snapshot run record of %v: %v", r.src, err)
	}
}

// Finish stops the periodic saves and saves the record of the run's end,
// which the caller's flush makes visible. It is safe to call more than once;
// only the first call saves.
func (r *Reporter) Finish(ctx context.Context, res *Result) {
	if r == nil {
		return
	}

	r.once.Do(func() {
		close(r.done)
		r.wg.Wait()

		// the outcome is recorded also when the run was canceled
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		defer cancel()

		if err := Save(ctx, r.rep, NewEnded(r.src, clock.Now(), res)); err != nil {
			r.logf("unable to save the snapshot run record of %v: %v", r.src, err)
		}
	})
}
