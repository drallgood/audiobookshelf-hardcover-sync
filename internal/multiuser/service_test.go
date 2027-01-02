package multiuser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/audiobookshelf"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/crypto"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/database"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/mismatch"
	syncsvc "github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync"
	statepkg "github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

func waitForSyncs(service *MultiUserService) {
	service.syncWaitGroup.Wait()
}

func isProfileSyncing(service *MultiUserService, profileID string) bool {
	service.syncMutex.RLock()
	defer service.syncMutex.RUnlock()
	_, exists := service.activeSyncs[profileID]
	return exists
}

func newTestABSClient(t testing.TB, baseURL, token string) *audiobookshelf.Client {
	t.Helper()
	client, err := audiobookshelf.NewClientWithNetworkTrust(baseURL, token, audiobookshelf.NetworkTrustAllowPrivate)
	require.NoError(t, err)
	return client
}

func TestProfileMismatchExportsRemainIsolated(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(t.TempDir(), "mismatches")
	ctx := logger.NewContext(context.Background(), logger.Get())

	profiles := []struct {
		id    string
		title string
	}{
		{id: "profile-a", title: "Profile A"},
		{id: "profile-b", title: "Profile B"},
	}
	configs := make([]*config.Config, 0, len(profiles))
	collectors := make([]*mismatch.Collector, 0, len(profiles))
	for _, profile := range profiles {
		profileConfig := &database.ProfileWithTokens{
			Profile: database.SyncProfile{ID: profile.id},
		}
		configs = append(configs, service.createProfileSpecificConfig(profileConfig))

		collector := mismatch.NewCollector()
		collector.Add(mismatch.BookMismatch{BookID: profile.id, Title: profile.title})
		collectors = append(collectors, collector)
	}

	require.NotEqual(t, configs[0].Paths.MismatchOutputDir, configs[1].Paths.MismatchOutputDir)
	for i, collector := range collectors {
		require.NoError(t, collector.SaveToFile(ctx, nil, "", configs[i]))
	}

	for i, profile := range profiles {
		path := filepath.Join(
			configs[i].Paths.MismatchOutputDir,
			"edition_001_"+mismatch.SanitizeFilename(profile.title)+".json",
		)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Contains(t, string(data), `"title": "`+profile.title+`"`)
	}
}

func TestProfileCollectionEnablementPreservesPersistedModes(t *testing.T) {
	service, db := newStatusLookupService(t)
	for _, test := range []struct {
		name                    string
		persisted               string
		wantEnabled             bool
		wantOnly                bool
		wantNewestFirst         bool
		wantPersistedEnablement bool
	}{
		{
			name:                    "v4.1.0 normal profile",
			persisted:               `{"sync_collections":false,"collection_only":false}`,
			wantPersistedEnablement: false,
		},
		{
			name:                    "existing enabled profile",
			persisted:               `{"sync_collections":true,"collection_only":false,"collection_newest_first":true}`,
			wantEnabled:             true,
			wantNewestFirst:         true,
			wantPersistedEnablement: true,
		},
		{
			name:        "collection-only profile with disabled flag",
			persisted:   `{"sync_collections":false,"collection_only":true}`,
			wantEnabled: true,
			wantOnly:    true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			profileID := "collection-" + strings.ReplaceAll(test.name, " ", "-")
			require.NoError(t, service.repository.CreateProfile(
				profileID, test.name, "http://audiobookshelf.invalid", "abs-token", "hc-token", database.SyncConfigData{},
			))
			require.NoError(t, db.Model(&database.SyncProfileConfig{}).
				Where("profile_id = ?", profileID).
				Update("sync_config", test.persisted).Error)

			profile, err := service.GetProfile(profileID)
			require.NoError(t, err)
			require.NotNil(t, profile)
			effective := service.createProfileSpecificConfig(profile)
			require.Equal(t, test.wantEnabled, effective.Sync.Collections.Enabled)
			require.Equal(t, test.wantOnly, effective.Sync.Collections.Only)
			require.Equal(t, test.wantNewestFirst, effective.Sync.Collections.NewestFirst)
			require.Equal(t, test.wantPersistedEnablement, profile.SyncConfig.SyncCollections)

			var stored database.SyncProfileConfig
			require.NoError(t, db.Where("profile_id = ?", profileID).First(&stored).Error)
			require.Equal(t, test.persisted, stored.SyncConfig, "runtime defaults must not rewrite persisted API settings")
		})
	}
}

func TestGetSyncRunSnapshotUsesCurrentRunWithoutProfileHydration(t *testing.T) {
	service, db := newStatusLookupService(t)
	profileID := "profile-a"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Profile A", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))

	const queryCallbackName = "multiuser_test_forbid_snapshot_profile_hydration"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(queryCallbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Name != "SyncProfile" {
			return
		}
		t.Errorf("GetSyncRunSnapshot hydrated profile metadata from the database")
		require.ErrorIs(t, tx.AddError(gorm.ErrInvalidValue), gorm.ErrInvalidValue)
	}))
	t.Cleanup(func() {
		require.NoError(t, db.Callback().Query().Remove(queryCallbackName))
	})

	cfg := config.DefaultConfig()
	cfg.Sync.StateFile = filepath.Join(t.TempDir(), "state.json")
	cfg.Paths.CacheDir = filepath.Join(t.TempDir(), "cache")
	cfg.Paths.MismatchOutputDir = filepath.Join(t.TempDir(), "mismatches")
	hcConfig := hardcover.DefaultClientConfig()
	hcConfig.BaseURL = "http://hardcover.invalid"
	liveService, err := syncsvc.NewServiceWithRunIdentity(
		newTestABSClient(t, "http://audiobookshelf.invalid", "abs-token"),
		hardcover.NewClientWithConfig(hcConfig, "hc-token", logger.Get()),
		cfg,
		"",
		time.Time{},
	)
	require.NoError(t, err)

	run := activeSyncRun{generation: 1, runID: "profile-a-run-1", startedAt: time.Now().UTC()}
	_, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	service.syncMutex.Lock()
	service.activeRuns[profileID] = run
	service.activeSyncs[profileID] = cancel
	service.syncMutex.Unlock()
	require.True(t, service.registerSyncService(profileID, run.generation, liveService))
	t.Cleanup(func() {
		service.removeSyncService(profileID, run.generation, liveService)
		service.finishActiveRun(profileID, run.generation)
	})

	snapshot, err := service.GetSyncRunSnapshot(profileID, run.runID)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, run.runID, snapshot.RunID)
	require.Equal(t, profileID, snapshot.ProfileID)
	require.Equal(t, string(syncsvc.RunPhaseQueued), snapshot.State)
}

func TestGetSyncRunSnapshotRestoresRetainedRunWithoutProfileHydration(t *testing.T) {
	service, db := newStatusLookupService(t)
	profileID := "profile-retained"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	queuedAt := time.Date(2026, time.September, 16, 12, 0, 0, 0, time.UTC)
	report := acceptTestSyncRun(t, service.repository, profileID, "run-retained", false, queuedAt)
	report.Phase = database.SyncRunPhaseCompleted
	report.FinishedAt = timePtrForMultiuserTest(queuedAt.Add(time.Minute))
	report.SnapshotJSON = `{"run_id":"run-retained","state":"completed"}`
	require.NoError(t, service.repository.UpsertSyncRunReportContext(context.Background(), report))

	const queryCallbackName = "multiuser_test_forbid_retained_snapshot_profile_hydration"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(queryCallbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Name != "SyncProfile" {
			return
		}
		t.Errorf("GetSyncRunSnapshot hydrated profile metadata from the database")
		require.ErrorIs(t, tx.AddError(gorm.ErrInvalidValue), gorm.ErrInvalidValue)
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(queryCallbackName)) })

	snapshot, err := service.GetSyncRunSnapshot(profileID, report.RunID)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, profileID, snapshot.ProfileID)
	require.Equal(t, "run-retained", snapshot.RunID)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), snapshot.State)
}

func TestGetSyncRunSnapshotLooksUpOnlyTheRequestedRetainedRun(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-exact-report"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	queuedAt := time.Date(2026, time.September, 16, 12, 0, 0, 0, time.UTC)
	report := acceptTestSyncRun(t, service.repository, profileID, "run-exact", false, queuedAt)
	report.Phase = database.SyncRunPhaseFailed
	report.FinishedAt = timePtrForMultiuserTest(queuedAt.Add(time.Minute))
	report.RunError = "retained failure"
	report.SnapshotJSON = `{"run_id":"run-exact","state":"failed"}`
	require.NoError(t, service.repository.UpsertSyncRunReportContext(context.Background(), report))

	snapshot, err := service.GetSyncRunSnapshot(profileID, "run-exact")
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, profileID, snapshot.ProfileID)
	require.Equal(t, "run-exact", snapshot.RunID)
	require.Equal(t, string(syncsvc.RunPhaseFailed), snapshot.State)
	require.Equal(t, "retained failure", snapshot.RunError)

	missing, err := service.GetSyncRunSnapshot(profileID, "does-not-exist")
	require.NoError(t, err)
	require.Nil(t, missing)
}

func timePtrForMultiuserTest(value time.Time) *time.Time {
	return &value
}

func acceptTestSyncRun(t *testing.T, repo *database.Repository, profileID, runID string, dryRun bool, queuedAt time.Time) *database.SyncRunReport {
	t.Helper()
	report, err := repo.AcceptSyncRun(&database.SyncRunReport{
		ProfileID: profileID, RunID: runID, Phase: database.SyncRunPhaseQueued,
		DryRun: dryRun, QueuedAt: &queuedAt,
		SnapshotJSON: "{}",
	})
	require.NoError(t, err)
	return report
}

func TestStatusAggregateOmitsRunErrorAndDetailsRetainIt(t *testing.T) {
	service, _ := newStatusLookupService(t)
	profileID := "profile-a"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Profile A", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))

	lastSync := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	status := &SyncProfileStatus{
		ProfileID:        profileID,
		ProfileName:      "Profile A",
		LastAttemptedAt:  &lastSync,
		LastSuccessfulAt: &lastSync,
		Snapshot: &syncsvc.SyncSnapshot{
			RunID:            "profile-a-run-1",
			State:            "failed",
			RunError:         "upstream response: sensitive details",
			BooksTotal:       12,
			ProcessedSoFar:   1,
			UnattemptedCount: 11,
			OutcomeCounts:    syncsvc.OutcomeCounts{Failed: 1},
			BookOutcomes: []syncsvc.BookOutcomeRecord{{
				BookID:  "book-1",
				Outcome: syncsvc.OutcomeFailed,
			}},
		},
	}
	service.updateProfileStatus(profileID, status)

	aggregate, err := service.GetAllProfileStatuses()
	require.NoError(t, err)
	require.Len(t, aggregate, 1)
	require.Equal(t, profileID, aggregate[0].ProfileID)
	require.Equal(t, status.ProfileName, aggregate[0].ProfileName)
	require.Equal(t, status.LastAttemptedAt, aggregate[0].LastAttemptedAt)
	require.Equal(t, status.LastSuccessfulAt, aggregate[0].LastSuccessfulAt)
	require.NotNil(t, aggregate[0].Snapshot)
	require.Equal(t, status.Snapshot.RunID, aggregate[0].Snapshot.RunID)
	require.Equal(t, status.Snapshot.OutcomeCounts, aggregate[0].Snapshot.OutcomeCounts)
	require.Equal(t, status.Snapshot.UnattemptedCount, aggregate[0].Snapshot.UnattemptedCount)
	require.Empty(t, aggregate[0].Snapshot.RunError)
	require.Nil(t, aggregate[0].Snapshot.BookOutcomes)

	direct := profileStatusForTest(t, service, profileID)
	require.NotNil(t, direct)
	require.Equal(t, status.Snapshot.RunError, direct.Snapshot.RunError)
}

func TestAggregateStatusPreservesUnknownBooksTotalFromExplicitSnapshot(t *testing.T) {
	service, _ := newStatusLookupService(t)
	profileID := "profile-a"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Profile A", "http://audiobookshelf.invalid", "abs-token", "hc-token", database.SyncConfigData{},
	))

	snapshot := syncsvc.SyncSnapshot{
		ProfileID:      profileID,
		RunID:          "profile-a-run-1",
		State:          string(syncsvc.RunPhaseRunning),
		BooksTotal:     0,
		ProcessedSoFar: 3,
		OutcomeCounts:  syncsvc.OutcomeCounts{NotFound: 3},
	}
	service.updateProfileStatus(profileID, &SyncProfileStatus{
		ProfileID:   profileID,
		ProfileName: "Profile A",
		Snapshot:    &snapshot,
	})

	statuses, err := service.GetAllProfileStatuses()
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.NotNil(t, statuses[0].Snapshot)
	require.Zero(t, statuses[0].Snapshot.BooksTotal)
	require.Equal(t, int32(3), statuses[0].Snapshot.ProcessedSoFar)
}

