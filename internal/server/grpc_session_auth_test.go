package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/acl"
	"github.com/kopia/kopia/internal/apiclient"
	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/internal/user"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
)

// recheckInterval is short, so that the tests need no fake clock: a test
// changes the rules or users, asks the server to refresh, as "kopia server
// refresh" does, and waits for an open connection to see the change.
const (
	recheckInterval = 50 * time.Millisecond
	sessionPassword = "pass1234"
	waitForRecheck  = 10 * time.Second
)

var otherComputersSnapshot = snapshot.SourceInfo{Host: "pc", UserName: "tim", Path: "/docs"}

// startACLServer starts a repository server that applies the repository's
// access rules: computers may add their own snapshots, and the given rules
// more. It holds one snapshot of another computer.
func startACLServer(t *testing.T, opts servertesting.StartServerOptions, extra ...*acl.Entry) (context.Context, *repotesting.Environment, *repo.APIServerInfo) {
	t.Helper()

	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	entries := append([]*acl.Entry{
		{User: "*@*", Target: auth.ContentRule, Access: acl.AccessLevelAppend},
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelAppend},
	}, extra...)

	for _, e := range entries {
		require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
	}

	_, err := snapshot.SaveSnapshot(ctx, env.RepositoryWriter, &snapshot.Manifest{
		Source:    otherComputersSnapshot,
		StartTime: 1,
		EndTime:   2,
		RootEntry: &snapshot.DirEntry{Name: "docs", Type: snapshot.EntryTypeDirectory, ObjectID: mustParseObjectID(t, "k0123456789abcdef0123456789abcdef")},
	})
	require.NoError(t, err)
	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	opts.TLS = true
	opts.Authorizer = auth.DefaultAuthorizer()
	opts.SessionAuthRecheckInterval = recheckInterval

	return ctx, env, servertesting.StartServerContextWithOptions(ctx, t, env, opts)
}

// refreshServer asks the server to read the repository, the access rules and
// the users again, as "kopia server refresh" does.
func refreshServer(ctx context.Context, t *testing.T, asi *repo.APIServerInfo) {
	t.Helper()

	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL:                             asi.BaseURL,
		TrustedServerCertificateFingerprint: asi.TrustedServerCertificateFingerprint,
		Username:                            servertesting.TestServerControlUsername,
		Password:                            servertesting.TestServerControlPassword,
	})
	require.NoError(t, err)
	require.NoError(t, cli.Post(ctx, "control/refresh", &serverapi.Empty{}, &serverapi.Empty{}))
}

// openAs connects to the server as username@client.
func openAs(ctx context.Context, t *testing.T, asi *repo.APIServerInfo, username string) repo.Repository {
	t.Helper()

	rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, asi, repo.ClientOptions{Username: username, Hostname: "client"},
		content.CachingOptions{CacheDirectory: testutil.TempDirectory(t)}, sessionPassword, &repo.Options{})
	require.NoError(t, err)

	t.Cleanup(func() { rep.Close(ctx) })

	return rep
}

// visibleSnapshots counts the other computer's snapshots that a connection
// may read.
func visibleSnapshots(ctx context.Context, t *testing.T, rep repo.Repository) int {
	t.Helper()

	entries, err := rep.FindManifests(ctx, map[string]string{
		manifest.TypeLabelKey:  snapshot.ManifestType,
		snapshot.HostnameLabel: otherComputersSnapshot.Host,
	})
	require.NoError(t, err)

	return len(entries)
}

func readerRule() *acl.Entry {
	return &acl.Entry{User: "reader@client", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.ManifestType}, Access: acl.AccessLevelRead}
}

// An access rule removed while a client is connected applies to its open
// connection.
func TestSessionAuth_ruleRemovedDuringSession(t *testing.T) {
	ctx, env, asi := startACLServer(t, servertesting.StartServerOptions{
		Users: map[string]string{"reader@client": sessionPassword},
	}, readerRule())

	rep := openAs(ctx, t, asi, "reader")
	require.Equal(t, 1, visibleSnapshots(ctx, t, rep))

	entries, err := acl.LoadEntries(ctx, env.RepositoryWriter, nil)
	require.NoError(t, err)

	removed := false

	for _, e := range entries {
		if e.User == "reader@client" {
			require.NoError(t, env.RepositoryWriter.DeleteManifest(ctx, e.ManifestID))

			removed = true
		}
	}

	require.True(t, removed)
	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	refreshServer(ctx, t, asi)

	require.Eventually(t, func() bool { return visibleSnapshots(ctx, t, rep) == 0 }, waitForRecheck, 20*time.Millisecond)
}

