package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
)

// imageListing is what listing disk images shows beyond their manifests: the
// layout and metadata of each image, read from its files, and the space of
// each disk's images, calculated from their chunk lists.
//
// A server with a direct repository works it out and keeps it. As a
// repository server it does so for all of its clients, which ask for it
// (GetImageListingRequest) rather than each reading it from the repository:
// they get the same listing, and the server's storage is read once, when the
// images are written, not whenever a client lists them.
type imageListing struct {
	Images  map[manifest.ID]*listedImage `json:"images"`
	Sources []*listedSource              `json:"sources"`
}

// listedImage is what was read of an image.
type listedImage struct {
	// Layout is the partition table of the imaged disk, nil if the image
	// has none or it cannot be read.
	Layout *image.Layout `json:"layout,omitempty"`

	// Metadata is the image's image.json, nil when Error says why not.
	Metadata *image.Metadata `json:"metadata,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// listedSource is the space of one source's images, as far as it is
// calculated.
type listedSource struct {
	Source snapshot.SourceInfo `json:"source"`

	// Pending is set while the space is calculated.
	Pending bool   `json:"pending,omitempty"`
	Error   string `json:"error,omitempty"`

	StoredBytes    *int64                `json:"storedBytes,omitempty"`
	ExclusiveBytes map[manifest.ID]int64 `json:"exclusiveBytes,omitempty"`
}

// source returns the space of src's images, nil if the listing has none.
func (l *imageListing) source(src snapshot.SourceInfo) *listedSource {
	for _, s := range l.Sources {
		if s.Source == src {
			return s
		}
	}

	return nil
}

// imageListingHost is what working out an image listing needs of a server.
type imageListingHost interface {
	getOptions() *Options
	imageSpaceCache() *imageSpaceCache
	imageDetailsCache() *imageDetailsCache
	imageBackgroundWork() *backgroundWork
}

// buildImageListing works out the listing of the images describe, reading
// from rep what the server does not keep, with the space of their sources
// calculated from all: every image of each of those sources; nil when the
// space is not needed. The space is calculated in the background, from the
// server's repository; until it is, the listing says so.
func buildImageListing(ctx context.Context, srv imageListingHost, rep repo.Repository, describe, all []*snapshot.Manifest) *imageListing {
	cfg := srv.getOptions().ConfigFile

	srv.imageSpaceCache().setFile(func() string { return cacheFilePath(ctx, cfg, imageSpaceFileName) })
	srv.imageDetailsCache().setFile(func() string { return cacheFilePath(ctx, cfg, imageDetailsFileName) })

	l := &imageListing{Images: map[manifest.ID]*listedImage{}, Sources: []*listedSource{}}

	described := map[snapshot.SourceInfo]bool{}

	for _, m := range describe {
		li := &listedImage{}

		layout, md, err := srv.imageDetailsCache().get(ctx, rep, m)

		li.Layout, li.Metadata = layout, md
		if err != nil {
			li.Error = err.Error()
		}

		l.Images[m.ID] = li
		described[m.Source] = true
	}

	srv.imageDetailsCache().save(ctx)

	bySource := map[snapshot.SourceInfo][]*snapshot.Manifest{}

	var order []snapshot.SourceInfo

	for _, m := range all {
		if !described[m.Source] {
			continue
		}

		if _, ok := bySource[m.Source]; !ok {
			order = append(order, m.Source)
		}

		bySource[m.Source] = append(bySource[m.Source], m)
	}

	for _, src := range order {
		s := &listedSource{Source: src}

		switch e := srv.imageSpaceCache().get(ctx, srv.imageBackgroundWork(), src, bySource[src]); {
		case e == nil:
			s.Pending = true
		case e.err != nil:
			s.Error = e.err.Error()
		default:
			stored := e.space.StoredBytes
			s.StoredBytes = &stored
			s.ExclusiveBytes = e.space.ExclusiveBytes
		}

		l.Sources = append(l.Sources, s)
	}

	return l
}

// fetchImageListing asks a repository server for the listing of mans. If it
// cannot, the listing says why for each image and source.
func fetchImageListing(ctx context.Context, rl repo.RemoteImageListing, mans []*snapshot.Manifest) *imageListing {
	ids := make([]manifest.ID, 0, len(mans))
	for _, m := range mans {
		ids = append(ids, m.ID)
	}

	var l imageListing

	b, err := rl.ImageListing(ctx, ids)
	if err == nil {
		err = errors.Wrap(json.Unmarshal(b, &l), "invalid image listing")
	}

	if err == nil {
		if l.Images == nil {
			l.Images = map[manifest.ID]*listedImage{}
		}

		return &l
	}

	failed := &imageListing{Images: map[manifest.ID]*listedImage{}, Sources: []*listedSource{}}
	msg := "unable to get the image listing from the repository server: " + err.Error()

	for _, m := range mans {
		failed.Images[m.ID] = &listedImage{Error: msg}

		if failed.source(m.Source) == nil {
			failed.Sources = append(failed.Sources, &listedSource{Source: m.Source, Error: msg})
		}
	}

	return failed
}

// listImages returns the listing of mans, which are among all, the images of
// rep (nil when the space is not needed): from its repository server if it
// works it out, otherwise worked out here.
func listImages(ctx context.Context, srv imageListingHost, rep repo.Repository, mans, all []*snapshot.Manifest) *imageListing {
	if rl, ok := rep.(repo.RemoteImageListing); ok && rl.SupportsImageListing() {
		return fetchImageListing(ctx, rl, mans)
	}

	return buildImageListing(ctx, srv, rep, mans, all)
}

// imageMetadataOf returns the metadata of the images mans from the image
// listing, which keeps it, rather than reading it from the repository each
// time: nil for an image whose metadata cannot be read.
func imageMetadataOf(ctx context.Context, srv imageListingHost, rep repo.Repository, mans []*snapshot.Manifest) func(m *snapshot.Manifest) *image.Metadata {
	l := listImages(ctx, srv, rep, mans, nil)

	return func(m *snapshot.Manifest) *image.Metadata {
		if li := l.Images[m.ID]; li != nil {
			return li.Metadata
		}

		return nil
	}
}

// fillImageBytesRead is image.FillBytesRead with the metadata from the image
// listing.
func fillImageBytesRead(ctx context.Context, srv imageListingHost, rep repo.Repository, mans []*snapshot.Manifest) {
	var need []*snapshot.Manifest

	for _, m := range mans {
		if image.NeedsBytesRead(m) {
			need = append(need, m)
		}
	}

	if len(need) > 0 {
		image.FillBytesReadFrom(need, imageMetadataOf(ctx, srv, rep, need))
	}
}

// ImageListing implements reposerver.ImageLister: the listing of the images
// with the given IDs that authz may read, with the space of their sources.
func (s *Server) ImageListing(ctx context.Context, authz auth.AuthorizationInfo, ids []manifest.ID) ([]byte, error) {
	rep := s.Repository()
	if rep == nil {
		return nil, errors.New("not connected to a repository")
	}

	readable, err := image.ListSnapshotsWhere(ctx, rep, func(labels map[string]string) bool {
		return authz.ManifestAccessLevel(labels) >= auth.AccessLevelRead
	})
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	asked := make(map[manifest.ID]bool, len(ids))
	for _, id := range ids {
		asked[id] = true
	}

	var describe []*snapshot.Manifest

	for _, m := range readable {
		if asked[m.ID] {
			describe = append(describe, m)
		}
	}

	b, err := json.Marshal(buildImageListing(ctx, s, rep, describe, readable))

	return b, errors.Wrap(err, "unable to encode the image listing")
}

// SessionFlushed implements reposerver.FlushObserver: a client that wrote an
// image flushes it, and its listing is worked out while the storage is
// awake, before a client lists it.
func (s *Server) SessionFlushed() {
	s.precomputeImageListing()
}

// precomputeImageListing works out in the background the listing of the
// images of the server's repository, if it is direct, so that it is ready
// before a client asks: what was read is kept, and the space of a source is
// calculated whenever its images change.
func (s *Server) precomputeImageListing() {
	s.imageListingRunner.trigger(&s.imageWork, func(ctx context.Context, rep repo.Repository) {
		if _, ok := rep.(repo.DirectRepository); !ok {
			return
		}

		mans, err := image.ListSnapshots(ctx, rep)
		if err != nil {
			userLog(ctx).Debugf("unable to list images: %v", err)
			return
		}

		s.imageDetailsCache().keepOnly(ctx, mans)
		buildImageListing(ctx, s, rep, mans, mans)
	})
}

// cacheFilePath is the file name in the cache directory of the repository
// that configFile connects to, or "" when it has none.
func cacheFilePath(ctx context.Context, configFile, name string) string {
	if configFile == "" {
		return ""
	}

	opt, err := repo.GetCachingOptions(ctx, configFile)
	if err != nil || opt.CacheDirectory == "" {
		return ""
	}

	return filepath.Join(opt.CacheDirectory, name)
}

// coalescedRunner runs work in the background, one at a time: work asked for
// while other work runs replaces any that waits, and runs after it.
type coalescedRunner struct {
	mu sync.Mutex

	// +checklocks:mu
	next func(ctx context.Context, rep repo.Repository)
	// +checklocks:mu
	running bool
}

// trigger runs f as work of w, after the work that runs.
func (r *coalescedRunner) trigger(w *backgroundWork, f func(ctx context.Context, rep repo.Repository)) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.next = f

	if r.running {
		return
	}

	r.running = w.spawn(r.loop)
}

func (r *coalescedRunner) loop(ctx context.Context, rep repo.Repository) {
	for {
		r.mu.Lock()

		f := r.next
		r.next = nil

		// work stopped: what waits is for a repository that is closed
		if f == nil || ctx.Err() != nil {
			r.next = nil
			r.running = false
			r.mu.Unlock()

			return
		}

		r.mu.Unlock()

		f(ctx, rep)
	}
}
