package server

import (
	"bytes"
	"context"
	"encoding/json"
	"hash/fnv"
	"os"
	"slices"
	"strconv"
	"sync"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/atomicfile"
	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/reposerver"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
	"github.com/kopia/kopia/snapshot/image/imagecompare"
	"github.com/kopia/kopia/snapshot/image/imagerestore"
)

const (
	// imageComparesFileName is the file in the repository's cache directory
	// that keeps the comparisons worked out, which never change, across
	// server restarts.
	imageComparesFileName = "image-compares.json"

	// maxKeptImageCompares is how many comparisons worked out are kept.
	maxKeptImageCompares = 50

	// maxImageCompareSample bounds the chunks a comparison reads: each one
	// sampled is read from both images.
	maxImageCompareSample = 10000
)

// imageCompareJobs works out comparisons of images in the background, one at
// a time, and keeps them. A server with a direct repository does so for all
// of its clients, which ask for them (the "compare" image service): the
// comparison reads chunks from both images, and the MFT of each NTFS volume,
// which is quick next to the storage and slow through a repository server.
type imageCompareJobs struct {
	mu sync.Mutex

	// +checklocks:mu
	jobs map[string]*serverapi.ImageCompareJob

	// +checklocks:mu
	file string
	// +checklocks:mu
	loaded bool

	// turn lets one comparison run at a time.
	turn sync.Mutex
}

// imageCompareKey identifies a comparison: the sample is chosen from the
// images, so asking again gives the same comparison.
func imageCompareKey(req *serverapi.ImageCompareRequest) string {
	return string(req.Older) + "/" + string(req.Newer) + "/" + strconv.Itoa(req.Sample) + "/" + strconv.FormatBool(req.Files)
}

// imageCompareSeed picks the chunk sample of a comparison from its key.
func imageCompareSeed(key string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(key))

	return h.Sum64() | 1
}

// setFile sets where comparisons are kept, from file called before the first
// use only.
func (c *imageCompareJobs) setFile(file func() string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.loaded {
		c.file = file()
	}
}

// get returns a copy of the comparison with key, nil if there is none.
func (c *imageCompareJobs) get(ctx context.Context, key string) *serverapi.ImageCompareJob {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.loadLocked(ctx)

	if j := c.jobs[key]; j != nil {
		cp := *j
		return &cp
	}

	return nil
}

// update changes the comparison with key under the lock.
func (c *imageCompareJobs) update(key string, f func(j *serverapi.ImageCompareJob)) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if j := c.jobs[key]; j != nil {
		f(j)
	}
}

// request returns the comparison asked for: worked out, being worked out, or
// started now in w when req.Start is set. A comparison that failed starts
// again.
func (c *imageCompareJobs) request(ctx context.Context, w *backgroundWork, req *serverapi.ImageCompareRequest) *serverapi.ImageCompareJob {
	key := imageCompareKey(req)

	c.mu.Lock()
	c.loadLocked(ctx)

	if j := c.jobs[key]; j != nil && (j.State != serverapi.ImageCompareFailed || !req.Start) {
		cp := *j
		c.mu.Unlock()

		return &cp
	}

	if !req.Start {
		c.mu.Unlock()

		return &serverapi.ImageCompareJob{Older: req.Older, Newer: req.Newer, Sample: req.Sample, Files: req.Files, State: serverapi.ImageCompareNone}
	}

	j := &serverapi.ImageCompareJob{Older: req.Older, Newer: req.Newer, Sample: req.Sample, Files: req.Files, State: serverapi.ImageCompareQueued}
	c.jobs[key] = j
	c.mu.Unlock()

	// the comparison outlives the request, until the repository closes
	if !w.spawn(func(ctx context.Context, rep repo.Repository) { c.run(ctx, rep, key) }) { //nolint:contextcheck
		c.update(key, func(j *serverapi.ImageCompareJob) {
			j.State, j.Error = serverapi.ImageCompareFailed, "the server is not connected to a repository"
		})
	}

	return c.get(ctx, key)
}

// run works out the comparison with key from rep, after the one running.
func (c *imageCompareJobs) run(ctx context.Context, rep repo.Repository, key string) {
	c.turn.Lock()
	defer c.turn.Unlock()

	j := c.get(ctx, key)
	if j == nil {
		return
	}

	started := clock.Now()

	c.update(key, func(j *serverapi.ImageCompareJob) {
		j.State, j.StartedAt = serverapi.ImageCompareRunning, &started
	})

	res, err := compareImages(ctx, rep, j, imageCompareSeed(key), func(volume, stage string, done, total int64) {
		c.update(key, func(j *serverapi.ImageCompareJob) {
			j.Volume, j.Stage, j.Done, j.Total = volume, stage, done, total
		})
	})

	finished := clock.Now()

	c.update(key, func(j *serverapi.ImageCompareJob) {
		j.FinishedAt = &finished
		j.Volume, j.Stage, j.Done, j.Total = "", "", 0, 0

		if err != nil {
			j.State, j.Error = serverapi.ImageCompareFailed, err.Error()
			return
		}

		j.State, j.Result = serverapi.ImageCompareDone, res
	})

	if err == nil {
		c.save(ctx)
	}
}