func TestAggregateStatusMapsLiveTerminalSnapshotState(t *testing.T) {
	for _, test := range []struct {
		name          string
		librariesCode int
		wantState     string
		wantSyncError bool
	}{
		{name: "completed", librariesCode: http.StatusOK, wantState: "completed"},
		{name: "failed", librariesCode: http.StatusInternalServerError, wantState: "failed", wantSyncError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, _ := newStatusLookupService(t)
			profileID := "profile-" + test.name
			require.NoError(t, service.repository.CreateProfile(
				profileID, "Profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
			))

			absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/me":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				case "/api/libraries":
					if test.librariesCode != http.StatusOK {
						w.WriteHeader(test.librariesCode)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"libraries":[]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(absServer.Close)

			dataDir := t.TempDir()
			cfg := config.DefaultConfig()
			cfg.Audiobookshelf.URL = absServer.URL
			cfg.Audiobookshelf.Token = "abs-token"
			cfg.Sync.StateFile = filepath.Join(dataDir, "state.json")
			cfg.Paths.CacheDir = filepath.Join(dataDir, "cache")
			cfg.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
			hcConfig := hardcover.DefaultClientConfig()
			hcConfig.BaseURL = "http://hardcover.invalid"
			liveService, err := syncsvc.NewServiceWithRunIdentity(
				newTestABSClient(t, absServer.URL, "abs-token"),
				hardcover.NewClientWithConfig(hcConfig, "hc-token", logger.Get()),
				cfg,
				"",
				time.Time{},
			)
			require.NoError(t, err)

			run := activeSyncRun{generation: 1, runID: profileID + "-run", startedAt: time.Now().UTC()}
			service.syncMutex.Lock()
			service.activeRuns[profileID] = run
			service.syncMutex.Unlock()
			require.True(t, service.registerSyncService(profileID, run.generation, liveService))

			syncErr := liveService.Sync(context.Background())
			if test.wantSyncError {
				require.Error(t, syncErr)
			} else {
				require.NoError(t, syncErr)
			}

			// Keep the completed service registered and the run current to model
			// the terminal handoff window before publication/removal.
			statuses, err := service.GetAllProfileStatuses()
			require.NoError(t, err)
			require.Len(t, statuses, 1)
			require.NotNil(t, statuses[0].Snapshot)
			require.Equal(t, test.wantState, statuses[0].Snapshot.State)

			service.removeSyncService(profileID, run.generation, liveService)
			service.finishActiveRun(profileID, run.generation)
		})
	}
}

func installAcceptedTestRun(t *testing.T, service *MultiUserService, profileID, runID string, dryRun bool) activeSyncRun {
	t.Helper()
	queuedAt := time.Date(2026, time.September, 16, 12, 0, 0, 0, time.UTC)
	report := acceptTestSyncRun(t, service.repository, profileID, runID, dryRun, queuedAt)
	run := activeSyncRun{
		generation:  report.Generation,
		runID:       runID,
		startedAt:   queuedAt,
		profileName: profileID,
		dryRun:      dryRun,
	}
	_, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	service.syncMutex.Lock()
	service.activeSyncs[profileID] = cancel
	service.activeRuns[profileID] = run
	service.latestRuns[profileID] = run
	service.syncMutex.Unlock()
	return run
}

func TestDeleteProfileDrainsWorkerAndClearsLifecycleCaches(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-delete"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Delete profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	run := installAcceptedTestRun(t, service, profileID, "run-delete", false)
	gate := service.profileGate(profileID)
	gate.workerWaitGroup.Add(1)
	workerRelease := make(chan struct{})
	go func() {
		defer gate.workerWaitGroup.Done()
		<-workerRelease
	}()

	deleteDone := make(chan error, 1)
	go func() { deleteDone <- service.DeleteProfile(profileID) }()
	deadline := time.Now().Add(time.Second)
	for {
		service.admissionMutex.Lock()
		_, deleting := service.deletingProfiles[profileID]
		service.admissionMutex.Unlock()
		if deleting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for profile deletion admission")
		}
		time.Sleep(time.Millisecond)
	}

	late := acceptedTerminalStatus(profileID, run, string(syncsvc.RunPhaseFailed))
	lateDone := make(chan bool, 1)
	go func() { lateDone <- service.publishFinalStatus(profileID, run.generation, late) }()
	close(workerRelease)
	require.NoError(t, <-deleteDone)
	require.False(t, <-lateDone)

	service.syncMutex.RLock()
	_, latestExists := service.latestRuns[profileID]
	_, gateExists := service.profileGates[profileID]
	service.syncMutex.RUnlock()
	require.False(t, latestExists)
	require.False(t, gateExists)
	report, err := service.repository.GetSyncRunReport(profileID, run.runID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseCanceled, report.Phase)
}

func TestReconcileInterruptedSyncRunsMarksDurableQueuedRunFailed(t *testing.T) {
	service, db := newStatusLookupService(t)
	const profileID = "profile-restart-reconcile"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Restart reconcile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	queuedAt := time.Date(2026, time.September, 18, 12, 0, 0, 0, time.UTC)
	report := acceptTestSyncRun(t, service.repository, profileID, "run-restart", false, queuedAt)
	report.SnapshotJSON = `{"state":"queued","processed_so_far":2}`
	require.NoError(t, db.Save(report).Error)
	require.NoError(t, db.Model(&database.SyncRunReport{}).
		Where("profile_id = ? AND run_id = ?", profileID, report.RunID).
		Update("phase", "running").Error)

	require.NoError(t, service.ReconcileInterruptedSyncRuns())
	restored, err := service.repository.GetSyncRunReport(profileID, report.RunID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseFailed, restored.Phase)
	require.Equal(t, "sync run interrupted by application restart", restored.RunError)
	require.Contains(t, restored.SnapshotJSON, "processed_so_far")
}

func TestActiveSnapshotCheckpointSurvivesRestartReconcile(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-active-checkpoint"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Active checkpoint", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	run := installAcceptedTestRun(t, service, profileID, "run-active-checkpoint", false)
	processingStarted := run.startedAt.Add(time.Second)
	lastActivity := run.startedAt.Add(2 * time.Second)
	lastProcessed := run.startedAt.Add(3 * time.Second)
	snapshot := syncsvc.SyncSnapshot{
		ProfileID: profileID, RunID: run.runID, State: string(syncsvc.RunPhaseRunning),
		QueuedAt: run.startedAt, ProcessingStartedAt: processingStarted,
		LastActivityAt: lastActivity, LastProcessedAt: lastProcessed,
		BooksTotal: 2, ProcessedSoFar: 1, UnattemptedCount: 1,
		OutcomeCounts: syncsvc.OutcomeCounts{Skipped: 1},
		BookOutcomes:  []syncsvc.BookOutcomeRecord{{BookID: "book-1", Outcome: syncsvc.OutcomeSkipped, Title: "Skipped"}},
	}
	require.NoError(t, service.persistActiveSnapshot(profileID, run.generation, snapshot))

	report, err := service.repository.GetSyncRunReport(profileID, run.runID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseRunning, report.Phase)
	require.Equal(t, &processingStarted, report.ProcessingStartedAt)
	require.Equal(t, &lastProcessed, report.LastProcessedAt)
	require.Contains(t, string(report.SnapshotJSON), "book-1")

	require.NoError(t, service.ReconcileInterruptedSyncRuns())
	report, err = service.repository.GetSyncRunReport(profileID, run.runID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseFailed, report.Phase)
	require.Equal(t, "sync run interrupted by application restart", report.RunError)
	restored, err := NewMultiUserService(service.repository, config.DefaultConfig(), logger.Get()).GetSyncRunSnapshot(profileID, run.runID)
	require.NoError(t, err)
	require.NotNil(t, restored)
	require.Equal(t, int32(1), restored.ProcessedSoFar)
	require.Len(t, restored.BookOutcomes, 1)
	require.Equal(t, lastActivity, restored.LastActivityAt)
	require.Equal(t, lastProcessed, restored.LastProcessedAt)
	require.Equal(t, string(syncsvc.RunPhaseFailed), restored.State)
}

func TestActiveSnapshotCheckpointIgnoresReplacedRun(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-replaced-checkpoint"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Replaced checkpoint", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	oldRun := installAcceptedTestRun(t, service, profileID, "run-old-checkpoint", false)
	newRun := installAcceptedTestRun(t, service, profileID, "run-new-checkpoint", false)
	oldSnapshot := syncsvc.SyncSnapshot{
		ProfileID: profileID, RunID: oldRun.runID, State: string(syncsvc.RunPhaseRunning),
		ProcessedSoFar: 1, OutcomeCounts: syncsvc.OutcomeCounts{Failed: 1},
		BookOutcomes: []syncsvc.BookOutcomeRecord{{BookID: "old-book", Outcome: syncsvc.OutcomeFailed}},
	}
	require.NoError(t, service.persistActiveSnapshot(profileID, oldRun.generation, oldSnapshot))
	newReport, err := service.repository.GetSyncRunReport(profileID, newRun.runID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseQueued, newReport.Phase)
	require.NotContains(t, string(newReport.SnapshotJSON), "old-book")
}

func TestDryRunActiveSnapshotCheckpointDoesNotAdvanceSuccess(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-dry-checkpoint"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Dry checkpoint", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	run := installAcceptedTestRun(t, service, profileID, "run-dry-checkpoint", true)
	snapshot := syncsvc.SyncSnapshot{
		ProfileID: profileID, RunID: run.runID, State: string(syncsvc.RunPhaseRunning),
		DryRun: true, ProcessedSoFar: 1, OutcomeCounts: syncsvc.OutcomeCounts{WouldSync: 1},
		BookOutcomes: []syncsvc.BookOutcomeRecord{{BookID: "dry-book", Outcome: syncsvc.OutcomeWouldSync}},
	}
	require.NoError(t, service.persistActiveSnapshot(profileID, run.generation, snapshot))
	stored, err := service.repository.GetSyncRunReport(profileID, run.runID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseRunning, stored.Phase)
	require.True(t, stored.DryRun)
	state, err := service.repository.GetSyncState(profileID)
	require.NoError(t, err)
	require.Nil(t, state.LastSuccessfulAt)
}

func TestForgetEditionAssociationRemovesAssociationAndItemCheckpoints(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const profileID = "forget-association-profile"
	const itemID = "abs-forget-item"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Forget association", "http://audiobookshelf", "abs-token", "hc-token",
		database.SyncConfigData{Incremental: true},
	))
	statePath := service.profileSpecificStatePath(profileID, "")
	stored := statepkg.NewState()
	stored.UpdateBookWithUserBookID(itemID, 0.35, "IN_PROGRESS", "user-book")
	stored.SetHasProgressSeconds(itemID)
	stored.UpdateBookWithUserBookID(itemID+":edition-45", 0.35, "IN_PROGRESS", "user-book")
	stored.SetHasProgressSeconds(itemID + ":edition-45")
	stored.UpdateBookWithUserBookID("unrelated-item", 0.7, "IN_PROGRESS", "other-user-book")
	require.NoError(t, stored.SetAssociation(statepkg.Association{
		ABSItemID: itemID, SourceASIN: "B012345678", HardcoverBookID: "book-12",
		HardcoverEditionID: "edition-45", ReadingFormat: "audiobook", Provenance: "audible_mapping",
	}))
	require.NoError(t, stored.Save(statePath))

	result, err := service.ForgetEditionAssociation(profileID, itemID)
	require.NoError(t, err)
	require.Equal(t, itemID, result.ABSItemID)
	require.Equal(t, &ForgetAssociationResolution{
		HardcoverBookID: "book-12", HardcoverEditionID: "edition-45", ReadingFormat: "audiobook", Provenance: "audible_mapping",
	}, result.PreviousResolution)
	require.True(t, result.AssociationRemoved)
	require.True(t, result.PersistentChangeMade)
	require.False(t, result.DryRun)

	updated, err := statepkg.LoadState(statePath)
	require.NoError(t, err)
	_, exists := updated.GetAssociation(itemID)
	require.False(t, exists)
	_, exists = updated.GetBookState(itemID)
	require.False(t, exists, "base incremental checkpoint should be cleared")
	_, exists = updated.GetBookState(itemID + ":edition-45")
	require.False(t, exists, "edition-specific incremental checkpoint should be cleared")
	_, exists = updated.GetBookState("unrelated-item")
	require.True(t, exists, "forgetting one item should preserve unrelated checkpoints")

	second, err := service.ForgetEditionAssociation(profileID, itemID)
	require.NoError(t, err)
	require.Nil(t, second.PreviousResolution)
	require.False(t, second.AssociationRemoved)
	require.False(t, second.PersistentChangeMade)
}

