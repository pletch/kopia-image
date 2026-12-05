package ntfsfs

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Images may come from any client of a repository server, so the checker and
// the owner scan must survive crafted file system structures.

func TestAttributeContent_hugeRunLength(t *testing.T) {
	const clusterSize, clusters = 1024, 1024

	c := &checker{
		vol:     bytes.NewReader(make([]byte, clusterSize*clusters)),
		volSize: clusterSize * clusters,
		r:       &CheckResult{ClusterSize: clusterSize, Clusters: clusters},
	}

	// a run of 2^53 clusters at LCN 1: its length times the cluster size
	// overflowed into a negative slice bound
	b, err := c.attributeContent(&attribute{
		nonResident: true,
		dataSize:    4 * clusterSize,
		runList:     []byte{0x17, 0, 0, 0, 0, 0, 0, 0x20, 0x01, 0},
	})
	require.NoError(t, err)
	require.Len(t, b, 4*clusterSize)

	// a run starting past the volume is refused, not read at an overflowed
	// offset: LCN 2^48
	_, err = c.attributeContent(&attribute{
		nonResident: true,
		dataSize:    clusterSize,
		runList:     []byte{0x71, 0x01, 0, 0, 0, 0, 0, 0, 0x01, 0},
	})
	require.ErrorContains(t, err, "outside the volume")
}

func TestClaimClusters_hugeRun(t *testing.T) {
	c := &checker{r: &CheckResult{Clusters: 1024}, claimed: make([]byte, 128), volBitmap: make([]byte, 128)}

	// lcn+length overflows int64
	c.claimClusters(30, 10, 1<<62|1<<61|1<<60)
	require.Equal(t, int64(1<<62|1<<61|1<<60), c.outside.clusters)
	require.Zero(t, c.r.ReferencedClusters)

	s := &ownerScan{wanted: []int64{5, 20}, owners: []int64{-1, -1}}
	s.claim(30, 10, 1<<62|1<<61|1<<60)
	require.Equal(t, []int64{-1, 30}, s.owners)
}

func TestCheck_hugeMFT(t *testing.T) {
	tv := newTestVolume(t)

	// the $MFT claims 2^32 clusters: the check allocated per record and
	// scanned billions of records
	setMFTDataClusters(t, tv, []byte{0, 0, 0, 0, 1})

	start := time.Now() //nolint:forbidigo
	r := tv.check(t)

	requireProblem(t, r, "larger than its volume or NTFS allows")
	require.Less(t, time.Since(start), 10*time.Second) //nolint:forbidigo

	_, err := clusterUses(t.Context(), bytes.NewReader(tv.img), int64(len(tv.img)), nil, []int64{1}, ClusterUseOptions{})
	require.Error(t, err)
}

// setMFTDataClusters rewrites the run list of the $MFT's $DATA attribute to
// one run of the given little-endian number of clusters, with sizes to match.
func setMFTDataClusters(t *testing.T, tv *testVolume, lenBytes []byte) {
	t.Helper()

	le := binary.LittleEndian
	rec := tv.record(0)

	// undo the fixups, edit, and redo them
	usaOff, usaCount := int(le.Uint16(rec[4:])), int(le.Uint16(rec[6:]))
	for i := 1; i < usaCount; i++ {
		copy(rec[i*fixupStride-2:i*fixupStride], rec[usaOff+2*i:])
	}

	off := int(le.Uint16(rec[0x14:]))
	for le.Uint32(rec[off:]) != attrTypeData {
		off += int(le.Uint32(rec[off+4:]))
	}

	attrLen, used := int(le.Uint32(rec[off+4:])), int(le.Uint32(rec[0x18:]))

	const grow = 16

	copy(rec[off+attrLen+grow:used+grow], rec[off+attrLen:used])
	le.PutUint32(rec[off+4:], uint32(attrLen+grow)) //nolint:gosec
	le.PutUint32(rec[0x18:], uint32(used+grow))     //nolint:gosec

	runOff := int(le.Uint16(rec[off+0x20:]))
	clear(rec[off+runOff : off+attrLen+grow])

	runList := append([]byte{byte(len(lenBytes)) | 0x20}, lenBytes...)
	runList = append(runList, 0x55, 0x0d, 0)
	copy(rec[off+runOff:], runList)

	var clusters uint64
	for _, b := range slices.Backward(lenBytes) {
		clusters = clusters<<8 | uint64(b)
	}

	le.PutUint64(rec[off+0x18:], clusters-1)

	for _, f := range []int{0x28, 0x30, 0x38} {
		le.PutUint64(rec[off+f:], clusters*uint64(tv.clusterSize)) //nolint:gosec
	}

	usn := rec[usaOff : usaOff+2]
	for i := 1; i < usaCount; i++ {
		copy(rec[usaOff+2*i:], rec[i*fixupStride-2:i*fixupStride])
		copy(rec[i*fixupStride-2:], usn)
	}
}
