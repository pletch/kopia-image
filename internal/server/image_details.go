package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/atomicfile"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
)

// imageDetailsFileName is the file in the repository's cache directory that
// keeps the layout and metadata of each image across server restarts.
const imageDetailsFileName = "image-details.json"

// imageDetailsCache keeps the layout and metadata of each image. An image's
// files never change once it is written, so listing the images reads them
// from the repository once, not on every request: through a repository
// server each read is a round trip, and the server's storage may have to
// wake up for it. What was read is saved to a file, so that a server started
// again does not read it again.
type imageDetailsCache struct {
	mu sync.Mutex

	// +checklocks:mu
	entries map[manifest.ID]*imageDetails

	// file is where the details are saved, "" for nowhere; loaded is
	// whether it was read, and changed whether entries changed since.
	// +checklocks:mu
	file string
	// +checklocks:mu
	loaded bool
	// +checklocks:mu
	changed bool
}

// imageDetails is what was read of an image. A file that could not be read
// is not kept, so it is read again next time, unless the image has none.
type imageDetails struct {
	layoutRead bool
	layout     *image.Layout // nil for an image without one

	metadata *image.Metadata
}

// imageDetailsRecord is the saved details of one image: only details read
// in full are saved.
type imageDetailsRecord struct {
	Layout   *image.Layout   `json:"layout,omitempty"` // nil for an image without one
	Metadata *image.Metadata `json:"metadata"`
}

type imageDetailsFile struct {
	Images map[manifest.ID]imageDetailsRecord `json:"images"`
}

// setFile sets where the details are saved, from file called before the
// first use only.
func (c *imageDetailsCache) setFile(file func() string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.loaded {
		c.file = file()
	}
}

// get returns the layout of an image (nil if it has none or it cannot be
// read) and its metadata, reading from the repository what is not kept.
func (c *imageDetailsCache) get(ctx context.Context, rep repo.Repository, m *snapshot.Manifest) (*image.Layout, *image.Metadata, error) {
	var d imageDetails

	c.mu.Lock()
	c.loadLocked(ctx)

	if e := c.entries[m.ID]; e != nil {
		d = *e
	}
	c.mu.Unlock()

	if d.layoutRead && d.metadata != nil {
		return d.layout, d.metadata, nil
	}

	// the reads happen outside the lock; two requests may both read an image
	if !d.layoutRead {
		l, err := image.ReadLayout(ctx, rep, m)

		switch {
		case err == nil:
			d.layoutRead, d.layout = true, l
		case errors.Is(err, fs.ErrEntryNotFound):
			d.layoutRead = true
		}
	}

	var mdErr error

	if d.metadata == nil {
		d.metadata, mdErr = image.ReadMetadata(ctx, rep, m)
	}

	c.mu.Lock()
	c.entries[m.ID] = &d
	c.changed = true
	c.mu.Unlock()

	return d.layout, d.metadata, mdErr //nolint:wrapcheck
}

// keepOnly forgets the images that are not among mans: they were deleted.
func (c *imageDetailsCache) keepOnly(ctx context.Context, mans []*snapshot.Manifest) {
	current := make(map[manifest.ID]bool, len(mans))
	for _, m := range mans {
		current[m.ID] = true
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// the saved details are read first, so that those of deleted images
	// are forgotten too
	c.loadLocked(ctx)

	for id := range c.entries {
		if !current[id] {
			delete(c.entries, id)

			c.changed = true
		}
	}
}

// loadLocked reads the details saved by an earlier server, once. A file
// that cannot be read only means reading the images again.
//
// +checklocks:c.mu
func (c *imageDetailsCache) loadLocked(ctx context.Context) {
	if c.entries == nil {
		c.entries = map[manifest.ID]*imageDetails{}
	}

	if c.loaded {
		return
	}

	c.loaded = true

	if c.file == "" {
		return
	}

	b, err := os.ReadFile(c.file)
	if err != nil {
		if !os.IsNotExist(err) {
			userLog(ctx).Debugf("unable to read saved image details: %v", err)
		}

		return
	}

	var f imageDetailsFile
	if err := json.Unmarshal(b, &f); err != nil {
		userLog(ctx).Debugf("unable to parse saved image details: %v", err)
		return
	}

	for id, r := range f.Images {
		if r.Metadata != nil && c.entries[id] == nil {
			c.entries[id] = &imageDetails{layoutRead: true, layout: r.Layout, metadata: r.Metadata}
		}
	}
}

// save saves the details read in full, if they changed. Failing to save only
// means reading the images again after a restart.
func (c *imageDetailsCache) save(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.changed || c.file == "" {
		return
	}

	f := imageDetailsFile{Images: map[manifest.ID]imageDetailsRecord{}}

	for id, d := range c.entries {
		if d.layoutRead && d.metadata != nil {
			f.Images[id] = imageDetailsRecord{Layout: d.layout, Metadata: d.metadata}
		}
	}

	b, err := json.Marshal(f)
	if err != nil {
		userLog(ctx).Debugf("unable to encode image details: %v", err)
		return
	}

	if err := atomicfile.Write(c.file, bytes.NewReader(b)); err != nil {
		userLog(ctx).Debugf("unable to save image details: %v", err)
		return
	}

	c.changed = false
}
