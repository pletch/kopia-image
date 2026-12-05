package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/acl"
	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/image"
)

const listingTestPassword = "pass1234"

// listingTestServer is a repository server whose computers may add their own
// snapshots and whose admin may read every computer's.
type listingTestServer struct {
	env *repotesting.Environment
	srv *Server
	url string
	fp  string
}

func startListingTestServer(ctx context.Context, t *testing.T) *listingTestServer {
	t.Helper()

	_, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	for _, e := range []*acl.Entry{
		{User: "*@*", Target: auth.ContentRule, Access: acl.AccessLevelAppend},
		{User: "*@*", Target: acl.TargetRule{
			manifest.TypeLabelKey:  snapshot.ManifestType,
			snapshot.UsernameLabel: acl.OwnUser,
			snapshot.HostnameLabel: acl.OwnHost,
		}, Access: acl.AccessLevelAppend},
		{User: "admin@server", Target: acl.TargetRule{manifest.TypeLabelKey: snapshot.ManifestType}, Access: acl.AccessLevelRead},
	} {
		require.NoError(t, acl.AddACL(ctx, env.RepositoryWriter, e, false))
	}

	require.NoError(t, env.RepositoryWriter.Flush(ctx))

	// the server keeps what it works out in the repository's cache directory
	require.NoError(t, repo.SetCachingOptions(ctx, env.ConfigFile(), &content.CachingOptions{
		CacheDirectory:        testutil.TempDirectory(t),
		ContentCacheSizeBytes: 1 << 20,
	}))

	rep, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{})
	require.NoError(t, err)

	srv, err := New(ctx, &Options{
		ConfigFile:      env.ConfigFile(),
		PasswordPersist: passwordpersist.File(),
		Authorizer:      auth.DefaultAuthorizer(),
		Authenticator: auth.CombineAuthenticators(
			auth.AuthenticateSingleUser("system@pc", listingTestPassword),
			auth.AuthenticateSingleUser("system@other", listingTestPassword),
			auth.AuthenticateSingleUser("admin@server", listingTestPassword),
		),
		RefreshInterval: time.Hour,
	})
	require.NoError(t, err)

	require.NoError(t, srv.SetRepository(ctx, rep))
	t.Cleanup(func() { srv.SetRepository(testlogging.ContextForCleanup(t), nil) })

	m := mux.NewRouter()
	srv.SetupControlAPIHandlers(m)

	hs := httptest.NewUnstartedServer(srv.GRPCRouterHandler(m))
	hs.EnableHTTP2 = true
	hs.StartTLS()
	t.Cleanup(hs.Close)

	fp := sha256.Sum256(hs.Certificate().Raw)

	return &listingTestServer{env: env, srv: srv, url: hs.URL, fp: hex.EncodeToString(fp[:])}
}

// open connects a computer to the repository server, and returns the
// repository and KopiaUI's server on the computer, not connected to it.
func (s *listingTestServer) open(ctx context.Context, t *testing.T, user, host string) (repo.Repository, *Server) {
	t.Helper()

	cfg := filepath.Join(t.TempDir(), "client.config")
	require.NoError(t, repo.ConnectAPIServer(ctx, cfg, &repo.APIServerInfo{
		BaseURL:                             s.url,
		TrustedServerCertificateFingerprint: s.fp,
	}, listingTestPassword, &repo.ConnectOptions{
		Username:       user,
		Hostname:       host,
		CacheDirectory: testutil.TempDirectory(t),
	}))

	rep, err := repo.Open(ctx, cfg, listingTestPassword, &repo.Options{})
	require.NoError(t, err)

	t.Cleanup(func() { rep.Close(testlogging.ContextForCleanup(t)) })

	ui, err := New(ctx, &Options{ConfigFile: cfg, PasswordPersist: passwordpersist.File(), Authorizer: auth.LegacyAuthorizer(), RefreshInterval: time.Hour})
	require.NoError(t, err)

	return rep, ui
}

// createImageThrough writes an image of a disk of the repository's host
// through rep, its data made from fill.
func createImageThrough(ctx context.Context, t *testing.T, rep repo.Repository, fill byte) *snapshot.Manifest {
	t.Helper()

	const diskGUID = "0f6ab3f2-1c3d-4e5f-8a9b-0c1d2e3f4a51"

	data := make([]byte, 3<<20)
	for i := range data {
		data[i] = byte(i) ^ fill
	}

	path, err := image.DiskSourcePath(diskGUID)
	require.NoError(t, err)

	co := rep.ClientOptions()

	var man *snapshot.Manifest

	require.NoError(t, repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "image"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		var cerr error

		man, _, cerr = image.Create(ctx, w, &image.CreateOptions{
			Source: snapshot.SourceInfo{Host: co.Hostname, UserName: co.Username, Path: path},
			Layout: &image.Layout{
				DiskGUID:   diskGUID,
				SectorSize: 512,
				DiskSize:   1 << 30,
				Partitions: []image.Partition{{
					Number: 1, TypeGUID: image.PartitionTypeBasicData, UniqueGUID: "11111111-2222-4333-8444-555555555551",
					Offset: 1 << 20, Length: int64(len(data)), Name: "data",
				}},
			},
			Volumes: []image.VolumeSource{{
				PartitionNumber: 1, Label: "D", Kind: image.VolumeKindRaw, Size: int64(len(data)),
				Open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil },
			}},
		})

		return cerr
	}))

	return man
}

