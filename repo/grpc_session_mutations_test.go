package repo

import (
	"testing"

	"github.com/stretchr/testify/require"

	apipb "github.com/kopia/kopia/internal/grpcapi"
)

func TestSessionMutations(t *testing.T) {
	var m sessionMutations

	require.True(t, m.allFlushed(), "nothing sent")

	m.markSent(1)
	require.False(t, m.allFlushed())

	// a flush sent while a change is unanswered does not cover it: the server
	// may handle the change after the flush.
	_, covers := m.flushStarting()
	require.False(t, covers)

	m.markAnswered(1)
	require.False(t, m.allFlushed())

	mark, covers := m.flushStarting()
	require.True(t, covers)

	// a change sent while the flush is in flight is not covered by it.
	m.markSent(2)
	m.flushSucceeded(mark)
	require.False(t, m.allFlushed())

	m.markAnswered(2)
	mark, covers = m.flushStarting()
	require.True(t, covers)
	m.flushSucceeded(mark)
	require.True(t, m.allFlushed())

	// answers to other requests change nothing.
	m.markAnswered(77)
	require.True(t, m.allFlushed())
}

func TestIsMutation(t *testing.T) {
	require.True(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_WriteContent{WriteContent: &apipb.WriteContentRequest{}}}))
	require.True(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_PutManifest{PutManifest: &apipb.PutManifestRequest{}}}))
	require.True(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_DeleteManifest{DeleteManifest: &apipb.DeleteManifestRequest{}}}))
	require.True(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_ApplyRetentionPolicy{ApplyRetentionPolicy: &apipb.ApplyRetentionPolicyRequest{ReallyDelete: true}}}))
	require.False(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_ApplyRetentionPolicy{ApplyRetentionPolicy: &apipb.ApplyRetentionPolicyRequest{}}}))
	require.False(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_FindManifests{FindManifests: &apipb.FindManifestsRequest{}}}))
	require.False(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_Flush{Flush: &apipb.FlushRequest{}}}))
	require.False(t, isMutation(&apipb.SessionRequest{Request: &apipb.SessionRequest_GetContentInfo{GetContentInfo: &apipb.GetContentInfoRequest{}}}))
}
