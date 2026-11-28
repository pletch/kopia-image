package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/acl"
	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image/disksource"
)

func TestImagesRuns(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	now := clock.Now()
	going := disksource.NewRunningRecord(snapshot.SourceInfo{Host: "pc-a", UserName: "system"}, now,
		&disksource.RunProgress{Volumes: []string{"C:"}, Disk: 1, Disks: 1}, []string{"INFO imaging"})
	lost := disksource.NewRunningRecord(snapshot.SourceInfo{Host: "pc-b", UserName: "system"}, now.Add(-time.Hour), &disksource.RunProgress{}, nil)
	failed := disksource.NewEndedRecord(snapshot.SourceInfo{Host: "pc-c", UserName: "system"}, now,
		&disksource.RunStatus{Volumes: []string{"C:"}, Error: "unable to image disk 0: boom"}, []string{"ERROR boom"})

	for _, r := range []*disksource.RunRecord{going, lost, failed} {
		require.NoError(t, disksource.SaveRunRecord(ctx, env.RepositoryWriter, r))
	}

	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	cli := startImageServer(t, env, &fakeImageHost{dir: testutil.TempDirectory(t)})

	resp, err := serverapi.ImageRuns(ctx, cli)
	require.NoError(t, err)
	require.Equal(t, env.Repository.ClientOptions().Hostname, resp.LocalHost)
	require.False(t, resp.ServerTime.IsZero())
	require.Len(t, resp.Runs, 3)

	a, b, c := resp.Runs[0], resp.Runs[1], resp.Runs[2]
	require.Equal(t, "pc-a", a.Host)
	require.Equal(t, disksource.RunStateRunning, a.State)
	require.False(t, a.Lost)
	require.Equal(t, []string{"INFO imaging"}, a.Log)

	require.Equal(t, "pc-b", b.Host)
	require.True(t, b.Lost)

	require.Equal(t, "pc-c", c.Host)
	require.Equal(t, disksource.RunStateFailed, c.State)
	require.Equal(t, "unable to image disk 0: boom", c.Result.Error)
	require.False(t, c.Lost)
}

func TestImagesRuns_noRecords(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	cli := startImageServer(t, env, &fakeImageHost{dir: testutil.TempDirectory(t)})

	resp, err := serverapi.ImageRuns(ctx, cli)
	require.NoError(t, err)
	require.NotNil(t, resp.Runs)
	require.Empty(t, resp.Runs)
}

// Through a repository server with ACLs, a computer that may only add its own
// snapshots replaces its own run record, an account that reads every
// computer's snapshots reads every record, and other computers read none.
func TestImageRunRecords_throughAPIServerWithACLs(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	for _, e := range []*acl.Entry{
		{User: "*@*", Target: auth.ContentRule, Access: acl.AccessLevelAppend},
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelAppend},
		{User: "admin@server", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.ManifestType}, Access: acl.AccessLevelRead},
	} {
		require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
	}

	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	const password = "pass1234"

	asi := servertesting.StartServerContextWithOptions(ctx, t, env, servertesting.StartServerOptions{
		TLS:        true,
		Authorizer: auth.DefaultAuthorizer(),
		Users:      map[string]string{"system@pc": password, "admin@server": password, "system@other": password},
	})

	open := func(user, host string) repo.Repository {
		t.Helper()

		rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, asi, repo.ClientOptions{Username: user, Hostname: host},
			content.CachingOptions{CacheDirectory: testutil.TempDirectory(t)}, password, &repo.Options{})
		require.NoError(t, err)

		t.Cleanup(func() { rep.Close(ctx) })

		return rep
	}

	pc := open("system", "pc")
	src := snapshot.SourceInfo{Host: "pc", UserName: "system"}

	// the second save deletes the first record, which takes more than
	// appending
	for _, r := range []*disksource.RunRecord{
		disksource.NewRunningRecord(src, clock.Now(), &disksource.RunProgress{Volumes: []string{"C:"}}, nil),
		disksource.NewEndedRecord(src, clock.Now(), &disksource.RunStatus{Volumes: []string{"C:"}, Error: "boom"}, []string{"ERROR boom"}),
	} {
		require.NoError(t, repo.WriteSession(ctx, pc, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, w repo.RepositoryWriter) error {
			return disksource.SaveRunRecord(ctx, w, r)
		}))
	}

	// a computer may not write another's record
	other := open("system", "other")
	require.Error(t, repo.WriteSession(ctx, other, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return disksource.SaveRunRecord(ctx, w, disksource.NewEndedRecord(src, clock.Now(), &disksource.RunStatus{Success: true}, nil))
	}))

	records, err := disksource.ListRunRecords(ctx, other)
	require.NoError(t, err)
	require.Empty(t, records)

	records, err = disksource.ListRunRecords(ctx, open("admin", "server"))
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "pc", records[0].Host)
	require.Equal(t, disksource.RunStateFailed, records[0].State)
	require.Equal(t, "boom", records[0].Result.Error)

	// one record is left of the two saves
	entries, err := env.RepositoryWriter.FindManifests(ctx, disksource.RunRecordLabels("pc", "system"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}