// An access rule added while a client is connected applies to its open
// connection.
func TestSessionAuth_ruleAddedDuringSession(t *testing.T) {
	ctx, env, asi := startACLServer(t, servertesting.StartServerOptions{
		Users: map[string]string{"reader@client": sessionPassword},
	})

	rep := openAs(ctx, t, asi, "reader")
	require.Equal(t, 0, visibleSnapshots(ctx, t, rep))

	require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, readerRule(), false))
	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	refreshServer(ctx, t, asi)

	require.Eventually(t, func() bool { return visibleSnapshots(ctx, t, rep) == 1 }, waitForRecheck, 20*time.Millisecond)
}

// startUserServer starts a server whose users are those stored in the
// repository, with one user, client@client.
func startUserServer(t *testing.T) (context.Context, *repotesting.Environment, *repo.APIServerInfo) {
	t.Helper()

	ctx, env, asi := startACLServer(t, servertesting.StartServerOptions{Authenticator: auth.AuthenticateRepositoryUsers()}, readerRule())

	setPassword(ctx, t, env, "client@client", sessionPassword)
	refreshServer(ctx, t, asi)

	return ctx, env, asi
}

func setPassword(ctx context.Context, t *testing.T, env *repotesting.Environment, username, password string) {
	t.Helper()

	p := &user.Profile{Username: username}
	require.NoError(t, p.SetPassword(password))
	require.NoError(t, user.SetUserProfile(ctx, env.RepositoryWriter, p))
	require.NoError(t, env.RepositoryWriter.Flush(ctx))
}

// sessionEnds waits until the connection's requests fail, which they do once
// the server ended the session and the client cannot log in again. The
// client takes the ended session for a broken connection and tries to log in
// again about 10 times, for some 11 seconds, before a request fails.
func sessionEnds(ctx context.Context, t *testing.T, rep repo.Repository) {
	t.Helper()

	const clientGivesUp = time.Minute

	require.Eventually(t, func() bool {
		_, err := rep.FindManifests(ctx, map[string]string{manifest.TypeLabelKey: snapshot.ManifestType})
		return err != nil
	}, clientGivesUp, 20*time.Millisecond)
}

// A user removed while connected loses the connection.
func TestSessionAuth_userDeletedDuringSession(t *testing.T) {
	ctx, env, asi := startUserServer(t)

	rep := openAs(ctx, t, asi, "client")
	require.Equal(t, 0, visibleSnapshots(ctx, t, rep))

	require.NoError(t, user.DeleteUserProfile(ctx, env.RepositoryWriter, "client@client"))
	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	refreshServer(ctx, t, asi)

	sessionEnds(ctx, t, rep)
}

// A user whose password changed while connected loses the connection.
func TestSessionAuth_passwordChangedDuringSession(t *testing.T) {
	ctx, env, asi := startUserServer(t)

	rep := openAs(ctx, t, asi, "client")
	require.Equal(t, 0, visibleSnapshots(ctx, t, rep))

	setPassword(ctx, t, env, "client@client", "another-password")
	refreshServer(ctx, t, asi)

	sessionEnds(ctx, t, rep)
}

// A user that stays as it was keeps its connection past many rechecks.
func TestSessionAuth_unchangedUserKeepsSession(t *testing.T) {
	ctx, _, asi := startUserServer(t)

	rep := openAs(ctx, t, asi, "client")

	deadline := time.Now().Add(10 * recheckInterval) //nolint:forbidigo

	for time.Now().Before(deadline) { //nolint:forbidigo
		require.Equal(t, 0, visibleSnapshots(ctx, t, rep))
	}
}

// Without access rules, the legacy authorizer applies as before, and a
// connection goes on past many rechecks.
func TestSessionAuth_legacyAuthorizer(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	asi := servertesting.StartServerContextWithOptions(ctx, t, env, servertesting.StartServerOptions{
		TLS:                        true,
		SessionAuthRecheckInterval: recheckInterval,
	})

	rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, asi, repo.ClientOptions{
		Username: servertesting.TestUsername,
		Hostname: servertesting.TestHostname,
	}, content.CachingOptions{CacheDirectory: testutil.TempDirectory(t)}, servertesting.TestPassword, &repo.Options{})
	require.NoError(t, err)

	defer rep.Close(ctx)

	own := snapshot.SourceInfo{Host: servertesting.TestHostname, UserName: servertesting.TestUsername, Path: "/own"}

	deadline := time.Now().Add(10 * recheckInterval) //nolint:forbidigo

	for time.Now().Before(deadline) { //nolint:forbidigo
		// its own snapshots, as before
		require.NoError(t, repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, w repo.RepositoryWriter) error {
			_, err := w.PutManifest(ctx, map[string]string{
				manifest.TypeLabelKey:  snapshot.ManifestType,
				snapshot.HostnameLabel: own.Host,
				snapshot.UsernameLabel: own.UserName,
				snapshot.PathLabel:     own.Path,
			}, map[string]string{"x": "y"})

			return err
		}))

		// and nobody else's
		_, err := rep.FindManifests(ctx, map[string]string{manifest.TypeLabelKey: snapshot.ManifestType, snapshot.HostnameLabel: "pc"})
		require.NoError(t, err)
	}
}
