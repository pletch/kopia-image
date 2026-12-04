package server

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
	"github.com/kopia/kopia/snapshot/image/disksource"
	"github.com/kopia/kopia/snapshot/image/recoverymedia"
	"github.com/kopia/kopia/snapshot/image/schedule"
)

// ImageHost is kopia image on the computer the server runs on: the
// scheduled image tasks, and the files where image runs and recovery media
// builds record their outcome. The server only reads these and starts the
// scheduled image task, which runs as SYSTEM; it never images disks itself,
// since that needs an administrator.
type ImageHost interface {
	// QueryTask returns a scheduled task's status, an error wrapping
	// schedule.ErrTaskNotFound if it is not installed, or
	// schedule.ErrNotSupported where tasks cannot be scheduled.
	QueryTask(ctx context.Context, name string) (schedule.TaskStatus, error)

	// RunTask starts a scheduled task now.
	RunTask(ctx context.Context, name string) error

	// StateDir is the folder, readable by every user, where image runs,
	// schedule installs and recovery media builds record what they did.
	StateDir() (string, error)

	// Disks lists the disks that hold a volume with a drive letter, which
	// are the disks the schedule can image.
	Disks() ([]disksource.LocalDisk, error)
}

// windowsImageHost is the ImageHost of Windows Task Scheduler and the image
// state folders under ProgramData. Elsewhere its methods return
// schedule.ErrNotSupported or disksource.ErrNotSupported.
type windowsImageHost struct{}

func (windowsImageHost) QueryTask(ctx context.Context, name string) (schedule.TaskStatus, error) {
	props, err := schedule.Query(ctx, name)
	if err != nil {
		return schedule.TaskStatus{}, err //nolint:wrapcheck
	}

	return schedule.StatusFromProperties(props), nil
}

func (windowsImageHost) RunTask(ctx context.Context, name string) error {
	return schedule.Run(ctx, name) //nolint:wrapcheck
}

func (windowsImageHost) StateDir() (string, error) {
	return schedule.StateDir() //nolint:wrapcheck
}

func (windowsImageHost) Disks() ([]disksource.LocalDisk, error) {
	return disksource.LocalDisks() //nolint:wrapcheck
}

func imageHostOf(rc requestContext) ImageHost {
	if h := rc.srv.getOptions().ImageHost; h != nil {
		return h
	}

	return windowsImageHost{}
}

// handleImagesList lists the image snapshots of the repository's host, or of
// every host with ?all=1.
func handleImagesList(ctx context.Context, rc requestContext) (any, *apiError) {
	mans, err := image.ListSnapshots(ctx, rc.rep)
	if err != nil {
		return nil, internalServerError(err)
	}

	co := rc.rep.ClientOptions()

	rc.srv.imageDetailsCache().keepOnly(mans)

	if rc.queryParam("all") == "" {
		mans = slices.DeleteFunc(mans, func(m *snapshot.Manifest) bool { return m.Source.Host != co.Hostname })
	}

	slices.SortFunc(mans, func(a, b *snapshot.Manifest) int {
		if s := strings.Compare(a.Source.String(), b.Source.String()); s != 0 {
			return s
		}

		return b.StartTime.ToTime().Compare(a.StartTime.ToTime())
	})

	resp := &serverapi.ImagesResponse{
		Images:        []*serverapi.ImageSnapshot{},
		LocalHost:     co.Hostname,
		LocalUsername: co.Username,
	}

	for _, m := range mans {
		resp.Images = append(resp.Images, convertImageSnapshot(ctx, rc, m))
	}

	addImageSpace(rc, mans, resp) //nolint:contextcheck // the space is calculated in the background, beyond the request

	return resp, nil
}

// addImageSpace adds the repository space of each listed source's images,
// as far as it is calculated; a source's images are always listed together.
func addImageSpace(rc requestContext, mans []*snapshot.Manifest, resp *serverapi.ImagesResponse) {
	bySource := map[snapshot.SourceInfo][]*snapshot.Manifest{}

	var order []snapshot.SourceInfo

	for _, m := range mans {
		if _, ok := bySource[m.Source]; !ok {
			order = append(order, m.Source)
		}

		bySource[m.Source] = append(bySource[m.Source], m)
	}

	exclusive := map[manifest.ID]int64{}

	rc.srv.imageSpaceCache().setFile(func() string { return imageSpaceFilePath(rc) })

	for _, src := range order {
		s := &serverapi.ImageSourceSpace{Source: src}

		switch e := rc.srv.imageSpaceCache().get(rc.srv.rootContext(), rc.rep, src, bySource[src]); {
		case e == nil:
			s.Pending = true
		case e.err != nil:
			s.Error = e.err.Error()
		default:
			stored := e.space.StoredBytes
			s.StoredBytes = &stored

			maps.Copy(exclusive, e.space.ExclusiveBytes)
		}

		resp.Space = append(resp.Space, s)
	}

	for _, img := range resp.Images {
		if v, ok := exclusive[img.ID]; ok {
			img.ExclusiveBytes = &v
		}
	}
}