func TestForgetEditionAssociationWithoutSavedMatchPreservesPendingEditionAction(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const (
		profileID = "forget-pending-action-profile"
		itemID    = "abs-forget-pending-item"
		runID     = "run-pending-action"
	)
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Forget pending action", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	pending := syncsvc.EditionActionRecord{
		Outcome: "unconfirmed", HTTPStatus: http.StatusServiceUnavailable,
		Error: "Hardcover has not confirmed the edition request yet",
		Data: &syncsvc.EditionActionData{
			AudibleIdentifier: "B012345678:uk", HardcoverBookID: "book-12", RecoveryToken: "signed-recovery-token",
		},
		SubmittedBody: &syncsvc.EditionActionSubmittedBody{RunID: runID, ABSItemID: itemID},
	}
	require.NoError(t, service.SaveEditionAction(profileID, runID, itemID, pending))

	result, err := service.ForgetEditionAssociation(profileID, itemID)
	require.NoError(t, err)
	require.Nil(t, result.PreviousResolution)
	require.False(t, result.AssociationRemoved)
	require.False(t, result.PersistentChangeMade)

	action, found, err := service.GetEditionAction(profileID, runID, itemID)
	require.NoError(t, err)
	require.True(t, found, "forgetting an item without a saved match must not clear its unresolved create request")
	require.Equal(t, pending.Outcome, action.Outcome)
	require.Equal(t, pending.Error, action.Error)
	require.Equal(t, pending.Data.RecoveryToken, action.Data.RecoveryToken)
}

func TestForgetEditionAssociationDryRunLeavesStateFileUnchanged(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const profileID = "forget-dry-run-profile"
	const itemID = "abs-forget-dry-run-item"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Forget dry run", "http://audiobookshelf", "abs-token", "hc-token",
		database.SyncConfigData{DryRun: true},
	))
	statePath := service.profileSpecificStatePath(profileID, "")
	stored := statepkg.NewState()
	stored.UpdateBookWithUserBookID(itemID, 0.5, "IN_PROGRESS", "user-book")
	require.NoError(t, stored.SetAssociation(statepkg.Association{
		ABSItemID: itemID, HardcoverBookID: "book-1", HardcoverEditionID: "edition-1",
		ReadingFormat: "ebook", Provenance: "isbn",
	}))
	require.NoError(t, stored.Save(statePath))
	before, err := os.ReadFile(statePath)
	require.NoError(t, err)

	result, err := service.ForgetEditionAssociation(profileID, itemID)
	require.NoError(t, err)
	require.NotNil(t, result.PreviousResolution)
	require.True(t, result.DryRun)
	require.False(t, result.AssociationRemoved)
	require.False(t, result.PersistentChangeMade)
	after, err := os.ReadFile(statePath)
	require.NoError(t, err)
	require.Equal(t, before, after)
	stillStored, err := statepkg.LoadState(statePath)
	require.NoError(t, err)
	_, exists := stillStored.GetAssociation(itemID)
	require.True(t, exists)
}

func TestForgetEditionAssociationDryRunDoesNotMigrateLegacyState(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const (
		profileID = "legacy/forget-profile"
		itemID    = "abs-legacy-forget-item"
	)
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Legacy forget", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{DryRun: true},
	))
	canonicalPath := service.profileSpecificStatePath(profileID, "")
	legacyPath := service.legacyProfileStatePath(profileID, "")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0755))
	legacyState := statepkg.NewState()
	require.NoError(t, legacyState.SetAssociation(statepkg.Association{
		ABSItemID: itemID, HardcoverBookID: "book-legacy", HardcoverEditionID: "edition-legacy",
		ReadingFormat: "audiobook", Provenance: "audible_mapping",
	}))
	require.NoError(t, legacyState.Save(legacyPath))

	result, err := service.ForgetEditionAssociation(profileID, itemID)
	require.NoError(t, err)
	require.NotNil(t, result.PreviousResolution)
	require.Equal(t, "edition-legacy", result.PreviousResolution.HardcoverEditionID)
	require.False(t, result.PersistentChangeMade)
	_, err = os.Lstat(canonicalPath)
	require.True(t, os.IsNotExist(err), "dry-run must not create the migrated canonical file")
	_, err = os.Lstat(legacyPath)
	require.NoError(t, err, "dry-run must not rename the legacy file")
	_, err = os.Lstat(legacyPath + ".migrated")
	require.True(t, os.IsNotExist(err), "dry-run must not create a legacy migration backup")
}

func TestForgetEditionAssociationSerializesWithLegacyStateMigration(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const (
		profileID = "legacy/concurrent-forget-profile"
		itemID    = "abs-concurrent-forget-item"
	)
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Concurrent legacy forget", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	legacyPath := service.legacyProfileStatePath(profileID, "")
	canonicalPath := service.profileSpecificStatePath(profileID, "")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0755))
	legacy := statepkg.NewState()
	legacy.UpdateBookWithUserBookID(itemID, 0.42, "IN_PROGRESS", "user-book")
	legacy.SetHasProgressSeconds(itemID)
	legacy.UpdateBookWithUserBookID(itemID+":edition-9", 0.42, "IN_PROGRESS", "user-book")
	require.NoError(t, legacy.SetAssociation(statepkg.Association{
		ABSItemID: itemID, HardcoverBookID: "book-9", HardcoverEditionID: "edition-9",
		ReadingFormat: "audiobook", Provenance: "audible_mapping",
	}))
	require.NoError(t, legacy.Save(legacyPath))

	entered := make(chan struct{})
	releaseMigration := make(chan struct{})
	migrationDone := make(chan error, 1)
	go func() {
		migrationDone <- service.withProfileStateFileLock(profileID, "", func(lockedStatePath string) error {
			close(entered)
			<-releaseMigration
			return service.migrateLegacyProfileStatePath(profileID, "", lockedStatePath)
		})
	}()
	<-entered // Migration owns the same canonical sidecar lock used by forget.

	_, err := service.ForgetEditionAssociation(profileID, itemID)
	require.ErrorIs(t, err, ErrProfileStateBusy)
	legacyBefore, err := os.ReadFile(legacyPath)
	require.NoError(t, err)
	_, err = os.Lstat(canonicalPath)
	require.True(t, os.IsNotExist(err), "a rejected forget must not create canonical state")

	close(releaseMigration)
	require.NoError(t, <-migrationDone)
	result, err := service.ForgetEditionAssociation(profileID, itemID)
	require.NoError(t, err)
	require.True(t, result.AssociationRemoved)
	require.Equal(t, "edition-9", result.PreviousResolution.HardcoverEditionID)

	updated, err := statepkg.LoadState(canonicalPath)
	require.NoError(t, err)
	_, exists := updated.GetAssociation(itemID)
	require.False(t, exists, "the later sync load must observe the forget instead of a stale migration snapshot")
	_, exists = updated.GetBookState(itemID)
	require.False(t, exists)
	_, exists = updated.GetBookState(itemID + ":edition-9")
	require.False(t, exists)
	_, err = os.Lstat(legacyPath + ".migrated")
	require.NoError(t, err)
	legacyAfter, err := os.ReadFile(legacyPath + ".migrated")
	require.NoError(t, err)
	require.Equal(t, legacyBefore, legacyAfter, "migration backup should retain the pre-forget source snapshot")
}

func TestUpdateProfileConfigSerializesWithForgetEditionAssociation(t *testing.T) {
	service, db := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const (
		profileID = "forget-config-serialization-profile"
		itemID    = "abs-forget-config-serialization-item"
		oldFile   = "old-state.json"
		newFile   = "new-state.json"
	)
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Forget config serialization", "http://audiobookshelf", "abs-token", "hc-token",
		database.SyncConfigData{StateFile: oldFile},
	))
	writeAssociation := func(configuredPath, editionID string) string {
		path := service.profileSpecificStatePath(profileID, configuredPath)
		state := statepkg.NewState()
		require.NoError(t, state.SetAssociation(statepkg.Association{
			ABSItemID: itemID, HardcoverBookID: "book-" + editionID, HardcoverEditionID: editionID,
			ReadingFormat: "audiobook", Provenance: "audible_mapping",
		}))
		require.NoError(t, state.Save(path))
		return path
	}
	oldStatePath := writeAssociation(oldFile, "old-edition")
	newStatePath := writeAssociation(newFile, "new-edition")

	updateReadEntered := make(chan struct{})
	releaseUpdateRead := make(chan struct{})
	var releaseUpdateOnce sync.Once
	releaseUpdate := func() { releaseUpdateOnce.Do(func() { close(releaseUpdateRead) }) }
	const updateReadCallback = "multiuser_test_block_profile_config_read_for_forget"
	var updateReadOnce sync.Once
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(updateReadCallback, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Name != "SyncProfileConfig" {
			return
		}
		updateReadOnce.Do(func() {
			close(updateReadEntered)
			<-releaseUpdateRead
		})
	}))
	t.Cleanup(func() {
		releaseUpdate()
		require.NoError(t, db.Callback().Query().Remove(updateReadCallback))
	})

	forgetReadEntered := make(chan struct{})
	var forgetReadOnce sync.Once
	const forgetReadCallback = "multiuser_test_observe_forget_profile_read"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(forgetReadCallback, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "SyncProfile" {
			forgetReadOnce.Do(func() { close(forgetReadEntered) })
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(forgetReadCallback)) })

	updateDone := make(chan error, 1)
	go func() {
		updateDone <- service.UpdateProfileConfig(profileID, "http://audiobookshelf", "", "", database.SyncConfigData{StateFile: newFile})
	}()
	select {
	case <-updateReadEntered: // The update owns its profile gate while paused in the repository read.
	case <-time.After(5 * time.Second):
		releaseUpdate()
		t.Fatal("profile configuration update did not reach its repository read")
	}

	forgetDone := make(chan struct {
		result *ForgetAssociationResult
		err    error
	}, 1)
	forgetStarted := make(chan struct{})
	go func() {
		close(forgetStarted)
		result, err := service.ForgetEditionAssociation(profileID, itemID)
		forgetDone <- struct {
			result *ForgetAssociationResult
			err    error
		}{result: result, err: err}
	}()
	<-forgetStarted
	select {
	case <-forgetReadEntered:
		releaseUpdate()
		t.Fatal("forget read the profile before the config update completed")
	case <-time.After(100 * time.Millisecond):
	}

	releaseUpdate()
	require.NoError(t, <-updateDone)
	<-forgetReadEntered
	forgot := <-forgetDone
	require.NoError(t, forgot.err)
	require.True(t, forgot.result.AssociationRemoved)
	require.Equal(t, "new-edition", forgot.result.PreviousResolution.HardcoverEditionID)

	oldState, err := statepkg.LoadState(oldStatePath)
	require.NoError(t, err)
	_, exists := oldState.GetAssociation(itemID)
	require.True(t, exists, "the update completed first, so forget should leave the old configured state file untouched")
	newState, err := statepkg.LoadState(newStatePath)
	require.NoError(t, err)
	_, exists = newState.GetAssociation(itemID)
	require.False(t, exists, "forget should clear the association from the newly configured state file")
}

