package server_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
)

// kopia server pings HTTP/2 connections that are silent for a while and
// closes those that don't answer. A client whose write session is idle (such
// as while an image reads a disk locally) must answer, so the session stays.
func TestIdleWriteSessionSurvivesServerPing(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	asi := servertesting.StartServerContextWithOptions(ctx, t, env, servertesting.StartServerOptions{
		TLS: true,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 500 * time.Millisecond,
			PingTimeout:     500 * time.Millisecond,
		},
	})

	rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, asi, repo.ClientOptions{
		Username: servertesting.TestUsername,
		Hostname: servertesting.TestHostname,
	}, content.CachingOptions{
		CacheDirectory: testutil.TempDirectory(t),
	}, servertesting.TestPassword, &repo.Options{})
	require.NoError(t, err)

	defer rep.Close(ctx)

	wctx, w, err := rep.NewWriter(ctx, repo.WriteSessionOptions{Purpose: "idle-test"})
	require.NoError(t, err)

	defer w.Close(wctx) //nolint:errcheck

	labels := map[string]string{
		// a snapshot of the test's own user and host, which a client may write
		"type":     "snapshot",
		"path":     "/idle-test",
		"username": servertesting.TestUsername,
		"hostname": servertesting.TestHostname,
	}

	_, err = w.FindManifests(wctx, labels)
	require.NoError(t, err)

	// several ping intervals of silence
	time.Sleep(4 * time.Second)

	_, err = w.FindManifests(wctx, labels)
	require.NoError(t, err)

	_, err = w.PutManifest(wctx, labels, map[string]string{"k": "v"})
	require.NoError(t, err)
	require.NoError(t, w.Flush(wctx))
}