// imageSpaceFilePath is where the server saves the space of the images: the
// repository's cache directory, or "" when it has none.
func imageSpaceFilePath(rc requestContext) string {
	cfg := rc.srv.getOptions().ConfigFile
	if cfg == "" {
		return ""
	}

	opt, err := repo.GetCachingOptions(rc.req.Context(), cfg)
	if err != nil || opt.CacheDirectory == "" {
		return ""
	}

	return filepath.Join(opt.CacheDirectory, imageSpaceFileName)
}

func convertImageSnapshot(ctx context.Context, rc requestContext, m *snapshot.Manifest) *serverapi.ImageSnapshot {
	img := &serverapi.ImageSnapshot{
		ID:          m.ID,
		Source:      m.Source,
		Description: m.Description,
		StartTime:   m.StartTime,
		EndTime:     m.EndTime,
		Pins:        append([]string{}, m.Pins...),
		RootID:      m.RootObjectID().String(),
		Volumes:     []serverapi.ImageVolume{},
	}

	if m.RootEntry != nil && m.RootEntry.DirSummary != nil {
		img.Size = m.RootEntry.DirSummary.TotalFileSize
	}

	l, md, err := rc.srv.imageDetailsCache().get(ctx, rc.rep, m)

	// the disk map is an extra; the image is listed without it
	if l != nil {
		img.DiskSize = l.DiskSize

		for _, p := range l.Partitions {
			img.Partitions = append(img.Partitions, serverapi.ImagePartition{
				Number:   p.Number,
				Name:     p.Name,
				TypeGUID: p.TypeGUID,
				Length:   p.Length,
			})
		}
	}

	if err != nil {
		img.MetadataError = err.Error()
		return img
	}

	img.DiskGUID = md.DiskGUID
	img.Totals = md.Totals()
	img.NewDataBytes = md.NewDataBytes
	img.UploadedBytes = md.UploadedBytes
	img.Drivers = md.Drivers

	for i := range md.Volumes {
		v := &md.Volumes[i]

		img.Volumes = append(img.Volumes, serverapi.ImageVolume{
			EntryName:       v.EntryName,
			PartitionNumber: v.PartitionNumber,
			Kind:            v.Kind,
			Size:            v.Size,
			FreeBytes:       v.FreeBytes,
			ExcludedBytes:   image.ExcludedBytes(v.Excluded),
		})
	}

	return img
}

// imageCreateTaskPaths returns the tasks that create images: one for each
// schedule recorded in the state folder, or the single one kopia has always
// had.
func imageCreateTaskPaths(host ImageHost) []string {
	var s *schedule.Settings

	if dir, err := host.StateDir(); err == nil {
		s, _ = schedule.ReadSettings(schedule.SettingsPath(dir))
	}

	var out []string

	for _, name := range s.CreateTaskNames() {
		out = append(out, schedule.TaskPath(schedule.DefaultTaskFolder, name))
	}

	return out
}

// handleImagesStatus reports the scheduled image tasks, the last image run
// and the last recovery media built on the server's computer. A part that
// cannot be read is reported in the response, not as a failed request, so
// that the rest still shows.
func handleImagesStatus(ctx context.Context, rc requestContext) (any, *apiError) {
	host := imageHostOf(rc)
	resp := &serverapi.ImageStatusResponse{Supported: true, Tasks: []*serverapi.ImageTask{}, KopiaVersion: repo.BuildVersion}

	stateDir, stateErr := host.StateDir()
	if stateErr == nil {
		readImageState(rc, stateDir, resp)
	}

	for _, name := range append(resp.Schedule.CreateTaskNames(), schedule.CheckTaskName) {
		t := &serverapi.ImageTask{Name: schedule.TaskPath(schedule.DefaultTaskFolder, name)}

		ts, err := host.QueryTask(ctx, t.Name)

		switch {
		case errors.Is(err, schedule.ErrNotSupported):
			return &serverapi.ImageStatusResponse{Tasks: []*serverapi.ImageTask{}}, nil
		case errors.Is(err, schedule.ErrTaskNotFound):
			// Task Scheduler hides the tasks of SYSTEM from other accounts as
			// if they did not exist; the settings tell that they do
			t.Scheduled = scheduleHasTask(resp.Schedule, name)
			t.StatusHidden = t.Scheduled
		case err != nil:
			t.Error = err.Error()
		default:
			t.Scheduled = true
			t.TaskStatus = ts
		}

		resp.Tasks = append(resp.Tasks, t)
	}

	if stateErr != nil {
		resp.LastRunError = stateErr.Error()
		return resp, nil
	}

	return resp, nil
}

