package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/audiobookshelf"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/crypto"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/database"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/multiuser"
	syncsvc "github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync"
	statepkg "github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
	"github.com/stretchr/testify/require"
)

type statusServiceFixture struct {
	dataDir   string
	db        *database.Database
	repo      *database.Repository
	multiUser *multiuser.MultiUserService
}

func newStatusServiceFixture(t *testing.T, hardcoverURL string) *statusServiceFixture {
	t.Helper()
	return newStatusServiceFixtureWithConfig(t, hardcoverURL, nil)
}

func newStatusServiceFixtureWithConfig(t *testing.T, hardcoverURL string, configure func(*config.Config)) *statusServiceFixture {
	t.Helper()
	logger.ForceSetup(logger.Config{Level: "error", Format: logger.FormatJSON, Output: io.Discard})

	dataDir := t.TempDir()
	db, err := database.NewDatabase(&database.DatabaseConfig{
		Type: database.DatabaseTypeSQLite,
		Path: filepath.Join(dataDir, "status-test.db"),
	}, logger.Get())
	require.NoError(t, err)
	encryptor, err := crypto.NewEncryptionManagerWithDataDir(dataDir, logger.Get())
	require.NoError(t, err)
	repo := database.NewRepository(db, encryptor, logger.Get())
	cfg := config.DefaultConfig()
	cfg.Paths.DataDir = dataDir
	cfg.Paths.CacheDir = filepath.Join(dataDir, "cache")
	cfg.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	cfg.RateLimit.Rate = time.Nanosecond
	cfg.RateLimit.MaxConcurrent = 1
	cfg.Hardcover.BaseURL = hardcoverURL
	if configure != nil {
		configure(cfg)
	}
	multiUser := multiuser.NewMultiUserService(repo, cfg, logger.Get())
	t.Cleanup(func() {
		require.NoError(t, multiUser.Shutdown(context.Background()))
		require.NoError(t, db.Close())
	})

	return &statusServiceFixture{
		dataDir:   dataDir,
		db:        db,
		repo:      repo,
		multiUser: multiUser,
	}
}

func (f *statusServiceFixture) createProfile(t *testing.T, id, name, absURL, token string) {
	t.Helper()
	require.NoError(t, f.repo.CreateProfile(
		id,
		name,
		absURL,
		id,
		token,
		database.SyncConfigData{
			StateFile:          filepath.Join(f.dataDir, "sync-state.json"),
			ProcessUnreadBooks: true,
			DryRun:             true,
		},
	))
}

func TestStartSyncRegistersWorkBeforeResponding(t *testing.T) {
	absServer := newStatusAudiobookshelfServer()
	t.Cleanup(absServer.Close)
	hardcoverServer := newEmptyHardcoverServer(t)
	t.Cleanup(hardcoverServer.Close)

	fixture := newStatusServiceFixture(t, hardcoverServer.URL)
	const profileID = "start-sync-profile"
	fixture.createProfile(t, profileID, "Start sync profile", absServer.URL, profileID)
	absServer.books[profileID] = statusBook(profileID, "Queued sync", "Test Author")

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/profiles/{id}/sync", handler.StartSync)

	recorder := requestJSONRoute(routes, http.MethodPost, "/api/profiles/"+profileID+"/sync")
	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Message  string    `json:"message"`
			RunID    string    `json:"run_id"`
			State    string    `json:"state"`
			QueuedAt time.Time `json:"queued_at"`
			DryRun   bool      `json:"dry_run"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	require.Equal(t, "Sync started", response.Data.Message)
	require.NotEmpty(t, response.Data.RunID)
	require.Equal(t, "queued", response.Data.State)
	require.False(t, response.Data.QueuedAt.IsZero())
	require.True(t, response.Data.DryRun)
	require.NotNil(t, profileStatusForAPITest(t, fixture.multiUser, profileID))

	status := waitForStatusRun(t, fixture.multiUser, profileID)
	require.NotNil(t, status)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), status.Snapshot.State)
}

func TestStartSyncReturnsErrorWhenProfileConfigurationCannotBeLoaded(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	const profileID = "invalid-start-profile"
	fixture.createProfile(t, profileID, "Invalid start profile", "http://audiobookshelf.invalid", profileID)
	result := fixture.db.GetDB().Model(&database.SyncProfileConfig{}).
		Where("profile_id = ?", profileID).
		Update("audiobookshelf_token_encrypted", "invalid-encrypted-token")
	require.NoError(t, result.Error)

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/profiles/{id}/sync", handler.StartSync)

	recorder := requestJSONRoute(routes, http.MethodPost, "/api/profiles/"+profileID+"/sync")
	require.Equal(t, http.StatusInternalServerError, recorder.Code, recorder.Body.String())
	var response struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.False(t, response.Success)
	require.Equal(t, "Failed to start sync", response.Error)
}

func TestStartSyncReturnsControlledErrorForUnknownPublicProfile(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	handler := NewHandler(fixture.multiUser, logger.Get())
	handler.SetAuthEnabled(false)
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/profiles/{id}/sync", handler.StartSync)

	recorder := requestJSONRoute(routes, http.MethodPost, "/api/profiles/missing-profile/sync")
	require.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
	var response struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.False(t, response.Success)
	require.Equal(t, "Sync profile not found", response.Error)
}

func TestStartSyncReturnsErrorWhenProfileIsAlreadySyncing(t *testing.T) {
	absServer := newLiveStatusAudiobookshelfServer([]map[string]interface{}{
		statusBookWithProgress("blocked-book", "Blocked Until Released", "Author"),
	})
	t.Cleanup(absServer.Server.Close)
	hardcoverServer := newLiveStatusHardcoverServer()
	fixture := newStatusServiceFixture(t, hardcoverServer.URL)
	t.Cleanup(func() {
		hardcoverServer.releaseBlocked()
		hardcoverServer.Server.Close()
	})
	const profileID = "already-syncing-profile"
	fixture.createProfile(t, profileID, "Already syncing profile", absServer.URL, profileID)
	accepted, err := fixture.multiUser.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	select {
	case <-hardcoverServer.blockedStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for initial sync to become active")
	}

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/profiles/{id}/sync", handler.StartSync)
	recorder := requestJSONRoute(routes, http.MethodPost, "/api/profiles/"+profileID+"/sync")
	require.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())
	var response struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.False(t, response.Success)
	require.Equal(t, "Sync already in progress", response.Error)

	hardcoverServer.releaseBlocked()
	status := waitForStatusRun(t, fixture.multiUser, profileID)
	require.Equal(t, accepted.RunID, status.Snapshot.RunID)
}

func TestStatusAndRunDetailsExposeSeparateSuccessfulAndAttemptedTimes(t *testing.T) {
	absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			_, _ = io.WriteString(w, `{"mediaProgress":[],"listeningSessions":[]}`)
		case "/api/libraries":
			_, _ = io.WriteString(w, `{"libraries":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(absServer.Close)
	hardcoverServer := newEmptyHardcoverServer(t)
	t.Cleanup(hardcoverServer.Close)
	fixture := newStatusServiceFixture(t, hardcoverServer.URL)
	const profileID = "successful-timestamp-profile"
	require.NoError(t, fixture.repo.CreateProfile(
		profileID,
		"Successful timestamp profile",
		absServer.URL,
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{ProcessUnreadBooks: true, DryRun: false},
	))

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := newMountedStatusRoutes(handler)
	accepted := requestJSONRoute(routes, http.MethodPost, "/api/profiles/"+profileID+"/sync")
	require.Equal(t, http.StatusAccepted, accepted.Code, accepted.Body.String())
	var status *multiuser.SyncProfileStatus
	require.Eventually(t, func() bool {
		status = profileStatusForAPITest(t, fixture.multiUser, profileID)
		return status != nil && status.Snapshot != nil && status.Snapshot.RunID != "" &&
			!isActiveTestPhase(status.Snapshot.State) && status.LastSuccessfulAt != nil
	}, 10*time.Second, time.Millisecond)
	require.NotNil(t, status.LastAttemptedAt)
	require.False(t, status.Snapshot.DryRun)
	require.Equal(t, status.Snapshot.FinishedAt, *status.LastSuccessfulAt)

	var detailsResponse runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+status.Snapshot.RunID+"/details", &detailsResponse)
	require.True(t, detailsResponse.Success)
	require.Equal(t, status.Snapshot.RunID, detailsResponse.Data.RunID)
	require.Equal(t, status.Snapshot.FinishedAt, detailsResponse.Data.FinishedAt)
}

