package server_test

import (
	"context"
	"crypto/rand"
	"net/http/httptest"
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

type reconnectFixture struct {
	ctx    context.Context //nolint:containedctx
	env    *repotesting.Environment
	hs     *httptest.Server
	w      repo.RepositoryWriter
	wctx   context.Context //nolint:containedctx
	labels map[string]string
}

func newReconnectFixture(t *testing.T) *reconnectFixture {
	t.Helper()

	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	asi, hs := servertesting.StartServerWithHTTPServer(ctx, t, env, servertesting.StartServerOptions{TLS: true})

	rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, asi, repo.ClientOptions{
		Username: servertesting.TestUsername,
		Hostname: servertesting.TestHostname,
	}, content.CachingOptions{
		CacheDirectory: testutil.TempDirectory(t),
	}, servertesting.TestPassword, &repo.Options{})
	require.NoError(t, err)

	t.Cleanup(func() { rep.Close(ctx) })

	wctx, w, err := rep.NewWriter(ctx, repo.WriteSessionOptions{Purpose: "reconnect-test"})
	require.NoError(t, err)

	t.Cleanup(func() { w.Close(wctx) }) //nolint:errcheck

	return &reconnectFixture{
		ctx: ctx, env: env, hs: hs, w: w, wctx: wctx,
		labels: map[string]string{
			// a snapshot of the test's own user and host, which a client may write
			"type":     "snapshot",
			"path":     "/reconnect-test",
			"username": servertesting.TestUsername,
			"hostname": servertesting.TestHostname,
		},
	}
}

// writeContent writes random data through the writer and waits until the
// server has handled it.
func (f *reconnectFixture) writeContent(t *testing.T) content.ID {
	t.Helper()

	data := make([]byte, 100_000)
	_, err := rand.Read(data)
	require.NoError(t, err)

	ow := f.w.NewObjectWriter(f.wctx, object.WriterOptions{})
	_, err = ow.Write(data)
	require.NoError(t, err)

	oid, err := ow.Result()
	require.NoError(t, err)
	require.NoError(t, ow.Close())

	cid, _, ok := oid.ContentID()
	require.True(t, ok)

	require.Eventually(t, func() bool {
		_, cerr := f.w.ContentInfo(f.wctx, cid)
		return cerr == nil
	}, 10*time.Second, 50*time.Millisecond)

	return cid
}

// A write session that is idle when its connection drops, as while an image
// task scans a disk for an hour, carries on in a new session.
func TestWriteSessionReconnectsWhenNothingUnflushed(t *testing.T) {
	f := newReconnectFixture(t)

	_, err := f.w.FindManifests(f.wctx, f.labels)
	require.NoError(t, err)

	f.hs.CloseClientConnections()

	// reads, as the image task's policy lookup
	_, err = f.w.FindManifests(f.wctx, f.labels)
	require.NoError(t, err)

	cid := f.writeContent(t)

	mid, err := f.w.PutManifest(f.wctx, f.labels, map[string]string{"k": "v"})
	require.NoError(t, err)
	require.NoError(t, f.w.Flush(f.wctx))

	require.NoError(t, f.env.RepositoryWriter.Refresh(f.ctx))

	_, err = f.env.RepositoryWriter.ContentInfo(f.ctx, cid)
	require.NoError(t, err)

	var got map[string]string

	_, err = f.env.RepositoryWriter.GetManifest(f.ctx, mid, &got)
	require.NoError(t, err)
	require.Equal(t, "v", got["k"])
}

// A write session whose changes were flushed before its connection dropped
// carries on in a new session too.
func TestWriteSessionReconnectsAfterFlush(t *testing.T) {
	f := newReconnectFixture(t)

	f.writeContent(t)

	_, err := f.w.PutManifest(f.wctx, f.labels, map[string]string{"k": "v"})
	require.NoError(t, err)
	require.NoError(t, f.w.Flush(f.wctx))

	f.hs.CloseClientConnections()

	_, err = f.w.FindManifests(f.wctx, f.labels)
	require.NoError(t, err)

	_, err = f.w.PutManifest(f.wctx, f.labels, map[string]string{"k": "v2"})
	require.NoError(t, err)
	require.NoError(t, f.w.Flush(f.wctx))
}

// A write session with changes not yet flushed when its connection drops
// fails: the client cannot know whether the server kept them.
func TestWriteSessionWithUnflushedChangesFailsAfterDrop(t *testing.T) {
	f := newReconnectFixture(t)

	f.writeContent(t)

	_, err := f.w.PutManifest(f.wctx, f.labels, map[string]string{"k": "v"})
	require.NoError(t, err)

	f.hs.CloseClientConnections()

	require.Eventually(t, func() bool {
		_, ferr := f.w.FindManifests(f.wctx, f.labels)
		return ferr != nil
	}, 10*time.Second, 50*time.Millisecond)

	require.Error(t, f.w.Flush(f.wctx))
	require.True(t, repo.IsConnectionLost(f.w.Flush(f.wctx)))
}
