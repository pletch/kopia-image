package image

import (
	"context"
	"encoding/json"
	"io"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotfs"
)

// maxMetadataSize bounds the image.json read from a snapshot.
const maxMetadataSize = 16 << 20

// ListSnapshots returns the complete image snapshots of every host, in no
// particular order. Checkpoints of runs in progress or failed are left out:
// they are not images.
func ListSnapshots(ctx context.Context, rep repo.Repository) ([]*snapshot.Manifest, error) {
	return ListSnapshotsWhere(ctx, rep, nil)
}

// ListSnapshotsWhere is ListSnapshots of the snapshots whose manifest labels
// keep accepts; nil keeps all. A repository server keeps those its client
// may read.
func ListSnapshotsWhere(ctx context.Context, rep repo.Repository, keep func(labels map[string]string) bool) ([]*snapshot.Manifest, error) {
	entries, err := rep.FindManifests(ctx, map[string]string{
		manifest.TypeLabelKey: snapshot.ManifestType,
		TagKey:                TagValue,
	})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list image snapshots")
	}

	ids := make([]manifest.ID, 0, len(entries))

	for _, e := range entries {
		if keep == nil || keep(e.Labels) {
			ids = append(ids, e.ID)
		}
	}

	mans, err := snapshot.LoadSnapshots(ctx, rep, ids)
	if err != nil {
		return nil, errors.Wrap(err, "unable to load image snapshots")
	}

	complete := mans[:0]

	for _, m := range mans {
		if m.IncompleteReason == "" {
			complete = append(complete, m)
		}
	}

	return complete, nil
}

// ReadMetadata reads the image.json of an image snapshot.
func ReadMetadata(ctx context.Context, rep repo.Repository, m *snapshot.Manifest) (*Metadata, error) {
	var md Metadata

	if err := readRootJSON(ctx, rep, m, MetadataFileName, &md); err != nil {
		return nil, err
	}

	return &md, nil
}

// ReadLayout reads the layout.json of an image snapshot: the partition table
// of the imaged disk.
func ReadLayout(ctx context.Context, rep repo.Repository, m *snapshot.Manifest) (*Layout, error) {
	var l Layout

	if err := readRootJSON(ctx, rep, m, LayoutFileName, &l); err != nil {
		return nil, err
	}

	return &l, nil
}

// readRootJSON decodes a JSON file in the root of an image snapshot.
func readRootJSON(ctx context.Context, rep repo.Repository, m *snapshot.Manifest, name string, v any) error {
	root, err := snapshotfs.SnapshotRoot(rep, m)
	if err != nil {
		return errors.Wrap(err, "unable to open snapshot root")
	}

	dir, ok := root.(fs.Directory)
	if !ok {
		return errors.New("snapshot root is not a directory")
	}

	e, err := dir.Child(ctx, name)
	if err != nil {
		return errors.Wrapf(err, "%v not found", name)
	}

	f, ok := e.(fs.File)
	if !ok {
		return errors.Errorf("%v is not a file", name)
	}

	r, err := f.Open(ctx)
	if err != nil {
		return errors.Wrapf(err, "unable to open %v", name)
	}
	defer r.Close() //nolint:errcheck

	b, err := io.ReadAll(io.LimitReader(r, maxMetadataSize))
	if err != nil {
		return errors.Wrapf(err, "unable to read %v", name)
	}

	if err := json.Unmarshal(b, v); err != nil {
		return errors.Wrapf(err, "invalid JSON in %v", name)
	}

	return nil
}

// FillBytesRead sets ImageBytesRead of image snapshots taken before it was
// recorded in the manifest, from their image.json. Other snapshots, and
// images whose metadata cannot be read, are left unchanged.
func FillBytesRead(ctx context.Context, rep repo.Repository, mans []*snapshot.Manifest) {
	FillBytesReadFrom(mans, func(m *snapshot.Manifest) *Metadata {
		md, err := ReadMetadata(ctx, rep, m)
		if err != nil {
			return nil
		}

		return md
	})
}

// NeedsBytesRead reports whether m is an image snapshot whose manifest does
// not record ImageBytesRead, which FillBytesRead reads from its image.json.
func NeedsBytesRead(m *snapshot.Manifest) bool {
	return m != nil && m.ImageBytesRead == nil && m.Tags[TagKey] == TagValue
}

// FillBytesReadFrom is FillBytesRead with the metadata of each image from
// metadata, nil where it is unknown.
func FillBytesReadFrom(mans []*snapshot.Manifest, metadata func(m *snapshot.Manifest) *Metadata) {
	for _, m := range mans {
		if !NeedsBytesRead(m) {
			continue
		}

		md := metadata(m)
		if md == nil {
			continue
		}

		n := md.Totals().BytesRead
		m.ImageBytesRead = &n
	}
}

// Totals are the statistics of an image summed over its volumes.
type Totals struct {
	BytesRead   int64 `json:"bytesRead"`
	ChunksTotal int64 `json:"chunksTotal"`
	ZeroChunks  int64 `json:"zeroChunks"`
}

// Totals sums the statistics of the image's volumes.
func (m *Metadata) Totals() Totals {
	var t Totals

	for i := range m.Volumes {
		t.BytesRead += m.Volumes[i].Stats.BytesRead
		t.ChunksTotal += m.Volumes[i].Stats.ChunksTotal
		t.ZeroChunks += m.Volumes[i].Stats.ZeroChunks
	}

	return t
}
