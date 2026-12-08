package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLastStartedSessionSurvivesCheckpointInvalidation(t *testing.T) {
	s := NewState()
	require.NoError(t, s.SetAssociation(ownershipTestAssociation()))
	s.SetLastStartedSession("item-1", "session-1")

	s.InvalidateItemCheckpoints("item-1")

	sessionID, ok := s.LastStartedSession("item-1")
	require.True(t, ok)
	assert.Equal(t, "session-1", sessionID)
}

func TestLastStartedSessionSurvivesAssociationRemoval(t *testing.T) {
	s := NewState()
	require.NoError(t, s.SetAssociation(ownershipTestAssociation()))
	s.SetLastStartedSession("item-1", "session-1")

	_, removed := s.RemoveAssociation("item-1")
	require.True(t, removed)

	sessionID, ok := s.LastStartedSession("item-1")
	require.True(t, ok)
	assert.Equal(t, "session-1", sessionID)
}

func TestLastStartedSessionHistoryKeepsOlderSessions(t *testing.T) {
	s := NewState()
	s.SetLastStartedSession("item-1", "session-a")
	s.SetLastStartedSession("item-1", "session-b")

	assert.True(t, s.WasSessionStarted("item-1", "session-a"))
	assert.True(t, s.WasSessionStarted("item-1", "session-b"))
	assert.False(t, s.WasSessionStarted("item-1", "session-c"))
}