type allStatusHTTPResponse struct {
	Success bool                          `json:"success"`
	Data    []multiuser.SyncProfileStatus `json:"data"`
}

type runDetailsHTTPResponse struct {
	Success bool                 `json:"success"`
	Data    syncsvc.SyncSnapshot `json:"data"`
}

func TestAggregateStatusAndRunDetailsShareCurrentRunIdentity(t *testing.T) {
	absServer := newStatusAudiobookshelfServer()
	t.Cleanup(absServer.Server.Close)
	hardcoverServer := newEmptyHardcoverServer(t)
	t.Cleanup(hardcoverServer.Close)
	fixture := newStatusServiceFixture(t, hardcoverServer.URL)

	for _, profile := range []struct {
		id     string
		name   string
		title  string
		author string
	}{
		{id: "profile-a", name: "A", title: "Missing A", author: "Author A"},
		{id: "profile-b", name: "B", title: "Missing B", author: "Author B"},
	} {
		fixture.createProfile(t, profile.id, profile.name, absServer.Server.URL, "hardcover-token")
		absServer.books[profile.id] = statusBookWithProgress(profile.id, profile.title, profile.author)
	}

	for _, profileID := range []string{"profile-a", "profile-b"} {
		_, err := fixture.multiUser.StartSyncWithAcceptedRun(profileID)
		require.NoError(t, err)
		status := waitForStatusRun(t, fixture.multiUser, profileID)
		require.Equal(t, string(syncsvc.RunPhaseCompleted), status.Snapshot.State)
		require.NotNil(t, status.Snapshot)
		require.Equal(t, int32(1), status.Snapshot.ProcessedSoFar)
		require.Equal(t, int32(1), status.Snapshot.OutcomeCounts.NotFound)
		require.Len(t, status.Snapshot.BookOutcomes, 1)
	}

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := newMountedStatusRoutes(handler)
	status := aggregateStatusForProfile(t, routes, "profile-a")
	require.NotNil(t, status.Snapshot)
	statusSnapshot := status.Snapshot
	var detailsResponse runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/profile-a/runs/"+statusSnapshot.RunID+"/details", &detailsResponse)
	require.True(t, detailsResponse.Success)
	require.Equal(t, statusSnapshot.RunID, detailsResponse.Data.RunID)
	require.Equal(t, "profile-a", detailsResponse.Data.ProfileID)
	require.Len(t, detailsResponse.Data.BookOutcomes, 1)
	require.Equal(t, "Missing A", detailsResponse.Data.BookOutcomes[0].Title)

	var allStatusesResponse allStatusHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/status", &allStatusesResponse)
	require.True(t, allStatusesResponse.Success)
	require.Len(t, allStatusesResponse.Data, 2)
	byID := make(map[string]multiuser.SyncProfileStatus, len(allStatusesResponse.Data))
	for _, status := range allStatusesResponse.Data {
		byID[status.ProfileID] = status
	}
	rawAggregate := requestJSONRoute(routes, http.MethodGet, "/api/status")
	require.Equal(t, http.StatusOK, rawAggregate.Code, rawAggregate.Body.String())
	var aggregateEnvelope struct {
		Data []map[string]interface{} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rawAggregate.Body.Bytes(), &aggregateEnvelope))
	require.Len(t, aggregateEnvelope.Data, 2)
	for _, item := range aggregateEnvelope.Data {
		for _, removed := range []string{"status", "dry_run", "last_sync", "progress", "books_total", "error"} {
			require.NotContains(t, item, removed)
		}
		snapshot, ok := item["snapshot"].(map[string]interface{})
		require.True(t, ok)
		require.NotContains(t, snapshot, "book_outcomes")
		for _, removed := range []string{"user_id", "profile_id", "run_started_at", "processed_count", "attention_records"} {
			require.NotContains(t, snapshot, removed)
		}
		counts, ok := snapshot["outcome_counts"].(map[string]interface{})
		require.True(t, ok)
		expectedCounts := map[string]float64{
			"synced": 0, "already_current": 0, "skipped": 0,
			"needs_review": 0, "not_found": 1, "failed": 0, "would_sync": 0,
		}
		for key, expected := range expectedCounts {
			value, exists := counts[key]
			require.True(t, exists, "missing outcome count %q", key)
			require.Equal(t, expected, value, "unexpected outcome count %q", key)
		}
	}
	require.Contains(t, byID, "profile-a")
	require.Contains(t, byID, "profile-b")
	require.NotNil(t, byID["profile-a"].Snapshot)
	require.NotNil(t, byID["profile-b"].Snapshot)
	require.Equal(t, statusSnapshot.RunID, byID["profile-a"].Snapshot.RunID)
	require.Equal(t, statusSnapshot.State, byID["profile-a"].Snapshot.State)
	require.Equal(t, statusSnapshot.QueuedAt, byID["profile-a"].Snapshot.QueuedAt)
	require.Equal(t, statusSnapshot.BooksTotal, byID["profile-a"].Snapshot.BooksTotal)
	require.Equal(t, statusSnapshot.ProcessedSoFar, byID["profile-a"].Snapshot.ProcessedSoFar)
	require.Equal(t, statusSnapshot.OutcomeCounts, byID["profile-a"].Snapshot.OutcomeCounts)
	require.Empty(t, byID["profile-a"].Snapshot.BookOutcomes)
	require.Empty(t, byID["profile-b"].Snapshot.BookOutcomes)
	profileBRunID := profileStatusForAPITest(t, fixture.multiUser, "profile-b").Snapshot.RunID
	recorder := requestJSONRoute(routes, http.MethodGet, "/api/profiles/profile-a/runs/"+profileBRunID+"/details")
	require.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
	recorder = requestJSONRoute(routes, http.MethodGet, "/api/profiles/unknown/runs/"+statusSnapshot.RunID+"/details")
	require.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
	require.Equal(t, int32(1), byID["profile-a"].Snapshot.BooksTotal)
	require.Equal(t, int32(1), byID["profile-b"].Snapshot.BooksTotal)
}

func TestCreateProfileValidatesIDs(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	handler := NewHandler(fixture.multiUser, logger.Get())

	for _, test := range []struct {
		name       string
		profileID  string
		statusCode int
	}{
		{name: "empty", statusCode: http.StatusBadRequest},
		{name: "current directory", profileID: ".", statusCode: http.StatusBadRequest},
		{name: "parent directory", profileID: "..", statusCode: http.StatusBadRequest},
		{name: "slash", profileID: "unsafe/profile", statusCode: http.StatusBadRequest},
		{name: "query", profileID: "unsafe?query", statusCode: http.StatusBadRequest},
		{name: "fragment", profileID: "unsafe#fragment", statusCode: http.StatusBadRequest},
		{name: "percent", profileID: "unsafe%id", statusCode: http.StatusBadRequest},
		{name: "backslash", profileID: "unsafe\\id", statusCode: http.StatusBadRequest},
		{name: "maximum length", profileID: strings.Repeat("a", maxNewProfileIDBytes), statusCode: http.StatusOK},
		{name: "one byte over maximum", profileID: strings.Repeat("a", maxNewProfileIDBytes+1), statusCode: http.StatusBadRequest},
		{name: "allowed punctuation", profileID: "valid-profile_1.~", statusCode: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(CreateProfileRequest{
				ID:                  test.profileID,
				Name:                "Profile ID validation",
				AudiobookshelfURL:   "http://audiobookshelf.invalid",
				AudiobookshelfToken: "abs-token",
				HardcoverToken:      "hardcover-token",
			})
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			handler.CreateProfile(recorder, httptest.NewRequest(http.MethodPost, "/api/profiles", bytes.NewReader(payload)))
			require.Equal(t, test.statusCode, recorder.Code, recorder.Body.String())
			profile, err := fixture.multiUser.GetProfile(test.profileID)
			require.NoError(t, err)
			if test.statusCode == http.StatusOK {
				require.NotNil(t, profile)
			} else {
				require.Nil(t, profile)
			}
		})
	}
}