func TestForgetEditionAssociationRejectsActiveSyncAndExternalStateLock(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const profileID = "forget-busy-profile"
	const itemID = "abs-forget-busy-item"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Forget busy", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	statePath := service.profileSpecificStatePath(profileID, "")
	stored := statepkg.NewState()
	require.NoError(t, stored.SetAssociation(statepkg.Association{
		ABSItemID: itemID, HardcoverBookID: "book-1", HardcoverEditionID: "edition-1",
		ReadingFormat: "ebook", Provenance: "isbn",
	}))
	require.NoError(t, stored.Save(statePath))
	before, err := os.ReadFile(statePath)
	require.NoError(t, err)

	installAcceptedTestRun(t, service, profileID, "forget-active-run", false)
	_, err = service.ForgetEditionAssociation(profileID, itemID)
	require.ErrorIs(t, err, ErrSyncAlreadyActive)
	service.syncMutex.Lock()
	delete(service.activeSyncs, profileID)
	delete(service.activeRuns, profileID)
	service.syncMutex.Unlock()

	fileLock, err := statepkg.AcquireFileLock(statePath)
	require.NoError(t, err)
	_, err = service.ForgetEditionAssociation(profileID, itemID)
	require.ErrorIs(t, err, ErrProfileStateBusy)
	require.NoError(t, fileLock.Close())

	after, err := os.ReadFile(statePath)
	require.NoError(t, err)
	require.Equal(t, before, after, "busy requests must leave persisted state unchanged")
}

func TestForgetEditionAssociationReturnsStorageErrorWithoutClaimingRemoval(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	const profileID = "forget-storage-error-profile"
	const itemID = "abs-forget-storage-error-item"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Forget storage error", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	statePath := service.profileSpecificStatePath(profileID, "")
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0755))
	const invalidState = `{"version":"unsupported"}`
	require.NoError(t, os.WriteFile(statePath, []byte(invalidState), 0600))

	result, err := service.ForgetEditionAssociation(profileID, itemID)
	require.Error(t, err)
	require.Nil(t, result)
	after, readErr := os.ReadFile(statePath)
	require.NoError(t, readErr)
	require.Equal(t, invalidState, string(after))
}

func acceptedTerminalStatus(profileID string, run activeSyncRun, phase string) *SyncProfileStatus {
	snapshot := newRunSnapshot(profileID, run, phase)
	snapshot.FinishedAt = run.startedAt.Add(time.Minute)
	return &SyncProfileStatus{
		ProfileID:       profileID,
		LastAttemptedAt: timeValue(run.startedAt),
		Snapshot:        &snapshot,
	}
}

func TestStartSyncWithAcceptedRunMatchesQueuedDurableAndStatusIdentity(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-requestStarted:
		default:
			close(requestStarted)
		}
		<-releaseRequest
	}))
	t.Cleanup(absServer.Close)

	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	const profileID = "profile-queued"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Queued profile", absServer.URL, "abs-token", "hc-token", database.SyncConfigData{},
	))

	accepted, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	require.NotEmpty(t, accepted.RunID)
	require.Equal(t, string(syncsvc.RunPhaseQueued), accepted.State)
	require.False(t, accepted.DryRun)
	report, err := service.repository.GetSyncRunReport(profileID, accepted.RunID)
	require.NoError(t, err)
	require.NotNil(t, report)
	require.Equal(t, database.SyncRunPhaseQueued, report.Phase)
	require.Equal(t, accepted.RunID, report.RunID)
	require.Equal(t, accepted.QueuedAt, *report.QueuedAt)
	require.Contains(t, report.SnapshotJSON, accepted.RunID)

	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, accepted.RunID, status.Snapshot.RunID)

	require.NoError(t, service.CancelSync(profileID))
	close(releaseRequest)
	waitForSyncs(service)
}

func TestStartSyncWithAcceptedRunRejectsAtomicAcceptanceFailure(t *testing.T) {
	service, db := newStatusLookupService(t)
	const profileID = "profile-accept-failure"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Accept failure", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))

	writeErr := errors.New("queued report write unavailable")
	const callbackName = "multiuser_test_fail_accepted_report_create"
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "SyncRunReport" {
			require.ErrorIs(t, tx.AddError(writeErr), writeErr)
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Create().Remove(callbackName)) })

	_, err := service.StartSyncWithAcceptedRun(profileID)
	require.ErrorIs(t, err, writeErr)
	require.False(t, isProfileSyncing(service, profileID))
	var reportCount int64
	require.NoError(t, db.Model(&database.SyncRunReport{}).
		Where("profile_id = ?", profileID).
		Count(&reportCount).Error)
	require.Zero(t, reportCount)
	state, stateErr := service.repository.GetSyncState(profileID)
	require.NoError(t, stateErr)
	require.Nil(t, state.LastAttemptedAt)
	require.Empty(t, state.LastAttemptedRunID)
}

func TestStartSyncReturnsTypedProfileAndActiveErrors(t *testing.T) {
	service, _ := newStatusLookupService(t)
	_, err := service.StartSyncWithAcceptedRun("missing-profile")
	require.ErrorIs(t, err, ErrProfileNotFound)

	const profileID = "profile-active"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Active profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	installAcceptedTestRun(t, service, profileID, "run-active", false)
	_, err = service.StartSyncWithAcceptedRun(profileID)
	require.ErrorIs(t, err, ErrSyncAlreadyActive)
}

func TestShutdownClosesAdmissionCancelsActiveRunsAndDrainsWorkers(t *testing.T) {
	requestStarted := make(chan struct{})
	var requestStartedOnce sync.Once
	absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/me" {
			http.NotFound(w, r)
			return
		}
		requestStartedOnce.Do(func() { close(requestStarted) })
		<-r.Context().Done()
	}))
	t.Cleanup(absServer.Close)

	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	const profileID = "profile-shutdown"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Shutdown profile", absServer.URL, "abs-token", "hc-token", database.SyncConfigData{},
	))

	_, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active sync request")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, service.Shutdown(shutdownCtx))
	require.False(t, isProfileSyncing(service, profileID))
	_, err = service.StartSyncWithAcceptedRun(profileID)
	require.ErrorIs(t, err, ErrServiceShuttingDown)
}

func TestShutdownDeadlineBoundsBlockedCancellationPersistence(t *testing.T) {
	service, db := newStatusLookupService(t)
	const profileID = "profile-shutdown-timeout"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Shutdown timeout", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	_ = installAcceptedTestRun(t, service, profileID, "run-shutdown-timeout", false)

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	const callbackName = "multiuser_test_block_shutdown_report"
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Name != "SyncRunReport" {
			return
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		require.NoError(t, db.Callback().Update().Remove(callbackName))
	})

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- service.Shutdown(shutdownCtx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for cancellation persistence")
	}
	select {
	case err := <-shutdownDone:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("shutdown exceeded its context deadline")
	}
	drainDone := make(chan error, 1)
	go func() { drainDone <- service.Shutdown(context.Background()) }()
	select {
	case err := <-drainDone:
		t.Fatalf("shutdown retry returned before cancellation drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-drainDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("shutdown retry did not drain cancellation")
	}
}

func TestStartSyncWithAcceptedRunKeepsIdentityWhenWorkerFinishesImmediately(t *testing.T) {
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

	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	const profileID = "profile-immediate"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Immediate profile", absServer.URL, "abs-token", "hc-token", database.SyncConfigData{},
	))

	accepted, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	waitForSyncs(service)

	report, err := service.repository.GetSyncRunReport(profileID, accepted.RunID)
	require.NoError(t, err)
	require.NotNil(t, report)
	require.Equal(t, accepted.RunID, report.RunID)
	require.Equal(t, accepted.QueuedAt, *report.QueuedAt)
	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, accepted.RunID, status.Snapshot.RunID)
	require.Equal(t, accepted.QueuedAt, status.Snapshot.QueuedAt)
}

func TestCanceledProfileWorkersRunInAcceptanceOrder(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	var requestOnce sync.Once
	var requestCount atomic.Int32
	absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			requestCount.Add(1)
			requestOnce.Do(func() { close(requestStarted) })
			<-releaseRequest
			_, _ = io.WriteString(w, `{}`)
		case "/api/libraries":
			_, _ = io.WriteString(w, `{"libraries":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		select {
		case <-releaseRequest:
		default:
			close(releaseRequest)
		}
		absServer.Close()
	})

	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	const profileID = "profile-gated-workers"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Gated workers", absServer.URL, "abs-token", "hc-token", database.SyncConfigData{},
	))

	// Reserve the first execution position with a worker that blocks before its
	// filesystem work. Cancellation must return while this worker is blocked.
	oldRun := installAcceptedTestRun(t, service, profileID, "run-old", false)
	gate := service.profileGate(profileID)
	gate.mu.Lock()
	oldTicket := gate.enqueueExecutionLocked()
	gate.mu.Unlock()
	oldEntered := make(chan struct{})
	oldRelease := make(chan struct{})
	oldDone := make(chan struct{})
	go func() {
		service.runSyncWorker(profileID, oldRun.runID, oldRun.generation, gate, oldTicket, func() {
			close(oldEntered)
			<-oldRelease
		})
		close(oldDone)
	}()
	select {
	case <-oldEntered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the old worker")
	}

	require.NoError(t, service.CancelSync(profileID))
	firstReplacement, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	require.NoError(t, service.CancelSync(profileID))
	secondReplacement, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)

	// Both replacements are queued behind the blocked old worker. The first
	// replacement was canceled while queued and must not enter Sync at all.
	select {
	case <-requestStarted:
		t.Fatal("replacement worker overtook the blocked old worker")
	default:
	}

	close(oldRelease)
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the non-stale replacement worker")
	}
	close(releaseRequest)
	waitForSyncs(service)
	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the old worker to exit")
	}

	require.Equal(t, int32(1), requestCount.Load(), "the queued canceled replacement must not initialize a sync client")
	firstReport, err := service.repository.GetSyncRunReport(profileID, firstReplacement.RunID)
	require.NoError(t, err)
	require.NotNil(t, firstReport)
	require.Equal(t, database.SyncRunPhaseCanceled, firstReport.Phase)
	secondReport, err := service.repository.GetSyncRunReport(profileID, secondReplacement.RunID)
	require.NoError(t, err)
	require.NotNil(t, secondReport)
}

func TestPublishFinalStatusRejectsCanceledRunBeforeDurableSuccess(t *testing.T) {
	service, _ := newStatusLookupService(t)
	profileID := "profile-a"
	require.NoError(t, service.repository.CreateProfile(profileID, "Profile A", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{}))
	run := installAcceptedTestRun(t, service, profileID, "run-a", false)

	// Make cancellation win the lifecycle decision before a worker that was
	// already returning a completed snapshot reaches final publication.
	require.NoError(t, service.CancelSync(profileID))
	require.False(t, service.publishFinalStatus(profileID, run.generation, acceptedTerminalStatus(profileID, run, string(syncsvc.RunPhaseCompleted))))
	require.False(t, service.publishFinalStatus(profileID, run.generation, acceptedTerminalStatus(profileID, run, string(syncsvc.RunPhaseFailed))))
	stored, err := service.repository.GetSyncRunReport(profileID, run.runID)
	require.NoError(t, err)
	require.Equal(t, database.SyncRunPhaseCanceled, stored.Phase)
	state, err := service.repository.GetSyncState(profileID)
	require.NoError(t, err)
	require.Nil(t, state.LastSuccessfulAt)
}

func TestCancelSyncRejectsTerminalServiceSnapshots(t *testing.T) {
	for _, test := range []struct {
		name          string
		librariesCode int
		wantPhase     syncsvc.RunPhase
	}{
		{name: "completed", librariesCode: http.StatusOK, wantPhase: syncsvc.RunPhaseCompleted},
		{name: "failed", librariesCode: http.StatusInternalServerError, wantPhase: syncsvc.RunPhaseFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, _ := newStatusLookupService(t)
			profileID := "profile-terminal-cancel-" + test.name
			require.NoError(t, service.repository.CreateProfile(profileID, "Profile", "http://unused", "abs-token", "hc-token", database.SyncConfigData{}))

			absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/me":
					_, _ = io.WriteString(w, `{}`)
				case "/api/libraries":
					if test.librariesCode != http.StatusOK {
						w.WriteHeader(test.librariesCode)
						return
					}
					_, _ = io.WriteString(w, `{"libraries":[]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(absServer.Close)

			dataDir := t.TempDir()
			cfg := config.DefaultConfig()
			cfg.Audiobookshelf.URL = absServer.URL
			cfg.Sync.StateFile = filepath.Join(dataDir, "state.json")
			cfg.Paths.CacheDir = filepath.Join(dataDir, "cache")
			cfg.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
			hcConfig := hardcover.DefaultClientConfig()
			hcConfig.BaseURL = "http://hardcover.invalid"
			liveService, err := syncsvc.NewServiceWithRunIdentity(
				newTestABSClient(t, absServer.URL, "abs-token"),
				hardcover.NewClientWithConfig(hcConfig, "hc-token", logger.Get()),
				cfg, "run-terminal-race", time.Now().UTC(),
			)
			require.NoError(t, err)

			queuedAt := time.Now().UTC()
			report := acceptTestSyncRun(t, service.repository, profileID, "run-terminal-race", false, queuedAt)
			run := activeSyncRun{generation: report.Generation, runID: report.RunID, startedAt: queuedAt, profileName: "Profile"}
			_, cancel := context.WithCancel(context.Background())
			service.syncMutex.Lock()
			service.activeSyncs[profileID] = cancel
			service.activeRuns[profileID] = run
			service.latestRuns[profileID] = run
			service.syncMutex.Unlock()
			require.True(t, service.registerSyncService(profileID, run.generation, liveService))
			t.Cleanup(func() {
				cancel()
				service.removeSyncService(profileID, run.generation, liveService)
				service.finishActiveRun(profileID, run.generation)
			})

			syncErr := liveService.Sync(context.Background())
			if test.wantPhase == syncsvc.RunPhaseCompleted {
				require.NoError(t, syncErr)
			} else {
				require.Error(t, syncErr)
			}
			require.Equal(t, string(test.wantPhase), liveService.GetSnapshotStatus().State)

			err = service.CancelSync(profileID)
			require.ErrorIs(t, err, ErrSyncAlreadyTerminal)
			require.True(t, isProfileSyncing(service, profileID))
			stored, getErr := service.repository.GetSyncRunReport(profileID, run.runID)
			require.NoError(t, getErr)
			require.Equal(t, database.SyncRunPhaseQueued, stored.Phase)
		})
	}
}

