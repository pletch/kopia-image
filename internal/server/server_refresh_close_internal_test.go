package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo"
)

// blockingAuthenticator holds a refresh until released.
type blockingAuthenticator struct {
	entered chan struct{}
	release chan struct{}
}

func (a *blockingAuthenticator) IsValid(context.Context, repo.Repository, string, string) bool {
	return false
}

func (a *blockingAuthenticator) Refresh(context.Context) error {
	select {
	case a.entered <- struct{}{}:
		<-a.release
	default:
	}

	return nil
}

// A refresh reads the repository without the server lock; disconnecting
// waits for it rather than closing the repository underneath it.
func TestSetRepository_waitsForRefreshBeforeClosing(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	rep, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{})
	require.NoError(t, err)

	a := &blockingAuthenticator{entered: make(chan struct{}), release: make(chan struct{})}

	srv, err := New(ctx, &Options{
		ConfigFile:      env.ConfigFile(),
		PasswordPersist: passwordpersist.File(),
		Authorizer:      auth.LegacyAuthorizer(),
		Authenticator:   a,
		RefreshInterval: time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, srv.SetRepository(ctx, rep))

	refreshed := make(chan struct{})

	go func() {
		srv.Refresh()
		close(refreshed)
	}()

	<-a.entered

	disconnected := make(chan error, 1)

	go func() { disconnected <- srv.SetRepository(ctx, nil) }()

	select {
	case <-disconnected:
		t.Fatal("the repository was closed while a refresh was reading it")
	case <-time.After(200 * time.Millisecond):
	}

	close(a.release)

	require.NoError(t, <-disconnected)
	<-refreshed

	// a refresh of a closed repository does nothing
	srv.Refresh()
}