func TestUpdateProfileConfigPreservesOmittedFieldsAndRejectsNull(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	const profileID = "audnexus-clear-profile"
	require.NoError(t, fixture.repo.CreateProfile(
		profileID,
		"Audnex region profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{
			Incremental:        true,
			SyncWantToRead:     true,
			ProcessUnreadBooks: true,
			SyncOwned:          true,
			IncludeEbooks:      true,
			DryRun:             true,
			AudnexusRegion:     "jp",
		},
	))

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("PUT /api/profiles/{id}/config", handler.UpdateProfileConfig)
	omittedRegionResponse := httptest.NewRecorder()
	routes.ServeHTTP(omittedRegionResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"audiobookshelf_url":"http://updated.invalid"}`),
	))
	require.Equal(t, http.StatusOK, omittedRegionResponse.Code, omittedRegionResponse.Body.String())
	profile, err := fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.Equal(t, "jp", profile.SyncConfig.AudnexusRegion, "omitted fields preserve the saved preference")

	nullFields := []struct {
		name    string
		payload string
	}{
		{name: "incremental", payload: `{"sync_config":{"incremental":null}}`},
		{name: "sync want to read", payload: `{"sync_config":{"sync_want_to_read":null}}`},
		{name: "process unread books", payload: `{"sync_config":{"process_unread_books":null}}`},
		{name: "sync owned", payload: `{"sync_config":{"sync_owned":null}}`},
		{name: "include ebooks", payload: `{"sync_config":{"include_ebooks":null}}`},
		{name: "dry run", payload: `{"sync_config":{"dry_run":null}}`},
		{name: "preserve dnf", payload: `{"sync_config":{"preserve_dnf":null}}`},
		{name: "Audnexus region", payload: `{"sync_config":{"audnexus_region":null}}`},
	}
	for _, test := range nullFields {
		t.Run("reject null "+test.name, func(t *testing.T) {
			var request UpdateProfileConfigRequest
			err := json.Unmarshal([]byte(test.payload), &request)
			require.ErrorContains(t, err, "cannot be null")

			response := httptest.NewRecorder()
			routes.ServeHTTP(response, httptest.NewRequest(
				http.MethodPut,
				"/api/profiles/"+profileID+"/config",
				strings.NewReader(test.payload),
			))
			require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())

			profile, err := fixture.multiUser.GetProfile(profileID)
			require.NoError(t, err)
			require.NotNil(t, profile)
			require.Equal(t, "http://updated.invalid", profile.AudiobookshelfURL)
			require.Equal(t, "jp", profile.SyncConfig.AudnexusRegion)
			require.True(t, profile.SyncConfig.DryRun)
		})
	}

	response := httptest.NewRecorder()
	routes.ServeHTTP(response, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"sync_config":{"audnexus_region":""}}`),
	))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	profile, err = fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.Empty(t, profile.SyncConfig.AudnexusRegion)
	require.True(t, profile.SyncConfig.Incremental)
	require.True(t, profile.SyncConfig.SyncWantToRead)
	require.True(t, profile.SyncConfig.ProcessUnreadBooks)
	require.True(t, profile.SyncConfig.SyncOwned)
	require.True(t, profile.SyncConfig.IncludeEbooks)
	require.True(t, profile.SyncConfig.DryRun)
	preferredRegion, supported := supportedAudnexPreference(profile.SyncConfig.AudnexusRegion)
	require.True(t, supported)
	require.Equal(t, "us", preferredRegion, "the next draft should use the default US preference")

	falseFlagsResponse := httptest.NewRecorder()
	routes.ServeHTTP(falseFlagsResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"sync_config":{"incremental":false,"sync_want_to_read":false,"process_unread_books":false,"sync_owned":false,"include_ebooks":false,"dry_run":false}}`),
	))
	require.Equal(t, http.StatusOK, falseFlagsResponse.Code, falseFlagsResponse.Body.String())
	profile, err = fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.False(t, profile.SyncConfig.Incremental)
	require.False(t, profile.SyncConfig.SyncWantToRead)
	require.False(t, profile.SyncConfig.ProcessUnreadBooks)
	require.False(t, profile.SyncConfig.SyncOwned)
	require.False(t, profile.SyncConfig.IncludeEbooks)
	require.False(t, profile.SyncConfig.DryRun)
}

func TestProfileAudiobookshelfURLValidationAtHTTPBoundary(t *testing.T) {
	fixture := newStatusServiceFixtureWithConfig(t, "http://hardcover.invalid", func(cfg *config.Config) {
		cfg.Audiobookshelf.NetworkTrust = audiobookshelf.NetworkTrustPublicOnly
	})
	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/profiles", handler.CreateProfile)
	routes.HandleFunc("PUT /api/profiles/{id}/config", handler.UpdateProfileConfig)

	rejectedURLs := []struct {
		name string
		url  string
	}{
		{name: "HTTP under public_only", url: "http://audiobookshelf.example"},
		{name: "unsupported scheme", url: "ftp://audiobookshelf.example"},
		{name: "embedded credentials", url: "https://user:secret@audiobookshelf.example"},
	}
	for _, test := range rejectedURLs {
		t.Run("create "+test.name, func(t *testing.T) {
			profileID := "url-" + strings.ReplaceAll(test.name, " ", "-")
			payload, err := json.Marshal(CreateProfileRequest{
				ID:                  profileID,
				Name:                "New profile",
				AudiobookshelfURL:   test.url,
				AudiobookshelfToken: "abs-token",
				HardcoverToken:      "hardcover-token",
			})
			require.NoError(t, err)
			response := httptest.NewRecorder()
			routes.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/profiles", bytes.NewReader(payload)))
			require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "audiobookshelf_url is invalid")
			require.NotContains(t, response.Body.String(), "public_only")
			created, err := fixture.multiUser.GetProfile(profileID)
			require.NoError(t, err)
			require.Nil(t, created)
		})
	}

	createPayload, err := json.Marshal(CreateProfileRequest{
		ID:                  "public-profile",
		Name:                "Public profile",
		AudiobookshelfURL:   "https://audiobookshelf.example/abs/",
		AudiobookshelfToken: "abs-token",
		HardcoverToken:      "hardcover-token",
	})
	require.NoError(t, err)
	createResponse := httptest.NewRecorder()
	routes.ServeHTTP(createResponse, httptest.NewRequest(http.MethodPost, "/api/profiles", bytes.NewReader(createPayload)))
	require.Equal(t, http.StatusOK, createResponse.Code, createResponse.Body.String())
	created, err := fixture.multiUser.GetProfile("public-profile")
	require.NoError(t, err)
	require.NotNil(t, created)
	require.Equal(t, "https://audiobookshelf.example/abs", created.AudiobookshelfURL)

	updatePayload, err := json.Marshal(UpdateProfileConfigRequest{AudiobookshelfURL: "http://audiobookshelf.example"})
	require.NoError(t, err)
	updateResponse := httptest.NewRecorder()
	routes.ServeHTTP(updateResponse, httptest.NewRequest(
		http.MethodPut, "/api/profiles/public-profile/config", bytes.NewReader(updatePayload),
	))
	require.Equal(t, http.StatusBadRequest, updateResponse.Code, updateResponse.Body.String())
	require.Contains(t, updateResponse.Body.String(), "audiobookshelf_url is invalid")
	require.NotContains(t, updateResponse.Body.String(), "public_only")
	unchanged, err := fixture.multiUser.GetProfile("public-profile")
	require.NoError(t, err)
	require.Equal(t, "https://audiobookshelf.example/abs", unchanged.AudiobookshelfURL)
}

func TestProfileStateFilenameValidationAtHTTPBoundary(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/profiles", handler.CreateProfile)
	routes.HandleFunc("PUT /api/profiles/{id}/config", handler.UpdateProfileConfig)

	unsafeStateFiles := []struct {
		name string
		path string
	}{
		{name: "encoded filename too long", path: strings.Repeat("s", 245) + ".json"},
		{name: "parent component too long", path: filepath.Join(strings.Repeat("p", 256), "state.json")},
		{name: "NUL byte", path: "state\x00.json"},
	}
	for _, test := range unsafeStateFiles {
		t.Run("create "+test.name, func(t *testing.T) {
			profileID := "new-profile-" + strings.ReplaceAll(test.name, " ", "-")
			createPayload, err := json.Marshal(CreateProfileRequest{
				ID:                  profileID,
				Name:                "New profile",
				AudiobookshelfURL:   "http://audiobookshelf.invalid",
				AudiobookshelfToken: "abs-token",
				HardcoverToken:      "hardcover-token",
				SyncConfig:          database.SyncConfigData{StateFile: test.path},
			})
			require.NoError(t, err)
			createResponse := httptest.NewRecorder()
			routes.ServeHTTP(createResponse, httptest.NewRequest(http.MethodPost, "/api/profiles", bytes.NewReader(createPayload)))
			require.Equal(t, http.StatusBadRequest, createResponse.Code, createResponse.Body.String())
			created, err := fixture.multiUser.GetProfile(profileID)
			require.NoError(t, err)
			require.Nil(t, created)
		})
	}

	profileID := "configured-profile"
	originalURL := "http://original.invalid"
	originalStateFile := "original.json"
	require.NoError(t, fixture.repo.CreateProfile(
		profileID,
		"Configured profile",
		originalURL,
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{StateFile: originalStateFile},
	))
	updatePayload, err := json.Marshal(UpdateProfileConfigRequest{
		AudiobookshelfURL: "http://should-not-persist.invalid",
		SyncConfig:        database.SyncConfigData{StateFile: "../escape.json"},
	})
	require.NoError(t, err)
	updateResponse := httptest.NewRecorder()
	routes.ServeHTTP(updateResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		bytes.NewReader(updatePayload),
	))
	require.Equal(t, http.StatusBadRequest, updateResponse.Code, updateResponse.Body.String())
	unchanged, err := fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, unchanged)
	require.Equal(t, originalURL, unchanged.AudiobookshelfURL)
	require.Equal(t, originalStateFile, unchanged.SyncConfig.StateFile)

	legacyID := strings.Repeat("l", 245)
	require.NoError(t, fixture.repo.CreateProfile(
		legacyID,
		"Legacy profile",
		"http://legacy.invalid",
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{},
	))
	legacyPayload, err := json.Marshal(UpdateProfileConfigRequest{AudiobookshelfToken: "updated-token"})
	require.NoError(t, err)
	legacyResponse := httptest.NewRecorder()
	routes.ServeHTTP(legacyResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+legacyID+"/config",
		bytes.NewReader(legacyPayload),
	))
	require.Equal(t, http.StatusOK, legacyResponse.Code, legacyResponse.Body.String())
	legacy, err := fixture.multiUser.GetProfile(legacyID)
	require.NoError(t, err)
	require.NotNil(t, legacy)
	require.Equal(t, "updated-token", legacy.AudiobookshelfToken)
}

func TestAggregateStatusAndRunDetailsExposeLiveAttentionOutcomes(t *testing.T) {
	absServer := newLiveStatusAudiobookshelfServer([]map[string]interface{}{
		statusBookWithProgress("title-only-book", "Title Only", "Author One"),
		statusBookWithProgress("no-result-book", "No Result", "Author Two"),
		statusBookWithProgress("blocked-book", "Blocked Until Released", "Author Three"),
	})
	t.Cleanup(absServer.Server.Close)
	hardcoverServer := newLiveStatusHardcoverServer()
	fixture := newStatusServiceFixture(t, hardcoverServer.Server.URL)
	t.Cleanup(func() {
		hardcoverServer.releaseBlocked()
		hardcoverServer.Server.Close()
	})

	profileID := "live-profile"
	fixture.createProfile(t, profileID, "Live profile", absServer.Server.URL, "hardcover-token")
	accepted, err := fixture.multiUser.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)

	// The third lookup cannot complete until released. Since processing is
	// serial for one library, this signal proves the first two outcomes were
	// recorded while the run is still active.
	select {
	case <-hardcoverServer.blockedStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the third Hardcover lookup")
	}

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := newMountedStatusRoutes(handler)
	var liveDetails runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+accepted.RunID+"/details", &liveDetails)
	require.True(t, liveDetails.Success)
	liveSnapshot := &liveDetails.Data
	require.Equal(t, absServer.Server.URL, liveSnapshot.AudiobookshelfURL)
	require.Equal(t, "running", liveSnapshot.State)
	require.False(t, liveSnapshot.QueuedAt.IsZero())
	require.False(t, liveSnapshot.ProcessingStartedAt.IsZero())
	require.False(t, liveSnapshot.LastActivityAt.IsZero())
	require.Equal(t, int32(3), liveSnapshot.BooksTotal)
	require.Equal(t, int32(2), liveSnapshot.ProcessedSoFar)
	require.Equal(t, int32(2), liveSnapshot.OutcomeCounts.Total())
	require.Equal(t, int32(1), liveSnapshot.OutcomeCounts.NeedsReview)
	require.Equal(t, int32(1), liveSnapshot.OutcomeCounts.NotFound)
	require.Len(t, liveSnapshot.BookOutcomes, 2)

	// Aggregate polling must observe the active service snapshot as outcomes
	// arrive, while omitting the potentially large per-book detail arrays.
	var aggregateResponse allStatusHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/status", &aggregateResponse)
	require.True(t, aggregateResponse.Success)
	var aggregateLiveStatus *multiuser.SyncProfileStatus
	for i := range aggregateResponse.Data {
		if aggregateResponse.Data[i].ProfileID == profileID {
			aggregateLiveStatus = &aggregateResponse.Data[i]
			break
		}
	}
	require.NotNil(t, aggregateLiveStatus)
	require.NotNil(t, aggregateLiveStatus.Snapshot)
	require.Equal(t, "running", aggregateLiveStatus.Snapshot.State)
	require.True(t, aggregateLiveStatus.Snapshot.DryRun)
	require.False(t, aggregateLiveStatus.Snapshot.QueuedAt.IsZero())
	require.False(t, aggregateLiveStatus.Snapshot.ProcessingStartedAt.IsZero())
	require.NotNil(t, aggregateLiveStatus.LastAttemptedAt)
	require.Nil(t, aggregateLiveStatus.LastSuccessfulAt)
	require.Equal(t, liveSnapshot.RunID, aggregateLiveStatus.Snapshot.RunID)
	require.Equal(t, int32(2), aggregateLiveStatus.Snapshot.ProcessedSoFar)
	require.Equal(t, liveSnapshot.OutcomeCounts, aggregateLiveStatus.Snapshot.OutcomeCounts)
	require.Empty(t, aggregateLiveStatus.Snapshot.AudiobookshelfURL)
	require.Empty(t, aggregateLiveStatus.Snapshot.BookOutcomes)

	attentionByID := make(map[string]syncsvc.BookOutcomeRecord, len(liveSnapshot.BookOutcomes))
	for _, record := range liveSnapshot.BookOutcomes {
		attentionByID[record.BookID] = record
	}
	require.Equal(t, syncsvc.OutcomeNeedsReview, attentionByID["title-only-book"].Outcome)
	require.Equal(t, "title_author", attentionByID["title-only-book"].MatchMethod)
	require.Equal(t, syncsvc.OutcomeNotFound, attentionByID["no-result-book"].Outcome)
	require.NotContains(t, attentionByID, "blocked-book")

	require.Equal(t, liveSnapshot.RunID, liveDetails.Data.RunID)
	require.Equal(t, absServer.Server.URL, liveDetails.Data.AudiobookshelfURL)
	require.Equal(t, liveSnapshot.ProcessedSoFar, liveDetails.Data.ProcessedSoFar)
	require.Len(t, liveDetails.Data.BookOutcomes, 2)
	for _, record := range liveDetails.Data.BookOutcomes {
		require.Equal(t, absServer.Server.URL+"/api/items/"+record.BookID+"/cover", record.CoverURL)
		require.Equal(t, "Audiobook", record.Format)
		require.Equal(t, "Status Series", record.Series)
		require.Equal(t, "2", record.SeriesNumber)
	}
	detailAttentionByID := make(map[string]syncsvc.BookOutcomeRecord, len(liveDetails.Data.BookOutcomes))
	for _, record := range liveDetails.Data.BookOutcomes {
		detailAttentionByID[record.BookID] = record
	}
	require.Equal(t, "Hardcover Series", detailAttentionByID["title-only-book"].HardcoverSeries)
	require.Equal(t, "3", detailAttentionByID["title-only-book"].HardcoverSeriesNumber)

	hardcoverServer.releaseBlocked()
	completed := waitForStatusRun(t, fixture.multiUser, profileID)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), completed.Snapshot.State)
	require.NotNil(t, completed.Snapshot)
	require.Equal(t, "completed", completed.Snapshot.State)
	require.NotNil(t, completed.LastAttemptedAt)
	require.Nil(t, completed.LastSuccessfulAt)
	require.True(t, completed.Snapshot.DryRun)
	require.False(t, completed.Snapshot.FinishedAt.IsZero())
	require.Equal(t, int32(3), completed.Snapshot.ProcessedSoFar)
	require.Equal(t, int32(3), completed.Snapshot.OutcomeCounts.Total())
	require.Equal(t, int32(1), completed.Snapshot.OutcomeCounts.NeedsReview)
	require.Equal(t, int32(2), completed.Snapshot.OutcomeCounts.NotFound)
	var terminalDetails runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+completed.Snapshot.RunID+"/details", &terminalDetails)
	require.True(t, terminalDetails.Success)
	require.Equal(t, completed.Snapshot.RunID, terminalDetails.Data.RunID)
	require.Len(t, terminalDetails.Data.BookOutcomes, 3)
}

func TestPublicStatusPublishesSecondLookupOutcomeBeforeEnrichment(t *testing.T) {
	book := statusBookWithEnrichment("delayed-book", "Delayed Enrichment", "Author")
	absServer := newLiveStatusAudiobookshelfServer([]map[string]interface{}{book})
	t.Cleanup(absServer.Server.Close)
	hardcoverServer := newDelayedSecondLookupHardcoverServer()
	fixture := newStatusServiceFixture(t, hardcoverServer.Server.URL)
	t.Cleanup(func() {
		hardcoverServer.releaseEnrichment()
		hardcoverServer.Server.Close()
	})
	profileID := "delayed-profile"
	fixture.createEbookEnabledProfile(t, profileID, "Delayed profile", absServer.Server.URL, "hardcover-token")
	accepted, err := fixture.multiUser.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)

	select {
	case <-hardcoverServer.enrichmentStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for delayed enrichment")
	}

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := newMountedStatusRoutes(handler)
	var details runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+accepted.RunID+"/details", &details)
	require.True(t, details.Success)
	require.Equal(t, "running", details.Data.State)
	require.Equal(t, int32(1), details.Data.ProcessedSoFar)
	require.Equal(t, int32(1), details.Data.OutcomeCounts.NotFound)
	require.Len(t, details.Data.BookOutcomes, 1)
	require.Equal(t, "delayed-book", details.Data.BookOutcomes[0].BookID)

	hardcoverServer.releaseEnrichment()
	completed := waitForMountedStatusRun(t, routes, profileID, accepted.RunID)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), completed.Snapshot.State)
}

func TestPublicStatusRunReplacementKeepsNewRunCurrent(t *testing.T) {
	book := statusBookWithEnrichment("replacement-book", "Replacement", "Author")
	absServer := newLiveStatusAudiobookshelfServer([]map[string]interface{}{book})
	t.Cleanup(absServer.Server.Close)
	hardcoverServer := newDelayedSecondLookupHardcoverServer()
	fixture := newStatusServiceFixture(t, hardcoverServer.Server.URL)
	t.Cleanup(func() {
		hardcoverServer.releaseEnrichment()
		hardcoverServer.Server.Close()
	})
	profileID := "replacement-profile"
	fixture.createEbookEnabledProfile(t, profileID, "Replacement profile", absServer.Server.URL, "hardcover-token")
	_, err := fixture.multiUser.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	select {
	case <-hardcoverServer.enrichmentStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for first run to block in enrichment")
	}

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := newMountedStatusRoutes(handler)
	oldStatus := aggregateStatusForProfile(t, routes, profileID)
	require.NotNil(t, oldStatus.Snapshot)
	oldRunID := oldStatus.Snapshot.RunID
	require.NoError(t, fixture.multiUser.CancelSync(profileID))
	_, err = fixture.multiUser.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	newStatus := aggregateStatusForProfile(t, routes, profileID)
	require.NotNil(t, newStatus.Snapshot)
	newRunID := newStatus.Snapshot.RunID
	require.NotEqual(t, oldRunID, newRunID)

	var oldDetails runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+oldRunID+"/details", &oldDetails)
	require.True(t, oldDetails.Success)
	require.Equal(t, oldRunID, oldDetails.Data.RunID)
	require.Equal(t, "canceled", oldDetails.Data.State)
	recorder := requestJSONRoute(routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/unknown-run/details")
	require.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
	var currentDetails runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+newRunID+"/details", &currentDetails)
	require.True(t, currentDetails.Success)
	require.Equal(t, newRunID, currentDetails.Data.RunID)

	// Release the canceled run's blocked upstream request and wait until its
	// handler has returned before asserting the replacement remains current.
	hardcoverServer.releaseEnrichment()
	select {
	case <-hardcoverServer.firstEnrichmentDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for canceled run to finish its blocked lookup")
	}
	waitForMountedStatusRun(t, routes, profileID, newRunID)

	finalStatus := aggregateStatusForProfile(t, routes, profileID)
	require.NotNil(t, finalStatus.Snapshot)
	require.Equal(t, newRunID, finalStatus.Snapshot.RunID)
}

func TestRunDetailsExposeTechnicalTimeoutAsFailedOutcome(t *testing.T) {
	absServer := newLiveStatusAudiobookshelfServer([]map[string]interface{}{
		statusBookWithProgress("timeout-book", "Timeout Candidate", "Timeout Author"),
	})
	t.Cleanup(absServer.Server.Close)
	hardcoverServer := newTimeoutStatusHardcoverServer()
	t.Cleanup(hardcoverServer.Close)
	fixture := newStatusServiceFixture(t, hardcoverServer.URL)
	profileID := "timeout-profile"
	fixture.createProfile(t, profileID, "Timeout profile", absServer.Server.URL, "hardcover-token")
	_, err := fixture.multiUser.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)

	completed := waitForStatusRun(t, fixture.multiUser, profileID)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), completed.Snapshot.State)
	require.NotNil(t, completed.Snapshot)
	require.Equal(t, "completed", completed.Snapshot.State)
	require.Equal(t, int32(1), completed.Snapshot.ProcessedSoFar)
	require.Equal(t, int32(1), completed.Snapshot.OutcomeCounts.Total())
	require.Equal(t, int32(1), completed.Snapshot.OutcomeCounts.Failed)
	require.Len(t, completed.Snapshot.BookOutcomes, 1)
	require.Equal(t, syncsvc.OutcomeFailed, completed.Snapshot.BookOutcomes[0].Outcome)
	require.Equal(t, "timeout-book", completed.Snapshot.BookOutcomes[0].BookID)

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := newMountedStatusRoutes(handler)
	var detailsResponse runDetailsHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+completed.Snapshot.RunID+"/details", &detailsResponse)
	require.True(t, detailsResponse.Success)
	require.Equal(t, profileID, detailsResponse.Data.ProfileID)
	require.Equal(t, completed.Snapshot.RunID, detailsResponse.Data.RunID)
	require.Equal(t, completed.Snapshot.OutcomeCounts, detailsResponse.Data.OutcomeCounts)
	require.Equal(t, int32(1), detailsResponse.Data.OutcomeCounts.Failed)
	require.Len(t, detailsResponse.Data.BookOutcomes, 1)
	require.Equal(t, syncsvc.OutcomeFailed, detailsResponse.Data.BookOutcomes[0].Outcome)
}

type statusAudiobookshelfServer struct {
	*httptest.Server
	books map[string]map[string]interface{}
}

func newStatusAudiobookshelfServer() *statusAudiobookshelfServer {
	fixture := &statusAudiobookshelfServer{books: make(map[string]map[string]interface{})}
	fixture.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		profileID := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.URL.Path == "/api/me":
			_, _ = io.WriteString(w, `{"mediaProgress":[],"listeningSessions":[]}`)
		case r.URL.Path == "/api/libraries":
			_, _ = io.WriteString(w, `{"libraries":[{"id":"library","name":"Library"}]}`)
		case r.URL.Path == "/api/libraries/library/items":
			book, ok := fixture.books[profileID]
			if !ok {
				http.Error(w, "unknown profile", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{book}})
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	return fixture
}

func newEmptyHardcoverServer(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "unexpected method "+r.Method, http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{
				"search": map[string]interface{}{
					"error":   "",
					"results": map[string]interface{}{"hits": []interface{}{}},
				},
			},
		})
	}))
}

type liveStatusAudiobookshelfServer struct {
	*httptest.Server
	books []map[string]interface{}
}

func newLiveStatusAudiobookshelfServer(books []map[string]interface{}) *liveStatusAudiobookshelfServer {
	fixture := &liveStatusAudiobookshelfServer{books: books}
	fixture.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			_, _ = io.WriteString(w, `{"mediaProgress":[],"listeningSessions":[]}`)
		case "/api/libraries":
			_, _ = io.WriteString(w, `{"libraries":[{"id":"library","name":"Library"}]}`)
		case "/api/libraries/library/items":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": fixture.books})
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	return fixture
}

type liveStatusHardcoverServer struct {
	*httptest.Server
	blockedStarted chan struct{}
	release        chan struct{}
	startedOnce    sync.Once
	releaseOnce    sync.Once
}

func newLiveStatusHardcoverServer() *liveStatusHardcoverServer {
	fixture := &liveStatusHardcoverServer{
		blockedStarted: make(chan struct{}),
		release:        make(chan struct{}),
	}
	fixture.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string `json:"query"`
			Variables struct {
				Query string `json:"query"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid GraphQL request", http.StatusBadRequest)
			return
		}

		if strings.Contains(request.Query, "GetBookByID") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{"books": []interface{}{map[string]interface{}{
					"id":            101,
					"title":         "Title Only",
					"slug":          "title-only",
					"contributions": []interface{}{},
					"editions":      []interface{}{},
					"book_series": []interface{}{map[string]interface{}{
						"position": 3,
						"series":   map[string]interface{}{"name": "Hardcover Series"},
					}},
				}},
				}})
			return
		}

		searchTerm := request.Variables.Query
		if strings.Contains(searchTerm, "Blocked Until Released") {
			fixture.startedOnce.Do(func() { close(fixture.blockedStarted) })
			select {
			case <-fixture.release:
			case <-r.Context().Done():
				return
			}
		}

		results := []map[string]interface{}{}
		if strings.Contains(searchTerm, "Title Only") {
			results = append(results, map[string]interface{}{
				"id":    "101",
				"title": "Title Only",
			})
		}
		hits := make([]map[string]interface{}, 0, len(results))
		for _, result := range results {
			hits = append(hits, map[string]interface{}{"document": result})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{
				"search": map[string]interface{}{
					"error":   "",
					"results": map[string]interface{}{"hits": hits},
				},
			},
		})
	}))
	return fixture
}