func TestPublishFinalStatusRejectsReplacedRunBeforeDurableSuccess(t *testing.T) {
	service, _ := newStatusLookupService(t)
	profileID := "profile-a"
	require.NoError(t, service.repository.CreateProfile(profileID, "Profile A", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{}))
	oldRun := installAcceptedTestRun(t, service, profileID, "run-old", false)
	installAcceptedTestRun(t, service, profileID, "run-new", false)

	require.False(t, service.publishFinalStatus(profileID, oldRun.generation, acceptedTerminalStatus(profileID, oldRun, string(syncsvc.RunPhaseCompleted))))
	oldReport, err := service.repository.GetSyncRunReport(profileID, oldRun.runID)
	require.NoError(t, err)
	require.Nil(t, oldReport)
	state, err := service.repository.GetSyncState(profileID)
	require.NoError(t, err)
	require.Nil(t, state.LastSuccessfulAt)
}

func TestDryRunTerminalStatusKeepsAttemptWithoutSuccess(t *testing.T) {
	service, _ := newStatusLookupService(t)
	profileID := "profile-dry"
	require.NoError(t, service.repository.CreateProfile(profileID, "Dry profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{}))
	run := installAcceptedTestRun(t, service, profileID, "run-dry", true)

	require.True(t, service.publishFinalStatus(profileID, run.generation, acceptedTerminalStatus(profileID, run, string(syncsvc.RunPhaseCompleted))))
	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.LastAttemptedAt)
	require.Nil(t, status.LastSuccessfulAt)
	state, err := service.repository.GetSyncState(profileID)
	require.NoError(t, err)
	require.Equal(t, run.runID, state.LastAttemptedRunID)
	require.Nil(t, state.LastSuccessfulAt)
}

func TestRestartRestoresNewestTerminalReport(t *testing.T) {
	service, _ := newStatusLookupService(t)
	profileID := "profile-restart"
	require.NoError(t, service.repository.CreateProfile(profileID, "Restart profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{}))
	first := installAcceptedTestRun(t, service, profileID, "run-first", false)
	require.True(t, service.publishFinalStatus(profileID, first.generation, acceptedTerminalStatus(profileID, first, string(syncsvc.RunPhaseCompleted))))
	second := installAcceptedTestRun(t, service, profileID, "run-second", false)
	secondStatus := acceptedTerminalStatus(profileID, second, string(syncsvc.RunPhaseCanceled))
	require.True(t, service.publishFinalStatus(profileID, second.generation, secondStatus))

	restarted := NewMultiUserService(service.repository, config.DefaultConfig(), logger.Get())
	status := profileStatusForTest(t, restarted, profileID)
	require.NotNil(t, status)
	require.Equal(t, second.runID, status.Snapshot.RunID)
	require.Equal(t, string(syncsvc.RunPhaseCanceled), status.Snapshot.State)
}

func TestRestartRestoresNormalSyncFailureRunError(t *testing.T) {
	absServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case "/api/libraries":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(absServer.Close)

	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	const profileID = "profile-normal-failure"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Normal failure", absServer.URL, "abs-token", "hc-token", database.SyncConfigData{},
	))

	accepted, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	waitForSyncs(service)

	requireFailedRunRestoration(t, service, profileID, accepted.RunID)
}

func TestRestartRestoresPreServiceSetupFailureRunError(t *testing.T) {
	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	const profileID = "setup/failure"
	const stateFile = "state.json"
	legacyPath := service.legacyProfileStatePath(profileID, stateFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0755))
	require.NoError(t, os.WriteFile(legacyPath, []byte(`{not valid JSON`), 0600))
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Setup failure", "http://audiobookshelf.invalid", "abs-token", "hc-token",
		database.SyncConfigData{StateFile: stateFile},
	))

	accepted, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	waitForSyncs(service)

	requireFailedRunRestoration(t, service, profileID, accepted.RunID)
}

func requireFailedRunRestoration(t *testing.T, service *MultiUserService, profileID, runID string) {
	t.Helper()
	report, err := service.repository.GetSyncRunReport(profileID, runID)
	require.NoError(t, err)
	require.NotNil(t, report)
	require.Equal(t, database.SyncRunPhaseFailed, report.Phase)
	require.NotEmpty(t, report.RunError)

	snapshot, err := service.GetSyncRunSnapshot(profileID, runID)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, report.RunError, snapshot.RunError)

	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, report.RunError, status.Snapshot.RunError)

	restarted := NewMultiUserService(service.repository, config.DefaultConfig(), logger.Get())
	restored, err := restarted.GetSyncRunSnapshot(profileID, runID)
	require.NoError(t, err)
	require.NotNil(t, restored)
	require.Equal(t, report.RunError, restored.RunError)
}

func TestRestartRestoresNewestTerminalWhenQueuedReportFollowsTenTerminals(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-terminal-history"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Terminal history", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	queuedAt := time.Date(2026, time.September, 16, 12, 0, 0, 0, time.UTC)
	for generation := 1; generation <= 10; generation++ {
		runID := fmt.Sprintf("terminal-%d", generation)
		report := acceptTestSyncRun(t, service.repository, profileID, runID, false, queuedAt.Add(time.Duration(generation)*time.Minute))
		report.Phase = database.SyncRunPhaseCompleted
		report.FinishedAt = timePtrForMultiuserTest(queuedAt.Add(time.Duration(generation) * time.Minute))
		report.SnapshotJSON = database.SyncSnapshotJSON(fmt.Sprintf(`{"run_id":%q,"state":"completed"}`, runID))
		require.NoError(t, service.repository.UpsertSyncRunReportContext(context.Background(), report))
	}
	_, err := service.repository.AcceptSyncRun(&database.SyncRunReport{
		ProfileID: profileID, RunID: "queued-after-history", Phase: database.SyncRunPhaseQueued,
		QueuedAt: timePtrForMultiuserTest(queuedAt.Add(11 * time.Minute)), SnapshotJSON: `{"state":"queued"}`,
	})
	require.NoError(t, err)
	oldest, err := service.repository.GetSyncRunReport(profileID, "terminal-1")
	require.NoError(t, err)
	require.NotNil(t, oldest)

	restarted := NewMultiUserService(service.repository, config.DefaultConfig(), logger.Get())
	status := profileStatusForTest(t, restarted, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, "terminal-10", status.Snapshot.RunID)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), status.Snapshot.State)
}

func TestRestartRestoresTerminalWhenQueuedReportsExceedLookupLimit(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-terminal-before-queued"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Terminal before queued", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	queuedAt := time.Date(2026, time.September, 16, 12, 0, 0, 0, time.UTC)
	terminal := acceptTestSyncRun(t, service.repository, profileID, "terminal-retained", false, queuedAt)
	terminal.Phase = database.SyncRunPhaseCompleted
	terminal.FinishedAt = timePtrForMultiuserTest(queuedAt.Add(time.Minute))
	terminal.SnapshotJSON = `{"state":"completed"}`
	require.NoError(t, service.repository.UpsertSyncRunReportContext(context.Background(), terminal))

	for generation := 1; generation <= 10; generation++ {
		acceptTestSyncRun(t, service.repository, profileID, fmt.Sprintf("queued-%d", generation), false,
			queuedAt.Add(time.Duration(generation+1)*time.Minute))
	}

	restarted := NewMultiUserService(service.repository, config.DefaultConfig(), logger.Get())
	status := profileStatusForTest(t, restarted, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, "terminal-retained", status.Snapshot.RunID)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), status.Snapshot.State)
}

func TestAggregateStatusRestoresTerminalScalarsWithoutDetails(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "profile-aggregate-restart"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Aggregate restart", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	queuedAt := time.Date(2026, time.September, 16, 12, 0, 0, 0, time.UTC)
	report := acceptTestSyncRun(t, service.repository, profileID, "run-aggregate", false, queuedAt)
	report.Phase = database.SyncRunPhaseCompleted
	report.FinishedAt = timePtrForMultiuserTest(queuedAt.Add(time.Minute))
	report.SnapshotJSON = `{"books_total":12,"processed_so_far":7,"processed_count":7,"unattempted_count":5,"outcome_counts":{"synced":5},"total_books_processed":99,"books_synced":99,"books_not_found":[],"mismatches":[],"last_sync_summary":{"books_synced":99},"book_outcomes":[{"book_id":"book-1"}],"attention_records":[{"book_id":"book-1"}]}`
	require.NoError(t, service.repository.UpsertSyncRunReportContext(context.Background(), report))

	restarted := NewMultiUserService(service.repository, config.DefaultConfig(), logger.Get())
	for poll := 0; poll < 2; poll++ {
		statuses, err := restarted.GetAllProfileStatuses()
		require.NoError(t, err)
		require.Len(t, statuses, 1)
		status := statuses[0]
		require.NotNil(t, status.Snapshot)
		require.Equal(t, "run-aggregate", status.Snapshot.RunID)
		require.Equal(t, string(syncsvc.RunPhaseCompleted), status.Snapshot.State)
		require.Equal(t, int32(5), status.Snapshot.UnattemptedCount)
		require.Equal(t, int32(12), status.Snapshot.BooksTotal)
		require.Equal(t, int32(7), status.Snapshot.ProcessedSoFar)
		require.Equal(t, int32(5), status.Snapshot.OutcomeCounts.Synced)
		require.Empty(t, status.Snapshot.BookOutcomes)
	}
}

func TestPublishFinalStatusSurfacesTerminalPersistenceFailure(t *testing.T) {
	service, db := newStatusLookupService(t)
	profileID := "profile-persist-failure"
	require.NoError(t, service.repository.CreateProfile(profileID, "Failure profile", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{}))
	run := installAcceptedTestRun(t, service, profileID, "run-failure", false)

	const callbackName = "multiuser_test_fail_terminal_report_update"
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "SyncRunReport" {
			require.Error(t, tx.AddError(errors.New("terminal persistence unavailable")))
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove(callbackName)) })

	require.False(t, service.publishFinalStatus(profileID, run.generation, acceptedTerminalStatus(profileID, run, string(syncsvc.RunPhaseCompleted))))
	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, string(syncsvc.RunPhaseFailed), status.Snapshot.State)
	require.Contains(t, status.Snapshot.RunError, "failed to persist sync report")
}

func TestCancelSyncReturnsPersistenceFailureAfterPublishingCanceledRunError(t *testing.T) {
	service, db := newStatusLookupService(t)
	const profileID = "profile-cancel-persist-failure"
	require.NoError(t, service.repository.CreateProfile(
		profileID, "Cancel persistence failure", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	run := installAcceptedTestRun(t, service, profileID, "run-cancel-persist-failure", false)

	writeErr := errors.New("canceled report persistence unavailable")
	const callbackName = "multiuser_test_fail_canceled_report_update"
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "SyncRunReport" {
			require.ErrorIs(t, tx.AddError(writeErr), writeErr)
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove(callbackName)) })

	err := service.CancelSync(profileID)
	require.ErrorIs(t, err, writeErr)
	require.False(t, isProfileSyncing(service, profileID))

	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.NotNil(t, status.Snapshot)
	require.Equal(t, run.runID, status.Snapshot.RunID)
	require.Equal(t, string(syncsvc.RunPhaseFailed), status.Snapshot.State)
	require.Contains(t, status.Snapshot.RunError, "failed to persist canceled sync report")
}

