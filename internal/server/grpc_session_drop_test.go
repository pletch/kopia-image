package server_test

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/object"
)

// When a client drops its connection before flushing, the server must still
// persist what it acknowledged: the end-of-session flush must not use the
// stream context, which the disconnect cancels.
func TestServerPersistsUnflushedWritesOfDroppedSession(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	asi, hs := servertesting.StartServerWithHTTPServer(ctx, t, env, servertesting.StartServerOptions{TLS: true})

	rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, asi, repo.ClientOptions{
		Username: servertesting.TestUsername,
		Hostname: servertesting.TestHostname,
	}, content.CachingOptions{
		CacheDirectory: testutil.TempDirectory(t),
	}, servertesting.TestPassword, &repo.Options{})
	require.NoError(t, err)

	defer rep.Close(ctx)

	wctx, w, err := rep.NewWriter(ctx, repo.WriteSessionOptions{Purpose: "drop-test"})
	require.NoError(t, err)

	// the session is broken by the end, so closing it fails; it must still be
	// closed, or the test server waits for its connection.
	defer w.Close(wctx) //nolint:errcheck

	data := make([]byte, 100_000)
	_, err = rand.Read(data)
	require.NoError(t, err)

	ow := w.NewObjectWriter(wctx, object.WriterOptions{})
	_, err = ow.Write(data)
	require.NoError(t, err)

	oid, err := ow.Result()
	require.NoError(t, err)
	require.NoError(t, ow.Close())

	cid, _, ok := oid.ContentID()
	require.True(t, ok)

	// content writes are asynchronous: wait until the server has handled it.
	require.Eventually(t, func() bool {
		_, cerr := w.ContentInfo(wctx, cid)
		return cerr == nil
	}, 10*time.Second, 50*time.Millisecond)

	labels := map[string]string{
		// a snapshot of the test's own user and host, which a client may write
		"type":     "snapshot",
		"path":     "/drop-test",
		"username": servertesting.TestUsername,
		"hostname": servertesting.TestHostname,
	}

	mid, err := w.PutManifest(wctx, labels, map[string]string{"k": "v"})
	require.NoError(t, err)

	hs.CloseClientConnections()

	// the server flushes the session once it notices the disconnect.
	require.Eventually(t, func() bool {
		if rerr := env.RepositoryWriter.Refresh(ctx); rerr != nil {
			return false
		}

		if _, cerr := env.RepositoryWriter.ContentInfo(ctx, cid); cerr != nil {
			return false
		}

		mds, ferr := env.RepositoryWriter.FindManifests(ctx, labels)

		return ferr == nil && len(mds) == 1 && mds[0].ID == mid
	}, 15*time.Second, 100*time.Millisecond)

	var got map[string]string

	_, err = env.RepositoryWriter.GetManifest(ctx, mid, &got)
	require.NoError(t, err)
	require.Equal(t, "v", got["k"])
}