func (s *liveStatusHardcoverServer) releaseBlocked() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func newTimeoutStatusHardcoverServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A gateway timeout is a real HTTP-level upstream timeout. The
		// Hardcover client retries it, allowing the sync outcome to exercise
		// the technical failure classification rather than no-result handling.
		http.Error(w, "upstream timeout", http.StatusGatewayTimeout)
	}))
}

type delayedSecondLookupHardcoverServer struct {
	*httptest.Server
	enrichmentStarted   chan struct{}
	firstEnrichmentDone chan struct{}
	release             chan struct{}
	startOnce           sync.Once
	firstDoneOnce       sync.Once
	releaseOnce         sync.Once
	mu                  sync.Mutex
	isbnCalls           int
	enrichmentCalls     int
}

func newDelayedSecondLookupHardcoverServer() *delayedSecondLookupHardcoverServer {
	fixture := &delayedSecondLookupHardcoverServer{
		enrichmentStarted:   make(chan struct{}),
		firstEnrichmentDone: make(chan struct{}),
		release:             make(chan struct{}),
	}
	fixture.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid GraphQL request", http.StatusBadRequest)
			return
		}

		switch {
		case strings.Contains(request.Query, "BookByISBN"):
			fixture.mu.Lock()
			fixture.isbnCalls++
			firstCall := fixture.isbnCalls == 1
			fixture.mu.Unlock()
			books := []map[string]interface{}{}
			if firstCall {
				books = []map[string]interface{}{{
					"id": 501, "title": "Delayed Enrichment", "book_status_id": 0,
					"editions": []map[string]interface{}{{
						"id": 601, "isbn_13": "9780306406157", "reading_format_id": 2,
					}},
				}}
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"books": books}})
		case strings.Contains(request.Query, "GetEdition"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"editions": []map[string]interface{}{{
				"id": 601, "book_id": 501, "title": "Delayed Enrichment", "isbn_13": "9780306406157",
			}}}})
		case strings.Contains(request.Query, "GetCurrentUserID"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"me": []map[string]interface{}{{"id": 1}}}})
		case strings.Contains(request.Query, "SearchPublishers"):
			fixture.mu.Lock()
			fixture.enrichmentCalls++
			enrichmentCall := fixture.enrichmentCalls
			fixture.mu.Unlock()
			fixture.startOnce.Do(func() { close(fixture.enrichmentStarted) })
			defer func() {
				if enrichmentCall == 1 {
					fixture.firstDoneOnce.Do(func() { close(fixture.firstEnrichmentDone) })
				}
			}()
			select {
			case <-fixture.release:
			case <-r.Context().Done():
				// Keep the fixture's completion barrier deterministic: the test
				// releases the blocked request after replacing the run, then
				// waits for this handler to return before its final HTTP read.
				<-fixture.release
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"publishers": []interface{}{}}})
		case strings.Contains(request.Query, "SearchBooks"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"search": map[string]interface{}{
				"error": "", "results": map[string]interface{}{"hits": []interface{}{}},
			}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"user_books": []interface{}{}}})
		}
	}))
	return fixture
}