// readImageState fills in what the state folder records: the last run, the
// recovery media, the schedule and the run in progress. The run and the
// progress of another repository's images are left out.
func readImageState(rc requestContext, stateDir string, resp *serverapi.ImageStatusResponse) {
	// the repository this server serves, to tell its runs and schedule
	// from those of another repository on the same computer
	thisRepo := ""
	if lc, err := repo.LoadConfigFromFile(rc.srv.getOptions().ConfigFile); err == nil {
		thisRepo = recoverymedia.ConnectionDigest(lc)
	}

	resp.LastRun, resp.LastRunError = readImageStatusFile(disksource.StatusPathIn(stateDir), disksource.ReadRunStatus)
	resp.RecoveryMedia, resp.RecoveryMediaError = readImageStatusFile(filepath.Join(stateDir, recoverymedia.RecordFileName), readRecoveryMedia)
	resp.Schedule, resp.ScheduleError = readImageStatusFile(schedule.SettingsPath(stateDir), schedule.ReadSettings)
	resp.LastRequest, _ = readImageStatusFile(schedule.RequestPath(stateDir), schedule.ReadRequest)

	if resp.Schedule != nil && resp.Schedule.ConnectionDigest != "" && thisRepo != "" {
		same := resp.Schedule.ConnectionDigest == thisRepo
		resp.ScheduleForThisRepository = &same
	}

	// the last run of another repository's images is not this one's
	if r := resp.LastRun; r != nil && runOfOtherRepository(r.Repository, thisRepo, resp.ScheduleForThisRepository) {
		resp.LastRun = nil
	}

	// the last run checked the media it found; media built since replaces it
	if r := resp.LastRun; r != nil && resp.RecoveryMedia != nil && resp.RecoveryMedia.BuiltAt.After(r.EndTime) {
		r.RecoveryMedia = nil
	}

	// images are created by another process: once a run ends, read the
	// repository again, so that the images, the drivers they store and
	// their sizes show without waiting for the next periodic refresh
	if r := resp.LastRun; r != nil && !r.EndTime.IsZero() && !rc.srv.refreshedSince(r.EndTime) {
		rc.srv.Refresh()
	}

	// a file not updated for a minute belongs to a run that ended without
	// removing it
	if p, _ := readImageStatusFile(disksource.ProgressPathIn(stateDir), disksource.ReadRunProgress); p != nil && clock.Now().Sub(p.UpdatedAt) < imageProgressStale &&
		!runOfOtherRepository(p.Repository, thisRepo, resp.ScheduleForThisRepository) {
		resp.Progress = p
	}
}

// runOfOtherRepository reports whether an image run, whose status or
// progress names the repository runRepo, wrote to another repository than
// thisRepo. A run recorded before runs named their repository belongs to
// the schedule's.
func runOfOtherRepository(runRepo, thisRepo string, scheduleForThisRepository *bool) bool {
	if runRepo != "" && thisRepo != "" {
		return runRepo != thisRepo
	}

	return scheduleForThisRepository != nil && !*scheduleForThisRepository
}

// scheduleHasTask reports whether the schedule settings include a task:
// the image task always, the weekly check unless it was turned off.
func scheduleHasTask(s *schedule.Settings, name string) bool {
	if s == nil {
		return false
	}

	return name != schedule.CheckTaskName || (s.CheckDay != "" && s.CheckDay != "none")
}

// scheduleInstalled reports whether "kopia image schedule install" recorded
// settings, which "remove" deletes.
func scheduleInstalled(host ImageHost) bool {
	dir, err := host.StateDir()
	if err != nil {
		return false
	}

	_, err = os.Stat(schedule.SettingsPath(dir)) //nolint:gosec // dir is the image state folder, not request input

	return err == nil
}

