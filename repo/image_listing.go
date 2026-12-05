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

// RemoteImageService is implemented by a repository client whose server works
// out things about disk images for all of its clients, such as the
// comparison of two images, rather than each client reading the repository
// for them.
type RemoteImageService interface {
	// SupportsImageService reports whether the server answers method.
	SupportsImageService(method string) bool

	// CallImageService calls method of the server with JSON-encoded args
	// and returns its JSON-encoded result.
	CallImageService(ctx context.Context, method string, args []byte) ([]byte, error)
}
