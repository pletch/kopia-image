package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/logging"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot/image"
	"github.com/kopia/kopia/snapshot/image/disksource"
)

func TestImageLogTail(t *testing.T) {
	tail := &imageLogTail{}
	ctx := logging.WithAdditionalLogger(t.Context(), tail.loggerFactory)

	l := logging.Module("test")(ctx)
	l.Debugf("not kept")
	l.Infof("first")
	l.Warnf("second")
	l.Errorf("%v", strings.Repeat("x", 2*imageLogTailLineLength))

	lines := tail.Lines()
	require.Len(t, lines, 3)
	require.Contains(t, lines[0], "first")
	require.Contains(t, lines[1], "WARN")
	require.Contains(t, lines[1], "second")
	require.Contains(t, lines[2], "ERROR")
	require.Less(t, len(lines[2]), imageLogTailLineLength+10)

	for i := range 2 * imageLogTailLines {
		l.Infof("line %v", i)
	}

	lines = tail.Lines()
	require.Len(t, lines, imageLogTailLines)
	require.Contains(t, lines[len(lines)-1], fmt.Sprintf("line %v", 2*imageLogTailLines-1))

	// a line written in parts is kept once complete
	_, _ = tail.Write([]byte("par"))
	require.NotContains(t, tail.Lines()[imageLogTailLines-1], "par")
	_, _ = tail.Write([]byte("tial\r\n"))
	require.Equal(t, "partial", tail.Lines()[imageLogTailLines-1])

	var none *imageLogTail
	require.Nil(t, none.Lines())
}

func TestImageRunMonitorRecords(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, format.FormatVersion3)

	_, cancel := context.WithCancel(ctx)
	defer cancel()

	var progress image.Progress

	m := startImageRunMonitor(ctx, t.TempDir(), "digest", clock.Now(), []string{"C:"}, 1, &progress, func() int64 { return 42 }, cancel)
	m.setDisk(1, 0)
	m.startRecords(ctx, env.RepositoryWriter, func() []string { return []string{"INFO started"} })

	// the first record is saved at once, and flushed for other connections
	other := env.MustConnectOpenAnother(t)

	require.Eventually(t, func() bool {
		require.NoError(t, other.Refresh(ctx))

		records, err := disksource.ListRunRecords(ctx, other)
		require.NoError(t, err)

		return len(records) == 1 && records[0].State == disksource.RunStateRunning && records[0].Progress.UploadedBytes == 42
	}, 10*time.Second, 50*time.Millisecond)

	m.close(ctx)

	c := &commandImageCreate{svc: noNotificationsServices{}, logTail: &imageLogTail{}}
	c.finishRun(ctx, env.RepositoryWriter, &disksource.RunStatus{Volumes: []string{"C:"}, Error: "boom"}, errors.New("boom"))
	require.True(t, c.finalDone)

	records, err := disksource.ListRunRecords(ctx, env.RepositoryWriter)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, disksource.RunStateFailed, records[0].State)
	require.Equal(t, "boom", records[0].Result.Error)

	// recorded already: no new connection is opened
	c.finishRunWithNewConnection(ctx, errors.New("boom"))
}

func TestImageFinishRunFailedSave(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, format.FormatVersion3)

	status := &disksource.RunStatus{Volumes: []string{"C:"}, Success: true}

	// a lost connection leaves the record to a new connection
	c := &commandImageCreate{svc: noNotificationsServices{}}
	c.finishRun(ctx, failingManifestsWriter{env.RepositoryWriter, errors.Wrap(repo.ErrServerUnreachable, "unable to establish session")}, status, nil)
	require.False(t, c.finalDone)
	require.Equal(t, status, c.finalStatus)

	// a server that refuses the record would refuse it again
	c = &commandImageCreate{svc: noNotificationsServices{}}
	c.finishRun(ctx, failingManifestsWriter{env.RepositoryWriter, errors.New("access denied")}, status, nil)
	require.True(t, c.finalDone)

	// a run that never recorded its status and did not fail has nothing to record
	c = &commandImageCreate{svc: noNotificationsServices{}}
	c.finishRunWithNewConnection(ctx, nil)
	require.Nil(t, c.finalStatus)
}

// noNotificationsServices are the services of a run that sends no
// notifications; it has no others.
type noNotificationsServices struct{ appServices }

func (noNotificationsServices) enableErrorNotifications() bool { return false }

// failingManifestsWriter fails to save manifests with err.
type failingManifestsWriter struct {
	repo.RepositoryWriter

	err error
}

func (w failingManifestsWriter) ReplaceManifests(context.Context, map[string]string, any) (manifest.ID, error) {
	return "", w.err
}
