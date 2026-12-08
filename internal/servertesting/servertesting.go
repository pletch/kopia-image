// Package servertesting provides helpers for launching and testing Kopia server.
package servertesting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/server"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
)

const (
	TestUsername = "foo"
	TestHostname = "bar"
	TestPassword = "123"

	TestUIUsername = "ui-user"
	TestUIPassword = "123456"

	TestServerControlUsername = "server-control"
	TestServerControlPassword = "654321"
)

// StartServerOptions controls test server startup behavior.
type StartServerOptions struct {
	TLS bool

	GRPCKeepaliveMinTime time.Duration
	GRPCKeepaliveTime    time.Duration
	GRPCKeepaliveTimeout time.Duration

	WebDAVMounts bool

	ImageHost server.ImageHost

	// Authorizer replaces the legacy authorizer, such as to apply the
	// repository's ACLs.
	Authorizer auth.Authorizer

	// Users are more repository users, by user@host, with their passwords.
	Users map[string]string

	// Authenticator is one more authenticator, such as of the users stored
	// in the repository.
	Authenticator auth.Authenticator

	// SessionAuthRecheckInterval is server.Options.SessionAuthRecheckInterval.
	SessionAuthRecheckInterval time.Duration

	// HTTP2 is the test HTTP server's HTTP/2 configuration, such as to ping
	// idle connections the way kopia server does.
	HTTP2 *http.HTTP2Config
}

// StartServer starts a test server and returns APIServerInfo.
func StartServer(t *testing.T, env *repotesting.Environment, tls bool) *repo.APIServerInfo {
	t.Helper()

	return StartServerContextWithOptions(testlogging.Context(t), t, env, StartServerOptions{TLS: tls})
}

// StartServerContext starts a test server with a given root context and returns APIServerInfo.
func StartServerContext(ctx context.Context, t *testing.T, env *repotesting.Environment, tls bool) *repo.APIServerInfo {
	t.Helper()

	return StartServerContextWithOptions(ctx, t, env, StartServerOptions{TLS: tls})
}

// StartServerContextWithOptions starts a test server with a given root context and returns APIServerInfo.
func StartServerContextWithOptions(ctx context.Context, t *testing.T, env *repotesting.Environment, opts StartServerOptions) *repo.APIServerInfo {
	t.Helper()

	asi, _ := StartServerWithHTTPServer(ctx, t, env, opts)

	return asi
}

// StartServerWithHTTPServer starts a test server like StartServerContextWithOptions and also returns
// the underlying HTTP server, so tests can drop client connections.
func StartServerWithHTTPServer(ctx context.Context, t *testing.T, env *repotesting.Environment, opts StartServerOptions) (*repo.APIServerInfo, *httptest.Server) {
	t.Helper()

	authorizer := opts.Authorizer
	if authorizer == nil {
		authorizer = auth.LegacyAuthorizer()
	}

	authenticators := []auth.Authenticator{
		auth.AuthenticateSingleUser(TestUsername+"@"+TestHostname, TestPassword),
		auth.AuthenticateSingleUser(TestUIUsername, TestUIPassword),
		auth.AuthenticateSingleUser(TestServerControlUsername, TestServerControlPassword),
	}

	for u, p := range opts.Users {
		authenticators = append(authenticators, auth.AuthenticateSingleUser(u, p))
	}

	if opts.Authenticator != nil {
		authenticators = append(authenticators, opts.Authenticator)
	}

	s, err := server.New(ctx, &server.Options{
		ConfigFile:           env.ConfigFile(),
		PasswordPersist:      passwordpersist.File(),
		Authorizer:           authorizer,
		Authenticator:        auth.CombineAuthenticators(authenticators...),
		RefreshInterval:      1 * time.Minute,
		GRPCKeepaliveMinTime: opts.GRPCKeepaliveMinTime,
		GRPCKeepaliveTime:    opts.GRPCKeepaliveTime,
		GRPCKeepaliveTimeout: opts.GRPCKeepaliveTimeout,

		SessionAuthRecheckInterval: opts.SessionAuthRecheckInterval,
		UIUser:                     TestUIUsername,
		ServerControlUser:          TestServerControlUsername,
		UIPreferencesFile:          filepath.Join(testutil.TempDirectory(t), "ui-pref.json"),
		WebDAVMounts:               opts.WebDAVMounts,
		ImageHost:                  opts.ImageHost,
	})

	require.NoError(t, err)

	s.SetRepository(ctx, env.Repository)

	// ensure we disconnect the repository before shutting down the server.
	t.Cleanup(func() { s.SetRepository(testlogging.ContextForCleanup(t), nil) })

	require.NoError(t, err)

	asi := &repo.APIServerInfo{}

	m := mux.NewRouter()
	s.SetupHTMLUIAPIHandlers(m)
	s.SetupControlAPIHandlers(m)
	s.ServeStaticFiles(m, server.AssetFile())

	hs := httptest.NewUnstartedServer(s.GRPCRouterHandler(m))
	hs.Config.HTTP2 = opts.HTTP2

	if opts.TLS {
		hs.EnableHTTP2 = true
		hs.StartTLS()
		serverHash := sha256.Sum256(hs.Certificate().Raw)
		asi.BaseURL = hs.URL
		asi.TrustedServerCertificateFingerprint = hex.EncodeToString(serverHash[:])
	} else {
		hs.Start()
		asi.BaseURL = hs.URL
	}

	t.Cleanup(hs.Close)

	return asi, hs
}

// ConnectAndOpenAPIServer creates temporary config file and to and opens API server for testing.
func ConnectAndOpenAPIServer(t *testing.T, ctx context.Context, asi *repo.APIServerInfo, rco repo.ClientOptions, caching content.CachingOptions, password string, opt *repo.Options) (repo.Repository, error) {
	t.Helper()

	configFile := filepath.Join(t.TempDir(), "tmp.config")

	if err := repo.ConnectAPIServer(ctx, configFile, asi, password, &repo.ConnectOptions{
		ClientOptions:  rco,
		CachingOptions: caching,
	}); err != nil {
		return nil, err
	}

	t.Cleanup(func() {
		repo.Disconnect(testlogging.ContextForCleanup(t), configFile)
	})

	return repo.Open(ctx, configFile, password, opt)
}
