package multiuser

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/database"
	"github.com/stretchr/testify/require"
)

// TestSyncUsesProfileHardcoverTokenOverGlobalConfig protects the contract that a
// sync run authenticates with the per-profile Hardcover token, not the
// deployment-wide HARDCOVER_TOKEN / config.yaml value, and that rotating the
// profile token changes what the next run sends on the wire. It exercises
// newProfileHardcoverClient, the same helper performSync uses to build the run's
// Hardcover client, so a regression that selected the global token there would
// fail this test. A user who updates only the environment variable or config
// file while the profile still holds an older token would otherwise keep sending
// the stale token.
func TestSyncUsesProfileHardcoverTokenOverGlobalConfig(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "hardcover-token-profile"

	// A deployment-wide token (e.g. HARDCOVER_TOKEN) must never win over the profile.
	service.globalConfig.Hardcover.Token = "deployment-wide-token"

	require.NoError(t, service.repository.CreateProfile(
		profileID,
		"Hardcover token profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"profile-hardcover-v1",
		database.SyncConfigData{},
	))

	profile, err := service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)

	require.Equal(t, "profile-hardcover-v1", service.createProfileSpecificConfig(profile).Hardcover.Token,
		"the per-profile Hardcover token must override the deployment-wide token")

	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"me":[]}}`)
	}))
	defer server.Close()

	service.globalConfig.Hardcover.BaseURL = server.URL
	service.globalConfig.RateLimit.Rate = time.Nanosecond
	service.globalConfig.RateLimit.MaxConcurrent = 1

	send := func(profileConfig *database.ProfileWithTokens) string {
		client := service.newProfileHardcoverClient(profileConfig)
		require.NoError(t, client.GraphQLQuery(context.Background(), "query { me { id } }", nil, nil))
		return gotAuth
	}

	require.Equal(t, "Bearer profile-hardcover-v1", send(profile))

	// Rotating the profile token changes what the next run sends.
	require.NoError(t, service.repository.UpdateUserConfig(
		profileID, profile.AudiobookshelfURL, "", "profile-hardcover-v2", profile.SyncConfig,
	))
	updated, err := service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.Equal(t, "profile-hardcover-v2", service.createProfileSpecificConfig(updated).Hardcover.Token)
	require.Equal(t, "Bearer profile-hardcover-v2", send(updated))
}

// TestHardcoverTokenFingerprintForLogIgnoresSurroundingWhitespace keeps the
// diagnostic comparable to an externally tested token: the log value must match
// the trimmed token that the client actually sends, must not be the token
// itself, and must be empty for an empty or whitespace-only token so the log
// never implies a credential is present.
func TestHardcoverTokenFingerprintForLogIgnoresSurroundingWhitespace(t *testing.T) {
	trimmed := hardcoverTokenFingerprintForLog("hardcover-token")
	require.Equal(t, trimmed, hardcoverTokenFingerprintForLog("  hardcover-token\n"))
	require.Len(t, trimmed, 12)
	require.NotContains(t, trimmed, "hardcover-token")

	require.Empty(t, hardcoverTokenFingerprintForLog(""))
	require.Empty(t, hardcoverTokenFingerprintForLog("  \n\t"))
}