// compareImages compares the images of j from rep.
func compareImages(ctx context.Context, rep repo.Repository, j *serverapi.ImageCompareJob, seed uint64, progress func(volume, stage string, done, total int64)) (res *imagecompare.Result, err error) {
	// the images may be crafted by any client that may read them: a bug
	// comparing them fails the comparison, not the server
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, errors.Errorf("comparing the images failed: %v", r)
		}
	}()

	olderMan, err := snapshot.LoadSnapshot(ctx, rep, j.Older)
	if err != nil {
		return nil, errors.Wrap(err, "unable to load the older image")
	}

	newerMan, err := snapshot.LoadSnapshot(ctx, rep, j.Newer)
	if err != nil {
		return nil, errors.Wrap(err, "unable to load the newer image")
	}

	older, err := imagerestore.LoadSnapshot(ctx, rep, olderMan)
	if err != nil {
		return nil, errors.Wrapf(err, "image %v", olderMan.ID)
	}

	newer, err := imagerestore.LoadSnapshot(ctx, rep, newerMan)
	if err != nil {
		return nil, errors.Wrapf(err, "image %v", newerMan.ID)
	}

	res, err = imagecompare.Compare(ctx, rep, older, newer, imagecompare.Options{
		Sample:   j.Sample,
		Seed:     seed,
		Files:    j.Files,
		Progress: progress,
	})

	return res, errors.Wrap(err, "unable to compare the images")
}

// loadLocked reads the comparisons kept by an earlier server, once.
//
// +checklocks:c.mu
func (c *imageCompareJobs) loadLocked(ctx context.Context) {
	if c.jobs == nil {
		c.jobs = map[string]*serverapi.ImageCompareJob{}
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
			userLog(ctx).Debugf("unable to read saved image comparisons: %v", err)
		}

		return
	}

	var kept []*serverapi.ImageCompareJob
	if err := json.Unmarshal(b, &kept); err != nil {
		userLog(ctx).Debugf("unable to parse saved image comparisons: %v", err)
		return
	}

	for _, j := range kept {
		if j.State == serverapi.ImageCompareDone && j.Result != nil {
			c.jobs[imageCompareKey(&serverapi.ImageCompareRequest{Older: j.Older, Newer: j.Newer, Sample: j.Sample, Files: j.Files})] = j
		}
	}
}

// save keeps the newest comparisons worked out. Failing only means working
// them out again after a restart.
func (c *imageCompareJobs) save(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var done []*serverapi.ImageCompareJob

	for _, j := range c.jobs {
		if j.State == serverapi.ImageCompareDone && j.FinishedAt != nil {
			done = append(done, j)
		}
	}

	slices.SortFunc(done, func(a, b *serverapi.ImageCompareJob) int { return b.FinishedAt.Compare(*a.FinishedAt) })

	if len(done) > maxKeptImageCompares {
		for _, j := range done[maxKeptImageCompares:] {
			delete(c.jobs, imageCompareKey(&serverapi.ImageCompareRequest{Older: j.Older, Newer: j.Newer, Sample: j.Sample, Files: j.Files}))
		}

		done = done[:maxKeptImageCompares]
	}

	if c.file == "" {
		return
	}

	b, err := json.Marshal(done)
	if err != nil {
		userLog(ctx).Debugf("unable to encode image comparisons: %v", err)
		return
	}

	if err := atomicfile.Write(c.file, bytes.NewReader(b)); err != nil {
		userLog(ctx).Debugf("unable to save image comparisons: %v", err)
	}
}

// imageCompareHost is what comparing images needs of a server.
type imageCompareHost interface {
	getOptions() *Options
	imageCompareJobs() *imageCompareJobs
	imageBackgroundWork() *backgroundWork
}

// requestImageCompare checks a comparison asked for on rep, by a client with
// access authz (nil for full access), and returns it as far as it got from
// the server's comparisons. The older image is put first.
func requestImageCompare(ctx context.Context, srv imageCompareHost, rep repo.Repository, authz auth.AuthorizationInfo, req serverapi.ImageCompareRequest) (*serverapi.ImageCompareJob, error) {
	if authz != nil && authz.ContentAccessLevel() < auth.AccessLevelRead {
		return nil, reposerver.ErrAccessDenied
	}

	older, err := loadImageToCompare(ctx, rep, authz, req.Older)
	if err != nil {
		return nil, err
	}

	newer, err := loadImageToCompare(ctx, rep, authz, req.Newer)
	if err != nil {
		return nil, err
	}

	switch {
	case older.ID == newer.ID:
		return nil, errors.New("both are the same image")
	case older.Source != newer.Source:
		return nil, errors.New("the images are of different disks")
	case older.StartTime.After(newer.StartTime):
		req.Older, req.Newer = req.Newer, req.Older
	}

	if req.Sample <= 0 {
		req.Sample = imagecompare.DefaultSample
	}

	req.Sample = min(req.Sample, maxImageCompareSample)

	cfg := srv.getOptions().ConfigFile
	jobs := srv.imageCompareJobs()

	jobs.setFile(func() string { return cacheFilePath(ctx, cfg, imageComparesFileName) })

	return jobs.request(ctx, srv.imageBackgroundWork(), &req), nil
}

// loadImageToCompare loads the image with id, which authz must be able to
// read: an image it may not read is reported as not found.
func loadImageToCompare(ctx context.Context, rep repo.Repository, authz auth.AuthorizationInfo, id manifest.ID) (*snapshot.Manifest, error) {
	m := &snapshot.Manifest{}

	em, err := rep.GetManifest(ctx, id, m)
	if err == nil && authz != nil && authz.ManifestAccessLevel(em.Labels) < auth.AccessLevelRead {
		err = manifest.ErrNotFound
	}

	if err != nil {
		return nil, errors.Wrapf(err, "image %v", id)
	}

	m.ID = id

	if em.Labels[manifest.TypeLabelKey] != snapshot.ManifestType || m.Tags[image.TagKey] != image.TagValue {
		return nil, errors.Errorf("%v is not an image", id)
	}

	return m, nil
}