func (s *delayedSecondLookupHardcoverServer) releaseEnrichment() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func statusBook(id, title, author string) map[string]interface{} {
	return map[string]interface{}{
		"id":        id,
		"libraryId": "library",
		"mediaType": "book",
		"media": map[string]interface{}{
			"coverPath": "/covers/" + id + ".jpg",
			"metadata": map[string]interface{}{
				"title":      title,
				"authorName": author,
				"series": []map[string]interface{}{{
					"name":     "Status Series",
					"sequence": "2",
				}},
			},
			"duration": 100,
		},
	}
}

func statusBookWithProgress(id, title, author string) map[string]interface{} {
	book := statusBook(id, title, author)
	book["progress"] = map[string]interface{}{"currentTime": 40.0}
	return book
}

func statusBookWithEnrichment(id, title, author string) map[string]interface{} {
	book := statusBookWithProgress(id, title, author)
	// This fixture uses an ebook for the persisted-ISBN and second-lookup
	// contract exercised by its delayed enrichment test.
	book["mediaType"] = "ebook"
	metadata := book["media"].(map[string]interface{})["metadata"].(map[string]interface{})
	metadata["isbn"] = "9780306406157"
	metadata["publisher"] = "Delayed Publisher"
	return book
}

// createEbookEnabledProfile mirrors statusServiceFixture.createProfile but also
// enables IncludeEbooks, required for a statusBookWithEnrichment fixture book.
func (f *statusServiceFixture) createEbookEnabledProfile(t *testing.T, id, name, absURL, token string) {
	t.Helper()
	require.NoError(t, f.repo.CreateProfile(
		id,
		name,
		absURL,
		id,
		token,
		database.SyncConfigData{
			StateFile:          filepath.Join(f.dataDir, "sync-state.json"),
			ProcessUnreadBooks: true,
			IncludeEbooks:      true,
			DryRun:             true,
		},
	))
}

