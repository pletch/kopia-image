package image

import (
	"context"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/compression"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/object"
)

// contentRewriter is the part of a repository server client that reads and
// writes single contents.
type contentRewriter interface {
	GetContent(ctx context.Context, contentID content.ID) ([]byte, error)
	WriteContent(ctx context.Context, data gather.Bytes, prefix content.IDPrefix, comp compression.HeaderID) (content.ID, error)
}

// verifyVolumeObject checks that the repository holds every content of the
// image object of a volume, like VerifyObject, and repairs contents marked
// deleted instead of failing on them.
//
// A content gets marked deleted while the image is written when the volume
// reuses a content that an older image left unreferenced and maintenance
// collects it before anything refers to it again. Its data is still in the
// repository, so the content is written again, which stores it unmarked:
// directly, by undeleting it; through a repository server, by reading it and
// sending it back, which the server stores again because its copy is marked.
//
// A content still marked after that is tolerated with a warning: once the
// image (or a checkpoint) refers to it, the next snapshot garbage collection
// undeletes it, before maintenance would drop it.
func (opt *CreateOptions) verifyVolumeObject(ctx context.Context, rep repo.RepositoryWriter, oid object.ID, name string) error {
	infos, err := lookupObjectContents(ctx, rep, oid, ContentLookups, opt.Progress.checkedChunks)
	if err != nil {
		return err
	}

	deleted := deletedContents(infos)
	if len(deleted) == 0 {
		return nil
	}

	opt.logf("%v of the %v contents of %v are marked deleted in the repository, likely by maintenance running during the upload; writing them again", len(deleted), len(infos), name)

	if err := opt.rewriteContents(ctx, rep, deleted, infos); err != nil {
		return err
	}

	if err := rep.Flush(ctx); err != nil {
		return errors.Wrapf(err, "unable to flush the repaired contents of %v", name)
	}

	var still []content.ID

	for _, id := range deleted {
		info, err := rep.ContentInfo(ctx, id)
		if err != nil {
			return errors.Wrapf(err, "error getting content info for %v", id)
		}

		if info.Deleted {
			still = append(still, id)
		}
	}

	if len(still) == 0 {
		opt.logf("Repaired the %v contents of %v that were marked deleted", len(deleted), name)
		return nil
	}

	opt.logf("Warning: %v contents of %v are still marked deleted, such as %v; the image keeps them, and the next maintenance restores them because the image refers to them", len(still), name, still[0])

	return nil
}

// rewriteContents writes the given contents again, so the repository stores
// them unmarked. A content that cannot be read fails the image: its data is
// gone. One that cannot be written is left for verifyVolumeObject to tolerate.
func (opt *CreateOptions) rewriteContents(ctx context.Context, rep repo.RepositoryWriter, ids []content.ID, infos map[content.ID]content.Info) error {
	if dw, ok := rep.(repo.DirectRepositoryWriter); ok {
		for _, id := range ids {
			if err := dw.ContentManager().UndeleteContent(ctx, id); err != nil {
				opt.logf("Unable to undelete content %v: %v", id, err)
			}
		}

		return nil
	}

	rw, ok := rep.(contentRewriter)
	if !ok {
		opt.logf("The repository connection cannot write single contents, so contents marked deleted are left for maintenance to restore")
		return nil
	}

	for _, id := range ids {
		data, err := rw.GetContent(ctx, id)
		if err != nil {
			return errors.Wrapf(err, "unable to read content %v, which is marked deleted", id)
		}

		got, err := rw.WriteContent(ctx, gather.FromSlice(data), id.Prefix(), opt.rewriteCompression(id, infos[id]))
		if err != nil {
			opt.logf("Unable to write content %v again: %v", id, err)
			continue
		}

		if got != id {
			return errors.Errorf("content %v written again came back as %v", id, got)
		}
	}

	return nil
}

// rewriteCompression is the compression to write a content again with: the
// one it is stored with if the repository reports it, which a repository
// server does not, otherwise the one the image writes such contents with.
func (opt *CreateOptions) rewriteCompression(id content.ID, info content.Info) compression.HeaderID {
	if info.CompressionHeaderID != 0 {
		return info.CompressionHeaderID
	}

	name := opt.Compressor
	if id.HasPrefix() {
		name = opt.MetadataCompressor
	}

	if c := compression.ByName[name]; c != nil {
		return c.HeaderID()
	}

	return 0
}