func TestBlockedProfilePersistenceDoesNotBlockOtherProfileStatus(t *testing.T) {
	service, db := newStatusLookupService(t)
	for _, profileID := range []string{"profile-a", "profile-b"} {
		require.NoError(t, service.repository.CreateProfile(profileID, profileID, "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{}))
	}
	runA := installAcceptedTestRun(t, service, "profile-a", "run-a", false)
	_ = installAcceptedTestRun(t, service, "profile-b", "run-b", false)
	lastSync := runA.startedAt.Add(-time.Minute)
	service.updateProfileStatus("profile-b", &SyncProfileStatus{
		ProfileID: "profile-b", ProfileName: "profile-b",
		LastAttemptedAt: &lastSync, LastSuccessfulAt: &lastSync,
	})

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	const callbackName = "multiuser_test_block_profile_a_report"
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Name != "SyncRunReport" {
			return
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		require.NoError(t, db.Callback().Update().Remove(callbackName))
	})

	persistDone := make(chan bool, 1)
	go func() {
		persistDone <- service.publishFinalStatus("profile-a", runA.generation, acceptedTerminalStatus("profile-a", runA, string(syncsvc.RunPhaseCompleted)))
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for profile A persistence")
	}
	progressDone := make(chan struct{})
	advanced := lastSync.Add(time.Second)
	go func() {
		service.updateProfileStatus("profile-b", &SyncProfileStatus{
			ProfileID: "profile-b", ProfileName: "profile-b",
			LastAttemptedAt: &advanced, LastSuccessfulAt: &lastSync,
		})
		close(progressDone)
	}()
	select {
	case <-progressDone:
	case <-time.After(time.Second):
		t.Fatal("profile B progress update blocked behind profile A persistence")
	}
	statusDone := make(chan *SyncProfileStatus, 1)
	go func() { statusDone <- cachedProfileStatusForTest(service, "profile-b") }()
	select {
	case status := <-statusDone:
		require.NotNil(t, status)
		require.Equal(t, "profile-b", status.ProfileID)
		require.Equal(t, advanced, *status.LastAttemptedAt)
	case <-time.After(time.Second):
		t.Fatal("profile B status blocked behind profile A persistence")
	}
	releaseOnce.Do(func() { close(release) })
	require.True(t, <-persistDone)
}

func TestCreateProfileValidatesComposedStateFilenameLength(t *testing.T) {
	for _, test := range []struct {
		name           string
		profileID      string
		configuredPath string
		wantError      bool
	}{
		{name: "default 255 bytes", profileID: strings.Repeat("d", 244)},
		{name: "default 256 bytes", profileID: strings.Repeat("d", 245), wantError: true},
		{name: "custom 255 bytes", profileID: "id", configuredPath: strings.Repeat("c", 252) + ".json"},
		{name: "custom 256 bytes", profileID: "id", configuredPath: strings.Repeat("c", 253) + ".json", wantError: true},
		{name: "parent component 255 bytes", profileID: "id", configuredPath: filepath.Join(strings.Repeat("p", 255), "state.json")},
		{name: "parent component 256 bytes", profileID: "id", configuredPath: filepath.Join(strings.Repeat("p", 256), "state.json"), wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, _ := newStatusLookupService(t)
			service.globalConfig.Paths.DataDir = t.TempDir()
			err := service.CreateProfile(
				test.profileID,
				"Profile",
				"http://audiobookshelf",
				"abs-token",
				"hc-token",
				database.SyncConfigData{StateFile: test.configuredPath},
			)
			if test.wantError {
				require.ErrorIs(t, err, ErrProfileStateFileNameTooLong)
				profile, getErr := service.GetProfile(test.profileID)
				require.NoError(t, getErr)
				require.Nil(t, profile)
				return
			}
			require.NoError(t, err)
			profile, getErr := service.GetProfile(test.profileID)
			require.NoError(t, getErr)
			require.NotNil(t, profile)
		})
	}
}

func TestCreateProfileAtMaximumStateFilenameCanAcquireLock(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	profileID := strings.Repeat("d", 244)

	require.NoError(t, service.CreateProfile(
		profileID,
		"Profile",
		"http://audiobookshelf",
		"abs-token",
		"hc-token",
		database.SyncConfigData{},
	))
	profile, err := service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)

	statePath := service.profileSpecificStatePath(profileID, profile.SyncConfig.StateFile)
	require.Len(t, []byte(filepath.Base(statePath)), maxStateFileComponentBytes)
	fileLock, err := statepkg.AcquireFileLock(statePath)
	require.NoError(t, err)
	require.NoError(t, fileLock.Close())
}

func TestProfileAudnexusRegionNormalizationAndPersistence(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "audnexus-region-profile"

	require.NoError(t, service.CreateProfile(
		profileID,
		"Profile",
		"http://audiobookshelf",
		"abs-token",
		"hc-token",
		database.SyncConfigData{
			Incremental:        true,
			SyncWantToRead:     true,
			ProcessUnreadBooks: true,
			SyncOwned:          true,
			IncludeEbooks:      true,
			DryRun:             true,
			AudnexusRegion:     " JP ",
		},
	))
	profile, err := service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.Equal(t, "jp", profile.SyncConfig.AudnexusRegion)

	var clearRegionRequest struct {
		SyncConfig database.SyncConfigData `json:"sync_config"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{"sync_config":{"audnexus_region":""}}`), &clearRegionRequest))
	require.False(t, clearRegionRequest.SyncConfig.IsEmpty(), "an explicitly empty region is an update")
	require.NoError(t, service.UpdateProfileConfig(
		profileID,
		profile.AudiobookshelfURL,
		profile.AudiobookshelfToken,
		profile.HardcoverToken,
		clearRegionRequest.SyncConfig,
	))
	profile, err = service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.Empty(t, profile.SyncConfig.AudnexusRegion)
	require.True(t, profile.SyncConfig.Incremental)
	require.True(t, profile.SyncConfig.SyncWantToRead)
	require.True(t, profile.SyncConfig.ProcessUnreadBooks)
	require.True(t, profile.SyncConfig.SyncOwned)
	require.True(t, profile.SyncConfig.IncludeEbooks)
	require.True(t, profile.SyncConfig.DryRun)
	profileConfig := service.createProfileSpecificConfig(profile)
	require.Empty(t, profileConfig.Audiobookshelf.AudnexusRegion, "runtime should use the default US preference")

	require.NoError(t, service.UpdateProfileConfig(
		profileID,
		profile.AudiobookshelfURL,
		profile.AudiobookshelfToken,
		profile.HardcoverToken,
		database.SyncConfigData{AudnexusRegion: "mx"},
	))
	profile, err = service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.Equal(t, "us", profile.SyncConfig.AudnexusRegion)

	// Existing stored values also pass through the same validation at runtime.
	legacyProfile := &database.ProfileWithTokens{
		Profile:    database.SyncProfile{ID: "legacy-region-profile"},
		SyncConfig: database.SyncConfigData{AudnexusRegion: "ES"},
	}
	profileConfig = service.createProfileSpecificConfig(legacyProfile)
	require.Equal(t, "es", profileConfig.Audiobookshelf.AudnexusRegion)
	legacyProfile.SyncConfig.AudnexusRegion = "mx"
	profileConfig = service.createProfileSpecificConfig(legacyProfile)
	require.Equal(t, "us", profileConfig.Audiobookshelf.AudnexusRegion)
}

func TestProfileConfigAudnexusRegionFallsBackToGlobalConfig(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Audiobookshelf.AudnexusRegion = "fr"

	profile := &database.ProfileWithTokens{
		Profile:    database.SyncProfile{ID: "fallback-region-profile"},
		SyncConfig: database.SyncConfigData{},
	}
	profileConfig := service.createProfileSpecificConfig(profile)
	require.Equal(t, "fr", profileConfig.Audiobookshelf.AudnexusRegion,
		"an empty profile region should fall back to the legacy global setting")

	profile.SyncConfig.AudnexusRegion = "ca"
	profileConfig = service.createProfileSpecificConfig(profile)
	require.Equal(t, "ca", profileConfig.Audiobookshelf.AudnexusRegion,
		"a profile's own region preference should win over the global fallback")
}

func TestProfileConfigIgnoresLegacySyncInterval(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Sync.SyncInterval = 2 * time.Hour

	profile := &database.ProfileWithTokens{
		Profile:    database.SyncProfile{ID: "legacy-interval-profile"},
		SyncConfig: database.SyncConfigData{SyncInterval: "6h"},
	}
	require.Equal(t, 2*time.Hour, service.createProfileSpecificConfig(profile).Sync.SyncInterval)
}

func TestProfileOwnershipRecheckDaysDefaultZeroAndValidation(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const legacyID = "ownership-recheck-legacy"
	require.NoError(t, service.CreateProfile(
		legacyID, "Legacy", "http://audiobookshelf", "abs-token", "hc-token", database.SyncConfigData{},
	))
	legacy, err := service.GetProfile(legacyID)
	require.NoError(t, err)
	require.NotNil(t, legacy)
	require.Nil(t, legacy.SyncConfig.OwnershipRecheckDays, "legacy profiles keep the field omitted")
	require.Equal(t, config.DefaultOwnershipRecheckDays,
		service.createProfileSpecificConfig(legacy).Sync.OwnershipRecheckDays)

	var explicitZeroRequest struct {
		SyncConfig database.SyncConfigData `json:"sync_config"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{"sync_config":{"ownership_recheck_days":0}}`), &explicitZeroRequest))
	require.NoError(t, service.UpdateProfileConfig(
		legacyID, legacy.AudiobookshelfURL, legacy.AudiobookshelfToken, legacy.HardcoverToken,
		explicitZeroRequest.SyncConfig,
	))
	legacy, err = service.GetProfile(legacyID)
	require.NoError(t, err)
	require.NotNil(t, legacy.SyncConfig.OwnershipRecheckDays)
	require.Equal(t, 0, *legacy.SyncConfig.OwnershipRecheckDays)
	require.Zero(t, service.createProfileSpecificConfig(legacy).Sync.OwnershipRecheckDays)

	// Omitting this option on a later partial update preserves the explicit zero.
	require.NoError(t, service.UpdateProfileConfig(
		legacyID, legacy.AudiobookshelfURL, legacy.AudiobookshelfToken, legacy.HardcoverToken,
		database.SyncConfigData{},
	))
	legacy, err = service.GetProfile(legacyID)
	require.NoError(t, err)
	require.NotNil(t, legacy.SyncConfig.OwnershipRecheckDays)
	require.Zero(t, *legacy.SyncConfig.OwnershipRecheckDays)

	invalidDays := config.MaxOwnershipRecheckDays + 1
	const invalidID = "ownership-recheck-invalid"
	require.NoError(t, service.CreateProfile(
		invalidID, "Invalid", "http://audiobookshelf", "abs-token", "hc-token",
		database.SyncConfigData{OwnershipRecheckDays: &invalidDays},
	))
	invalid, err := service.GetProfile(invalidID)
	require.NoError(t, err)
	require.NotNil(t, invalid.SyncConfig.OwnershipRecheckDays)
	require.Equal(t, config.DefaultOwnershipRecheckDays, *invalid.SyncConfig.OwnershipRecheckDays)
	require.Equal(t, config.DefaultOwnershipRecheckDays,
		service.createProfileSpecificConfig(invalid).Sync.OwnershipRecheckDays)
}

func TestStartSyncRejectsStoredStateFileWithOverlongComponent(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	profileID := "stored-overlong-component"
	require.NoError(t, service.repository.CreateProfile(
		profileID,
		"Stored overlong profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hc-token",
		database.SyncConfigData{StateFile: filepath.Join(strings.Repeat("p", 256), "state.json")},
	))

	_, err := service.StartSyncWithAcceptedRun(profileID)
	require.ErrorIs(t, err, ErrProfileStateFileNameTooLong)
	require.False(t, isProfileSyncing(service, profileID))
}

