package cli

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/zaplogutil"
	"github.com/kopia/kopia/notification"
	"github.com/kopia/kopia/notification/notifydata"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/logging"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image/disksource"
)

const (
	// imageLogTailLines and imageLogTailLineLength bound the log an image
	// run record carries.
	imageLogTailLines      = 100
	imageLogTailLineLength = 500

	// imageRecordTimeout bounds saving a run record: a slow or broken
	// connection must not hold up the run.
	imageRecordTimeout = time.Minute

	// imageRecordReconnectTimeout bounds opening the repository again to
	// save the record of a run whose connection was lost.
	imageRecordReconnectTimeout = 2 * time.Minute
)

// imageLogTail keeps the last lines an image run logs at info level or
// above, for its run record.
type imageLogTail struct {
	mu sync.Mutex
	// +checklocks:mu
	lines []string
	// +checklocks:mu
	partial []byte
}

// loggerFactory returns loggers that write to the tail.
func (t *imageLogTail) loggerFactory(module string) logging.Logger {
	enc := zaplogutil.NewStdConsoleEncoder(zaplogutil.StdConsoleEncoderConfig{
		TimeLayout:   time.RFC3339,
		EmitLogLevel: true,
	})

	return zap.New(zapcore.NewCore(enc, zapcore.AddSync(t), zap.InfoLevel), zap.WithClock(zaplogutil.Clock())).Sugar().Named(module)
}

// Write adds the complete lines in p to the tail.
func (t *imageLogTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.partial = append(t.partial, p...)

	for {
		i := bytes.IndexByte(t.partial, '\n')
		if i < 0 {
			break
		}

		line := strings.TrimRight(string(t.partial[:i]), "\r")
		t.partial = t.partial[i+1:]

		if len(line) > imageLogTailLineLength {
			line = line[:imageLogTailLineLength] + "..."
		}

		t.lines = append(t.lines, line)
		if extra := len(t.lines) - imageLogTailLines; extra > 0 {
			t.lines = slices.Delete(t.lines, 0, extra)
		}
	}

	return len(p), nil
}

// Lines returns the lines kept.
func (t *imageLogTail) Lines() []string {
	if t == nil {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	return slices.Clone(t.lines)
}

// imageRunSource is the host and user an image run's record belongs to.
func imageRunSource(rep repo.Repository) snapshot.SourceInfo {
	co := rep.ClientOptions()

	return snapshot.SourceInfo{Host: co.Hostname, UserName: co.Username}
}

// saveImageRunRecord saves a run record and flushes it, so that others see
// it. Through a repository server that does not allow the record, it fails
// like any other error: the record is only informational.
func saveImageRunRecord(ctx context.Context, rep repo.RepositoryWriter, r *disksource.RunRecord) error {
	ctx, cancel := context.WithTimeout(ctx, imageRecordTimeout)
	defer cancel()

	if err := disksource.SaveRunRecord(ctx, rep, r); err != nil {
		return err //nolint:wrapcheck
	}

	return rep.Flush(ctx) //nolint:wrapcheck
}

// finishRun records the outcome of a run that ended, with status s and
// error runErr, in the repository, and sends a notification of a failure.
// A record that could not be saved because the connection was lost is saved
// over a new one by finishRunWithNewConnection.
func (c *commandImageCreate) finishRun(ctx context.Context, rep repo.RepositoryWriter, s *disksource.RunStatus, runErr error) {
	c.finalStatus, c.finalErr = s, runErr

	// the outcome is recorded also when the run was canceled
	ctx = context.WithoutCancel(ctx)

	c.syncImageScheduleRecord(ctx, rep)

	r := disksource.NewEndedRecord(imageRunSource(rep), clock.Now(), s, c.logTail.Lines())

	if err := saveImageRunRecord(ctx, rep, r); err != nil {
		// a repository server that does not allow run records refuses
		// them every time, so only a lost connection is worth another try
		log(ctx).Debugf("unable to save the image run record: %v", err)

		if repo.IsConnectionLost(err) {
			return
		}
	}

	c.finalDone = true

	c.notifyFailure(ctx, rep)
}

// finishRunWithNewConnection saves the record of a run whose own connection
// lost it, or never opened, and sends the notification of a failure over the
// new connection. runErr is the run's error, for a run that ended before it could
// record its status.
func (c *commandImageCreate) finishRunWithNewConnection(ctx context.Context, runErr error) {
	if c.finalDone {
		return
	}

	if c.finalStatus == nil {
		if runErr == nil {
			return
		}

		c.finalStatus = &disksource.RunStatus{
			Volumes:    c.volumes,
			StartTime:  c.runStart,
			EndTime:    clock.Now(),
			Error:      runErr.Error(),
			Images:     slices.Clone(c.doneImages),
			Repository: c.connectionDigest,
		}
		c.finalErr = runErr
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imageRecordReconnectTimeout)
	defer cancel()

	rep, err := c.svc.openRepository(ctx, true)
	if err != nil {
		log(ctx).Debugf("unable to open the repository to record the image run: %v", err)

		return
	}

	defer rep.Close(ctx) //nolint:errcheck

	if err := repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "cli:image create record"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		c.finishRun(ctx, w, c.finalStatus, c.finalErr)

		return nil
	}); err != nil {
		log(ctx).Debugf("unable to record the image run: %v", err)
	}
}

// notifyFailure sends the repository's notifications of a failed run.
func (c *commandImageCreate) notifyFailure(ctx context.Context, rep repo.Repository) {
	if c.finalErr == nil || !c.svc.enableErrorNotifications() {
		return
	}

	s := c.finalStatus

	notification.Send(ctx, rep, "generic-error", notifydata.NewErrorInfo(
		"disk imaging",
		"kopia image create "+strings.Join(s.Volumes, " "),
		s.StartTime,
		s.EndTime,
		c.finalErr,
	), notification.SeverityError, c.svc.notificationTemplateOptions())
}
