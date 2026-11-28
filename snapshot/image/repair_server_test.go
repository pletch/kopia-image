package image_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot/image"
)

// Through a repository server, a chunk marked deleted during the upload is
// read and sent back, which the server stores unmarked. A content that
// cannot be sent again is tolerated with a warning instead of failing the
// image.
func TestVerifyVolumeObject_repairsDeletedContentsThroughServer(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	data := make([]byte, 3*image.DefaultChunkSize)
	_, err := rand.Read(data)
	require.NoError(t, err)

	w := env.RepositoryWriter.NewObjectWriter(ctx, object.WriterOptions{Splitter: "FIXED-1M"})
	_, err = w.Write(data)
	require.NoError(t, err)

	oid, err := w.Result()
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	ids, err := image.ObjectContentsForTest(ctx, env.RepositoryWriter, oid)
	require.NoError(t, err)
	require.Len(t, ids, 4)

	// the chunk list and a chunk of data
	list, chunk := ids[0], ids[2]
	require.True(t, list.HasPrefix())
	require.False(t, chunk.HasPrefix())

	for _, id := range []content.ID{list, chunk} {
		require.NoError(t, env.RepositoryWriter.ContentManager().DeleteContent(ctx, id))
	}

	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	apiServerInfo := servertesting.StartServer(t, env, true)

	rep, err := servertesting.ConnectAndOpenAPIServer(t, ctx, apiServerInfo, repo.ClientOptions{
		Username: servertesting.TestUsername,
		Hostname: servertesting.TestHostname,
	}, content.CachingOptions{CacheDirectory: testutil.TempDirectory(t)}, servertesting.TestPassword, &repo.Options{})
	require.NoError(t, err)

	defer rep.Close(ctx)

	var logs []string

	require.NoError(t, repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, rw repo.RepositoryWriter) error {
		return image.VerifyVolumeObjectForTest(ctx, rw, oid, func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		})
	}))

	require.NoError(t, env.RepositoryWriter.Refresh(ctx))

	info, err := env.RepositoryWriter.ContentInfo(ctx, chunk)
	require.NoError(t, err)
	require.False(t, info.Deleted, "the chunk must be stored unmarked again")

	// the client has just read the chunk list, so it takes it for present and
	// does not send it: it stays marked, and that is tolerated
	info, err = env.RepositoryWriter.ContentInfo(ctx, list)
	require.NoError(t, err)
	require.True(t, info.Deleted)
	require.Contains(t, strings.Join(logs, "\n"), "1 contents of test are still marked deleted")
}