func TestProfileStateFileValidationRejectsAbsoluteAndEscapingPaths(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()

	for _, test := range []struct {
		name string
		path string
	}{
		{name: "absolute", path: filepath.Join(service.globalConfig.Paths.DataDir, "outside.json")},
		{name: "parent", path: "../outside.json"},
		{name: "nested parent", path: filepath.Join("nested", "..", "..", "outside.json")},
		{name: "current directory", path: "."},
		{name: "collapsing relative", path: "safe/.."},
		{name: "NUL byte", path: "state\x00.json"},
	} {
		t.Run("create "+test.name, func(t *testing.T) {
			profileID := "unsafe-create-" + strings.ReplaceAll(test.name, " ", "-")
			err := service.CreateProfile(
				profileID,
				"Profile",
				"http://audiobookshelf",
				"abs-token",
				"hc-token",
				database.SyncConfigData{StateFile: test.path},
			)
			require.Error(t, err)
			profile, getErr := service.GetProfile(profileID)
			require.NoError(t, getErr)
			require.Nil(t, profile, "rejected state paths must not create a profile")
		})
	}

	profileID := "unsafe-update"
	const originalURL = "http://original.invalid"
	require.NoError(t, service.CreateProfile(
		profileID,
		"Profile",
		originalURL,
		"abs-token",
		"hc-token",
		database.SyncConfigData{StateFile: "safe/state.json"},
	))
	err := service.UpdateProfileConfig(
		profileID,
		"http://should-not-persist.invalid",
		"",
		"",
		database.SyncConfigData{StateFile: "../../outside.json"},
	)
	require.Error(t, err)
	profile, getErr := service.GetProfile(profileID)
	require.NoError(t, getErr)
	require.NotNil(t, profile)
	require.Equal(t, originalURL, profile.AudiobookshelfURL)
	require.Equal(t, "safe/state.json", profile.SyncConfig.StateFile)
	require.Equal(t, "abs-token", profile.AudiobookshelfToken)
	require.Equal(t, "hc-token", profile.HardcoverToken)
}

func TestProfileStateFileAcceptsSafeRelativePathsUnderDataDir(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()

	for _, configuredPath := range []string{"state.json", filepath.Join("nested", "state.json")} {
		t.Run(configuredPath, func(t *testing.T) {
			profileID := "safe-" + strings.ReplaceAll(configuredPath, string(filepath.Separator), "-")
			require.NoError(t, service.CreateProfile(
				profileID,
				"Profile",
				"http://audiobookshelf",
				"abs-token",
				"hc-token",
				database.SyncConfigData{StateFile: configuredPath},
			))
			profile, err := service.GetProfile(profileID)
			require.NoError(t, err)
			require.NotNil(t, profile)
			require.Equal(t, configuredPath, profile.SyncConfig.StateFile)
		})
	}
}

func TestMigratedAbsoluteStateFileRemainsUsableForLegacyProfile(t *testing.T) {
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

	for _, profileID := range []string{"legacy/profile", "legacy/../../escape"} {
		t.Run(profileID, func(t *testing.T) {
			service, _ := newStatusLookupService(t)
			dataDir := t.TempDir()
			service.globalConfig.Paths.DataDir = dataDir
			service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
			service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")

			migratedStatePath := filepath.Join(dataDir, "migrated.json")
			require.NoError(t, service.repository.CreateProfile(
				profileID,
				"Migrated profile",
				absServer.URL,
				"abs-token",
				"hc-token",
				database.SyncConfigData{StateFile: migratedStatePath},
			))
			_, err := service.StartSyncWithAcceptedRun(profileID)
			require.NoError(t, err)
			waitForSyncs(service)

			status := profileStatusForTest(t, service, profileID)
			require.NotNil(t, status)
			require.NotNil(t, status.Snapshot)
			require.Equal(t, "completed", status.Snapshot.State)
			require.FileExists(t, filepath.Join(dataDir, "migrated."+url.PathEscape(profileID)))
		})
	}
}

func TestStartSyncRejectsStoredStateFileOutsideDataDir(t *testing.T) {
	for _, test := range []struct {
		name string
		path func(dataDir, outsideDir string) string
	}{
		{
			name: "relative traversal",
			path: func(_, outsideDir string) string {
				return filepath.Join("..", filepath.Base(outsideDir), "state.json")
			},
		},
		{
			name: "absolute outside",
			path: func(_, outsideDir string) string {
				return filepath.Join(outsideDir, "state.json")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, _ := newStatusLookupService(t)
			rootDir := t.TempDir()
			dataDir := filepath.Join(rootDir, "data")
			outsideDir := filepath.Join(rootDir, "outside")
			service.globalConfig.Paths.DataDir = dataDir
			configuredPath := test.path(dataDir, outsideDir)
			profileID := "stored/profile"

			legacyPath := service.legacyProfileStatePath(profileID, configuredPath)
			legacyState := statepkg.NewState()
			legacyState.UpdateBook("preserved-book", 0.5, "IN_PROGRESS")
			require.NoError(t, legacyState.Save(legacyPath))
			canonicalPath := service.profileSpecificStatePath(profileID, configuredPath)
			require.NotEqual(t, legacyPath, canonicalPath)

			require.NoError(t, service.repository.CreateProfile(
				profileID,
				"Stored unsafe profile",
				"http://audiobookshelf.invalid",
				"abs-token",
				"hc-token",
				database.SyncConfigData{StateFile: configuredPath},
			))

			_, err := service.StartSyncWithAcceptedRun(profileID)
			require.ErrorIs(t, err, ErrProfileStateFilePathNotAllowed)
			require.False(t, isProfileSyncing(service, profileID))
			require.FileExists(t, legacyPath)
			require.NoFileExists(t, legacyPath+".migrated")
			require.NoFileExists(t, canonicalPath)
		})
	}
}

func TestStartSyncRejectsStoredStateFileThroughExternalSymlink(t *testing.T) {
	service, _ := newStatusLookupService(t)
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "data")
	outsideDir := filepath.Join(rootDir, "outside")
	service.globalConfig.Paths.DataDir = dataDir
	require.NoError(t, os.MkdirAll(dataDir, 0755))
	require.NoError(t, os.MkdirAll(outsideDir, 0755))
	if err := os.Symlink(outsideDir, filepath.Join(dataDir, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	profileID := "stored/symlink"
	configuredPath := filepath.Join("escape", "state.json")
	canonicalPath := service.profileSpecificStatePath(profileID, configuredPath)
	legacyPath := service.legacyProfileStatePath(profileID, configuredPath)
	require.NoError(t, service.repository.CreateProfile(
		profileID,
		"Stored symlink profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hc-token",
		database.SyncConfigData{StateFile: configuredPath},
	))

	_, err := service.StartSyncWithAcceptedRun(profileID)
	require.ErrorIs(t, err, ErrProfileStateFilePathNotAllowed)
	require.False(t, isProfileSyncing(service, profileID))
	require.NoFileExists(t, canonicalPath)
	require.NoFileExists(t, legacyPath)
	require.NoFileExists(t, legacyPath+".migrated")
	require.NoFileExists(t, filepath.Join(outsideDir, "state."+encodeProfileID(profileID)))
	require.NoFileExists(t, filepath.Join(outsideDir, "state."+profileID))
}

func TestStartSyncRejectsDefaultStateFileSymlinksOutsideDataDir(t *testing.T) {
	for _, test := range []struct {
		name           string
		existingTarget bool
	}{
		{name: "existing outside target", existingTarget: true},
		{name: "dangling outside target"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, _ := newStatusLookupService(t)
			rootDir := t.TempDir()
			dataDir := filepath.Join(rootDir, "data")
			outsideDir := filepath.Join(rootDir, "outside")
			service.globalConfig.Paths.DataDir = dataDir
			require.NoError(t, os.MkdirAll(dataDir, 0755))
			require.NoError(t, os.MkdirAll(outsideDir, 0755))

			profileID := "default-symlink-" + strings.ReplaceAll(test.name, " ", "-")
			canonicalPath := service.profileSpecificStatePath(profileID, "")
			outsideTarget := filepath.Join(outsideDir, "state.json")
			if test.existingTarget {
				require.NoError(t, statepkg.NewState().Save(outsideTarget))
			}
			if err := os.Symlink(outsideTarget, canonicalPath); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			require.NoError(t, service.repository.CreateProfile(
				profileID,
				"Default symlink profile",
				"http://audiobookshelf.invalid",
				"abs-token",
				"hc-token",
				database.SyncConfigData{},
			))

			var before []byte
			if test.existingTarget {
				before, _ = os.ReadFile(outsideTarget)
			}
			_, err := service.StartSyncWithAcceptedRun(profileID)
			require.ErrorIs(t, err, ErrProfileStateFilePathNotAllowed)
			require.False(t, isProfileSyncing(service, profileID))
			if test.existingTarget {
				after, readErr := os.ReadFile(outsideTarget)
				require.NoError(t, readErr)
				require.Equal(t, before, after)
			} else {
				require.NoFileExists(t, outsideTarget)
			}
		})
	}
}

func TestStartSyncAcceptsDefaultStateFileSymlinkInsideDataDir(t *testing.T) {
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

	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	insideDir := filepath.Join(dataDir, "inside")
	service.globalConfig.Paths.DataDir = dataDir
	service.globalConfig.Paths.CacheDir = filepath.Join(dataDir, "cache")
	service.globalConfig.Paths.MismatchOutputDir = filepath.Join(dataDir, "mismatches")
	require.NoError(t, os.MkdirAll(insideDir, 0755))

	profileID := "default-inside-symlink"
	canonicalPath := service.profileSpecificStatePath(profileID, "")
	insideTarget := filepath.Join(insideDir, "state.json")
	require.NoError(t, statepkg.NewState().Save(insideTarget))
	if err := os.Symlink(insideTarget, canonicalPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, service.repository.CreateProfile(
		profileID,
		"Default inside symlink profile",
		absServer.URL,
		"abs-token",
		"hc-token",
		database.SyncConfigData{},
	))

	_, err := service.StartSyncWithAcceptedRun(profileID)
	require.NoError(t, err)
	waitForSyncs(service)
	status := profileStatusForTest(t, service, profileID)
	require.NotNil(t, status)
	require.Equal(t, string(syncsvc.RunPhaseCompleted), status.Snapshot.State)
	require.FileExists(t, insideTarget)
	info, err := os.Lstat(canonicalPath)
	require.NoError(t, err)
	require.NotEqual(t, os.FileMode(0), info.Mode()&os.ModeSymlink)
}

