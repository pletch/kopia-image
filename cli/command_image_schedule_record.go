package cli

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot/image/disksource"
	"github.com/kopia/kopia/snapshot/image/recoverymedia"
	"github.com/kopia/kopia/snapshot/image/schedule"
)

// The image schedule of a computer is recorded in the repository
// (schedule.Record), so that every computer and the repository server can
// tell when its images are due. Installing, pausing, resuming and removing
// the schedule update the record; each image run also saves it when it
// differs, which records schedules installed by an older kopia.

// saveImageScheduleRecord saves the record of the schedule settings s to
// rep, unless it records the same already. The record has the times Task
// Scheduler runs the tasks at, which differ from s when a task was changed
// in Task Scheduler: the repository server tells from it when images are
// overdue. The caller flushes.
func saveImageScheduleRecord(ctx context.Context, rep repo.RepositoryWriter, s *schedule.Settings) error {
	if drifts := imageTaskDrifts(ctx, s.TaskFolderOrDefault(), s); len(drifts) > 0 {
		s = s.WithTaskTimes(drifts)
	}

	r := schedule.NewRecord(imageRunSource(rep), s, clock.Now())

	old, err := schedule.FindRecord(ctx, rep, imageRunSource(rep))
	if err != nil {
		return err //nolint:wrapcheck
	}

	if r.Same(old) {
		return nil
	}

	return schedule.SaveRecord(ctx, rep, r) //nolint:wrapcheck
}

// imageTaskDrifts returns the schedules of s whose tasks, in the Task
// Scheduler folder, run at other times than s says. A task that cannot be
// read is left out, as are all of them where tasks cannot be scheduled.
func imageTaskDrifts(ctx context.Context, folder string, s *schedule.Settings) []schedule.Drift {
	return s.Drifts(func(name string) (schedule.TaskTimes, error) {
		return schedule.QueryTaskTimes(ctx, schedule.TaskPath(folder, name))
	})
}

// syncImageScheduleRecord saves, at the end of an image run, the record of
// the schedule installed in the state folder of statePath, if it schedules
// images to the repository the run wrote to.
func (c *commandImageCreate) syncImageScheduleRecord(ctx context.Context, rep repo.RepositoryWriter) {
	statePath := c.statePath
	if statePath == "" {
		p, err := disksource.DefaultStatePath()
		if err != nil {
			return
		}

		statePath = p
	}

	s, err := schedule.ReadSettings(schedule.SettingsPath(filepath.Dir(statePath)))
	if err != nil || s.ConnectionDigest == "" || s.ConnectionDigest != c.connectionDigest {
		return
	}

	if err := saveImageScheduleRecord(ctx, rep, s); err != nil {
		log(ctx).Debugf("unable to record the image schedule: %v", err)
	}
}

// updateImageScheduleRecord updates the schedule record over the scheduled
// tasks' own repository connection: saves the record of s, or deletes it when
// s is nil. The commands that change the schedule do not otherwise open the
// repository; failing only leaves the record as it was, which the next image
// run corrects.
func updateImageScheduleRecord(ctx context.Context, loc *imageScheduleLocation, s *schedule.Settings, out *textOutput) {
	if err := writeImageScheduleRecord(ctx, loc, s); err != nil {
		out.printStderr("Unable to record the image schedule in the repository, where other computers see it: %v\n", err)
	}
}

func writeImageScheduleRecord(ctx context.Context, loc *imageScheduleLocation, s *schedule.Settings) (err error) {
	cfg := loc.configFile()

	if _, err := os.Stat(cfg); err != nil {
		return errors.Wrap(err, "the scheduled tasks' repository connection is missing")
	}

	if s != nil {
		if lc, err := repo.LoadConfigFromFile(cfg); err == nil && s.ConnectionDigest != "" && recoverymedia.ConnectionDigest(lc) != s.ConnectionDigest {
			return errors.New("the scheduled tasks write to another repository")
		}
	}

	password, err := passwordpersist.MachineFile().GetPassword(ctx, cfg)
	if err != nil {
		return errors.Wrap(err, "unable to read the scheduled tasks' repository password")
	}

	ctx, cancel := context.WithTimeout(ctx, imageRecordReconnectTimeout)
	defer cancel()

	rep, err := repo.Open(ctx, cfg, password, &repo.Options{})
	if err != nil {
		return errors.Wrap(err, "unable to open the repository")
	}

	defer func() {
		err = stderrors.Join(err, rep.Close(ctx))
	}()

	return repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "cli:image schedule record"}, func(ctx context.Context, w repo.RepositoryWriter) error { //nolint:wrapcheck
		if s == nil {
			return schedule.DeleteRecord(ctx, w, imageRunSource(w))
		}

		return saveImageScheduleRecord(ctx, w, s)
	})
}
