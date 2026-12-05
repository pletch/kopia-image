package serverapi

import (
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
	"github.com/kopia/kopia/snapshot/image/disksource"
	"github.com/kopia/kopia/snapshot/image/imagecompare"
	"github.com/kopia/kopia/snapshot/image/schedule"
	"github.com/kopia/kopia/snapshot/snapshotrun"
)

// ImagesResponse lists image snapshots, newest first within each source.
type ImagesResponse struct {
	Images        []*ImageSnapshot `json:"images"`
	LocalHost     string           `json:"localHost"`
	LocalUsername string           `json:"localUsername"`

	// Space is the repository space of the images of each source listed.
	Space []*ImageSourceSpace `json:"space"`
}

// ImageSourceSpace is the repository space that the images of one source
// (disk) take. The server calculates it in the background: until it is
// done, Pending is set and StoredBytes is nil.
type ImageSourceSpace struct {
	Source snapshot.SourceInfo `json:"source"`

	// StoredBytes is the size, as stored, of the contents the images use,
	// each counted once.
	StoredBytes *int64 `json:"storedBytes,omitempty"`

	Pending bool   `json:"pending,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ImageSnapshot is a disk image snapshot with the statistics of the run
// that created it.
type ImageSnapshot struct {
	ID          manifest.ID         `json:"id"`
	Source      snapshot.SourceInfo `json:"source"`
	Description string              `json:"description"`
	StartTime   fs.UTCTimestamp     `json:"startTime"`
	EndTime     fs.UTCTimestamp     `json:"endTime"`
	Pins        []string            `json:"pins"`

	// RootID is the snapshot root, for browsing and mounting the image.
	RootID string `json:"rootID"`

	// Size is the size of the image's volumes as stored, before zeroed
	// chunks are left out.
	Size int64 `json:"size"`

	DiskGUID string        `json:"diskGuid,omitempty"`
	Volumes  []ImageVolume `json:"volumes"`

	// DiskSize and Partitions describe the imaged disk, including the
	// partitions that are not imaged; they are empty when its layout.json
	// cannot be read.
	DiskSize   int64            `json:"diskSize,omitempty"`
	Partitions []ImagePartition `json:"partitions,omitempty"`

	image.Totals

	// NewDataBytes is the new data the image stored before compression,
	// UploadedBytes after; each is nil when not recorded.
	NewDataBytes  *int64 `json:"newDataBytes,omitempty"`
	UploadedBytes *int64 `json:"uploadedBytes,omitempty"`

	// Drivers are the drivers of the imaged computer stored with the image.
	Drivers []image.Driver `json:"drivers,omitempty"`

	// ExclusiveBytes is the stored size of the contents that no other image
	// of the source uses: about what deleting the image frees, once
	// maintenance removes unused contents. It is nil until calculated.
	ExclusiveBytes *int64 `json:"exclusiveBytes,omitempty"`

	// MetadataError says why the image's statistics and volumes are
	// missing: its image.json could not be read.
	MetadataError string `json:"metadataError,omitempty"`
}

// ImageVolume is a partition saved in an image.
type ImageVolume struct {
	EntryName       string           `json:"entryName"`
	PartitionNumber int              `json:"partitionNumber"`
	Kind            image.VolumeKind `json:"kind"`
	Size            int64            `json:"size"`
	FreeBytes       int64            `json:"freeBytes,omitempty"`

	// ExcludedBytes is the size of the files read as zeros because the
	// programs using them recreate them, such as kopia's caches.
	ExcludedBytes int64 `json:"excludedBytes,omitempty"`
}

// ImageFilesResponse lists a folder of an image snapshot.
type ImageFilesResponse struct {
	// Path is the folder, from the snapshot root, with "/" between names.
	Path    string           `json:"path"`
	Entries []ImageFileEntry `json:"entries"`

	// Truncated is set when the folder has more entries than are listed.
	Truncated bool `json:"truncated,omitempty"`
}

// ImageFileEntry is a file or folder of an image snapshot.
type ImageFileEntry struct {
	Name    string    `json:"name"`
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
}

// ImagePartition is a GPT partition of an imaged disk.
type ImagePartition struct {
	Number   int    `json:"number"`
	Name     string `json:"name,omitempty"`
	TypeGUID string `json:"typeGuid"`
	Length   int64  `json:"length"`
}

// ImageStatusResponse describes kopia image on the computer the server runs
// on: its scheduled tasks, its last image run and its last recovery media.
type ImageStatusResponse struct {
	// Supported is false where kopia image cannot schedule runs, i.e. on
	// computers other than Windows; the other fields are then empty.
	Supported bool `json:"supported"`

	Tasks []*ImageTask `json:"tasks"`

	// LastRun is nil when no image run has completed yet.
	LastRun      *disksource.RunStatus `json:"lastRun,omitempty"`
	LastRunError string                `json:"lastRunError,omitempty"`

	// RecoveryMedia is nil when no recovery media was built.
	RecoveryMedia      *ImageRecoveryMedia `json:"recoveryMedia,omitempty"`
	RecoveryMediaError string              `json:"recoveryMediaError,omitempty"`

	// Schedule holds the settings the image tasks were installed with; nil
	// when they are not installed, or were installed by a kopia that did not
	// record them.
	Schedule      *schedule.Settings `json:"schedule,omitempty"`
	ScheduleError string             `json:"scheduleError,omitempty"`

	// ScheduleForThisRepository tells whether the tasks write to the
	// server's repository; nil when that is not known.
	ScheduleForThisRepository *bool `json:"scheduleForThisRepository,omitempty"`

	// KopiaVersion is the server's version; when the tasks run an older copy
	// of kopia, Schedule.KopiaVersion differs.
	KopiaVersion string `json:"kopiaVersion"`

	// Progress is the progress of the image run in progress, if any.
	Progress *disksource.RunProgress `json:"progress,omitempty"`

	// LastRequest is the outcome of the last image command KopiaUI ran as
	// administrator without a window, such as creating an image now.
	LastRequest *schedule.Request `json:"lastRequest,omitempty"`
}

// ImageDisksResponse lists the disks of the server's computer that the image
// schedule can image.
type ImageDisksResponse struct {
	// Supported is false on computers other than Windows; Disks is then empty.
	Supported bool                   `json:"supported"`
	Disks     []disksource.LocalDisk `json:"disks"`
}

// ImageTask is a scheduled image task.
type ImageTask struct {
	// Name is the task's full name, e.g. `\Kopia\Image create`.
	Name string `json:"name"`

	// Scheduled is false when the task is not installed.
	Scheduled bool `json:"scheduled"`

	// StatusHidden is set when the task is installed but Task Scheduler does
	// not show it to the server's account, which happens to tasks of SYSTEM
	// installed before kopia let every user read them; the status fields are
	// then empty until the schedule is installed again.
	StatusHidden bool `json:"statusHidden,omitempty"`

	schedule.TaskStatus

	// Error says why the task's status could not be read.
	Error string `json:"error,omitempty"`
}

// ImageRecoveryMedia describes the last recovery media built. Whether it
// still matches the computer is in the last run's RecoveryMedia findings.
type ImageRecoveryMedia struct {
	BuiltAt          time.Time `json:"builtAt"`
	KopiaVersion     string    `json:"kopiaVersion"`
	Target           string    `json:"target"`
	PasswordEmbedded bool      `json:"passwordEmbedded,omitempty"`

	// BuiltOn is the computer that built media registered for this one.
	BuiltOn string `json:"builtOn,omitempty"`

	// Drivers are the drivers the media holds, or null when not recorded.
	Drivers []image.Driver `json:"drivers"`
}

// ImageDriversResponse is the driver inventory: the drivers stored with the
// newest image of each computer that stores them.
type ImageDriversResponse struct {
	Hosts []image.HostDrivers `json:"hosts"`
}

// ImageRunsResponse lists the image run records that the server's
// connection to the repository may read: the run going or the last run of
// each computer and user, ordered by host and user.
type ImageRunsResponse struct {
	Runs          []*ImageRun `json:"runs"`
	LocalHost     string      `json:"localHost"`
	LocalUsername string      `json:"localUsername"`

	// ServerTime is when the server listed the runs, to tell how old their
	// records are without trusting the browser's clock.
	ServerTime time.Time `json:"serverTime"`
}

// ImageRun is the record of an image run.
type ImageRun struct {
	disksource.RunRecord

	// Lost is set for a run that stopped saving its record while going, as
	// when the computer lost power or its connection to the repository.
	Lost bool `json:"lost,omitempty"`
}

// SnapshotRunsResponse lists the folder snapshot run records that the
// server's connection to the repository may read: the run going or the last
// run of each folder, ordered by host, user and path.
type SnapshotRunsResponse struct {
	Runs          []*SnapshotRun `json:"runs"`
	LocalHost     string         `json:"localHost"`
	LocalUsername string         `json:"localUsername"`

	// ServerTime is when the server listed the runs.
	ServerTime time.Time `json:"serverTime"`
}

// SnapshotRun is the record of a folder snapshot run.
type SnapshotRun struct {
	snapshotrun.Record

	// Lost is set for a run that stopped saving its record while going.
	Lost bool `json:"lost,omitempty"`
}

// RunImageTaskResponse is the response of starting the scheduled image task.
type RunImageTaskResponse struct {
	// Task is the full name of the task started.
	Task string `json:"task"`
}

// ImageComputersResponse summarizes, for each computer whose images, image
// runs or image schedule the server's connection may read, when its disks
// were last imaged and whether an image is overdue. Through a repository
// server that works it out, every client gets the same summary.
type ImageComputersResponse struct {
	Computers     []*ImageComputer `json:"computers"`
	LocalHost     string           `json:"localHost"`
	LocalUsername string           `json:"localUsername"`

	// ServerTime is when the summary was worked out, by the clock of the
	// server that worked it out.
	ServerTime time.Time `json:"serverTime"`
}

// ImageComputer is the summary of the images of one computer and user.
type ImageComputer struct {
	Host string `json:"host"`
	User string `json:"user"`

	// Run is the image run going or the last one, nil when none is recorded.
	Run *ImageRun `json:"run,omitempty"`

	// Schedule is the image schedule the computer recorded, nil when it has
	// none or did not record it.
	Schedule *schedule.Record `json:"schedule,omitempty"`

	// Disks are the computer's imaged disks, then the scheduled volumes
	// that no image holds yet.
	Disks []*ImageComputerDisk `json:"disks"`

	// Overdue is set when an image of one of Disks is overdue.
	Overdue bool `json:"overdue,omitempty"`
}

// ImageComputerDisk is the summary of the images of one disk.
type ImageComputerDisk struct {
	// Source is the disk's image source; nil for scheduled volumes that no
	// image holds yet.
	Source *snapshot.SourceInfo `json:"source,omitempty"`

	// Volumes are the drive letters of the volumes of the latest image, or
	// the scheduled volumes.
	Volumes []string `json:"volumes"`

	Images          int                    `json:"images"`
	LatestImageID   manifest.ID            `json:"latestImageId,omitempty"`
	LatestImageTime *time.Time             `json:"latestImageTime,omitempty"`
	LatestBytesRead *int64                 `json:"latestBytesRead,omitempty"`
	Description     string                 `json:"description,omitempty"`
	Scheduled       *schedule.DiskSchedule `json:"scheduled,omitempty"`

	// LastDue is when the schedule last wanted an image, as far as it
	// matters for Overdue, and NextDue when it next does.
	LastDue *time.Time `json:"lastDue,omitempty"`
	NextDue *time.Time `json:"nextDue,omitempty"`

	// Overdue is set when no image was created for LastDue.
	Overdue bool `json:"overdue,omitempty"`
}

// ImageCompareRequest asks for the comparison of two images of a disk, which
// the server works out in the background: it returns the comparison as far
// as it got.
type ImageCompareRequest struct {
	Older manifest.ID `json:"older"`
	Newer manifest.ID `json:"newer"`

	// Sample is the number of new chunks compared, 0 for the default.
	Sample int `json:"sample,omitempty"`

	// Files attributes the changes of NTFS volumes to folders.
	Files bool `json:"files,omitempty"`

	// Start starts the comparison if it has not been worked out; without
	// it, a comparison not worked out has the state "none".
	Start bool `json:"start,omitempty"`
}

// Image comparison states.
const (
	ImageCompareNone    = "none"
	ImageCompareQueued  = "queued"
	ImageCompareRunning = "running"
	ImageCompareDone    = "done"
	ImageCompareFailed  = "failed"
)

// ImageCompareJob is the comparison of two images, as far as it got.
type ImageCompareJob struct {
	Older  manifest.ID `json:"older"`
	Newer  manifest.ID `json:"newer"`
	Sample int         `json:"sample"`
	Files  bool        `json:"files"`

	State string `json:"state"`

	// Volume and Stage tell what a running comparison does, and Done of
	// Total how far that got.
	Volume string `json:"volume,omitempty"`
	Stage  string `json:"stage,omitempty"`
	Done   int64  `json:"done,omitempty"`
	Total  int64  `json:"total,omitempty"`

	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`

	Error  string               `json:"error,omitempty"`
	Result *imagecompare.Result `json:"result,omitempty"`
}
