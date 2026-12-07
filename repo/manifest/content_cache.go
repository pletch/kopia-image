package manifest

import (
	"sync"

	"github.com/kopia/kopia/repo/content"
)

// ContentCache keeps manifest contents already read and decoded, for the
// managers that share it.
//
// A manager that has not loaded the manifests yet, or whose repository view
// changed, reads every manifest content again. Each write session of a
// repository has its own manager, and the repository server opens one for
// every client connection, so without the cache a client connecting, or any
// client's flush, made the server read and decode all manifest contents again
// for each session, although its own manager already had them in memory.
//
// A manifest content's ID is the hash of its data and decoded entries are
// never changed, so a cached content cannot go stale. It is safe for
// concurrent use.
type ContentCache struct {
	mu sync.Mutex
	// +checklocks:mu
	decoded map[content.ID]manifest
}

// NewContentCache returns an empty cache of manifest contents.
func NewContentCache() *ContentCache {
	return &ContentCache{decoded: map[content.ID]manifest{}}
}

func (c *ContentCache) get(id content.ID) (manifest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	man, ok := c.decoded[id]

	return man, ok
}

func (c *ContentCache) put(id content.ID, man manifest) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.decoded[id] = man
}

// retainOnly drops the contents a load did not find, such as those removed
// by compaction, so that the cache does not grow. A manager that still sees
// a dropped content reads it again.
func (c *ContentCache) retainOnly(loaded map[content.ID]manifest) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for id := range c.decoded {
		if _, ok := loaded[id]; !ok {
			delete(c.decoded, id)
		}
	}
}