// listImagesAPI lists the images as KopiaUI's server ui does, connected to
// rep, once the space of every disk is calculated.
func listImagesAPI(t *testing.T, ui *Server, rep repo.Repository) *serverapi.ImagesResponse {
	t.Helper()

	var resp *serverapi.ImagesResponse

	require.Eventually(t, func() bool {
		v, apiErr := handleImagesList(t.Context(), requestContext{
			req: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/images?all=1", http.NoBody),
			rep: rep,
			srv: ui,
		})
		require.Nil(t, apiErr)

		resp, _ = v.(*serverapi.ImagesResponse)
		require.NotNil(t, resp)

		for _, s := range resp.Space {
			if s.Pending {
				return false
			}
		}

		return true
	}, 30*time.Second, 20*time.Millisecond)

	return resp
}

// The repository server works out the image listing as soon as an image is
// written, before any client asks, and a client gets it from the server: the
// same listing the server shows, without working anything out itself.
func TestImageListing_throughRepositoryServer(t *testing.T) {
	ctx := testlogging.Context(t)
	s := startListingTestServer(ctx, t)

	pc, _ := s.open(ctx, t, "system", "pc")
	m1 := createImageThrough(ctx, t, pc, 1)
	m2 := createImageThrough(ctx, t, pc, 2)

	// worked out by the server after the flush, with no client asking
	require.Eventually(t, func() bool {
		s.srv.imageDetails.mu.Lock()
		described := s.srv.imageDetails.entries[m1.ID] != nil && s.srv.imageDetails.entries[m2.ID] != nil
		s.srv.imageDetails.mu.Unlock()

		s.srv.imageSpace.mu.Lock()
		e := s.srv.imageSpace.entries[m1.Source]
		calculated := e != nil && e.done && e.key == imageSetKey([]*snapshot.Manifest{m1, m2})
		s.srv.imageSpace.mu.Unlock()

		return described && calculated
	}, 30*time.Second, 20*time.Millisecond)

	admin, ui := s.open(ctx, t, "admin", "server")

	got := listImagesAPI(t, ui, admin)
	require.Len(t, got.Images, 2)
	require.Len(t, got.Space, 1)
	require.Empty(t, got.Space[0].Error)
	require.NotNil(t, got.Space[0].StoredBytes)

	for _, img := range got.Images {
		require.Empty(t, img.MetadataError)
		require.Equal(t, "0f6ab3f2-1c3d-4e5f-8a9b-0c1d2e3f4a51", img.DiskGUID)
		require.Equal(t, int64(1<<30), img.DiskSize)
		require.NotNil(t, img.ExclusiveBytes)
	}

	// the same as the server's own listing
	s.srv.serverMutex.RLock()
	serverRep := s.srv.rep
	s.srv.serverMutex.RUnlock()

	want := listImagesAPI(t, s.srv, serverRep)
	want.LocalHost, want.LocalUsername = got.LocalHost, got.LocalUsername
	require.Equal(t, want, got)

	// the client read no image files and calculated nothing
	ui.imageDetails.mu.Lock()
	require.Empty(t, ui.imageDetails.entries)
	ui.imageDetails.mu.Unlock()

	ui.imageSpace.mu.Lock()
	require.Empty(t, ui.imageSpace.entries)
	ui.imageSpace.mu.Unlock()
}

// A client gets the listing only of the images it may read, whatever it asks
// for.
func TestImageListing_onlyReadableImages(t *testing.T) {
	ctx := testlogging.Context(t)
	s := startListingTestServer(ctx, t)

	pc, _ := s.open(ctx, t, "system", "pc")
	m := createImageThrough(ctx, t, pc, 1)

	other, _ := s.open(ctx, t, "system", "other")

	rl, ok := other.(repo.RemoteImageListing)
	require.True(t, ok)
	require.True(t, rl.SupportsImageListing())

	b, err := rl.ImageListing(ctx, []manifest.ID{m.ID})
	require.NoError(t, err)

	var l imageListing
	require.NoError(t, json.Unmarshal(b, &l))
	require.Empty(t, l.Images)
	require.Empty(t, l.Sources)

	// the computer that wrote it gets it
	pcListing, ok := pc.(repo.RemoteImageListing)
	require.True(t, ok)

	b, err = pcListing.ImageListing(ctx, []manifest.ID{m.ID})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &l))
	require.Contains(t, l.Images, m.ID)
	require.Len(t, l.Sources, 1)
}

// fakeRemoteListing is a repository whose server answers image listings as
// set, or not at all.
type fakeRemoteListing struct {
	repo.Repository

	supported bool
	err       error
}

func (r *fakeRemoteListing) SupportsImageListing() bool { return r.supported }