// handleImagesDrivers lists the drivers that the images of each computer
// store, which recovery media needs to restore it.
func handleImagesDrivers(ctx context.Context, rc requestContext) (any, *apiError) {
	inv, err := image.DriverInventory(ctx, rc.rep)
	if err != nil {
		return nil, internalServerError(err)
	}

	if inv == nil {
		inv = []image.HostDrivers{}
	}

	return &serverapi.ImageDriversResponse{Hosts: inv}, nil
}

// handleImagesRuns lists the image run records of every computer that the
// server's connection may read; through a repository server, its access
// rules decide which, as for snapshots.
func handleImagesRuns(ctx context.Context, rc requestContext) (any, *apiError) {
	records, err := disksource.ListRunRecords(ctx, rc.rep)
	if err != nil {
		return nil, internalServerError(err)
	}

	co := rc.rep.ClientOptions()
	now := clock.Now()

	resp := &serverapi.ImageRunsResponse{
		Runs:          []*serverapi.ImageRun{},
		LocalHost:     co.Hostname,
		LocalUsername: co.Username,
		ServerTime:    now,
	}

	for _, r := range records {
		resp.Runs = append(resp.Runs, &serverapi.ImageRun{RunRecord: *r, Lost: r.Lost(now)})
	}

	return resp, nil
}

// handleImagesDisks lists the disks of the server's computer that the image
// schedule can image.
func handleImagesDisks(_ context.Context, rc requestContext) (any, *apiError) {
	disks, err := imageHostOf(rc).Disks()

	switch {
	case errors.Is(err, disksource.ErrNotSupported):
		return &serverapi.ImageDisksResponse{Disks: []disksource.LocalDisk{}}, nil
	case err != nil:
		return nil, internalServerError(err)
	}

	return &serverapi.ImageDisksResponse{Supported: true, Disks: disks}, nil
}

func readRecoveryMedia(path string) (*serverapi.ImageRecoveryMedia, error) {
	r, err := recoverymedia.ReadRecord(path)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	return &serverapi.ImageRecoveryMedia{
		BuiltAt:          r.BuiltAt,
		KopiaVersion:     r.KopiaVersion,
		Target:           r.Target,
		PasswordEmbedded: r.PasswordEmbedded,
		BuiltOn:          r.BuiltOn,
		Drivers:          r.Drivers,
	}, nil
}

// readImageStatusFile reads a file that an image run, a schedule install or
// a recovery media build writes. A file that does not exist yet is not an
// error.
func readImageStatusFile[T any](path string, read func(string) (*T, error)) (v *T, errorMessage string) {
	v, err := read(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err.Error()
	}

	return v, ""
}

// handleImagesScheduleRun starts the scheduled image tasks, which create
// images as SYSTEM one after another, the way "kopia image schedule run"
// does. When Task
// Scheduler refuses the server's account, it fails with ACCESS_DENIED, so
// that KopiaUI can run "kopia image schedule run" as administrator instead,
// after the UAC prompt.
func handleImagesScheduleRun(ctx context.Context, rc requestContext) (any, *apiError) {
	host := imageHostOf(rc)
	names := imageCreateTaskPaths(host)
	name := names[0]

	var err error

	for _, n := range names {
		if _, err = host.QueryTask(ctx, n); err == nil {
			err = host.RunTask(ctx, n)
		}

		if err != nil {
			break
		}
	}

	// a task hidden from the server's account can be started as administrator
	if errors.Is(err, schedule.ErrTaskNotFound) && scheduleInstalled(host) {
		err = schedule.ErrAccessDenied
	}

	switch {
	case err == nil:
		return &serverapi.RunImageTaskResponse{Task: name}, nil
	case errors.Is(err, schedule.ErrNotSupported):
		return nil, requestError(serverapi.ErrorMalformedRequest, "image tasks can only be scheduled on Windows")
	case errors.Is(err, schedule.ErrTaskNotFound):
		return nil, notFoundError("the image task is not scheduled; set it up with 'kopia image schedule install' as administrator")
	case errors.Is(err, schedule.ErrAccessDenied):
		return nil, &apiError{http.StatusForbidden, serverapi.ErrorAccessDenied, "starting the image task needs administrator rights"}
	default:
		return nil, internalServerError(err)
	}
}

// imageProgressStale is how old a progress file may be before its run counts
// as ended: a run updates it every disksource.ProgressInterval.
const imageProgressStale = 30 * disksource.ProgressInterval
