package auth_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/acl"
	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
)

func TestImageRunRecordAccess(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	entries := []*acl.Entry{
		{User: "*@*", Target: auth.ContentRule, Access: acl.AccessLevelAppend},
		// computers may only add their own snapshots
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelAppend},
		// an account that reads every snapshot
		{User: "admin@server", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.ManifestType}, Access: acl.AccessLevelRead},
		// an account given the records alone
		{User: "ops@server", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.ImageRunManifestType}, Access: acl.AccessLevelFull},
		// an account that reads the snapshots of one path
		{User: "path@server", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: "system",
			snapshot.HostnameLabel: "pc",
			snapshot.PathLabel:     "/data",
		}, Access: acl.AccessLevelRead},
	}

	for _, e := range entries {
		require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
	}

	record := map[string]string{
		manifest.TypeLabelKey:  snapshot.ImageRunManifestType,
		snapshot.HostnameLabel: "pc",
		snapshot.UsernameLabel: "system",
	}

	authorizer := auth.DefaultAuthorizer()

	for user, want := range map[string]auth.AccessLevel{
		// adding snapshots allows replacing the record, which deletes the last
		"system@pc":    auth.AccessLevelFull,
		"admin@server": auth.AccessLevelRead,
		"ops@server":   auth.AccessLevelFull,
		"path@server":  auth.AccessLevelNone,
		"system@other": auth.AccessLevelNone,
	} {
		t.Run(user, func(t *testing.T) {
			verifyManifestAccessLevel(t, authorizer.Authorize(ctx, env.RepositoryWriter, user), record, want)
		})
	}

	// the snapshots' access is unchanged
	verifyManifestAccessLevel(t, authorizer.Authorize(ctx, env.RepositoryWriter, "system@pc"), map[string]string{
		manifest.TypeLabelKey:  snapshot.ManifestType,
		snapshot.HostnameLabel: "pc",
		snapshot.UsernameLabel: "system",
		snapshot.PathLabel:     "/data",
	}, auth.AccessLevelAppend)
}

func TestImageRunRecordAccess_legacy(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	record := map[string]string{
		manifest.TypeLabelKey:  snapshot.ImageRunManifestType,
		snapshot.HostnameLabel: "pc",
		snapshot.UsernameLabel: "system",
	}

	// without ACLs, each user has its own records alone
	verifyManifestAccessLevel(t, auth.DefaultAuthorizer().Authorize(ctx, env.Repository, "system@pc"), record, auth.AccessLevelFull)
	verifyManifestAccessLevel(t, auth.DefaultAuthorizer().Authorize(ctx, env.Repository, "admin@server"), record, auth.AccessLevelNone)
}

// A folder's run records are allowed as the folder's own snapshots, path
// rules included.
func TestSnapshotRunRecordAccess(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	for _, e := range []*acl.Entry{
		{User: "*@*", Target: auth.ContentRule, Access: acl.AccessLevelAppend},
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelAppend},
		{User: "admin@server", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.ManifestType}, Access: acl.AccessLevelRead},
		{User: "docs@server", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: "tim",
			snapshot.HostnameLabel: "pc",
			snapshot.PathLabel:     "/docs",
		}, Access: acl.AccessLevelRead},
		{User: "ops@server", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.SnapshotRunManifestType}, Access: acl.AccessLevelRead},
	} {
		require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
	}

	record := func(path string) map[string]string {
		return map[string]string{
			manifest.TypeLabelKey:  snapshot.SnapshotRunManifestType,
			snapshot.HostnameLabel: "pc",
			snapshot.UsernameLabel: "tim",
			snapshot.PathLabel:     path,
		}
	}

	authorizer := auth.DefaultAuthorizer()

	for _, tc := range []struct {
		user string
		path string
		want auth.AccessLevel
	}{
		{"tim@pc", "/docs", auth.AccessLevelFull},
		{"admin@server", "/docs", auth.AccessLevelRead},
		{"docs@server", "/docs", auth.AccessLevelRead},
		{"docs@server", "/pictures", auth.AccessLevelNone},
		{"ops@server", "/pictures", auth.AccessLevelRead},
		{"tim@other", "/docs", auth.AccessLevelNone},
	} {
		t.Run(tc.user+tc.path, func(t *testing.T) {
			verifyManifestAccessLevel(t, authorizer.Authorize(ctx, env.RepositoryWriter, tc.user), record(tc.path), tc.want)
		})
	}
}

// TestRunRecordAccessWithoutACLs checks that without ACLs, and with the
// default ACLs, a computer can write the records of its own runs and schedule
// but not another's.
func TestRunRecordAccessWithoutACLs(t *testing.T) {
	for name, withDefaultACLs := range map[string]bool{"no ACLs": false, "default ACLs": true} {
		t.Run(name, func(t *testing.T) {
			ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

			if withDefaultACLs {
				for _, e := range auth.DefaultACLs {
					require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
				}
			}

			authorizer := auth.DefaultAuthorizer()

			for _, typ := range []string{snapshot.ImageRunManifestType, snapshot.SnapshotRunManifestType, snapshot.ImageScheduleManifestType} {
				record := map[string]string{
					manifest.TypeLabelKey:  typ,
					snapshot.HostnameLabel: "pc",
					snapshot.UsernameLabel: "system",
				}

				t.Run(typ, func(t *testing.T) {
					verifyManifestAccessLevel(t, authorizer.Authorize(ctx, env.RepositoryWriter, "system@pc"), record, auth.AccessLevelFull)
					verifyManifestAccessLevel(t, authorizer.Authorize(ctx, env.RepositoryWriter, "system@other"), record, auth.AccessLevelNone)
				})
			}
		})
	}
}
