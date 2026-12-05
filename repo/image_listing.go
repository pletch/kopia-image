package repo

import (
	"context"

	"github.com/kopia/kopia/repo/manifest"
)

// RemoteImageListing is implemented by a repository client whose server
// works out what listing disk images shows beyond their manifests, once for
// all of its clients, so that each client need not read it from the
// repository.
type RemoteImageListing interface {
	// SupportsImageListing reports whether the server answers ImageListing.
	SupportsImageListing() bool

	// ImageListing returns the server's listing of the images with the given
	// manifest IDs, JSON-encoded.
	ImageListing(ctx context.Context, ids []manifest.ID) ([]byte, error)
}
