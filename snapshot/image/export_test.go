package image

import (
	"context"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/object"
)

// ObjectContentsForTest exposes objectContents to external tests.
func ObjectContentsForTest(ctx context.Context, rep repo.Repository, oid object.ID) ([]content.ID, error) {
	return objectContents(ctx, rep, oid)
}

// VerifyVolumeObjectForTest runs the check Create makes of each volume.
func VerifyVolumeObjectForTest(ctx context.Context, rep repo.RepositoryWriter, oid object.ID, logf func(format string, args ...any)) error {
	opt := &CreateOptions{Logf: logf}

	return opt.verifyVolumeObject(ctx, rep, oid, "test")
}
