package manifest

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/blobtesting"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/repo/content"
)

// countingContentManager counts the contents read through it.
type countingContentManager struct {
	contentManager

	reads atomic.Int32
}

func (c *countingContentManager) GetContent(ctx context.Context, contentID content.ID) ([]byte, error) {
	c.reads.Add(1)

	return c.contentManager.GetContent(ctx, contentID)
}

func newCountingManager(ctx context.Context, t *testing.T, data blobtesting.DataMap, cache *ContentCache) (*Manager, *countingContentManager) {
	t.Helper()

	cm := &countingContentManager{contentManager: newContentManagerForTesting(ctx, t, data, contentManagerOpts{})}

	mgr, err := NewManager(ctx, cm, ManagerOptions{ContentCache: cache}, nil)
	require.NoError(t, err)

	return mgr, cm
}

// A manager that shares the cache of the manager that loaded or wrote the
// manifests, as a repository server session does, finds them without reading
// a manifest content again.
func TestContentCacheSharedBetweenManagers(t *testing.T) {
	ctx := testlogging.Context(t)
	data := blobtesting.DataMap{}
	cache := NewContentCache()

	labels := map[string]string{"type": "snapshot"}

	// several manifest contents, below the auto-compaction threshold
	for range 3 {
		w, _ := newCountingManager(ctx, t, data, nil)

		_, err := w.Put(ctx, labels, "payload")
		require.NoError(t, err)
		require.NoError(t, w.Flush(ctx))
		require.NoError(t, w.b.Flush(ctx))
	}

	first, firstCM := newCountingManager(ctx, t, data, cache)

	found, err := first.Find(ctx, labels)
	require.NoError(t, err)
	require.Len(t, found, 3)
	require.EqualValues(t, 3, firstCM.reads.Load(), "the first manager reads each content")

	session, sessionCM := newCountingManager(ctx, t, data, cache)

	found, err = session.Find(ctx, labels)
	require.NoError(t, err)
	require.Len(t, found, 3)
	require.Zero(t, sessionCM.reads.Load(), "a manager sharing the cache reads nothing again")

	// a manifest written through a manager sharing the cache is not read
	// again by the others either
	_, err = session.Put(ctx, labels, "payload")
	require.NoError(t, err)
	require.NoError(t, session.Flush(ctx))
	require.NoError(t, session.b.Flush(ctx))

	other, otherCM := newCountingManager(ctx, t, data, cache)

	found, err = other.Find(ctx, labels)
	require.NoError(t, err)
	require.Len(t, found, 4)
	require.Zero(t, otherCM.reads.Load())

	// a manager with its own cache reads them all
	own, ownCM := newCountingManager(ctx, t, data, nil)

	found, err = own.Find(ctx, labels)
	require.NoError(t, err)
	require.Len(t, found, 4)
	require.EqualValues(t, 4, ownCM.reads.Load())
}

// Contents that are gone from the repository, as after compaction, leave the
// cache at the next load.
func TestContentCacheDropsContentsNoLongerPresent(t *testing.T) {
	ctx := testlogging.Context(t)
	data := blobtesting.DataMap{}
	cache := NewContentCache()

	labels := map[string]string{"type": "snapshot"}

	for range 3 {
		w, _ := newCountingManager(ctx, t, data, cache)

		_, err := w.Put(ctx, labels, "payload")
		require.NoError(t, err)
		require.NoError(t, w.Flush(ctx))
		require.NoError(t, w.b.Flush(ctx))
	}

	mgr, _ := newCountingManager(ctx, t, data, cache)

	_, err := mgr.Find(ctx, labels)
	require.NoError(t, err)
	require.NoError(t, mgr.Compact(ctx))
	require.NoError(t, mgr.b.Flush(ctx))

	after, _ := newCountingManager(ctx, t, data, cache)

	found, err := after.Find(ctx, labels)
	require.NoError(t, err)
	require.Len(t, found, 3)

	cache.mu.Lock()
	defer cache.mu.Unlock()

	require.Len(t, cache.decoded, 1, "only the compacted content is left")
}