func TestCreateProfileAcceptsStateFileThroughInternalSymlink(t *testing.T) {
	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	insideDir := filepath.Join(dataDir, "inside")
	service.globalConfig.Paths.DataDir = dataDir
	require.NoError(t, os.MkdirAll(insideDir, 0755))
	if err := os.Symlink(insideDir, filepath.Join(dataDir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	configuredPath := filepath.Join("link", "state.json")
	require.NoError(t, service.CreateProfile(
		"inside-link",
		"Inside symlink profile",
		"http://audiobookshelf.invalid",
		"abs-token",
		"hc-token",
		database.SyncConfigData{StateFile: configuredPath},
	))
	profile, err := service.GetProfile("inside-link")
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.Equal(t, configuredPath, profile.SyncConfig.StateFile)
}

func TestMigratesLegacyRawProfileStatePath(t *testing.T) {
	service, _ := newStatusLookupService(t)
	dataDir := t.TempDir()
	service.globalConfig.Paths.DataDir = dataDir

	for _, profileID := range []string{"legacy profile", "legacy/profile"} {
		t.Run(profileID, func(t *testing.T) {
			configuredPath := "state.json"
			legacyPath := service.legacyProfileStatePath(profileID, configuredPath)
			canonicalPath := service.profileSpecificStatePath(profileID, configuredPath)
			legacyState := statepkg.NewState()
			legacyState.UpdateBook("preserved-book", 0.5, "IN_PROGRESS")
			require.NoError(t, legacyState.Save(legacyPath))

			require.NoError(t, service.migrateLegacyProfileStatePath(profileID, configuredPath, canonicalPath))

			migrated, err := statepkg.LoadState(canonicalPath)
			require.NoError(t, err)
			book, exists := migrated.GetBookState("preserved-book")
			require.True(t, exists)
			require.Equal(t, 0.5, book.LastProgress)
			require.NoFileExists(t, legacyPath)
			require.FileExists(t, legacyPath+".migrated")
		})
	}
}

func TestLegacyProfileStateMigrationSkipsUnsafeOrIneligibleCandidates(t *testing.T) {
	t.Run("dot segments cannot alias another legacy profile", func(t *testing.T) {
		service, _ := newStatusLookupService(t)
		dataDir := t.TempDir()
		service.globalConfig.Paths.DataDir = dataDir

		victimID := "sync_state.victim"
		victimPath := service.legacyProfileStatePath(victimID, "state.json")
		victimState := statepkg.NewState()
		victimState.UpdateBook("victim-book", 0.8, "IN_PROGRESS")
		require.NoError(t, victimState.Save(victimPath))

		attackerID := "foo/../sync_state.victim"
		attackerCanonicalPath := service.profileSpecificStatePath(attackerID, "state.json")
		require.NoError(t, service.migrateLegacyProfileStatePath(attackerID, "state.json", attackerCanonicalPath))

		require.NoFileExists(t, attackerCanonicalPath)
		require.FileExists(t, victimPath)
		require.NoFileExists(t, victimPath+".migrated")
		preserved, err := statepkg.LoadState(victimPath)
		require.NoError(t, err)
		_, exists := preserved.GetBookState("victim-book")
		require.True(t, exists)
	})

	t.Run("path escapes state directory", func(t *testing.T) {
		service, _ := newStatusLookupService(t)
		rootDir := t.TempDir()
		dataDir := filepath.Join(rootDir, "data")
		service.globalConfig.Paths.DataDir = dataDir
		require.NoError(t, os.MkdirAll(dataDir, 0755))

		profileID := "../../../outside"
		legacyPath := filepath.Clean(service.legacyProfileStatePath(profileID, "state.json"))
		legacyState := statepkg.NewState()
		require.NoError(t, legacyState.Save(legacyPath))
		canonicalPath := service.profileSpecificStatePath(profileID, "state.json")

		require.NoError(t, service.migrateLegacyProfileStatePath(profileID, "state.json", canonicalPath))
		require.NoFileExists(t, canonicalPath)
		require.FileExists(t, legacyPath)
	})

	t.Run("final path is a symlink", func(t *testing.T) {
		service, _ := newStatusLookupService(t)
		dataDir := t.TempDir()
		service.globalConfig.Paths.DataDir = dataDir
		outsidePath := filepath.Join(t.TempDir(), "outside-state.json")
		legacyState := statepkg.NewState()
		require.NoError(t, legacyState.Save(outsidePath))

		profileID := "legacy profile"
		legacyPath := service.legacyProfileStatePath(profileID, "state.json")
		if err := os.Symlink(outsidePath, legacyPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		canonicalPath := service.profileSpecificStatePath(profileID, "state.json")

		require.NoError(t, service.migrateLegacyProfileStatePath(profileID, "state.json", canonicalPath))
		require.NoFileExists(t, canonicalPath)
		_, err := os.Lstat(legacyPath)
		require.NoError(t, err)
	})

	t.Run("canonical path already exists", func(t *testing.T) {
		service, _ := newStatusLookupService(t)
		dataDir := t.TempDir()
		service.globalConfig.Paths.DataDir = dataDir
		profileID := "legacy profile"
		canonicalPath := service.profileSpecificStatePath(profileID, "state.json")
		canonicalState := statepkg.NewState()
		canonicalState.UpdateBook("canonical-book", 0.75, "IN_PROGRESS")
		require.NoError(t, canonicalState.Save(canonicalPath))

		legacyPath := service.legacyProfileStatePath(profileID, "state.json")
		legacyState := statepkg.NewState()
		legacyState.UpdateBook("legacy-book", 0.25, "IN_PROGRESS")
		require.NoError(t, legacyState.Save(legacyPath))

		require.NoError(t, service.migrateLegacyProfileStatePath(profileID, "state.json", canonicalPath))
		migrated, err := statepkg.LoadState(canonicalPath)
		require.NoError(t, err)
		_, exists := migrated.GetBookState("canonical-book")
		require.True(t, exists)
		_, exists = migrated.GetBookState("legacy-book")
		require.False(t, exists)
		require.FileExists(t, legacyPath)
	})
}

func TestCreateProfileRejectsStateFilenameLengthAfterLegacyIDEncoding(t *testing.T) {
	service, _ := newStatusLookupService(t)
	service.globalConfig.Paths.DataDir = t.TempDir()
	profileID := strings.Repeat("/", 200)

	err := service.CreateProfile(
		profileID,
		"Profile",
		"http://audiobookshelf",
		"abs-token",
		"hc-token",
		database.SyncConfigData{StateFile: "state.json"},
	)
	require.ErrorIs(t, err, ErrProfileStateFileNameTooLong)
	profile, getErr := service.GetProfile(profileID)
	require.NoError(t, getErr)
	require.Nil(t, profile)
}

func profileStatusForTest(t *testing.T, service *MultiUserService, profileID string) *SyncProfileStatus {
	t.Helper()
	statuses, err := service.GetAllProfileStatuses()
	require.NoError(t, err)
	for _, candidate := range statuses {
		if candidate != nil && candidate.ProfileID == profileID {
			if candidate.Snapshot != nil && candidate.Snapshot.RunID != "" {
				snapshot, snapshotErr := service.GetSyncRunSnapshot(profileID, candidate.Snapshot.RunID)
				require.NoError(t, snapshotErr)
				if snapshot != nil {
					candidate.Snapshot = snapshot
				}
			}
			return candidate
		}
	}
	return nil
}

// cachedProfileStatusForTest reads the already-published per-profile status
// without querying SQLite. It is used only while another profile's database
// write is deliberately blocked, to verify status-cache publication remains
// independent of persistence.
func cachedProfileStatusForTest(service *MultiUserService, profileID string) *SyncProfileStatus {
	service.statusMutex.RLock()
	defer service.statusMutex.RUnlock()
	return cloneProfileStatus(service.profileStatuses[profileID])
}

func newStatusLookupService(t *testing.T) (*MultiUserService, *gorm.DB) {
	t.Helper()
	logger.ForceSetup(logger.Config{Level: "error", Format: logger.FormatJSON, Output: io.Discard})
	dataDir := t.TempDir()
	db, err := database.NewDatabase(&database.DatabaseConfig{
		Type: database.DatabaseTypeSQLite,
		Path: filepath.Join(dataDir, "multiuser-status-test.db"),
	}, logger.Get())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	encryptor, err := crypto.NewEncryptionManagerWithDataDir(dataDir, logger.Get())
	require.NoError(t, err)
	repo := database.NewRepository(db, encryptor, logger.Get())
	return NewMultiUserService(repo, config.DefaultConfig(), logger.Get()), db.GetDB()
}

func TestCollectionProfileActive(t *testing.T) {
	service, _ := newStatusLookupService(t)
	require.False(t, service.collectionProfileActive("missing"))

	create := func(id string, cfg database.SyncConfigData) {
		t.Helper()
		require.NoError(t, service.repository.CreateProfile(id, id, "http://abs.example", "", "", cfg))
	}
	create("disabled", database.SyncConfigData{})
	require.False(t, service.collectionProfileActive("disabled"))

	create("no-targets", database.SyncConfigData{SyncCollections: true})
	require.False(t, service.collectionProfileActive("no-targets"))

	create("enabled", database.SyncConfigData{
		SyncCollections:   true,
		CollectionTargets: []config.CollectionTarget{{LibraryName: "Audiobooks", CollectionName: "Want to Read"}},
	})
	require.True(t, service.collectionProfileActive("enabled"))

	create("list-only", database.SyncConfigData{
		CollectionOnly: true,
		ListSources:    []config.CollectionListSource{{ListID: 1, LibraryName: "Audiobooks", CollectionName: "Reading Queue"}},
	})
	require.True(t, service.collectionProfileActive("list-only"))

	require.NoError(t, service.repository.DeleteProfile("enabled"))
	require.False(t, service.collectionProfileActive("enabled"), "a soft-deleted profile is inactive")
}

func TestProfileActiveProgressOnlyMappingAndPersistence(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "active-progress-mapping"

	require.NoError(t, service.CreateProfile(
		profileID,
		"Active progress profile",
		"http://audiobookshelf",
		"abs-token",
		"hc-token",
		database.SyncConfigData{ActiveProgressOnly: true},
	))
	profile, err := service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.True(t, profile.SyncConfig.ActiveProgressOnly)
	require.True(t, service.createProfileSpecificConfig(profile).Sync.ActiveProgressOnly,
		"the profile setting must reach the runtime sync config")

	// An omitted field preserves the saved value.
	require.NoError(t, service.UpdateProfileConfig(
		profileID,
		profile.AudiobookshelfURL,
		profile.AudiobookshelfToken,
		profile.HardcoverToken,
		database.SyncConfigData{SyncOwned: true},
	))
	profile, err = service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.True(t, profile.SyncConfig.ActiveProgressOnly, "omitted fields preserve the saved value")
	require.True(t, profile.SyncConfig.SyncOwned)

	// An explicit false clears the saved value.
	var clearRequest struct {
		SyncConfig database.SyncConfigData `json:"sync_config"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{"sync_config":{"active_progress_only":false}}`), &clearRequest))
	require.NoError(t, service.UpdateProfileConfig(
		profileID,
		profile.AudiobookshelfURL,
		profile.AudiobookshelfToken,
		profile.HardcoverToken,
		clearRequest.SyncConfig,
	))
	profile, err = service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.False(t, profile.SyncConfig.ActiveProgressOnly, "an explicit false clears the saved value")
	require.False(t, service.createProfileSpecificConfig(profile).Sync.ActiveProgressOnly)

	// A legacy profile without the field defaults to false.
	legacyProfile := &database.ProfileWithTokens{
		Profile:    database.SyncProfile{ID: "legacy-active-progress"},
		SyncConfig: database.SyncConfigData{},
	}
	require.False(t, service.createProfileSpecificConfig(legacyProfile).Sync.ActiveProgressOnly,
		"a missing field must default to false")
}

func TestProfilePreserveDNFMappingPersistenceAndFallback(t *testing.T) {
	service, _ := newStatusLookupService(t)
	const profileID = "preserve-dnf-mapping"

	preserveFalse := false
	require.NoError(t, service.CreateProfile(
		profileID,
		"Preserve DNF profile",
		"http://audiobookshelf",
		"abs-token",
		"hc-token",
		database.SyncConfigData{PreserveDNF: &preserveFalse},
	))
	profile, err := service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.NotNil(t, profile.SyncConfig.PreserveDNF)
	require.False(t, *profile.SyncConfig.PreserveDNF)
	require.False(t, service.createProfileSpecificConfig(profile).Sync.PreserveDNF,
		"the profile setting must reach the runtime sync config")

	// An omitted field preserves the saved value.
	require.NoError(t, service.UpdateProfileConfig(
		profileID,
		profile.AudiobookshelfURL,
		profile.AudiobookshelfToken,
		profile.HardcoverToken,
		database.SyncConfigData{SyncOwned: true},
	))
	profile, err = service.GetProfile(profileID)
	require.NoError(t, err)
	require.NotNil(t, profile.SyncConfig.PreserveDNF)
	require.False(t, *profile.SyncConfig.PreserveDNF, "omitted fields preserve the saved value")

	// A profile with no saved value falls back to the deployment-wide setting.
	legacyProfile := &database.ProfileWithTokens{
		Profile:    database.SyncProfile{ID: "legacy-preserve-dnf"},
		SyncConfig: database.SyncConfigData{},
	}
	service.globalConfig.Sync.PreserveDNF = false
	require.False(t, service.DeploymentPreserveDNF(),
		"the deployment default must track the global setting")
	require.False(t, service.createProfileSpecificConfig(legacyProfile).Sync.PreserveDNF,
		"a profile with no saved value must fall back to the global setting")
	service.globalConfig.Sync.PreserveDNF = true
	require.True(t, service.DeploymentPreserveDNF(),
		"the deployment default must track the global setting")
	require.True(t, service.createProfileSpecificConfig(legacyProfile).Sync.PreserveDNF,
		"the fallback must track the current global setting")

	// A saved profile value wins over the global fallback.
	require.False(t, service.createProfileSpecificConfig(profile).Sync.PreserveDNF,
		"a saved profile value must win over the global setting")
	require.False(t, service.ProfilePreserveDNF(profile.SyncConfig))
	require.True(t, service.ProfilePreserveDNF(database.SyncConfigData{}))
}