func (r *fakeRemoteListing) ImageListing(context.Context, []manifest.ID) ([]byte, error) {
	return nil, r.err
}

// A client of a server that does not work out image listings, an older one,
// works it out itself; one whose server fails to tells why for each image.
func TestImageListing_olderServerAndFailure(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	m := createImageThrough(ctx, t, env.Repository, 1)

	ui, err := New(ctx, &Options{PasswordPersist: passwordpersist.File(), Authorizer: auth.LegacyAuthorizer(), RefreshInterval: time.Hour})
	require.NoError(t, err)

	// as SetRepository does
	ui.imageWork.start(ctx, env.Repository)
	t.Cleanup(ui.imageWork.stop)

	older := &fakeRemoteListing{Repository: env.Repository}

	resp := listImagesAPI(t, ui, older)
	require.Len(t, resp.Images, 1)
	require.Empty(t, resp.Images[0].MetadataError)
	require.NotNil(t, resp.Space[0].StoredBytes)

	failing := &fakeRemoteListing{Repository: env.Repository, supported: true, err: errors.New("boom")}

	resp = listImagesAPI(t, ui, failing)
	require.Len(t, resp.Images, 1)
	require.Equal(t, m.ID, resp.Images[0].ID)
	require.Contains(t, resp.Images[0].MetadataError, "boom")
	require.Contains(t, resp.Space[0].Error, "boom")
}

// The details read of images are saved: a server started again reads no
// image files.
func TestImageDetailsCache_survivesRestart(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	m := createImageThrough(ctx, t, env.Repository, 1)

	file := filepath.Join(testutil.TempDirectory(t), imageDetailsFileName)

	var c imageDetailsCache

	c.setFile(func() string { return file })

	l, md, err := c.get(ctx, env.RepositoryWriter, m)
	require.NoError(t, err)
	c.save(ctx)

	rep := &countingRepo{Repository: env.RepositoryWriter}

	var c2 imageDetailsCache

	c2.setFile(func() string { return file })

	l2, md2, err := c2.get(ctx, rep, m)
	require.NoError(t, err)
	require.Zero(t, rep.opens.Load())
	require.Equal(t, l, l2)
	require.Equal(t, md, md2)

	// a deleted image is forgotten, and so is its saved file
	c2.keepOnly(ctx, nil)
	c2.save(ctx)

	var c3 imageDetailsCache

	c3.setFile(func() string { return file })
	c3.mu.Lock()
	c3.loadLocked(ctx)
	require.Empty(t, c3.entries)
	c3.mu.Unlock()
}

// Through a repository server, the size of an image whose manifest does not
// record what was read comes from the server's image listing, and the
// client reads no image files.
func TestFillImageBytesRead_throughRepositoryServer(t *testing.T) {
	ctx := testlogging.Context(t)
	s := startListingTestServer(ctx, t)

	pc, ui := s.open(ctx, t, "system", "pc")
	m := createImageThrough(ctx, t, pc, 1)
	require.NotNil(t, m.ImageBytesRead)

	want := *m.ImageBytesRead

	// as a manifest written before ImageBytesRead was recorded
	old := *m
	old.ImageBytesRead = nil

	fillImageBytesRead(ctx, ui, pc, []*snapshot.Manifest{&old})
	require.NotNil(t, old.ImageBytesRead)
	require.Equal(t, want, *old.ImageBytesRead)

	ui.imageDetails.mu.Lock()
	require.Empty(t, ui.imageDetails.entries)
	ui.imageDetails.mu.Unlock()

	// a manifest that records it is left alone, and asks nothing
	fillImageBytesRead(ctx, ui, &fakeRemoteListing{supported: true, err: errors.New("not asked")}, []*snapshot.Manifest{m})
	require.Equal(t, want, *m.ImageBytesRead)
}

// The driver inventory takes the newest image with drivers of each computer.
func TestDriverInventoryOf(t *testing.T) {
	at := func(host string, minute int) *snapshot.Manifest {
		return &snapshot.Manifest{
			ID:        manifest.ID(host + string(rune('a'+minute))),
			Source:    snapshot.SourceInfo{Host: host},
			StartTime: fs.UTCTimestampFromTime(time.Date(2026, 12, 5, 10, minute, 0, 0, time.UTC)),
		}
	}

	pcOld, pcNew, laptop := at("pc", 1), at("pc", 2), at("laptop", 1)

	md := map[manifest.ID]*image.Metadata{
		pcOld.ID:  {Drivers: []image.Driver{{INF: "old.inf"}}},
		pcNew.ID:  {}, // no drivers: the older image's are listed
		laptop.ID: {Drivers: []image.Driver{{INF: "net.inf"}}},
	}

	inv := image.DriverInventoryOf([]*snapshot.Manifest{pcOld, laptop, pcNew}, func(m *snapshot.Manifest) *image.Metadata { return md[m.ID] })
	require.Len(t, inv, 2)
	require.Equal(t, "laptop", inv[0].Host)
	require.Equal(t, "pc", inv[1].Host)
	require.Equal(t, pcOld.ID, inv[1].ImageID)
}