func waitForStatusRun(t *testing.T, service *multiuser.MultiUserService, profileID string) *multiuser.SyncProfileStatus {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status := profileStatusForAPITest(t, service, profileID)
		if status != nil && status.Snapshot != nil && status.Snapshot.RunID != "" &&
			!isActiveTestPhase(status.Snapshot.State) {
			return status
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for profile %q sync status", profileID)
	return nil
}

func profileStatusForAPITest(t *testing.T, service *multiuser.MultiUserService, profileID string) *multiuser.SyncProfileStatus {
	t.Helper()
	statuses, err := service.GetAllProfileStatuses()
	require.NoError(t, err)
	for _, status := range statuses {
		if status != nil && status.ProfileID == profileID {
			if status.Snapshot != nil && status.Snapshot.RunID != "" {
				snapshot, snapshotErr := service.GetSyncRunSnapshot(profileID, status.Snapshot.RunID)
				require.NoError(t, snapshotErr)
				if snapshot != nil {
					status.Snapshot = snapshot
				}
			}
			return status
		}
	}
	return nil
}

func newMountedStatusRoutes(handler *Handler) http.Handler {
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("POST /api/profiles/{id}/sync", handler.StartSync)
	apiMux.HandleFunc("GET /api/profiles/{id}/runs/{runID}/details", handler.GetRunDetails)

	root := http.NewServeMux()
	root.HandleFunc("GET /api/status", handler.GetAllProfileStatuses)
	root.Handle("/api/", apiMux)
	return root
}

func waitForMountedStatusRun(t *testing.T, routes http.Handler, profileID, runID string) *multiuser.SyncProfileStatus {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status := aggregateStatusForProfile(t, routes, profileID)
		if status.Snapshot != nil && status.Snapshot.RunID == runID &&
			!isActiveTestPhase(status.Snapshot.State) {
			return status
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for mounted status run %q to complete", runID)
	return nil
}

func aggregateStatusForProfile(t *testing.T, routes http.Handler, profileID string) *multiuser.SyncProfileStatus {
	t.Helper()
	var response allStatusHTTPResponse
	callJSONRoute(t, routes, http.MethodGet, "/api/status", &response)
	for i := range response.Data {
		if response.Data[i].ProfileID == profileID {
			return &response.Data[i]
		}
	}
	t.Fatalf("profile %q missing from aggregate status", profileID)
	return nil
}

func isActiveTestPhase(state string) bool {
	return state == string(syncsvc.RunPhaseQueued) || state == string(syncsvc.RunPhaseRunning) || state == string(syncsvc.RunPhaseFinalizing)
}

func callJSONRoute(t *testing.T, routes http.Handler, method, path string, target interface{}) {
	recorder := requestJSONRoute(routes, method, path)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), target))
}

