package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/acl"
	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/notification/notifydata"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotrun"
	"github.com/kopia/kopia/snapshot/upload"
)

type recordingController struct{}

func (recordingController) CurrentTaskID() string                         { return "task" }
func (recordingController) OnCancel(context.CancelFunc)                   {}
func (recordingController) ReportCounters(map[string]uitask.CounterValue) {}
func (recordingController) ReportProgressInfo(string)                     {}

// A snapshot that KopiaUI's server takes of a folder, connected to a
// repository server that applies access rules, saves the folder's run record
// in the repository, as "kopia snapshot create" does.
func TestSourceManagerSavesRunRecordThroughRepositoryServer(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	// computers may add their own snapshots, as the ransomware advice says
	for _, e := range []*acl.Entry{
		{User: "*@*", Target: auth.ContentRule, Access: acl.AccessLevelAppend},
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelAppend},
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  "policy",
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelRead},
	} {
		require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
	}

	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	const password = "pass1234"

	srv, err := New(ctx, &Options{
		ConfigFile:      env.ConfigFile(),
		PasswordPersist: passwordpersist.File(),
		Authorizer:      auth.DefaultAuthorizer(),
		Authenticator:   auth.AuthenticateSingleUser("tim@office-pc", password),
		RefreshInterval: time.Minute,
	})
	require.NoError(t, err)

	srv.SetRepository(ctx, env.Repository)
	t.Cleanup(func() { srv.SetRepository(testlogging.ContextForCleanup(t), nil) })

	m := mux.NewRouter()
	srv.SetupControlAPIHandlers(m)

	hs := httptest.NewUnstartedServer(srv.GRPCRouterHandler(m))
	hs.EnableHTTP2 = true
	hs.StartTLS()
	t.Cleanup(hs.Close)

	fp := sha256.Sum256(hs.Certificate().Raw)

	cfg := filepath.Join(t.TempDir(), "client.config")
	require.NoError(t, repo.ConnectAPIServer(ctx, cfg, &repo.APIServerInfo{
		BaseURL:                             hs.URL,
		TrustedServerCertificateFingerprint: hex.EncodeToString(fp[:]),
	}, password, &repo.ConnectOptions{
		Username:       "tim",
		Hostname:       "office-pc",
		CacheDirectory: testutil.TempDirectory(t),
	}))

	client, err := repo.Open(ctx, cfg, password, &repo.Options{})
	require.NoError(t, err)

	t.Cleanup(func() { client.Close(testlogging.ContextForCleanup(t)) })

	dir := testutil.TempDirectory(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o600))

	src := snapshot.SourceInfo{Host: "office-pc", UserName: "tim", Path: dir}

	sm := &sourceManager{
		src:      src,
		rep:      client,
		closed:   make(chan struct{}),
		progress: &upload.CountingUploadProgress{},
	}

	require.NoError(t, sm.snapshotInternal(ctx, recordingController{}, &notifydata.ManifestWithError{}))

	require.NoError(t, env.Repository.Refresh(ctx))

	records, err := snapshotrun.List(ctx, env.Repository)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, src, records[0].Source())
	require.Equal(t, snapshotrun.StateSucceeded, records[0].State)
	require.NotEmpty(t, records[0].Result.SnapshotID)
}
