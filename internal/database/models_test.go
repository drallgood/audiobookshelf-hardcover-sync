package database

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSyncConfigOwnershipRecheckDaysPreservesOmittedAndExplicitZero(t *testing.T) {
	var legacy SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"sync_owned":true}`), &legacy))
	require.Nil(t, legacy.OwnershipRecheckDays)
	require.False(t, legacy.IsEmpty())

	var explicitZero SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"ownership_recheck_days":0}`), &explicitZero))
	require.NotNil(t, explicitZero.OwnershipRecheckDays)
	require.Equal(t, 0, *explicitZero.OwnershipRecheckDays)
	require.False(t, explicitZero.IsEmpty(), "explicit zero must be treated as a profile update")

	encodedLegacy, err := json.Marshal(SyncConfigData{})
	require.NoError(t, err)
	require.NotContains(t, string(encodedLegacy), "ownership_recheck_days")
	encodedZero, err := json.Marshal(explicitZero)
	require.NoError(t, err)
	require.Contains(t, string(encodedZero), `"ownership_recheck_days":0`)
}

func TestSyncConfigRejectsNullOwnershipRecheckDays(t *testing.T) {
	var syncConfig SyncConfigData
	require.ErrorContains(t,
		json.Unmarshal([]byte(`{"ownership_recheck_days":null}`), &syncConfig),
		`sync config field "ownership_recheck_days" cannot be null`,
	)
}

func TestSyncConfigRejectsNullCollectionNewestFirst(t *testing.T) {
	var syncConfig SyncConfigData
	require.ErrorContains(t,
		json.Unmarshal([]byte(`{"collection_newest_first":null}`), &syncConfig),
		`sync config field "collection_newest_first" cannot be null`,
	)
}

func TestSyncConfigActiveProgressOnlyTracksPresenceAndRejectsNull(t *testing.T) {
	var legacy SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"sync_owned":true}`), &legacy))
	require.False(t, legacy.ActiveProgressOnly)
	require.False(t, legacy.activeProgressOnlySet)

	var explicitFalse SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"active_progress_only":false}`), &explicitFalse))
	require.False(t, explicitFalse.ActiveProgressOnly)
	require.True(t, explicitFalse.activeProgressOnlySet)
	require.False(t, explicitFalse.IsEmpty(), "an explicit false must count as a profile update")

	var enabled SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"active_progress_only":true}`), &enabled))
	require.True(t, enabled.ActiveProgressOnly)
	require.True(t, enabled.activeProgressOnlySet)

	require.ErrorContains(t,
		json.Unmarshal([]byte(`{"active_progress_only":null}`), &SyncConfigData{}),
		`sync config field "active_progress_only" cannot be null`,
	)
}

func TestSyncConfigPreserveDNFPresenceAndRejectsNull(t *testing.T) {
	var legacy SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"sync_owned":true}`), &legacy))
	require.Nil(t, legacy.PreserveDNF, "an omitted field means the profile has no saved preference")

	var explicitFalse SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"preserve_dnf":false}`), &explicitFalse))
	require.NotNil(t, explicitFalse.PreserveDNF)
	require.False(t, *explicitFalse.PreserveDNF)
	require.False(t, explicitFalse.IsEmpty(), "an explicit false must count as a profile update")

	var enabled SyncConfigData
	require.NoError(t, json.Unmarshal([]byte(`{"preserve_dnf":true}`), &enabled))
	require.NotNil(t, enabled.PreserveDNF)
	require.True(t, *enabled.PreserveDNF)

	require.ErrorContains(t,
		json.Unmarshal([]byte(`{"preserve_dnf":null}`), &SyncConfigData{}),
		`sync config field "preserve_dnf" cannot be null`,
	)

	encodedFalse, err := json.Marshal(explicitFalse)
	require.NoError(t, err)
	require.Contains(t, string(encodedFalse), `"preserve_dnf":false`)
	encodedLegacy, err := json.Marshal(SyncConfigData{})
	require.NoError(t, err)
	require.NotContains(t, string(encodedLegacy), "preserve_dnf")
}
