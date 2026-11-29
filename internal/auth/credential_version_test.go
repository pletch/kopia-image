package auth_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tg123/go-htpasswd"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/user"
)

func TestCredentialVersion(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	// repository users: changes with the password, empty once removed
	repoUsers := auth.AuthenticateRepositoryUsers()

	setPassword := func(password string) {
		t.Helper()

		p := &user.Profile{Username: "u@h"}
		require.NoError(t, p.SetPassword(password))
		require.NoError(t, user.SetUserProfile(ctx, env.RepositoryWriter, p))
		require.NoError(t, repoUsers.Refresh(ctx))
	}

	setPassword("first-password")

	v1, ok := auth.CredentialVersion(ctx, repoUsers, env.RepositoryWriter, "u@h")
	require.True(t, ok)
	require.NotEmpty(t, v1)

	again, _ := auth.CredentialVersion(ctx, repoUsers, env.RepositoryWriter, "u@h")
	require.Equal(t, v1, again)

	setPassword("second-password")

	v2, _ := auth.CredentialVersion(ctx, repoUsers, env.RepositoryWriter, "u@h")
	require.NotEmpty(t, v2)
	require.NotEqual(t, v1, v2)

	require.NoError(t, user.DeleteUserProfile(ctx, env.RepositoryWriter, "u@h"))
	require.NoError(t, repoUsers.Refresh(ctx))

	gone, _ := auth.CredentialVersion(ctx, repoUsers, env.RepositoryWriter, "u@h")
	require.Empty(t, gone)

	// a single user: fixed, and empty for anyone else
	single := auth.AuthenticateSingleUser("a@b", "pw")

	v, ok := auth.CredentialVersion(ctx, single, env.RepositoryWriter, "a@b")
	require.True(t, ok)
	require.NotEmpty(t, v)

	v, _ = auth.CredentialVersion(ctx, single, env.RepositoryWriter, "x@y")
	require.Empty(t, v)

	// combined: the first that knows the user
	combined := auth.CombineAuthenticators(single, repoUsers)

	v, ok = auth.CredentialVersion(ctx, combined, env.RepositoryWriter, "a@b")
	require.True(t, ok)
	require.NotEmpty(t, v)

	// a password file cannot tell, nor can a combination with one
	f := filepath.Join(t.TempDir(), "htpasswd")
	require.NoError(t, os.WriteFile(f, []byte("a@b:{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=\n"), 0o600))

	hf, err := htpasswd.New(f, htpasswd.DefaultSystems, nil)
	require.NoError(t, err)

	_, ok = auth.CredentialVersion(ctx, auth.AuthenticateHtpasswdFile(hf), env.RepositoryWriter, "a@b")
	require.False(t, ok)

	_, ok = auth.CredentialVersion(ctx, auth.CombineAuthenticators(single, auth.AuthenticateHtpasswdFile(hf)), env.RepositoryWriter, "a@b")
	require.False(t, ok)
}
