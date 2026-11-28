package image

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo/object"
)

// A volume whose contents maintenance marked deleted during the upload is
// repaired, not failed: each content is undeleted.
func TestVerifyVolumeObject_repairsDeletedContents(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	data := append(randomBytes(5, 3*DefaultChunkSize), make([]byte, DefaultChunkSize)...)

	w := env.RepositoryWriter.NewObjectWriter(ctx, object.WriterOptions{Splitter: imageSplitter})
	_, err := w.Write(data)
	require.NoError(t, err)

	oid, err := w.Result()
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	ids, err := objectContents(ctx, env.RepositoryWriter, oid)
	require.NoError(t, err)

	// the chunk list and a chunk of data
	deleted := []int{0, 2}
	for _, i := range deleted {
		require.NoError(t, env.RepositoryWriter.ContentManager().DeleteContent(ctx, ids[i]))
	}

	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	_, err = VerifyObject(ctx, env.RepositoryWriter, oid, 8, nil)
	require.ErrorContains(t, err, "marked deleted")

	var logs []string

	opt := &CreateOptions{Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
	require.NoError(t, opt.verifyVolumeObject(ctx, env.RepositoryWriter, oid, "p1"))
	require.Contains(t, logs[len(logs)-1], "Repaired the 2 contents of p1")

	for _, i := range deleted {
		info, err := env.RepositoryWriter.ContentInfo(ctx, ids[i])
		require.NoError(t, err)
		require.False(t, info.Deleted, "content %v is still marked deleted", ids[i])
	}

	_, err = VerifyObject(ctx, env.RepositoryWriter, oid, 8, nil)
	require.NoError(t, err)
}
