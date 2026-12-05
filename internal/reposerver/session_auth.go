package reposerver

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/repo"
)

// defaultSessionAuthRecheckInterval is how often an open repository client
// connection checks its user and access again by default. It matches how
// often the authorizer and the repository user authenticator read the access
// rules and users again, so checking more often would find nothing new.
const defaultSessionAuthRecheckInterval = 10 * time.Second

// sessionAuth is the user and the access of a repository client's
// connection. Clients such as KopiaUI keep one connection open for as long
// as they run, so the access checked when it opened would apply long after
// the access rules changed or the user was removed: sessionAuth checks again
// when its answer is older than the interval. It is safe for concurrent use.
type sessionAuth struct {
	srv      *Server
	rep      repo.Repository
	username string
	interval time.Duration

	// password is what the client logged in with, kept to check it again
	// where the authenticator cannot tell credential versions, which
	// credentialVersion is otherwise.
	password          string
	credentialVersion string
	versioned         bool

	mu sync.Mutex
	// +checklocks:mu
	authz auth.AuthorizationInfo
	// +checklocks:mu
	checkedAt time.Time
}

func (s *Server) newSessionAuth(ctx context.Context, rep repo.Repository, username, password string) *sessionAuth {
	interval := s.options.SessionAuthRecheckInterval
	if interval <= 0 {
		interval = defaultSessionAuthRecheckInterval
	}

	a := &sessionAuth{
		srv:      s,
		rep:      rep,
		username: username,
		password: password,
		interval: interval,
	}

	a.credentialVersion, a.versioned = auth.CredentialVersion(ctx, s.provider.Authenticator(), rep, username)

	if !a.versioned {
		// nothing but the password itself can be checked again
		a.credentialVersion = ""
	} else {
		a.password = ""
	}

	a.mu.Lock()
	a.authz = s.authorize(ctx, rep, username)
	a.checkedAt = clock.Now()
	a.mu.Unlock()

	return a
}

// authorize returns what the access rules allow a user, or no access.
func (s *Server) authorize(ctx context.Context, rep repo.Repository, username string) auth.AuthorizationInfo {
	if authz := s.provider.Authorizer().Authorize(ctx, rep, username); authz != nil {
		return authz
	}

	return auth.NoAccess()
}

// current returns what the connection may access now. Once the last check is
// older than the interval, it checks again; a user that was removed, or
// whose password changed, ends the connection with codes.Unauthenticated, so
// that the client has to log in again.
func (a *sessionAuth) current(ctx context.Context) (auth.AuthorizationInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := clock.Now()
	if now.Sub(a.checkedAt) < a.interval {
		return a.authz, nil
	}

	if !a.userStillValid(ctx) {
		return nil, status.Errorf(codes.Unauthenticated, "the credentials of %v are no longer valid", a.username)
	}

	a.authz = a.srv.authorize(ctx, a.rep, a.username)
	a.checkedAt = now

	return a.authz, nil
}

// userStillValid reports whether the user exists with the password it logged
// in with.
func (a *sessionAuth) userStillValid(ctx context.Context) bool {
	if a.versioned {
		v, _ := auth.CredentialVersion(ctx, a.srv.provider.Authenticator(), a.rep, a.username)

		return v != "" && v == a.credentialVersion
	}

	return a.srv.provider.Authenticator().IsValid(ctx, a.rep, a.username, a.password)
}