func requestJSONRoute(routes http.Handler, method, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	routes.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
	return recorder
}

func TestRunDetailsRestoreSavedEditionAdditionsAcrossClientsAndRestart(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	const profileID = "added-profile"
	const runID = "added-run"
	require.NoError(t, fixture.multiUser.CreateProfile(profileID, "Added", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{StateFile: "state.json"}))
	original := syncsvc.SyncSnapshot{
		ProfileID: profileID, RunID: runID, State: "completed",
		OutcomeCounts: syncsvc.OutcomeCounts{NeedsReview: 2},
		BookOutcomes: []syncsvc.BookOutcomeRecord{
			{BookID: "added", Outcome: syncsvc.OutcomeNeedsReview, Format: "Audiobook", ASIN: " b012345678 ", ISBN: "978-0-306-40615-7", HardcoverBookID: "41"},
			{BookID: "untouched", Outcome: syncsvc.OutcomeNeedsReview, Format: "Audiobook", ASIN: "B012345679", HardcoverBookID: "42"},
		},
	}
	encoded, err := json.Marshal(original)
	require.NoError(t, err)
	report, err := fixture.repo.AcceptSyncRun(&database.SyncRunReport{ProfileID: profileID, RunID: runID, Phase: database.SyncRunPhaseQueued, SnapshotJSON: "{}"})
	require.NoError(t, err)
	report.Phase = database.SyncRunPhaseCompleted
	report.SnapshotJSON = database.SyncSnapshotJSON(encoded)
	require.NoError(t, fixture.repo.UpsertSyncRunReportContext(context.Background(), report))
	readDetails := func(service *multiuser.MultiUserService) syncsvc.SyncSnapshot {
		routes := http.NewServeMux()
		routes.HandleFunc("GET /api/profiles/{id}/runs/{runID}/details", NewHandler(service, logger.Get()).GetRunDetails)
		response := requestJSONRoute(routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+runID+"/details")
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var body struct {
			Data syncsvc.SyncSnapshot `json:"data"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		return body.Data
	}
	require.False(t, readDetails(fixture.multiUser).BookOutcomes[0].EditionAdded)
	operation := func(*database.ProfileWithTokens) (statepkg.Association, error) {
		return statepkg.Association{
			ABSItemID: "added", SourceASIN: "B012345678", SourceISBN13: "9780306406157",
			HardcoverBookID: "41", HardcoverEditionID: "82", ReadingFormat: "audiobook", Provenance: "api_regional_recovered",
		}, nil
	}
	require.NoError(t, fixture.multiUser.RecoverEditionAssociation(context.Background(), profileID, "added", operation))
	cfg := config.DefaultConfig()
	cfg.Paths.DataDir = fixture.dataDir
	restarted := multiuser.NewMultiUserService(fixture.repo, cfg, logger.Get())
	t.Cleanup(func() { require.NoError(t, restarted.Shutdown(context.Background())) })
	for _, service := range []*multiuser.MultiUserService{fixture.multiUser, restarted} {
		details := readDetails(service)
		require.True(t, details.BookOutcomes[0].EditionAdded)
		require.False(t, details.BookOutcomes[1].EditionAdded)
		require.Equal(t, original.OutcomeCounts, details.OutcomeCounts)
		require.Equal(t, syncsvc.OutcomeNeedsReview, details.BookOutcomes[0].Outcome)
	}
	stored, err := fixture.repo.GetSyncRunReport(profileID, runID)
	require.NoError(t, err)
	require.Equal(t, report.SnapshotJSON, stored.SnapshotJSON, "historical report is unchanged")
	_, err = fixture.multiUser.ForgetEditionAssociation(profileID, "added")
	require.NoError(t, err)
	require.False(t, readDetails(restarted).BookOutcomes[0].EditionAdded)
}

func TestRunDetailsKeepsHistoricalSnapshotWhenEditionAnnotationFails(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	const profileID = "broken-state-profile"
	const runID = "broken-state-run"
	require.NoError(t, fixture.multiUser.CreateProfile(profileID, "Broken state", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{StateFile: "state.json"}))
	snapshot := syncsvc.SyncSnapshot{
		ProfileID: profileID, RunID: runID, State: "completed",
		OutcomeCounts: syncsvc.OutcomeCounts{NeedsReview: 1},
		BookOutcomes: []syncsvc.BookOutcomeRecord{{
			BookID: "item", Outcome: syncsvc.OutcomeNeedsReview, EditionAdded: true,
			EditionAction: &syncsvc.EditionActionRecord{Outcome: "unconfirmed", Data: &syncsvc.EditionActionData{RecoveryToken: "must-not-leak"}},
		}},
	}
	encoded, err := json.Marshal(snapshot)
	require.NoError(t, err)
	report, err := fixture.repo.AcceptSyncRun(&database.SyncRunReport{ProfileID: profileID, RunID: runID, Phase: database.SyncRunPhaseQueued, SnapshotJSON: "{}"})
	require.NoError(t, err)
	report.Phase = database.SyncRunPhaseCompleted
	report.SnapshotJSON = database.SyncSnapshotJSON(encoded)
	require.NoError(t, fixture.repo.UpsertSyncRunReportContext(context.Background(), report))
	require.NoError(t, os.WriteFile(filepath.Join(fixture.dataDir, "state."+profileID), []byte("corrupt state"), 0600))

	routes := http.NewServeMux()
	routes.HandleFunc("GET /api/profiles/{id}/runs/{runID}/details", NewHandler(fixture.multiUser, logger.Get()).GetRunDetails)
	response := requestJSONRoute(routes, http.MethodGet, "/api/profiles/"+profileID+"/runs/"+runID+"/details")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var body struct {
		Data syncsvc.SyncSnapshot `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.True(t, body.Data.EditionActionsUnavailable)
	require.False(t, body.Data.BookOutcomes[0].EditionAdded)
	require.Nil(t, body.Data.BookOutcomes[0].EditionAction)
	require.Equal(t, snapshot.OutcomeCounts, body.Data.OutcomeCounts)
}

func TestActiveProgressOnlyProfileConfigBoundary(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	const profileID = "active-progress-api-profile"
	require.NoError(t, fixture.repo.CreateProfile(
		profileID,
		"Active progress profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{ActiveProgressOnly: true},
	))

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("PUT /api/profiles/{id}/config", handler.UpdateProfileConfig)

	// An omitted field preserves the saved value.
	omittedResponse := httptest.NewRecorder()
	routes.ServeHTTP(omittedResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"audiobookshelf_url":"http://updated.invalid"}`),
	))
	require.Equal(t, http.StatusOK, omittedResponse.Code, omittedResponse.Body.String())
	profile, err := fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.True(t, profile.SyncConfig.ActiveProgressOnly, "omitted fields preserve the saved value")

	// An explicit false clears the saved value.
	falseResponse := httptest.NewRecorder()
	routes.ServeHTTP(falseResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"sync_config":{"active_progress_only":false}}`),
	))
	require.Equal(t, http.StatusOK, falseResponse.Code, falseResponse.Body.String())
	profile, err = fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.False(t, profile.SyncConfig.ActiveProgressOnly, "an explicit false clears the saved value")

	// A null value is rejected.
	nullResponse := httptest.NewRecorder()
	routes.ServeHTTP(nullResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"sync_config":{"active_progress_only":null}}`),
	))
	require.Equal(t, http.StatusBadRequest, nullResponse.Code, nullResponse.Body.String())
	profile, err = fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.False(t, profile.SyncConfig.ActiveProgressOnly, "a rejected null must not change the saved value")

	// Creating a profile carries the setting through to the stored config.
	payload, err := json.Marshal(CreateProfileRequest{
		ID:                  "active-progress-created",
		Name:                "Active progress created",
		AudiobookshelfURL:   "http://audiobookshelf.invalid",
		AudiobookshelfToken: "abs-token",
		HardcoverToken:      "hardcover-token",
		SyncConfig:          database.SyncConfigData{ActiveProgressOnly: true},
	})
	require.NoError(t, err)
	createResponse := httptest.NewRecorder()
	handler.CreateProfile(createResponse, httptest.NewRequest(http.MethodPost, "/api/profiles", bytes.NewReader(payload)))
	require.Equal(t, http.StatusOK, createResponse.Code, createResponse.Body.String())
	created, err := fixture.multiUser.GetProfile("active-progress-created")
	require.NoError(t, err)
	require.NotNil(t, created)
	require.True(t, created.SyncConfig.ActiveProgressOnly, "create must carry active_progress_only into the stored config")
}

func TestPreserveDNFProfileConfigBoundary(t *testing.T) {
	fixture := newStatusServiceFixture(t, "http://hardcover.invalid")
	const profileID = "preserve-dnf-api-profile"
	preserveFalse := false
	require.NoError(t, fixture.repo.CreateProfile(
		profileID,
		"Preserve DNF profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{PreserveDNF: &preserveFalse},
	))

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("PUT /api/profiles/{id}/config", handler.UpdateProfileConfig)

	// An omitted field preserves the saved value.
	omittedResponse := httptest.NewRecorder()
	routes.ServeHTTP(omittedResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"audiobookshelf_url":"http://updated.invalid"}`),
	))
	require.Equal(t, http.StatusOK, omittedResponse.Code, omittedResponse.Body.String())
	profile, err := fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.NotNil(t, profile.SyncConfig.PreserveDNF)
	require.False(t, *profile.SyncConfig.PreserveDNF, "omitted fields preserve the saved value")

	// An explicit true updates the saved value.
	trueResponse := httptest.NewRecorder()
	routes.ServeHTTP(trueResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"sync_config":{"preserve_dnf":true}}`),
	))
	require.Equal(t, http.StatusOK, trueResponse.Code, trueResponse.Body.String())
	profile, err = fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.NotNil(t, profile.SyncConfig.PreserveDNF)
	require.True(t, *profile.SyncConfig.PreserveDNF, "an explicit true updates the saved value")

	// A null value is rejected without changing the saved value.
	nullResponse := httptest.NewRecorder()
	routes.ServeHTTP(nullResponse, httptest.NewRequest(
		http.MethodPut,
		"/api/profiles/"+profileID+"/config",
		strings.NewReader(`{"sync_config":{"preserve_dnf":null}}`),
	))
	require.Equal(t, http.StatusBadRequest, nullResponse.Code, nullResponse.Body.String())
	profile, err = fixture.multiUser.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.NotNil(t, profile.SyncConfig.PreserveDNF)
	require.True(t, *profile.SyncConfig.PreserveDNF, "a rejected null must not change the saved value")

	// Creating a profile carries the setting through to the stored config.
	preserveTrue := true
	payload, err := json.Marshal(CreateProfileRequest{
		ID:                  "preserve-dnf-created",
		Name:                "Preserve DNF created",
		AudiobookshelfURL:   "http://audiobookshelf.invalid",
		AudiobookshelfToken: "abs-token",
		HardcoverToken:      "hardcover-token",
		SyncConfig:          database.SyncConfigData{PreserveDNF: &preserveTrue},
	})
	require.NoError(t, err)
	createResponse := httptest.NewRecorder()
	handler.CreateProfile(createResponse, httptest.NewRequest(http.MethodPost, "/api/profiles", bytes.NewReader(payload)))
	require.Equal(t, http.StatusOK, createResponse.Code, createResponse.Body.String())
	created, err := fixture.multiUser.GetProfile("preserve-dnf-created")
	require.NoError(t, err)
	require.NotNil(t, created)
	require.NotNil(t, created.SyncConfig.PreserveDNF)
	require.True(t, *created.SyncConfig.PreserveDNF, "create must carry preserve_dnf into the stored config")
}

func TestGetProfileReportsEffectivePreserveDNF(t *testing.T) {
	fixture := newStatusServiceFixtureWithConfig(t, "http://hardcover.invalid", func(cfg *config.Config) {
		cfg.Sync.PreserveDNF = false
	})
	const profileID = "effective-preserve-dnf-profile"
	require.NoError(t, fixture.repo.CreateProfile(
		profileID,
		"Effective preserve DNF",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hardcover-token",
		database.SyncConfigData{},
	))

	handler := NewHandler(fixture.multiUser, logger.Get())
	routes := http.NewServeMux()
	routes.HandleFunc("GET /api/profiles/{id}", handler.GetProfile)

	response := httptest.NewRecorder()
	routes.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/profiles/"+profileID, nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	var body struct {
		Success bool `json:"success"`
		Data    struct {
			SyncConfig database.SyncConfigData `json:"sync_config"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.True(t, body.Success)
	require.NotNil(t, body.Data.SyncConfig.PreserveDNF)
	require.False(t, *body.Data.SyncConfig.PreserveDNF,
		"the API must report the deployment-wide fallback for a profile with no saved preference")
}
