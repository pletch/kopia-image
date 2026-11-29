package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
)

// serverClientRepository is a repository opened through a repository server:
// it is not a direct repository.
type serverClientRepository struct {
	repo.Repository
}

// sourcesServer is a server with the given sources.
type sourcesServer struct {
	serverInterface

	sources map[snapshot.SourceInfo]*sourceManager
}

func (s sourcesServer) snapshotAllSourceManagers() map[snapshot.SourceInfo]*sourceManager {
	return s.sources
}

// The web UI offers to show other users' folders when it lists any: a direct
// connection reads every user's, and a repository server those its access
// rules allow.
func TestSourcesListMultiUser(t *testing.T) {
	_, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)

	co := env.Repository.ClientOptions()
	own := snapshot.SourceInfo{Host: co.Hostname, UserName: co.Username, Path: "/own"}
	other := snapshot.SourceInfo{Host: "desktop", UserName: "tim", Path: "/docs"}
	otherImage := snapshot.SourceInfo{Host: "desktop", UserName: "tim", Path: "image:disk:0f6ab3f2-1c3d-4e5f-8a9b-0c1d2e3f4a51"}

	list := func(rep repo.Repository, sources ...snapshot.SourceInfo) *serverapi.SourcesResponse {
		t.Helper()

		srv := sourcesServer{sources: map[snapshot.SourceInfo]*sourceManager{}}
		for _, src := range sources {
			srv.sources[src] = newSourceManager(src, nil, rep)
		}

		resp, apiErr := handleSourcesList(t.Context(), requestContext{
			req: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources", http.NoBody),
			rep: rep,
			srv: srv,
		})
		require.Nil(t, apiErr)

		sr, ok := resp.(*serverapi.SourcesResponse)
		require.True(t, ok)

		return sr
	}

	throughServer := serverClientRepository{env.Repository}

	// through a repository server: only when other users' folders are listed
	require.False(t, list(throughServer, own).MultiUser)
	require.True(t, list(throughServer, own, other).MultiUser)
	require.Len(t, list(throughServer, own, other).Sources, 2)

	// other users' disk images are not folders
	require.False(t, list(throughServer, own, otherImage).MultiUser)

	// a direct connection, as before
	require.True(t, list(env.Repository, own).MultiUser)
}
