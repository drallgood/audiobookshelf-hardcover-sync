package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/audiobookshelf"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/audnex"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/collection"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/isbn"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/mismatch"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

// Error definitions
var (
	ErrSkippedBook        = errors.New("book was skipped")
	errStateCheckpoint    = errors.New("failed to checkpoint sync state")
	errSnapshotCheckpoint = errors.New("failed to checkpoint sync snapshot")

	// These errors preserve the distinction between a completed search with no
	// result and a lookup that could not be completed. Callers should use
	// errors.Is rather than inspect rendered error text.
	errHardcoverBookNotFound  = errors.New("hardcover book not found")
	errHardcoverLookupFailed  = errors.New("hardcover lookup failed")
	errHardcoverTitleOnly     = errors.New("found by title/author only")
	errAudibleImportAvailable = errors.New("audible import available")
)

const reasonRetryableHardcoverASINLookup = "Temporary Hardcover ASIN lookup failure; this item will be retried on the next sync."
const reasonHardcoverLookupFailed = "Hardcover identifier lookup could not be completed."

type editionBoundMutationError struct {
	editionID string
	err       error
}

func (e *editionBoundMutationError) Error() string {
	return e.err.Error()
}

func (e *editionBoundMutationError) Unwrap() error {
	return e.err
}

func withEditionBoundMutation(err error, editionID string) error {
	if err == nil || editionID == "" {
		return err
	}
	return &editionBoundMutationError{editionID: editionID, err: err}
}

// progressUpdateInfo stores information about the last progress update for a book
type progressUpdateInfo struct {
	timestamp time.Time
	progress  float64
}

// SyncOutcome is the one final, mutually exclusive result assigned to an
// attempted Audiobookshelf item in a sync run.
type SyncOutcome string

const (
	OutcomeSynced         SyncOutcome = "synced"
	OutcomeAlreadyCurrent SyncOutcome = "already_current"
	OutcomeSkipped        SyncOutcome = "skipped"
	OutcomeNeedsReview    SyncOutcome = "needs_review"
	OutcomeNotFound       SyncOutcome = "not_found"
	OutcomeFailed         SyncOutcome = "failed"
	OutcomeWouldSync      SyncOutcome = "would_sync"
)

// RunPhase is the canonical lifecycle phase for one synchronization run.
// Callers can distinguish a queued run from one actively processing books and
// a run that is finalizing its report.
type RunPhase string

const (
	RunPhaseQueued     RunPhase = "queued"
	RunPhaseRunning    RunPhase = "running"
	RunPhaseFinalizing RunPhase = "finalizing"
	RunPhaseCompleted  RunPhase = "completed"
	RunPhaseCanceled   RunPhase = "canceled"
	RunPhaseFailed     RunPhase = "failed"
)

// OutcomeCounts contains exclusive category counts for a sync run.
type OutcomeCounts struct {
	Synced         int32 `json:"synced"`
	AlreadyCurrent int32 `json:"already_current"`
	Skipped        int32 `json:"skipped"`
	NeedsReview    int32 `json:"needs_review"`
	NotFound       int32 `json:"not_found"`
	Failed         int32 `json:"failed"`
	WouldSync      int32 `json:"would_sync"`
}

// Total returns the number of books with a final outcome.
func (c OutcomeCounts) Total() int32 {
	return c.Synced + c.AlreadyCurrent + c.Skipped + c.NeedsReview + c.NotFound + c.Failed + c.WouldSync
}

// BookOutcomeRecord describes one attempted item. Records are keyed by the
// Audiobookshelf item ID and replaced if a caller retries the same item.
type BookOutcomeRecord struct {
	EditionAdded           bool                 `json:"edition_added,omitempty"`
	EditionAction          *EditionActionRecord `json:"edition_action,omitempty"`
	BookID                 string               `json:"book_id"`
	Outcome                SyncOutcome          `json:"outcome"`
	Title                  string               `json:"title,omitempty"`
	Author                 string               `json:"author,omitempty"`
	ASIN                   string               `json:"asin,omitempty"`
	ISBN                   string               `json:"isbn,omitempty"`
	SourceASIN             string               `json:"source_asin,omitempty"`
	SourceISBN10           string               `json:"source_isbn_10,omitempty"`
	SourceISBN13           string               `json:"source_isbn_13,omitempty"`
	CoverURL               string               `json:"cover_url,omitempty"`
	Format                 string               `json:"format,omitempty"`
	Series                 string               `json:"series,omitempty"`
	SeriesNumber           string               `json:"series_number,omitempty"`
	Reason                 string               `json:"reason,omitempty"`
	Error                  string               `json:"error,omitempty"`
	MatchMethod            string               `json:"match_method,omitempty"`
	HardcoverBookID        string               `json:"hardcover_book_id,omitempty"`
	EditionID              string               `json:"edition_id,omitempty"`
	HardcoverTitle         string               `json:"hardcover_title,omitempty"`
	HardcoverAuthor        string               `json:"hardcover_author,omitempty"`
	HardcoverPublishedYear string               `json:"hardcover_published_year,omitempty"`
	HardcoverCoverURL      string               `json:"hardcover_cover_url,omitempty"`
	HardcoverPublisher     string               `json:"hardcover_publisher,omitempty"`
	HardcoverASIN          string               `json:"hardcover_asin,omitempty"`
	HardcoverISBN          string               `json:"hardcover_isbn,omitempty"`
	HardcoverSlug          string               `json:"hardcover_slug,omitempty"`
	HardcoverSeries        string               `json:"hardcover_series,omitempty"`
	HardcoverSeriesNumber  string               `json:"hardcover_series_number,omitempty"`
	UpdatedAt              time.Time            `json:"updated_at"`
}

// IsAudiobookIdentifierFallbackRecord reports whether an ISBN or edition-ASIN
// audiobook match can use the user-confirmed Audible import workflow.
func IsAudiobookIdentifierFallbackRecord(record BookOutcomeRecord) bool {
	if !strings.EqualFold(strings.TrimSpace(record.Format), models.ReadingFormatAudiobook) {
		return false
	}
	if record.MatchMethod != "isbn" && record.MatchMethod != string(hardcover.ASINMatchEditionASIN) {
		return false
	}
	switch record.Outcome {
	case OutcomeSynced, OutcomeAlreadyCurrent, OutcomeSkipped:
	default:
		return false
	}
	asin := record.SourceASIN
	if strings.TrimSpace(asin) == "" {
		asin = record.ASIN
	}
	_, valid := audnex.CanonicalASIN(asin)
	return valid
}

// EditionActionRecord exposes the server-persisted state of a user-confirmed
// edition request for this exact run and Audiobookshelf item.
type EditionActionRecord struct {
	Outcome       string                      `json:"outcome"`
	HTTPStatus    int                         `json:"http_status"`
	Error         string                      `json:"error,omitempty"`
	ErrorCode     string                      `json:"error_code,omitempty"`
	Data          *EditionActionData          `json:"data,omitempty"`
	SubmittedBody *EditionActionSubmittedBody `json:"submitted_body,omitempty"`
}

// EditionActionData carries verified result details or a signed read-only
// recovery capability. Persisted payloads are encrypted by the database layer.
type EditionActionData struct {
	AudibleIdentifier   string                     `json:"audible_identifier,omitempty"`
	AudnexusAudit       *state.AudnexusAuditRecord `json:"audnexus_audit,omitempty"`
	HardcoverBookID     string                     `json:"hardcover_book_id,omitempty"`
	HardcoverEditionID  string                     `json:"hardcover_edition_id,omitempty"`
	RecoveryToken       string                     `json:"recovery_token,omitempty"`
	RecoveryExpiresAt   int64                      `json:"recovery_expires_at,omitempty"`
	ReadingFormatID     string                     `json:"reading_format_id,omitempty"`
	HardcoverEditionURL string                     `json:"hardcover_edition_url,omitempty"`
	Guidance            string                     `json:"guidance,omitempty"`
}

// EditionActionSubmittedBody preserves the user's edited create fields so a
// later browser session can reconstruct a safe retry after a definitive
// not_submitted result.
type EditionActionSubmittedBody struct {
	RunID             string  `json:"run_id"`
	ABSItemID         string  `json:"abs_item_id"`
	AudibleIdentifier string  `json:"audible_identifier,omitempty"`
	AudnexusConfirmed bool    `json:"audnexus_confirmed,omitempty"`
	Title             *string `json:"title,omitempty"`
	Subtitle          *string `json:"subtitle,omitempty"`
	ASIN              *string `json:"asin,omitempty"`
	ISBN10            *string `json:"isbn_10,omitempty"`
	ISBN13            *string `json:"isbn_13,omitempty"`
	ReleaseDate       *string `json:"release_date,omitempty"`
	EditionFormat     *string `json:"edition_format,omitempty"`
	Resync            bool    `json:"resync,omitempty"`
}

// SyncSnapshot is a coherent, current-run view for status/API callers.
// GetSnapshot returns deep-copied slices so callers can safely retain or
// modify a response while the sync continues.
type SyncSnapshot struct {
	ProfileID                 string              `json:"profile_id,omitempty"`
	AudiobookshelfURL         string              `json:"audiobookshelf_url,omitempty"`
	RunID                     string              `json:"run_id,omitempty"`
	QueuedAt                  time.Time           `json:"queued_at,omitempty"`
	ProcessingStartedAt       time.Time           `json:"processing_started_at,omitempty"`
	LastActivityAt            time.Time           `json:"last_activity_at,omitempty"`
	LastProcessedAt           time.Time           `json:"last_processed_at,omitempty"`
	FinishedAt                time.Time           `json:"finished_at,omitempty"`
	DryRun                    bool                `json:"dry_run"`
	RunError                  string              `json:"run_error,omitempty"`
	UnattemptedCount          int32               `json:"unattempted_count"`
	State                     string              `json:"state,omitempty"`
	BooksTotal                int32               `json:"books_total"`
	ProcessedSoFar            int32               `json:"processed_so_far"`
	OutcomeCounts             OutcomeCounts       `json:"outcome_counts"`
	BookOutcomes              []BookOutcomeRecord `json:"book_outcomes"`
	EditionActionsUnavailable bool                `json:"edition_actions_unavailable,omitempty"`
	// Collection mirror results
	CollectionResults []collection.TargetResult `json:"collection_results,omitempty"`
	CollectionError   string                    `json:"collection_error,omitempty"`
	CollectionOnly    bool                      `json:"collection_only,omitempty"`
}

// processBookOutcomeReporterKey carries a best-effort outcome callback through
// existing progress handlers without changing their public signatures.
type processBookOutcomeReporterKey struct{}

type processBookOutcomeReporter func(SyncOutcome, string)

func reportProcessBookOutcome(ctx context.Context, outcome SyncOutcome, reason string) {
	if reporter, ok := ctx.Value(processBookOutcomeReporterKey{}).(processBookOutcomeReporter); ok {
		reporter(outcome, reason)
	}
}

type processBookOwnershipStateKey struct{}

type processBookOwnershipState struct {
	outcome SyncOutcome
	reason  string
	err     error
}

func reportProcessBookOwnership(ctx context.Context, outcome SyncOutcome, reason string, err error) {
	if state, ok := ctx.Value(processBookOwnershipStateKey{}).(*processBookOwnershipState); ok && state != nil {
		state.outcome = outcome
		state.reason = reason
		state.err = err
	}
}

type processBookEditionCorrectionStateKey struct{}

func reportProcessBookEditionCorrection(ctx context.Context, outcome SyncOutcome, reason string, err error) {
	if state, ok := ctx.Value(processBookEditionCorrectionStateKey{}).(*processBookOwnershipState); ok && state != nil {
		state.outcome = outcome
		state.reason = reason
		state.err = err
	}
}

type processBookUserBookCreationStateKey struct{}

func reportProcessBookUserBookCreation(ctx context.Context, outcome SyncOutcome, reason string, err error) {
	if state, ok := ctx.Value(processBookUserBookCreationStateKey{}).(*processBookOwnershipState); ok && state != nil {
		state.outcome = outcome
		state.reason = reason
		state.err = err
	}
}

// userProgressUnavailableContextKey marks a run whose /api/me progress request
// failed. Library items do not normally include per-user progress, so an item
// without reliable embedded progress must remain unattempted rather than being
// mislabeled as an unread skip or a WANT_TO_READ action.
type userProgressUnavailableContextKey struct{}

func userProgressUnavailable(ctx context.Context) bool {
	value, ok := ctx.Value(userProgressUnavailableContextKey{}).(bool)
	return ok && value
}

func hasReliableEmbeddedProgress(book models.AudiobookshelfBook) bool {
	if book.Progress.IsFinished && book.Progress.FinishedAt > 0 {
		return true
	}
	return book.Progress.CurrentTime > 0 && book.Media.Duration > 0
}

// HardcoverSyncClient is the Hardcover client contract required by sync.
// Sync needs an uncached edition lookup to distinguish a deleted edition from
// a stale cached result before removing a saved association.
// Exact edition-ASIN lookup is required before offering an Audible import.
type HardcoverSyncClient interface {
	hardcover.HardcoverClientInterface
	GetEditionUncached(context.Context, string) (*models.Edition, error)
	SearchBookByEditionASINResult(context.Context, string) (*hardcover.ASINLookupResult, error)
}

// Service handles the synchronization between Audiobookshelf and Hardcover.
type Service struct {
	audiobookshelf                  audiobookshelf.AudiobookshelfClientInterface
	hardcover                       HardcoverSyncClient
	findExistingUserBookForBookFunc func(context.Context, int64) (int64, error)
	config                          *config.Config
	log                             *logger.Logger
	state                           *state.State
	statePath                       string
	lastProgressUpdates             map[string]progressUpdateInfo // Cache of last progress updates
	lastProgressMutex               sync.RWMutex                  // Mutex to protect the cache
	userBookCache                   *PersistentUserBookCache      // Persistent user book cache
	runStateMutex                   sync.RWMutex
	booksTotal                      int32
	// Outcome state is scoped to this service instance and protected by the
	// run-state lock.
	outcomeCounts  OutcomeCounts
	outcomeRecords map[string]BookOutcomeRecord
	// libraryCandidateTotals tracks the largest observed library size across
	// pre-count and processing fetches.
	libraryCandidateTotals map[string]int
	// attentionCandidates stages enriched Hardcover candidate data before it is
	// folded into the canonical outcome record.
	attentionCandidates map[string]mismatch.BookMismatch
	// mismatchCollector is created for each Sync run so mismatch-file export is
	// isolated from other profiles and runs.
	mismatchCollector     *mismatch.Collector
	runID                 string
	queuedAt              time.Time
	processingStartedAt   time.Time
	lastActivityAt        time.Time
	lastProcessedAt       time.Time
	finishedAt            time.Time
	runError              string
	runState              string
	cancellationRequested bool
	// runIdentityInjected is true when an owner (currently MultiUserService)
	// supplied the opaque run ID and queued timestamp. Such an identity is
	// authoritative and must not be replaced when Sync begins.
	runIdentityInjected bool
	// Per-run guard to prevent duplicate read inserts
	createdReadsThisRun map[int64]struct{}
	createdReadsMutex   sync.Mutex
	// activeProgressWindow is the playback window used when the active_progress_only
	// policy needs fresh session evidence. It is the longer of 24 hours and the
	// effective profile sync interval.
	activeProgressWindow time.Duration
	// listeningSessionWindow caches the ABS listening-session window fetched
	// for the current run. It is nil until the policy first needs it.
	listeningSessionWindow     []models.AudiobookshelfListeningSession
	listeningSessionWindowErr  error
	listeningSessionWindowFetc bool
	listeningSessionWindowMu   sync.Mutex
	snapshotCheckpoint         func(SyncSnapshot) error
	// Collection mirror service (optional, set by SetCollectionService)
	collectionService *collection.Service
	// Collection results for snapshot reporting
	collectionResults []collection.TargetResult
	collectionError   string
	collectionOnly    bool
}

// hardcoverDailyQuotaPaused is intentionally optional for test clients and
// alternate implementations of HardcoverSyncClient.
func (s *Service) hardcoverDailyQuotaPaused() bool {
	client, ok := s.hardcover.(interface{ DailyQuotaPaused() bool })
	return ok && client.DailyQuotaPaused()
}

// debugRequestIntent logs that a Hardcover request is about to be made. Log
// every pre-admission "about to request" message through this helper: while an
// exhausted daily quota holds requests, they are not being sent, so the message
// would be misleading.
func (s *Service) debugRequestIntent(log *logger.Logger, msg string, fields ...map[string]interface{}) {
	if s.hardcoverDailyQuotaPaused() {
		return
	}
	log.Debug(msg, fields...)
}

// SetSnapshotCheckpoint installs a narrow callback for durable lifecycle
// snapshots. The callback is invoked after each attempted-book checkpoint,
// including dry runs, and receives an independent snapshot copy.
func (s *Service) SetSnapshotCheckpoint(callback func(SyncSnapshot) error) {
	s.runStateMutex.Lock()
	s.snapshotCheckpoint = callback
	s.runStateMutex.Unlock()
}

// SetCollectionService attaches the collection mirror service. Called by
// MultiUserService.performSync and RunOneTimeSync after constructing the
// collection service.
func (s *Service) SetCollectionService(svc *collection.Service) {
	s.collectionService = svc
}

// lockAndLoadState acquires the run's state lock before loading the latest state.
// It keeps the resolved path active until release returns and prepares the
// collection service to use the same state and checkpoint boundary.
func (s *Service) lockAndLoadState() (func() error, error) {
	stateLock, err := state.AcquireFileLock(s.statePath)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire sync state lock: %w", err)
	}

	configuredStatePath := s.statePath
	s.statePath = stateLock.StatePath()
	loadedState, err := state.LoadState(s.statePath)
	if err != nil {
		s.statePath = configuredStatePath
		if closeErr := stateLock.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to release sync state lock: %w", closeErr))
		}
		return nil, fmt.Errorf("failed to load state: %w", err)
	}

	s.state = loadedState
	if s.collectionService != nil {
		s.collectionService.RebindState(loadedState)
		s.collectionService.SetSaveCheckpoint(func() error {
			if s.dryRunEnabled() {
				return nil
			}
			return s.state.Save(s.statePath)
		})
	}

	return func() error {
		defer func() { s.statePath = configuredStatePath }()
		if err := stateLock.Close(); err != nil {
			return fmt.Errorf("failed to release sync state lock: %w", err)
		}
		return nil
	}, nil
}

func releaseStateOnReturn(release func() error, runErr *error) {
	if closeErr := release(); closeErr != nil {
		if *runErr != nil {
			*runErr = errors.Join(*runErr, closeErr)
		} else {
			*runErr = closeErr
		}
	}
}

// SyncCollections performs only the collection mirror sync, bypassing
// progress processing entirely. Used for collection-only mode.
func (s *Service) SyncCollections(ctx context.Context) (err error) {
	if s.collectionService == nil {
		return fmt.Errorf("collection sync enabled but no collection service attached")
	}

	s.beginCollectionOnlyOutcomeRun()

	defer func() {
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
		}
		runState := RunPhaseCompleted
		if err != nil {
			runState = RunPhaseFailed
			if errors.Is(err, context.Canceled) {
				runState = RunPhaseCanceled
			}
		}
		s.transitionRunPhase(runState, err)
	}()

	releaseState, lockErr := s.lockAndLoadState()
	if lockErr != nil {
		return lockErr
	}
	defer releaseStateOnReturn(releaseState, &err)

	// Transition to running before doing work.
	if !s.transitionRunPhase(RunPhaseRunning, nil) {
		return context.Canceled
	}
	if checkpointErr := s.checkpointSnapshot(); checkpointErr != nil {
		return fmt.Errorf("%w before processing: %w", errSnapshotCheckpoint, checkpointErr)
	}

	collResult, collErr := s.collectionService.Sync(ctx)
	s.recordCollectionResult(collResult, collErr)
	if collErr != nil {
		err = collErr
	}
	if ctxErr := ctx.Err(); err == nil && ctxErr != nil {
		err = ctxErr
	}

	if err == nil {
		if !s.transitionRunPhase(RunPhaseFinalizing, nil) {
			return context.Canceled
		}
		if checkpointErr := s.checkpointSnapshot(); checkpointErr != nil {
			return fmt.Errorf("%w before finalization: %w", errSnapshotCheckpoint, checkpointErr)
		}
	}

	if !s.dryRunEnabled() && s.state != nil {
		if saveErr := s.state.Save(s.statePath); saveErr != nil {
			stateErr := fmt.Errorf("failed to save final sync state: %w", saveErr)
			if err != nil {
				err = errors.Join(err, stateErr)
			} else {
				err = stateErr
			}
		}
	}

	return err
}

// RequestCancellation atomically reserves cancellation against lifecycle
// terminalization. A false result means finalization or a terminal phase
// already won the boundary and the caller must not alter its lifecycle markers
// or report.
func (s *Service) RequestCancellation() bool {
	s.runStateMutex.Lock()
	defer s.runStateMutex.Unlock()
	phase := RunPhase(s.runState)
	if phase == RunPhaseFinalizing || isTerminalRunPhase(phase) {
		return false
	}
	s.cancellationRequested = true
	return true
}

// NewServiceWithRunIdentity creates a sync service bound to an already
// accepted run. runID is opaque and is retained exactly as supplied. queuedAt
// is the accepted-start timestamp; when omitted for a non-empty run ID, the
// current UTC time is used so a queued snapshot exists before execution.
func NewServiceWithRunIdentity(absClient *audiobookshelf.Client, hcClient HardcoverSyncClient, cfg *config.Config, runID string, queuedAt time.Time) (*Service, error) {
	if client, ok := hcClient.(*hardcover.Client); ok {
		client.SetDryRun(cfg.Sync.DryRun)
	}
	if runID != "" && queuedAt.IsZero() {
		queuedAt = time.Now().UTC()
	}
	if !queuedAt.IsZero() {
		queuedAt = queuedAt.UTC()
	}

	svc := &Service{
		audiobookshelf:         absClient,
		hardcover:              hcClient,
		config:                 cfg,
		log:                    logger.Get(),
		activeProgressWindow:   activeProgressWindow(cfg),
		statePath:              cfg.Sync.StateFile,
		lastProgressUpdates:    make(map[string]progressUpdateInfo),
		userBookCache:          NewPersistentUserBookCache(cfg.Paths.CacheDir),
		mismatchCollector:      mismatch.NewCollector(),
		outcomeRecords:         make(map[string]BookOutcomeRecord),
		attentionCandidates:    make(map[string]mismatch.BookMismatch),
		runID:                  runID,
		queuedAt:               queuedAt,
		runState:               "idle",
		runIdentityInjected:    runID != "",
		libraryCandidateTotals: make(map[string]int),
		createdReadsThisRun:    make(map[int64]struct{}),
		state:                  state.NewState(),
	}
	if svc.runIdentityInjected {
		svc.runState = string(RunPhaseQueued)
		svc.lastActivityAt = queuedAt
	}

	// Sync reloads state only after it has acquired the cross-process state
	// lock. Keep an empty state available for service helpers before a run.

	// Load persistent user book cache
	if err := svc.userBookCache.Load(); err != nil {
		svc.log.Warn("Failed to load persistent user book cache, starting with empty cache", map[string]interface{}{
			"error": err.Error(),
		})
	} else {
		total, successful, failed := svc.userBookCache.Stats()
		svc.log.Debug("Loaded persistent user book cache", map[string]interface{}{
			"total_entries":      total,
			"successful_lookups": successful,
			"failed_lookups":     failed,
		})
	}

	return svc, nil
}

func outcomeCountPointer(counts *OutcomeCounts, outcome SyncOutcome) *int32 {
	switch outcome {
	case OutcomeSynced:
		return &counts.Synced
	case OutcomeAlreadyCurrent:
		return &counts.AlreadyCurrent
	case OutcomeSkipped:
		return &counts.Skipped
	case OutcomeNeedsReview:
		return &counts.NeedsReview
	case OutcomeNotFound:
		return &counts.NotFound
	case OutcomeFailed:
		return &counts.Failed
	case OutcomeWouldSync:
		return &counts.WouldSync
	default:
		return nil
	}
}

func classifyBookLookupOutcome(err error) SyncOutcome {
	if err == nil {
		return OutcomeFailed
	}
	// A technical failure remains failed even when a later fallback search
	// conclusively returns no result. Losing this precedence would make a
	// transient Hardcover outage look like a permanently missing book.
	if errors.Is(err, errHardcoverLookupFailed) {
		return OutcomeFailed
	}
	if errors.Is(err, errHardcoverTitleOnly) {
		return OutcomeNeedsReview
	}
	if errors.Is(err, hardcover.ErrASINLookupConflict) {
		return OutcomeNeedsReview
	}
	if errors.Is(err, errHardcoverBookNotFound) {
		return OutcomeNotFound
	}
	return OutcomeFailed
}

func bookLookupOutcomeReason(book models.AudiobookshelfBook, err error) string {
	if retryableAudiobookASINLookup(book, err) {
		return reasonRetryableHardcoverASINLookup
	}
	if errors.Is(err, errHardcoverLookupFailed) {
		// Keep upstream diagnostics in the outcome's Error field and logs,
		// separate from the operator-facing summary.
		return reasonHardcoverLookupFailed
	}
	return err.Error()
}

func retryableAudiobookASINLookup(book models.AudiobookshelfBook, err error) bool {
	if err == nil || book.ReadingFormat() != models.ReadingFormatAudiobook {
		return false
	}
	if _, validASIN := audnex.CanonicalASIN(book.Media.Metadata.ASIN); !validASIN {
		return false
	}
	if !errors.Is(err, errHardcoverLookupFailed) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr *hardcover.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusRequestTimeout ||
			httpErr.StatusCode == http.StatusTooManyRequests ||
			(httpErr.StatusCode >= http.StatusInternalServerError && httpErr.StatusCode <= 599)
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return true
	}
	var operationErr *net.OpError
	return errors.As(err, &operationErr)
}

// beginOutcomeRun starts a fresh, profile-local current-run partition. An
// externally supplied identity is retained; otherwise the service
// creates an opaque local ID for direct callers of Service.Sync. Run metadata
// and outcome data are protected by the run-state lock and can be published as
// one coherent snapshot.
func (s *Service) beginOutcomeRun() {
	s.beginOutcomeRunMode(false)
}

func (s *Service) beginCollectionOnlyOutcomeRun() {
	s.beginOutcomeRunMode(true)
}

func (s *Service) beginOutcomeRunMode(collectionOnly bool) {
	s.resetListeningSessionWindow()
	now := time.Now().UTC()
	s.runStateMutex.Lock()
	defer s.runStateMutex.Unlock()
	if !s.runIdentityInjected || s.runID == "" {
		s.runID = strconv.FormatInt(now.UnixNano(), 10)
		s.queuedAt = now
	}
	if !s.runIdentityInjected {
		s.cancellationRequested = false
	}
	// Consume the injected identity at the start of this run. If a direct
	// caller reuses the service for a later run, that later run gets a fresh
	// local ID instead of accidentally reusing a terminal run ID.
	s.runIdentityInjected = false
	if s.queuedAt.IsZero() {
		s.queuedAt = now
	}
	s.processingStartedAt = time.Time{}
	s.lastActivityAt = s.queuedAt
	s.lastProcessedAt = time.Time{}
	s.finishedAt = time.Time{}
	s.runError = ""
	s.runState = string(RunPhaseQueued)
	s.outcomeCounts = OutcomeCounts{}
	s.outcomeRecords = make(map[string]BookOutcomeRecord)
	s.attentionCandidates = make(map[string]mismatch.BookMismatch)
	s.libraryCandidateTotals = make(map[string]int)
	s.booksTotal = 0
	s.collectionResults = nil
	s.collectionError = ""
	s.collectionOnly = collectionOnly
}

func isTerminalRunPhase(phase RunPhase) bool {
	return phase == RunPhaseCompleted || phase == RunPhaseCanceled || phase == RunPhaseFailed
}

func isLegalRunPhaseTransition(from, to RunPhase) bool {
	switch from {
	case RunPhaseQueued:
		return to == RunPhaseRunning || to == RunPhaseCanceled || to == RunPhaseFailed
	case RunPhaseRunning:
		return to == RunPhaseFinalizing || to == RunPhaseCanceled || to == RunPhaseFailed
	case RunPhaseFinalizing:
		return isTerminalRunPhase(to)
	default:
		return false
	}
}

func (s *Service) touchLastActivityLocked(now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	if s.lastActivityAt.IsZero() || now.After(s.lastActivityAt) {
		s.lastActivityAt = now
	}
}

// transitionRunPhase applies one legal lifecycle transition. Terminal phases
// are immutable until beginOutcomeRun establishes a new run. Invalid or stale
// transitions are ignored so an old goroutine cannot overwrite a newer
// terminal snapshot.
func (s *Service) transitionRunPhase(to RunPhase, runErr error) bool {
	now := time.Now().UTC()
	s.runStateMutex.Lock()
	defer s.runStateMutex.Unlock()
	from := RunPhase(s.runState)
	if isTerminalRunPhase(from) || !isLegalRunPhaseTransition(from, to) {
		return false
	}
	if s.cancellationRequested && to == RunPhaseFinalizing {
		return false
	}
	if s.cancellationRequested && isTerminalRunPhase(to) && to != RunPhaseCanceled {
		to = RunPhaseCanceled
		runErr = context.Canceled
	}
	s.runState = string(to)
	s.touchLastActivityLocked(now)
	switch to {
	case RunPhaseQueued:
		if s.queuedAt.IsZero() {
			s.queuedAt = now
		}
	case RunPhaseRunning:
		s.processingStartedAt = now
	case RunPhaseCompleted, RunPhaseCanceled, RunPhaseFailed:
		s.cancellationRequested = false
		s.finishedAt = now
		if runErr != nil {
			s.runError = runErr.Error()
		} else {
			s.runError = ""
		}
	}
	return true
}

// recordLibraryCandidateTotal keeps the largest observed library size. The
// count occurs before processLibrary applies maxBooks so the denominator
// remains the library size rather than the test limit.
func (s *Service) recordLibraryCandidateTotal(libraryID string, total int) {
	if libraryID == "" {
		return
	}
	s.runStateMutex.Lock()
	defer s.runStateMutex.Unlock()
	if s.libraryCandidateTotals == nil {
		s.libraryCandidateTotals = make(map[string]int)
	}
	if prior, recorded := s.libraryCandidateTotals[libraryID]; recorded && total <= prior {
		s.touchLastActivityLocked(time.Now().UTC())
		return
	}
	s.booksTotal += int32(total - s.libraryCandidateTotals[libraryID])
	s.libraryCandidateTotals[libraryID] = total
	s.touchLastActivityLocked(time.Now().UTC())
}

// processedOutcomeTotal avoids cloning outcome details for progress logging.
func (s *Service) processedOutcomeTotal() int32 {
	s.runStateMutex.RLock()
	defer s.runStateMutex.RUnlock()
	return s.outcomeCounts.Total()
}

// Lookup failures still belong in the mismatch export even though their
// canonical outcome is Failed.
func shouldPublishMismatchRecord(outcome SyncOutcome, err error) bool {
	return outcome == OutcomeNeedsReview ||
		(outcome == OutcomeFailed && errors.Is(err, errHardcoverLookupFailed))
}

func (s *Service) ensureOutcomeStateLocked() {
	if s.outcomeRecords == nil {
		s.outcomeRecords = make(map[string]BookOutcomeRecord)
	}
	if s.attentionCandidates == nil {
		s.attentionCandidates = make(map[string]mismatch.BookMismatch)
	}
}

// upsertAttentionCandidateLocked publishes initial candidate data with its
// attention outcome. Later enrichment replaces it in the same service-local
// map without touching another profile's status.
func (s *Service) upsertAttentionCandidateLocked(book models.AudiobookshelfBook, record BookOutcomeRecord) {
	s.ensureOutcomeStateLocked()
	mismatchRecord := mismatch.BookMismatch{
		BookID:                 book.ID,
		ABSItemID:              book.ID,
		Title:                  book.Media.Metadata.Title,
		Subtitle:               book.Media.Metadata.Subtitle,
		Author:                 book.Media.Metadata.AuthorName,
		Narrator:               book.Media.Metadata.NarratorName,
		ASIN:                   book.Media.Metadata.ASIN,
		ISBN:                   book.Media.Metadata.ISBN,
		LibraryID:              book.LibraryID,
		PublishedYear:          book.Media.Metadata.PublishedYear,
		DurationSeconds:        int(book.Media.Duration),
		Publisher:              book.Media.Metadata.Publisher,
		Reason:                 record.Reason,
		Timestamp:              record.UpdatedAt.Unix(),
		CreatedAt:              record.UpdatedAt,
		HardcoverBookID:        record.HardcoverBookID,
		HardcoverTitle:         record.HardcoverTitle,
		HardcoverAuthor:        record.HardcoverAuthor,
		HardcoverCoverURL:      record.HardcoverCoverURL,
		HardcoverPublishedYear: record.HardcoverPublishedYear,
		HardcoverPublisher:     record.HardcoverPublisher,
		HardcoverASIN:          record.HardcoverASIN,
		HardcoverISBN:          record.HardcoverISBN,
		HardcoverSlug:          record.HardcoverSlug,
		HardcoverSeries:        record.HardcoverSeries,
		HardcoverSeriesNumber:  record.HardcoverSeriesNumber,
		Attempts:               1,
	}
	if book.Media.CoverPath != "" {
		mismatchRecord.CoverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
		mismatchRecord.ImageURL = mismatchRecord.CoverURL
	}
	if mismatchRecord.Reason == "" {
		mismatchRecord.Reason = record.Error
	}
	if mismatchRecord.Reason == mismatch.ReasonAudibleImportAvailable {
		// Rebuild this source-only outcome from the current Audiobookshelf item.
		// The outcome record omits fields such as split ISBNs, abridgement, and
		// edition format, while rebuilding naturally drops stale Hardcover data.
		mismatchRecord = s.audibleImportAvailableMismatch(book)
		mismatchRecord.Timestamp = record.UpdatedAt.Unix()
		mismatchRecord.CreatedAt = record.UpdatedAt
	}
	if previous, exists := s.attentionCandidates[book.ID]; exists && mismatchRecord.Reason != mismatch.ReasonAudibleImportAvailable {
		// The deferred outcome write contains only the current Audiobookshelf
		// fields. Start with the complete enriched record so identifiers,
		// relationship IDs, and other metadata survive that refresh.
		enriched := cloneBookMismatch(previous)
		if enriched.Attempts <= 0 {
			enriched.Attempts = 1
		}
		enriched.BookID = mismatchRecord.BookID
		enriched.Title = mismatchRecord.Title
		enriched.Author = mismatchRecord.Author
		enriched.ASIN = mismatchRecord.ASIN
		enriched.ISBN = mismatchRecord.ISBN
		enriched.LibraryID = mismatchRecord.LibraryID
		enriched.PublishedYear = mismatchRecord.PublishedYear
		enriched.DurationSeconds = mismatchRecord.DurationSeconds
		if mismatchRecord.Subtitle != "" {
			enriched.Subtitle = mismatchRecord.Subtitle
		}
		if mismatchRecord.Narrator != "" {
			enriched.Narrator = mismatchRecord.Narrator
		}
		if mismatchRecord.CoverURL != "" {
			enriched.CoverURL = mismatchRecord.CoverURL
			enriched.ImageURL = mismatchRecord.ImageURL
		}
		if mismatchRecord.Publisher != "" {
			enriched.Publisher = mismatchRecord.Publisher
		}

		// Keep the enriched technical reason when the deferred outcome write
		// republishes the same failure with its shorter outcome reason.
		if record.Error != "" && strings.Contains(previous.Reason, record.Error) {
			enriched.Reason = previous.Reason
		} else {
			enriched.Reason = mismatchRecord.Reason
		}
		enriched.Timestamp = mismatchRecord.Timestamp
		enriched.CreatedAt = mismatchRecord.CreatedAt
		if mismatchRecord.HardcoverBookID != "" {
			enriched.HardcoverBookID = mismatchRecord.HardcoverBookID
		}
		mismatchRecord = enriched
	}
	s.attentionCandidates[book.ID] = mismatchRecord
	s.updateOutcomeCandidateLocked(book.ID, mismatchRecord)
}

// enrichAttentionCandidate updates details for an already published attention item.
// Enrichment never changes its primary outcome or count.
func (s *Service) enrichAttentionCandidate(record mismatch.BookMismatch) {
	if record.BookID == "" {
		return
	}
	s.runStateMutex.Lock()
	defer s.runStateMutex.Unlock()
	s.ensureOutcomeStateLocked()
	if previous, exists := s.attentionCandidates[record.BookID]; exists && record.Reason != mismatch.ReasonAudibleImportAvailable {
		record = mergeMissingCandidateDetails(record, previous)
		if record.CreatedAt.IsZero() {
			record.CreatedAt = previous.CreatedAt
		}
		if record.Attempts <= 0 {
			record.Attempts = previous.Attempts
		}
	}
	if record.Attempts <= 0 {
		record.Attempts = 1
	}
	if record.Timestamp == 0 {
		record.Timestamp = time.Now().Unix()
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = time.Now()
	}
	s.attentionCandidates[record.BookID] = cloneBookMismatch(record)
	s.updateOutcomeCandidateLocked(record.BookID, record)
	s.touchLastActivityLocked(time.Now().UTC())
}

func (s *Service) addMismatch(record mismatch.BookMismatch) {
	s.mismatchCollector.Add(record)
}

func (s *Service) audibleImportAvailableMismatch(book models.AudiobookshelfBook) mismatch.BookMismatch {
	isbn10, isbn13 := isbn.Split(book.Media.Metadata.ISBN)
	coverURL := ""
	if book.Media.CoverPath != "" {
		coverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
	}
	return mismatch.BookMismatch{
		BookID: book.ID, ABSItemID: book.ID, Title: book.Media.Metadata.Title,
		Subtitle: book.Media.Metadata.Subtitle, Author: book.Media.Metadata.AuthorName,
		Narrator: book.Media.Metadata.NarratorName, ASIN: book.Media.Metadata.ASIN,
		ISBN: book.Media.Metadata.ISBN, ISBN10: isbn10, ISBN13: isbn13,
		LibraryID: book.LibraryID, PublishedYear: book.Media.Metadata.PublishedYear,
		DurationSeconds: int(book.Media.Duration + 0.5), CoverURL: coverURL, ImageURL: coverURL,
		Publisher: book.Media.Metadata.Publisher, Abridged: book.Media.Metadata.Abridged,
		EditionFormat: "Audible Audio", Reason: mismatch.ReasonAudibleImportAvailable,
		Timestamp: time.Now().Unix(), CreatedAt: time.Now().UTC(),
	}
}

func (s *Service) publishAudibleImportAvailableMismatch(book models.AudiobookshelfBook) {
	record := s.audibleImportAvailableMismatch(book)
	s.enrichAttentionCandidate(record)
	s.addMismatch(record)
}

func (s *Service) addMismatchWithMetadata(metadata mismatch.MediaMetadata, bookID, editionID, reason string, duration float64, audiobookShelfID string, audnexRegion string) mismatch.BookMismatch {
	return s.mismatchCollector.AddWithMetadata(
		metadata,
		bookID,
		editionID,
		reason,
		duration,
		audiobookShelfID,
		s.hardcover,
		audnexRegion,
	)
}

func cloneBookMismatch(record mismatch.BookMismatch) mismatch.BookMismatch {
	copyOf := record
	copyOf.AuthorIDs = append([]int(nil), record.AuthorIDs...)
	copyOf.NarratorIDs = append([]int(nil), record.NarratorIDs...)
	return copyOf
}

// mergeMissingCandidateDetails preserves candidate details when a later
// enrichment lookup returns a less complete record. Non-empty values from the
// later enrichment remain authoritative.
func mergeMissingCandidateDetails(record, fallback mismatch.BookMismatch) mismatch.BookMismatch {
	if record.HardcoverBookID != "" && record.HardcoverBookID != fallback.HardcoverBookID {
		return record
	}
	if record.HardcoverBookID == "" {
		record.HardcoverBookID = fallback.HardcoverBookID
	}
	if record.HardcoverTitle == "" {
		record.HardcoverTitle = fallback.HardcoverTitle
	}
	if record.HardcoverAuthor == "" {
		record.HardcoverAuthor = fallback.HardcoverAuthor
	}
	if record.HardcoverPublishedYear == "" {
		record.HardcoverPublishedYear = fallback.HardcoverPublishedYear
	}
	if record.HardcoverCoverURL == "" {
		record.HardcoverCoverURL = fallback.HardcoverCoverURL
	}
	if record.HardcoverPublisher == "" {
		record.HardcoverPublisher = fallback.HardcoverPublisher
	}
	if record.HardcoverASIN == "" {
		record.HardcoverASIN = fallback.HardcoverASIN
	}
	if record.HardcoverISBN == "" {
		record.HardcoverISBN = fallback.HardcoverISBN
	}
	if record.HardcoverSlug == "" {
		record.HardcoverSlug = fallback.HardcoverSlug
	}
	if record.HardcoverSeries == "" {
		record.HardcoverSeries = fallback.HardcoverSeries
	}
	if record.HardcoverSeries == fallback.HardcoverSeries && record.HardcoverSeriesNumber == "" {
		record.HardcoverSeriesNumber = fallback.HardcoverSeriesNumber
	}
	return record
}

func (s *Service) removeAttentionCandidateLocked(bookID string) {
	if s.attentionCandidates == nil {
		return
	}
	delete(s.attentionCandidates, bookID)
}

func (s *Service) updateOutcomeCandidateLocked(bookID string, record mismatch.BookMismatch) {
	outcome, ok := s.outcomeRecords[bookID]
	if !ok {
		return
	}
	if record.HardcoverBookID != outcome.HardcoverBookID {
		outcome.EditionID = ""
	}
	if record.Reason != "" {
		outcome.Reason = record.Reason
	}
	outcome.HardcoverBookID = record.HardcoverBookID
	outcome.HardcoverTitle = record.HardcoverTitle
	outcome.HardcoverAuthor = record.HardcoverAuthor
	outcome.HardcoverPublishedYear = record.HardcoverPublishedYear
	outcome.HardcoverCoverURL = record.HardcoverCoverURL
	outcome.HardcoverPublisher = record.HardcoverPublisher
	outcome.HardcoverASIN = record.HardcoverASIN
	outcome.HardcoverISBN = record.HardcoverISBN
	outcome.HardcoverSlug = record.HardcoverSlug
	outcome.HardcoverSeries = record.HardcoverSeries
	outcome.HardcoverSeriesNumber = record.HardcoverSeriesNumber
	s.outcomeRecords[bookID] = outcome
}

func firstNonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func normalizedSourceASIN(raw string) string {
	if asin, valid := audnex.CanonicalASIN(raw); valid {
		return asin
	}
	return strings.TrimSpace(raw)
}

// recordBookOutcomeWithMatchMethod atomically replaces the outcome for one ABS
// item and its category count. Repeated calls adjust the old category without
// inflating processed totals.
func (s *Service) recordBookOutcomeWithMatchMethod(book models.AudiobookshelfBook, outcome SyncOutcome, reason string, err error, hcBook *models.HardcoverBook, matchMethod string) {
	if book.ID == "" {
		return
	}
	if outcomeCountPointer(&OutcomeCounts{}, outcome) == nil {
		outcome = OutcomeFailed
		if reason == "" {
			reason = "invalid sync outcome"
		}
	}
	series, seriesNumber := audiobookshelfSeries(book.Media.Metadata)
	record := BookOutcomeRecord{
		BookID:       book.ID,
		Outcome:      outcome,
		Title:        book.Media.Metadata.Title,
		Author:       book.Media.Metadata.AuthorName,
		ASIN:         book.Media.Metadata.ASIN,
		ISBN:         book.Media.Metadata.ISBN,
		SourceASIN:   normalizedSourceASIN(book.Media.Metadata.ASIN),
		Format:       audiobookshelfDisplayFormat(book),
		Series:       series,
		SeriesNumber: seriesNumber,
		Reason:       reason,
		MatchMethod:  matchMethod,
		UpdatedAt:    time.Now().UTC(),
	}
	record.SourceISBN10, record.SourceISBN13 = isbn.Split(book.Media.Metadata.ISBN)
	if book.Media.CoverPath != "" && strings.TrimSpace(s.config.Audiobookshelf.URL) != "" {
		record.CoverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
	}
	if err != nil {
		record.Error = err.Error()
	}
	if hcBook != nil {
		record.HardcoverBookID = hcBook.ID
		record.EditionID = hcBook.EditionID
		populateHardcoverCandidate(&record, hcBook)
	}

	s.runStateMutex.Lock()
	defer s.runStateMutex.Unlock()
	if s.outcomeRecords == nil {
		s.outcomeRecords = make(map[string]BookOutcomeRecord)
	}
	s.ensureOutcomeStateLocked()
	if previous, exists := s.outcomeRecords[book.ID]; exists {
		if record.Reason == "" {
			record.Reason = previous.Reason
		}
		if record.MatchMethod == "" && record.Reason != mismatch.ReasonAudibleImportAvailable {
			record.MatchMethod = previous.MatchMethod
		}
		if record.Reason != mismatch.ReasonAudibleImportAvailable {
			if record.HardcoverBookID == "" {
				record.HardcoverBookID = previous.HardcoverBookID
			}
			if record.EditionID == "" {
				record.EditionID = previous.EditionID
			}
			mergeHardcoverCandidate(&record, &previous)
		}
		if count := outcomeCountPointer(&s.outcomeCounts, previous.Outcome); count != nil && *count > 0 {
			(*count)--
		}
	}
	s.outcomeRecords[book.ID] = record
	if count := outcomeCountPointer(&s.outcomeCounts, outcome); count != nil {
		(*count)++
	}
	now := record.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if s.lastProcessedAt.IsZero() || now.After(s.lastProcessedAt) {
		s.lastProcessedAt = now.UTC()
	}
	s.touchLastActivityLocked(now)
	if shouldPublishMismatchRecord(outcome, err) {
		s.upsertAttentionCandidateLocked(book, record)
	} else {
		s.removeAttentionCandidateLocked(book.ID)
	}
}

func populateHardcoverCandidate(record *BookOutcomeRecord, book *models.HardcoverBook) {
	if record == nil || book == nil {
		return
	}
	record.HardcoverBookID = firstNonEmpty(book.ID, record.HardcoverBookID)
	record.HardcoverTitle = book.Title
	if len(book.Authors) > 0 {
		authors := make([]string, 0, len(book.Authors))
		for _, author := range book.Authors {
			authors = append(authors, author.Name)
		}
		record.HardcoverAuthor = strings.Join(authors, ", ")
	}
	if book.ReleaseDate != "" {
		if date, err := time.Parse("2006-01-02", book.ReleaseDate); err == nil {
			record.HardcoverPublishedYear = date.Format("2006")
		}
	}
	record.HardcoverCoverURL = book.CoverImageURL
	record.HardcoverPublisher = book.Publisher
	record.HardcoverASIN = firstNonEmpty(book.EditionASIN, book.ASIN)
	record.HardcoverISBN = firstNonEmpty(book.EditionISBN13, firstNonEmpty(book.EditionISBN10, book.ISBN))
	record.HardcoverSlug = book.Slug
	record.HardcoverSeries = book.SeriesName
	record.HardcoverSeriesNumber = book.SeriesNumber
}

func mergeHardcoverCandidate(record, fallback *BookOutcomeRecord) {
	if record == nil || fallback == nil {
		return
	}
	record.HardcoverBookID = firstNonEmpty(record.HardcoverBookID, fallback.HardcoverBookID)
	record.HardcoverTitle = firstNonEmpty(record.HardcoverTitle, fallback.HardcoverTitle)
	record.HardcoverAuthor = firstNonEmpty(record.HardcoverAuthor, fallback.HardcoverAuthor)
	record.HardcoverPublishedYear = firstNonEmpty(record.HardcoverPublishedYear, fallback.HardcoverPublishedYear)
	record.HardcoverCoverURL = firstNonEmpty(record.HardcoverCoverURL, fallback.HardcoverCoverURL)
	record.HardcoverPublisher = firstNonEmpty(record.HardcoverPublisher, fallback.HardcoverPublisher)
	record.HardcoverASIN = firstNonEmpty(record.HardcoverASIN, fallback.HardcoverASIN)
	record.HardcoverISBN = firstNonEmpty(record.HardcoverISBN, fallback.HardcoverISBN)
	record.HardcoverSlug = firstNonEmpty(record.HardcoverSlug, fallback.HardcoverSlug)
	record.HardcoverSeries = firstNonEmpty(record.HardcoverSeries, fallback.HardcoverSeries)
	record.HardcoverSeriesNumber = firstNonEmpty(record.HardcoverSeriesNumber, fallback.HardcoverSeriesNumber)
}

// audiobookshelfDisplayFormat maps a library item to the format label shown in
// sync details. Audiobookshelf reports "book" as the media type for audiobooks
// and ebooks alike, so the media payload decides (see IsEbook).
func audiobookshelfDisplayFormat(book models.AudiobookshelfBook) string {
	if book.IsEbook() {
		return "Ebook"
	}
	return "Audiobook"
}

func audiobookshelfSeries(metadata models.AudiobookshelfMetadataStruct) (string, string) {
	seriesName := strings.TrimSpace(metadata.SeriesName)
	if len(metadata.Series) == 0 {
		return seriesName, ""
	}
	if name := strings.TrimSpace(metadata.Series[0].Name); name != "" {
		seriesName = name
	}
	return seriesName, strings.TrimSpace(metadata.Series[0].Sequence)
}

func audiobookshelfCoverURL(baseURL, bookID string) string {
	baseURL = sanitizeAudiobookshelfURL(baseURL)
	if baseURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/api/items/%s/cover", strings.TrimRight(baseURL, "/"), bookID)
}

// sanitizeAudiobookshelfURL removes credentials, query data, and fragments
// before an Audiobookshelf URL is exposed in a sync snapshot. Invalid URLs are
// omitted rather than echoed back, since they may contain credentials that
// cannot be safely parsed.
func sanitizeAudiobookshelfURL(raw string) string {
	if raw == "" {
		return ""
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if parsed.Opaque != "" {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

func sanitizeSnapshotAudiobookshelfURLs(snapshot *SyncSnapshot) {
	if snapshot == nil {
		return
	}

	snapshot.AudiobookshelfURL = sanitizeAudiobookshelfURL(snapshot.AudiobookshelfURL)
	for i := range snapshot.BookOutcomes {
		snapshot.BookOutcomes[i].CoverURL = sanitizeAudiobookshelfURL(snapshot.BookOutcomes[i].CoverURL)
		snapshot.BookOutcomes[i].HardcoverCoverURL = sanitizeAudiobookshelfURL(snapshot.BookOutcomes[i].HardcoverCoverURL)
	}
}

func (s *Service) dryRunEnabled() bool {
	return s.config != nil && s.config.Sync.DryRun
}

func cloneCollectionResults(results []collection.TargetResult) []collection.TargetResult {
	if results == nil {
		return nil
	}
	cloned := make([]collection.TargetResult, len(results))
	for i, result := range results {
		cloned[i] = result
		cloned[i].Added = slices.Clone(result.Added)
		cloned[i].Removed = slices.Clone(result.Removed)
		cloned[i].OrderedIDs = slices.Clone(result.OrderedIDs)
		if result.Ambiguous != nil {
			cloned[i].Ambiguous = make([]collection.AmbiguousEntry, len(result.Ambiguous))
			for j, entry := range result.Ambiguous {
				cloned[i].Ambiguous[j] = entry
				cloned[i].Ambiguous[j].ABSItemIDs = slices.Clone(entry.ABSItemIDs)
			}
		}
	}
	return cloned
}

func (s *Service) recordCollectionResult(result *collection.SyncResult, runErr error) {
	var results []collection.TargetResult
	collectionError := ""
	if result != nil {
		results = cloneCollectionResults(result.Targets)
		collectionError = result.Error
	}
	if collectionError == "" && runErr != nil {
		collectionError = runErr.Error()
	}

	s.runStateMutex.Lock()
	s.collectionResults = results
	s.collectionError = collectionError
	s.runStateMutex.Unlock()
}

// GetSnapshot returns one race-safe deep copy of the current run.
func (s *Service) GetSnapshot() SyncSnapshot {
	snapshot := SyncSnapshot{
		AudiobookshelfURL: s.config.Audiobookshelf.URL,
		BookOutcomes:      make([]BookOutcomeRecord, 0),
	}
	s.runStateMutex.RLock()
	defer s.runStateMutex.RUnlock()
	snapshot.RunID = s.runID
	snapshot.QueuedAt = s.queuedAt
	snapshot.ProcessingStartedAt = s.processingStartedAt
	snapshot.LastActivityAt = s.lastActivityAt
	snapshot.LastProcessedAt = s.lastProcessedAt
	snapshot.FinishedAt = s.finishedAt
	snapshot.DryRun = s.dryRunEnabled()
	snapshot.RunError = s.runError
	snapshot.State = s.runState
	snapshot.BooksTotal = s.booksTotal
	snapshot.ProcessedSoFar = s.outcomeCounts.Total()
	snapshot.UnattemptedCount = unattemptedCount(s.booksTotal, snapshot.ProcessedSoFar)
	snapshot.OutcomeCounts = s.outcomeCounts
	bookIDs := make([]string, 0, len(s.outcomeRecords))
	for bookID := range s.outcomeRecords {
		bookIDs = append(bookIDs, bookID)
	}
	sort.Strings(bookIDs)
	for _, bookID := range bookIDs {
		record := s.outcomeRecords[bookID]
		snapshot.BookOutcomes = append(snapshot.BookOutcomes, record)
	}
	snapshot.CollectionResults = cloneCollectionResults(s.collectionResults)
	snapshot.CollectionError = s.collectionError
	snapshot.CollectionOnly = s.collectionOnly
	sanitizeSnapshotAudiobookshelfURLs(&snapshot)
	return snapshot
}

// GetSnapshotStatus returns one race-safe scalar copy of the current run.
// Unlike GetSnapshot, it does not materialize per-book outcomes. This is the
// lightweight read path for aggregate status polling.
func (s *Service) GetSnapshotStatus() SyncSnapshot {
	s.runStateMutex.RLock()
	defer s.runStateMutex.RUnlock()

	processedCount := s.outcomeCounts.Total()
	return SyncSnapshot{
		RunID:               s.runID,
		QueuedAt:            s.queuedAt,
		ProcessingStartedAt: s.processingStartedAt,
		LastActivityAt:      s.lastActivityAt,
		LastProcessedAt:     s.lastProcessedAt,
		FinishedAt:          s.finishedAt,
		DryRun:              s.dryRunEnabled(),
		RunError:            s.runError,
		State:               s.runState,
		BooksTotal:          s.booksTotal,
		ProcessedSoFar:      processedCount,
		UnattemptedCount:    unattemptedCount(s.booksTotal, processedCount),
		OutcomeCounts:       s.outcomeCounts,
		CollectionError:     s.collectionError,
		CollectionOnly:      s.collectionOnly,
	}
}

func (s *Service) checkpointSnapshot() error {
	s.runStateMutex.RLock()
	callback := s.snapshotCheckpoint
	s.runStateMutex.RUnlock()
	if callback == nil {
		return nil
	}
	return callback(s.GetSnapshot())
}

func unattemptedCount(candidateTotal, processedCount int32) int32 {
	if candidateTotal <= processedCount {
		return 0
	}
	return candidateTotal - processedCount
}

// logSyncSummary logs a summary of the sync operation
func (s *Service) logSyncSummary() {
	s.runStateMutex.RLock()
	processedCount := s.outcomeCounts.Total()
	booksSynced := s.outcomeCounts.Synced
	notFoundCount := s.outcomeCounts.NotFound
	needsReviewCount := s.outcomeCounts.NeedsReview
	failedCount := s.outcomeCounts.Failed
	s.runStateMutex.RUnlock()

	// Log summary header
	s.log.Info("========================================", nil)
	s.log.Info("SYNC SUMMARY", nil)
	s.log.Info("========================================", nil)

	// Log total books processed
	s.log.Info(fmt.Sprintf("Total books processed: %d", processedCount), nil)
	s.log.Info(fmt.Sprintf("Books synced: %d", booksSynced), nil)
	if notFoundCount > 0 {
		s.log.Warn(fmt.Sprintf("Books not found in Hardcover: %d", notFoundCount), nil)
	}
	if needsReviewCount > 0 {
		s.log.Warn(fmt.Sprintf("Book mismatches found: %d", needsReviewCount), nil)
	}
	if failedCount > 0 {
		s.log.Warn(fmt.Sprintf("Book processing failures: %d", failedCount), nil)
	}

	// Log summary footer
	if notFoundCount == 0 && needsReviewCount == 0 && failedCount == 0 {
		s.log.Info("All books were successfully processed with no issues.", nil)
	}

	s.log.Info("========================================", nil)
}

// findOrCreateUserBookID finds or creates a user book ID for the given edition ID and status.
func (s *Service) findOrCreateUserBookID(ctx context.Context, editionID, status string) (int64, error) {
	return s.findOrCreateUserBookIDWithEdition(ctx, editionID, status, nil)
}

func (s *Service) findOrCreateUserBookIDWithEdition(ctx context.Context, editionID, status string, verifiedEdition *models.Edition) (int64, error) {
	s.log.Debug("Starting findOrCreateUserBookID", map[string]interface{}{
		"editionID": editionID,
		"status":    status,
	})

	editionIDInt, err := strconv.ParseInt(editionID, 10, 64)
	if err != nil {
		errMsg := fmt.Sprintf("invalid edition ID format: %v", err)
		s.log.Error(errMsg, map[string]interface{}{
			"editionID": editionID,
			"error":     err.Error(),
		})
		return 0, fmt.Errorf("invalid edition ID format: %w", err)
	}

	// Create a logger with context
	logCtx := s.log.With(map[string]interface{}{
		"editionID":    editionID,
		"editionIDInt": editionIDInt,
	})

	// The create-and-resync path supplies the edition it just verified. Other
	// callers retain the existing lookup behavior.
	edition := verifiedEdition
	if edition == nil || edition.ID != editionID {
		edition, err = s.hardcover.GetEdition(ctx, editionID)
		if err != nil {
			logCtx.Error("Failed to get edition details", map[string]interface{}{
				"error":     err.Error(),
				"editionID": editionID,
			})
			return 0, fmt.Errorf("failed to get edition details: %w", err)
		}
	}
	if edition == nil {
		err := errors.New("hardcover returned no edition details")
		reportProcessBookUserBookCreation(ctx, OutcomeFailed, "failed to get edition details", err)
		return 0, err
	}

	// Parse book ID
	bookID, err := strconv.ParseInt(edition.BookID, 10, 64)
	if err != nil {
		logCtx.Error("Invalid book ID format", map[string]interface{}{
			"error":   err.Error(),
			"book_id": edition.BookID,
		})
		return 0, fmt.Errorf("invalid book ID format: %w", err)
	}

	// FIRST: Check if there's already a user book for this book (any edition)
	// This prevents creating multiple user books for the same book with different editions
	logCtx.Debug("Checking for existing user book by book ID (any edition)", map[string]interface{}{
		"book_id": bookID,
	})

	existingUserBookID, err := s.findExistingUserBookForBook(ctx, bookID)
	if err != nil {
		logCtx.Warn("Failed to check for existing user book by book ID", map[string]interface{}{
			"error":   err.Error(),
			"book_id": bookID,
		})
		// Continue to edition-specific check if book-only check fails
	} else if existingUserBookID > 0 {
		logCtx.Debug("Found existing user book for same book, using it", map[string]interface{}{
			"book_id":               bookID,
			"existing_user_book_id": existingUserBookID,
			"requested_edition_id":  editionID,
		})

		// If the existing user_book is linked to a different edition, update it
		var existingUB *models.HardcoverBook
		var existingReads []hardcover.UserBookRead
		var ubErr error
		readsFetched := false
		if combined, ok := s.hardcover.(hardcoverUserBookWithReadsClient); ok {
			// The status and progress handlers need the reads next, so fetch them
			// with the user book instead of in a second request.
			existingUB, existingReads, ubErr = combined.GetUserBookWithReads(ctx, strconv.FormatInt(existingUserBookID, 10))
			readsFetched = ubErr == nil
			if ubErr != nil && ctx.Err() == nil {
				logCtx.Debug("Combined user book and reads lookup failed, falling back to separate queries", map[string]interface{}{
					"error": ubErr.Error(),
				})
				// The combined query is optional. Leave readsFetched false so the
				// status handler fetches reads after any edition correction.
				existingUB, ubErr = s.hardcover.GetUserBook(ctx, strconv.FormatInt(existingUserBookID, 10))
			}
		} else {
			existingUB, ubErr = s.hardcover.GetUserBook(ctx, strconv.FormatInt(existingUserBookID, 10))
		}
		if ubErr != nil {
			logCtx.Error("Failed to get existing user book details", map[string]interface{}{
				"error":                ubErr.Error(),
				"user_book_id":         existingUserBookID,
				"requested_edition_id": editionID,
			})
			return 0, fmt.Errorf("failed to get existing user book details: %w", ubErr)
		}
		if existingUB != nil && existingUB.EditionID != editionID {
			logCtx.Debug("Updating existing user book to correct edition", map[string]interface{}{
				"existing_user_book_id": existingUserBookID,
				"old_edition_id":        existingUB.EditionID,
				"new_edition_id":        editionID,
			})
			if s.config.Sync.DryRun {
				reportProcessBookEditionCorrection(ctx, OutcomeWouldSync, "would correct Hardcover user book edition", nil)
				setOperationUserBookSnapshot(ctx, int(existingUserBookID), existingUB)
			} else if edErr := s.hardcover.UpdateUserBookEdition(ctx, int(existingUserBookID), int(editionIDInt)); edErr != nil {
				if s.userBookCache != nil {
					s.userBookCache.InvalidateByUserBook(int(existingUserBookID))
				}
				logCtx.Warn("Failed to update user book edition", map[string]interface{}{
					"error": edErr.Error(),
				})
				reportProcessBookEditionCorrection(ctx, OutcomeFailed, "failed to correct Hardcover user book edition", edErr)
				return 0, withEditionBoundMutation(fmt.Errorf("failed to update user book edition: %w", edErr), editionID)
			} else {
				reportProcessBookEditionCorrection(ctx, OutcomeSynced, "corrected Hardcover user book edition", nil)
				snapshot := *existingUB
				applyEditionSnapshot(&snapshot, edition)
				if s.userBookCache != nil {
					s.userBookCache.InvalidateByUserBook(int(existingUserBookID))
				}
				setOperationUserBookSnapshot(ctx, int(existingUserBookID), &snapshot)
			}
		} else if existingUB != nil {
			// The common status/progress path consumes this within the same item sync.
			setOperationUserBookSnapshot(ctx, int(existingUserBookID), existingUB)
			// The reads were read before any mutation and the edition is unchanged,
			// so the handler can use them without asking Hardcover again.
			if readsFetched {
				setOperationUserBookReadsSnapshot(ctx, int(existingUserBookID), existingReads)
			}
		}

		return existingUserBookID, nil
	}

	// SECOND: If no user book exists for this book at all, check for the specific edition
	// This is for backward compatibility in case there's a user book with this specific edition
	logCtx.Debug("No existing user book found for book, checking for specific edition", map[string]interface{}{
		"editionID":    editionID,
		"editionIDInt": editionIDInt,
	})

	userBookID, err := s.getUserBookIDWithEdition(ctx, int(editionIDInt), edition)
	if err != nil {
		errMsg := fmt.Sprintf("Error checking for existing user book ID: %v", err)
		logCtx.Error(errMsg, map[string]interface{}{
			"error":     err,
			"editionID": editionID,
		})
		return 0, fmt.Errorf("error checking for existing user book ID: %w", err)
	}

	// If we found an existing user book ID for this specific edition, return it
	if userBookID > 0 {
		logCtx.Debug("Found existing user book ID for specific edition", map[string]interface{}{
			"editionID":    editionID,
			"editionIDInt": editionIDInt,
			"userBookID":   userBookID,
		})
		return int64(userBookID), nil
	}

	s.log.Debug("No existing user book ID found, will create new one", map[string]interface{}{
		"editionID": editionID,
	})

	// Creating a user book as FINISHED causes Hardcover to add a completed
	// read dated today. Create it as WANT_TO_READ instead so HandleFinishedBook
	// can add the Audiobookshelf-dated read before moving it to FINISHED.
	creationStatus := status
	if status == "FINISHED" {
		creationStatus = "WANT_TO_READ"
	}

	// If dry-run mode is enabled, log and return early without creating
	if s.config.Sync.DryRun {
		dryRunMsg := fmt.Sprintf("[DRY-RUN] Would create new user book with status: %s", creationStatus)
		logCtx.Info(dryRunMsg, map[string]interface{}{
			"status":        creationStatus,
			"target_status": status,
		})
		reportProcessBookUserBookCreation(ctx, OutcomeWouldSync, "would create Hardcover user book", nil)
		// CreateUserBook uses the same -1 sentinel; it must not be treated as a real user-book ID.
		return -1, nil
	}

	logCtx.Debug("Creating new user book with status", map[string]interface{}{
		"status":        creationStatus,
		"target_status": status,
	})

	// Create a new user book with the requested creation status.
	logCtx.Debug("Attempting to create new user book", map[string]interface{}{
		"status":        creationStatus,
		"target_status": status,
	})

	newUserBookID, err := s.createUserBookWithEdition(ctx, editionID, creationStatus, edition)
	if err != nil {
		// An insert can persist even when its response is lost or reports a
		// conflict. Recheck once while the request context is still usable and
		// continue with the existing row if it is now visible.
		if ctx.Err() == nil {
			recoveredUserBookID, lookupErr := s.getUserBookIDWithEdition(ctx, int(editionIDInt), edition)
			if lookupErr == nil && recoveredUserBookID > 0 {
				logCtx.Debug("Recovered existing user book after insert failure", map[string]interface{}{
					"userBookID": recoveredUserBookID,
				})
				return int64(recoveredUserBookID), nil
			}
		}
		reportProcessBookUserBookCreation(ctx, OutcomeFailed, "failed to create Hardcover user book", err)
		errMsg := fmt.Sprintf("Failed to create user book: %v", err)
		s.log.Error(errMsg, map[string]interface{}{
			"error":     err,
			"editionID": editionIDInt,
			"status":    creationStatus,
		})
		return 0, withEditionBoundMutation(fmt.Errorf("failed to create user book: %w", err), editionID)
	}

	// Convert the new user book ID to an integer64
	userBookID64, err := strconv.ParseInt(newUserBookID, 10, 64)
	if err != nil {
		reportProcessBookUserBookCreation(ctx, OutcomeFailed, "failed to parse created Hardcover user book ID", err)
		s.log.Error("Invalid user book ID format", map[string]interface{}{
			"error":      err,
			"userBookID": newUserBookID,
		})
		return 0, fmt.Errorf("invalid user book ID format: %w", err)
	}

	s.log.Debug("Successfully created new user book with status", map[string]interface{}{
		"editionID":  editionIDInt,
		"userBookID": userBookID64,
		"status":     creationStatus,
	})
	reportProcessBookUserBookCreation(ctx, OutcomeSynced, "created Hardcover user book", nil)

	return userBookID64, nil
}

type hardcoverEditionSnapshotUserBookClient interface {
	GetUserBookIDWithEdition(context.Context, int, *models.Edition) (int, error)
	CreateUserBookWithEdition(context.Context, string, string, *models.Edition) (string, error)
}

func (s *Service) getUserBookIDWithEdition(ctx context.Context, editionID int, edition *models.Edition) (int, error) {
	if client, ok := s.hardcover.(hardcoverEditionSnapshotUserBookClient); ok {
		return client.GetUserBookIDWithEdition(ctx, editionID, edition)
	}
	return s.hardcover.GetUserBookID(ctx, editionID)
}

func (s *Service) createUserBookWithEdition(ctx context.Context, editionID, status string, edition *models.Edition) (string, error) {
	if client, ok := s.hardcover.(hardcoverEditionSnapshotUserBookClient); ok {
		return client.CreateUserBookWithEdition(ctx, editionID, status, edition)
	}
	return s.hardcover.CreateUserBook(ctx, editionID, status)
}

// applyEditionSnapshot copies only edition attributes confirmed by the target edition read.
func applyEditionSnapshot(userBook *models.HardcoverBook, edition *models.Edition) {
	userBook.EditionID = edition.ID
	userBook.EditionASIN = edition.ASIN
	userBook.EditionISBN10 = edition.ISBN10
	userBook.EditionISBN13 = edition.ISBN13
}

// findExistingUserBookForBook checks if there's already a user book for this book (any edition)
func (s *Service) findExistingUserBookForBook(ctx context.Context, bookID int64) (int64, error) {
	if s.findExistingUserBookForBookFunc != nil {
		return s.findExistingUserBookForBookFunc(ctx, bookID)
	}

	// HardcoverClientInterface does not expose the book-level lookup helpers,
	// so use them when the configured implementation is the concrete client.
	if hcClient, ok := s.hardcover.(*hardcover.Client); ok {
		userID, err := hcClient.GetCurrentUserID(ctx)
		if err != nil {
			return 0, fmt.Errorf("failed to get current user ID: %w", err)
		}

		userBookID, err := hcClient.LookupUserBookByBookIDOnly(ctx, int(bookID), int(userID))
		if err != nil {
			return 0, fmt.Errorf("failed to lookup user book by book ID: %w", err)
		}

		return int64(userBookID), nil
	}

	// Fallback: return 0 (no existing user book)
	return 0, nil
}

// Sync performs a full synchronization between Audiobookshelf and Hardcover
func (s *Service) Sync(ctx context.Context) (err error) {
	s.mismatchCollector = mismatch.NewCollector()
	s.beginOutcomeRun()
	defer func() {
		if err == nil {
			// The context may be canceled after the final persistence check but
			// before the function returns. Prefer a truthful canceled terminal
			// phase over claiming completion in that window.
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
		}
		runState := RunPhaseCompleted
		if err != nil {
			runState = RunPhaseFailed
			if errors.Is(err, context.Canceled) {
				runState = RunPhaseCanceled
			}
		}
		s.transitionRunPhase(runState, err)
	}()

	// Load state only after acquiring the sidecar lock and hold it through all
	// per-book checkpoints and the final save. This prevents another CLI or web
	// process from loading the same old snapshot and overwriting this run.
	releaseState, lockErr := s.lockAndLoadState()
	if lockErr != nil {
		return lockErr
	}
	defer releaseStateOnReturn(releaseState, &err)

	// Mismatches are collected in the run-local collector and exported below.

	// Clear user book cache to ensure fresh edition-specific lookups
	s.hardcover.ClearUserBookCache()

	// Reset per-run guard map to avoid cross-run interference
	s.createdReadsMutex.Lock()
	s.createdReadsThisRun = make(map[int64]struct{})
	s.createdReadsMutex.Unlock()

	// Log the start of the sync
	s.log.Info("========================================", map[string]interface{}{
		"dry_run":          s.config.Sync.DryRun,
		"test_book_filter": s.config.Sync.TestBookFilter,
		"test_book_limit":  s.config.Sync.TestBookLimit,
	})
	s.log.Info("STARTING FULL SYNCHRONIZATION", nil)
	s.log.Info("========================================", nil)

	// Log service configuration (without accessing unexported fields directly)
	s.log.Debug("SYNC CONFIGURATION", nil)
	s.log.Debug("========================================", nil)
	s.log.Debug("Audiobookshelf Configuration", map[string]interface{}{
		"audiobookshelf_url":       s.config.Audiobookshelf.URL,
		"has_audiobookshelf_token": s.config.Audiobookshelf.Token != "",
	})

	s.log.Debug("Hardcover Configuration", map[string]interface{}{
		"has_hardcover_token": s.config.Hardcover.Token != "",
	})

	s.log.Debug("Sync Settings", map[string]interface{}{
		"minimum_progress":  s.config.Sync.MinimumProgress,
		"sync_want_to_read": s.config.Sync.SyncWantToRead,
		"sync_owned":        s.config.Sync.SyncOwned,
		"include_ebooks":    s.config.Sync.IncludeEbooks,
	})

	s.log.Debug("========================================", nil)

	// Initialize the total books limit from config
	totalBooksLimit := s.config.Sync.TestBookLimit

	// Log configuration for debugging
	s.log.Debug("Configuration for debugging", map[string]interface{}{
		"audiobookshelf_url":       s.config.Audiobookshelf.URL,
		"has_audiobookshelf_token": s.config.Audiobookshelf.Token != "",
		"has_hardcover_token":      s.config.Hardcover.Token != "",
		"minimum_progress":         s.config.Sync.MinimumProgress,
		"sync_want_to_read":        s.config.Sync.SyncWantToRead,
		"test_book_limit":          s.config.Sync.TestBookLimit,
	})

	// Fetch user progress data from Audiobookshelf
	s.log.Info("Fetching user progress data from Audiobookshelf...", nil)
	userProgress, progressErr := s.audiobookshelf.GetUserProgress(ctx)
	var userProgressRunError error
	if progressErr != nil {
		userProgressRunError = fmt.Errorf("failed to fetch user progress data: %w", progressErr)
		ctx = context.WithValue(ctx, userProgressUnavailableContextKey{}, true)
		s.log.Warn("Failed to fetch user progress data; only books with reliable embedded progress will be processed", map[string]interface{}{
			"error": progressErr,
		})
	} else {
		s.log.Debug("Fetched user progress data", map[string]interface{}{
			"media_progress_items": len(userProgress.MediaProgress),
			"listening_sessions":   len(userProgress.ListeningSessions),
		})
	}

	// Get all libraries from Audiobookshelf
	s.log.Info("Fetching libraries from Audiobookshelf...", nil)
	libraries, err := s.audiobookshelf.GetLibraries(ctx)
	if err != nil {
		s.log.Error("Failed to fetch libraries", map[string]interface{}{
			"error": err,
		})
		if userProgressRunError != nil {
			return errors.Join(userProgressRunError, fmt.Errorf("failed to fetch libraries: %w", err))
		}
		return fmt.Errorf("failed to fetch libraries: %w", err)
	}

	s.log.Info("Found libraries", map[string]interface{}{
		"libraries_count": len(libraries),
	})

	// Filter libraries based on configuration
	filteredLibraries := make([]audiobookshelf.AudiobookshelfLibrary, 0, len(libraries))
	skippedLibraries := make([]string, 0)
	for _, library := range libraries {
		if s.shouldSyncLibrary(&library) {
			filteredLibraries = append(filteredLibraries, library)
		} else {
			skippedLibraries = append(skippedLibraries, library.Name)
		}
	}

	// Log library filtering results
	if len(s.config.Sync.Libraries.Include) > 0 || len(s.config.Sync.Libraries.Exclude) > 0 {
		s.log.Debug("Library filtering applied", map[string]interface{}{
			"total_libraries":    len(libraries),
			"filtered_libraries": len(filteredLibraries),
			"skipped_libraries":  len(skippedLibraries),
			"include_filter":     s.config.Sync.Libraries.Include,
			"exclude_filter":     s.config.Sync.Libraries.Exclude,
		})
		if len(skippedLibraries) > 0 {
			s.log.Debug("Skipped libraries", map[string]interface{}{
				"skipped_library_names": skippedLibraries,
			})
		}
	} else {
		s.log.Debug("No library filtering configured, processing all libraries", nil)
		filteredLibraries = libraries
	}

	// Track total books processed across all libraries
	totalBooksProcessed := 0
	attemptedLibraries := make(map[string]bool)
	precountedItems := make(map[string][]models.AudiobookshelfBook, len(filteredLibraries))
	// A library fetch failure means its candidates were never observed. Keep
	// that run-level error separate instead of fabricating per-book outcomes.
	libraryErrors := make(map[string]error)

	// Pre-count all library items so BooksTotal is available immediately
	// in the status endpoint, showing 345/345 instead of counting up from 0.
	for i := range filteredLibraries {
		items, countErr := s.audiobookshelf.GetLibraryItems(ctx, filteredLibraries[i].ID)
		if countErr != nil {
			s.log.Warn("Failed to pre-count library items", map[string]interface{}{
				"library_id": filteredLibraries[i].ID,
				"error":      countErr,
			})
			libraryErrors[filteredLibraries[i].ID] = fmt.Errorf(
				"failed to pre-count library %q (%s): %w",
				filteredLibraries[i].Name,
				filteredLibraries[i].ID,
				countErr,
			)
			continue
		}
		precountedItems[filteredLibraries[i].ID] = items
		s.recordLibraryCandidateTotal(filteredLibraries[i].ID, len(items))
	}

	// Log the test book limit if it's set
	if totalBooksLimit > 0 {
		s.log.Debug("Test book limit is active", map[string]interface{}{
			"test_book_limit": totalBooksLimit,
		})
	}

	// Setup and pre-counting remain queued. Once the processing loop is about
	// to begin, publish the running phase even when no candidates were found so
	// every successful run follows the legal queued -> running path.
	s.transitionRunPhase(RunPhaseRunning, nil)
	if checkpointErr := s.checkpointSnapshot(); checkpointErr != nil {
		return fmt.Errorf("%w before processing: %w", errSnapshotCheckpoint, checkpointErr)
	}

	// Process each filtered library
	for i := range filteredLibraries {
		// Skip processing if we've reached the limit
		if totalBooksLimit > 0 && totalBooksProcessed >= totalBooksLimit {
			s.log.Debug("Reached test book limit before processing library", map[string]interface{}{
				"limit":             totalBooksLimit,
				"already_processed": totalBooksProcessed,
			})
			break
		}

		// Process the library and get the number of books processed
		attemptedLibraries[filteredLibraries[i].ID] = true
		var processed int
		var err error
		if items, ok := precountedItems[filteredLibraries[i].ID]; ok {
			processed, err = s.processLibraryItems(ctx, &filteredLibraries[i], items, totalBooksLimit-totalBooksProcessed, userProgress)
		} else {
			// A failed pre-count is retried through the established processing
			// path so its existing run-level error behavior is preserved.
			processed, err = s.processLibrary(ctx, &filteredLibraries[i], totalBooksLimit-totalBooksProcessed, userProgress)
		}
		if err != nil {
			s.log.Error("Failed to process library", map[string]interface{}{
				"error":      err,
				"library_id": filteredLibraries[i].ID,
			})
			if errors.Is(err, errStateCheckpoint) ||
				errors.Is(err, errSnapshotCheckpoint) ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			libraryErrors[filteredLibraries[i].ID] = fmt.Errorf(
				"failed to process library %q (%s): %w",
				filteredLibraries[i].Name,
				filteredLibraries[i].ID,
				err,
			)
			continue
		}
		delete(libraryErrors, filteredLibraries[i].ID)

		totalBooksProcessed += processed

		// Log progress
		if totalBooksLimit > 0 {
			s.log.Debug("Progress towards test book limit", map[string]interface{}{
				"processed": totalBooksProcessed,
				"limit":     totalBooksLimit,
			})

			if totalBooksProcessed >= totalBooksLimit {
				s.log.Debug("Successfully reached test book limit, stopping processing", map[string]interface{}{
					"limit":     totalBooksLimit,
					"processed": totalBooksProcessed,
				})
				break
			}
		}
	}

	// Report progress and library acquisition failures to the caller after
	// healthy libraries have had a chance to finish. Unseen library items stay
	// out of the per-book denominator because no processing attempt occurred.
	var libraryRunError error
	for i := range filteredLibraries {
		if libraryErr, ok := libraryErrors[filteredLibraries[i].ID]; ok && attemptedLibraries[filteredLibraries[i].ID] {
			if libraryRunError == nil {
				libraryRunError = libraryErr
			} else {
				libraryRunError = errors.Join(libraryRunError, libraryErr)
			}
		}
	}
	if userProgressRunError != nil && libraryRunError != nil {
		err = fmt.Errorf("sync completed with run-level errors: %w", errors.Join(userProgressRunError, fmt.Errorf("one or more libraries could not be synchronized: %w", libraryRunError)))
	} else if userProgressRunError != nil {
		err = userProgressRunError
	} else if libraryRunError != nil {
		err = fmt.Errorf("one or more libraries could not be synchronized: %w", libraryRunError)
	}

	// Save progress state before collection phase so collections see
	// committed progress and collection failure cannot overwrite it.
	if !s.config.Sync.DryRun {
		if saveErr := s.state.Save(s.statePath); saveErr != nil {
			s.log.Error("Failed to save sync state", map[string]interface{}{
				"error": saveErr.Error(),
			})
			stateErr := fmt.Errorf("failed to save final sync state: %w", saveErr)
			if err != nil {
				return errors.Join(err, stateErr)
			}
			return stateErr
		}
	} else {
		s.log.Info("[DRY-RUN] Skipping sync state save", nil)
	}

	if !s.config.Sync.DryRun {
		if cacheErr := s.userBookCache.Save(); cacheErr != nil {
			s.log.Warn("Failed to save persistent user book cache", map[string]interface{}{
				"error": cacheErr.Error(),
			})
		} else {
			s.log.Debug("Saved persistent user book cache", nil)
		}
	} else {
		s.log.Info("[DRY-RUN] Skipping persistent cache saves", nil)
	}

	// Collection phase (runs after progress save, while still in running
	// so RequestCancellation remains effective).
	if s.collectionService != nil && s.config.Sync.Collections.Enabled {
		collResult, collErr := s.collectionService.Sync(ctx)
		s.recordCollectionResult(collResult, collErr)
		if collErr != nil {
			s.log.Error("Collection sync failed", map[string]interface{}{"error": collErr.Error()})
		}
	}

	// A cancellation observed before persistence must not be reported as a
	// completed finalization. Later persistence failures still transition the
	// run from finalizing to failed and retain the partial outcome snapshot.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !s.transitionRunPhase(RunPhaseFinalizing, nil) {
		return context.Canceled
	}
	if checkpointErr := s.checkpointSnapshot(); checkpointErr != nil {
		return fmt.Errorf("%w before finalization: %w", errSnapshotCheckpoint, checkpointErr)
	}

	// Save only this run's mismatches. The collector serializes the shared
	// output-directory cleanup/write lifecycle across profile runs.
	if err := s.mismatchCollector.SaveToFile(ctx, s.hardcover, "", s.config); err != nil {
		s.log.Error("Failed to save mismatch files", map[string]interface{}{
			"error": err,
		})
		// Don't return error here as the sync itself completed successfully
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		if err != nil {
			err = errors.Join(err, ctxErr)
		} else {
			err = ctxErr
		}
	}

	// Log the sync summary
	s.logSyncSummary()

	if err != nil {
		s.log.Error("Sync completed with errors", map[string]interface{}{"error": err})
		return err
	}
	s.log.Info("Sync completed successfully", nil)

	return nil
}

// shouldSyncLibrary determines if a library should be synced based on configuration
func (s *Service) shouldSyncLibrary(library *audiobookshelf.AudiobookshelfLibrary) bool {
	// If include list is specified, only sync libraries in the include list
	if len(s.config.Sync.Libraries.Include) > 0 {
		for _, included := range s.config.Sync.Libraries.Include {
			// Match by name (case-insensitive) or ID
			if strings.EqualFold(included, library.Name) || included == library.ID {
				return true
			}
		}
		// If include list is specified but library is not in it, don't sync
		return false
	}

	// If exclude list is specified, don't sync libraries in the exclude list
	if len(s.config.Sync.Libraries.Exclude) > 0 {
		for _, excluded := range s.config.Sync.Libraries.Exclude {
			// Match by name (case-insensitive) or ID
			if strings.EqualFold(excluded, library.Name) || excluded == library.ID {
				return false
			}
		}
	}

	// Default: sync all libraries if no filtering is configured
	return true
}

// processLibrary processes a library and returns the number of books processed
func (s *Service) processLibrary(ctx context.Context, library *audiobookshelf.AudiobookshelfLibrary, maxBooks int, userProgress *models.AudiobookshelfUserProgress) (int, error) {
	// Get all items from the library
	items, err := s.audiobookshelf.GetLibraryItems(ctx, library.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to get library items: %w", err)
	}

	return s.processLibraryItems(ctx, library, items, maxBooks, userProgress)
}

func (s *Service) processLibraryItems(ctx context.Context, library *audiobookshelf.AudiobookshelfLibrary, items []models.AudiobookshelfBook, maxBooks int, userProgress *models.AudiobookshelfUserProgress) (int, error) {
	// Create a logger with library context
	libraryLog := s.log.With(map[string]interface{}{
		"library_id":   library.ID,
		"library_name": library.Name,
	})

	libraryLog.Info("Processing library", nil)
	libraryLog.Info("Found items in library", map[string]interface{}{
		"library_id":   library.ID,
		"library_name": library.Name,
		"items_count":  len(items),
	})
	s.recordLibraryCandidateTotal(library.ID, len(items))

	// If we have a maxBooks limit, apply it
	if maxBooks > 0 && len(items) > maxBooks {
		libraryLog.Debug("Limiting number of books to process based on remaining test book limit", map[string]interface{}{
			"original_count": len(items),
			"limit":          maxBooks,
		})
		items = items[:maxBooks]
	}

	// Process each item in the library
	processed := 0
	for itemIndex, book := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return processed, ctxErr
		}
		if book.ID == "" {
			libraryLog.Warn("Skipping library item without an ID", map[string]interface{}{
				"item_position": itemIndex + 1,
			})
			continue
		}
		if userProgressUnavailable(ctx) && !hasReliableEmbeddedProgress(book) {
			libraryLog.Debug("Skipping book because Audiobookshelf user progress is unavailable", map[string]interface{}{
				"item_id": book.ID,
			})
			continue
		}

		// Process the item
		err := s.processBook(ctx, book, userProgress)
		// Count every attempted book toward the caller's test-book limit,
		// including attempts that return an error.
		processed++
		if checkpointErr := s.checkpointState(book.ID); checkpointErr != nil {
			return processed, checkpointErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return processed, ctxErr
		}
		if err != nil {
			// Check if this is ErrSkippedBook - which we still count as processed
			// since we've recorded a mismatch and updated state for these books
			if err == ErrSkippedBook {
				libraryLog.Debug("Book was skipped but counted as processed", map[string]interface{}{
					"item_id": book.ID,
				})
			} else {
				libraryLog.Error("Failed to process item", map[string]interface{}{
					"error":   err,
					"item_id": book.ID,
				})
			}
			continue
		}
	}

	libraryLog.Info("Finished processing library", map[string]interface{}{
		"library_id":   library.ID,
		"library_name": library.Name,
		"processed":    processed,
	})

	return processed, nil
}

// checkpointState persists progress after each book so completed work survives
// cancellation or process termination before the full sync finishes.
func (s *Service) checkpointState(bookID string) error {
	var stateErr error
	if !s.config.Sync.DryRun && s.state.IsDirty() {
		if err := s.state.Save(s.statePath); err != nil {
			s.log.Error("Failed to checkpoint sync state", map[string]interface{}{
				"book_id":    bookID,
				"state_path": s.statePath,
				"error":      err.Error(),
			})
			stateErr = fmt.Errorf("%w after book %s: %w", errStateCheckpoint, bookID, err)
		}
	}

	snapshotErr := s.checkpointSnapshot()
	if stateErr != nil {
		if snapshotErr != nil {
			return errors.Join(stateErr, fmt.Errorf("%w after book %s: %w", errSnapshotCheckpoint, bookID, snapshotErr))
		}
		return stateErr
	}
	if snapshotErr != nil {
		return fmt.Errorf("%w after book %s: %w", errSnapshotCheckpoint, bookID, snapshotErr)
	}
	return nil
}

// enhanceBookProgressFromUserData populates book progress fields from the
// Audiobookshelf /api/me response (mediaProgress or listening sessions).
// The library items endpoint does not include per-user progress.
func (s *Service) enhanceBookProgressFromUserData(book *models.AudiobookshelfBook, userProgress *models.AudiobookshelfUserProgress, log *logger.Logger) *logger.Logger {
	if userProgress == nil {
		return log
	}

	var bestProgress *struct {
		ID            string  `json:"id"`
		LibraryItemID string  `json:"libraryItemId"`
		UserID        string  `json:"userId"`
		IsFinished    bool    `json:"isFinished"`
		Progress      float64 `json:"progress"`
		CurrentTime   float64 `json:"currentTime"`
		Duration      float64 `json:"duration"`
		StartedAt     int64   `json:"startedAt"`
		FinishedAt    int64   `json:"finishedAt"`
		LastUpdate    int64   `json:"lastUpdate"`
		TimeListening float64 `json:"timeListening"`
	}

	for i := range userProgress.MediaProgress {
		if userProgress.MediaProgress[i].LibraryItemID == book.ID {
			if bestProgress == nil || userProgress.MediaProgress[i].LastUpdate > bestProgress.LastUpdate {
				bestProgress = &userProgress.MediaProgress[i]
			}
		}
	}

	if bestProgress != nil {
		log = log.With(map[string]interface{}{
			"has_media_progress": true,
			"progress":           bestProgress.Progress,
			"is_finished":        bestProgress.IsFinished,
			"last_update":        bestProgress.LastUpdate,
		})

		book.Progress.CurrentTime = bestProgress.CurrentTime
		book.Progress.IsFinished = bestProgress.IsFinished
		book.Progress.FinishedAt = bestProgress.FinishedAt
		book.Progress.StartedAt = bestProgress.StartedAt

		log.Debug("Using enhanced progress from media progress data", map[string]interface{}{
			"current_time": book.Progress.CurrentTime,
			"finished_at":  book.Progress.FinishedAt,
		})
		return log
	}

	var bestSession *struct {
		ID            string `json:"id"`
		UserID        string `json:"userId"`
		LibraryItemID string `json:"libraryItemId"`
		MediaType     string `json:"mediaType"`
		MediaMetadata struct {
			Title  string `json:"title"`
			Author string `json:"author"`
		} `json:"mediaMetadata"`
		Duration    float64 `json:"duration"`
		CurrentTime float64 `json:"currentTime"`
		Progress    float64 `json:"progress"`
		IsFinished  bool    `json:"isFinished"`
		StartedAt   int64   `json:"startedAt"`
		UpdatedAt   int64   `json:"updatedAt"`
	}

	for i := range userProgress.ListeningSessions {
		session := &userProgress.ListeningSessions[i]
		if session.LibraryItemID == book.ID &&
			(bestSession == nil || session.UpdatedAt > bestSession.UpdatedAt) {
			bestSession = session
		}
	}

	if bestSession != nil {
		log = log.WithFields(map[string]interface{}{
			"has_session_progress": true,
			"session_progress":     bestSession.Progress,
			"session_finished":     bestSession.IsFinished,
			"session_updated":      bestSession.UpdatedAt,
		})

		book.Progress.CurrentTime = bestSession.CurrentTime
		book.Progress.IsFinished = bestSession.IsFinished

		log.Debug("Using progress from listening session", map[string]interface{}{
			"current_time": book.Progress.CurrentTime,
		})
		return log
	}

	log.Debug("No enhanced progress data found in /api/me response", nil)
	return log
}

// reconcileSavedAssociationOwnership reconciles ownership for an item from its
// saved association when active_progress_only is enabled. It is used by the
// early skip guards so ownership is independent of reading-progress decisions.
func (s *Service) reconcileSavedAssociationOwnership(ctx context.Context, book models.AudiobookshelfBook) {
	if !s.config.Sync.ActiveProgressOnly || !s.config.Sync.SyncOwned {
		return
	}
	saved := s.savedAssociationHardcoverBook(book)
	if saved == nil {
		return
	}
	s.reconcileBookOwnership(ctx, saved, book)
}

// savedAssociationHardcoverBook returns the Hardcover book and edition saved for
// an item when its association still matches the Audiobookshelf identifiers. It
// makes no Hardcover request and returns nil when there is no usable match.
func (s *Service) savedAssociationHardcoverBook(book models.AudiobookshelfBook) *models.HardcoverBook {
	if s.state == nil {
		return nil
	}
	association, ok := s.state.GetAssociation(book.ID)
	if !ok || !associationMatchesBook(association, book) || strings.TrimSpace(association.HardcoverBookID) == "" {
		return nil
	}
	return &models.HardcoverBook{
		ID:        association.HardcoverBookID,
		EditionID: association.HardcoverEditionID,
	}
}

// processBook processes a single book and updates its status in Hardcover.
func (s *Service) processBook(ctx context.Context, book models.AudiobookshelfBook, userProgress *models.AudiobookshelfUserProgress) error {
	return s.processBookWithVerifiedEdition(ctx, book, userProgress, nil)
}

func (s *Service) processBookWithVerifiedEdition(ctx context.Context, book models.AudiobookshelfBook, userProgress *models.AudiobookshelfUserProgress, verifiedEdition *models.Edition) error {
	ctx = withOperationUserBookSnapshots(ctx)
	// Create a logger with book context at the start of the function
	bookTitle := book.Media.Metadata.Title
	authorName := ""
	if book.Media.Metadata.AuthorName != "" {
		authorName = book.Media.Metadata.AuthorName
	}

	bookLog := s.log.WithFields(map[string]interface{}{
		"book_id": book.ID,
		"title":   bookTitle,
		"author":  authorName,
	})

	// Track whether processing reached a countable result while the outcome
	// hint drives one exclusive per-item record. Mutations discovered while
	// matching are tracked separately so a later no-op cannot hide them.
	var bookProcessed bool
	var outcomeHint SyncOutcome
	var outcomeReason string
	var outcomeError error
	ownershipState := &processBookOwnershipState{}
	editionCorrectionState := &processBookOwnershipState{}
	userBookCreationState := &processBookOwnershipState{}
	var (
		hcBook                       *models.HardcoverBook
		findErr                      error
		editionID                    string
		stateKey                     string
		matchMethod                  string
		verifiedDurableISBNMatch     *models.HardcoverBook
		durableISBNVerificationRun   bool
		verifiedAudiobookISBNMatch   *models.HardcoverBook
		audiobookISBNVerificationRun bool
		postMatchVerificationFailed  bool
		ownershipReconciled          bool
		associationReused            bool
		savedMatchMethod             string
	)
	setOutcome := func(outcome SyncOutcome, reason string) {
		// A completed mutation is authoritative. Later no-op guards can run
		// after stale-reread closure and must not downgrade it.
		if (outcome == OutcomeAlreadyCurrent || outcome == OutcomeSkipped) &&
			(outcomeHint == OutcomeSynced || outcomeHint == OutcomeFailed || outcomeHint == OutcomeWouldSync) {
			return
		}
		outcomeHint = outcome
		outcomeReason = reason
	}
	ctx = context.WithValue(ctx, processBookOutcomeReporterKey{}, processBookOutcomeReporter(setOutcome))
	ctx = context.WithValue(ctx, processBookOwnershipStateKey{}, ownershipState)
	ctx = context.WithValue(ctx, processBookEditionCorrectionStateKey{}, editionCorrectionState)
	ctx = context.WithValue(ctx, processBookUserBookCreationStateKey{}, userBookCreationState)
	defer func() {
		for _, mutationState := range []*processBookOwnershipState{ownershipState, editionCorrectionState, userBookCreationState} {
			switch mutationState.outcome {
			case OutcomeFailed:
				if outcomeHint != OutcomeFailed {
					outcomeHint = OutcomeFailed
					outcomeReason = mutationState.reason
				}
				if outcomeError == nil {
					outcomeError = mutationState.err
				}
			case OutcomeSynced:
				if outcomeHint == "" || outcomeHint == OutcomeAlreadyCurrent || outcomeHint == OutcomeSkipped {
					outcomeHint = OutcomeSynced
					outcomeReason = mutationState.reason
				}
			case OutcomeWouldSync:
				if outcomeHint == "" || outcomeHint == OutcomeAlreadyCurrent || outcomeHint == OutcomeSkipped {
					outcomeHint = OutcomeWouldSync
					outcomeReason = mutationState.reason
				}
			}
		}
		if outcomeHint == "" {
			if bookProcessed {
				if s.config.Sync.DryRun {
					outcomeHint = OutcomeWouldSync
				} else {
					outcomeHint = OutcomeSynced
				}
			} else {
				outcomeHint = OutcomeSkipped
			}
		}
		s.recordBookOutcomeWithMatchMethod(book, outcomeHint, outcomeReason, outcomeError, hcBook, matchMethod)
		bookLog.Debug("Book processing outcome recorded", map[string]interface{}{
			"outcome":          outcomeHint,
			"processed_so_far": s.processedOutcomeTotal(),
		})
	}()

	bookLog.Debug("Starting book processing")

	// Media type filtering: skip ebooks unless explicitly enabled
	if book.IsEbook() && !s.config.Sync.IncludeEbooks {
		bookLog.Info("Skipping ebook because include_ebooks is disabled", map[string]interface{}{
			"media_type":     book.MediaType,
			"include_ebooks": s.config.Sync.IncludeEbooks,
		})
		bookProcessed = false // not counted as synced
		setOutcome(OutcomeSkipped, "ebook excluded by configuration")
		return ErrSkippedBook
	}

	// Every Hardcover lookup for this item, including mismatch enrichment,
	// must resolve editions of the item's own reading format.
	ctx = hardcover.WithReadingFormat(ctx, book.ReadingFormat())

	// Enhance book progress from the /api/me endpoint before any sync checks.
	// The library items endpoint does not include per-user progress, so
	// book.Progress.CurrentTime is always 0 unless enhanced here.
	bookLog = s.enhanceBookProgressFromUserData(&book, userProgress, bookLog)

	// Apply test book filter if configured - do this before any expensive lookups
	if s.config.Sync.TestBookFilter != "" {
		// Check if the book title contains the filter string (case-insensitive)
		if !strings.Contains(strings.ToLower(bookTitle), strings.ToLower(s.config.Sync.TestBookFilter)) {
			bookLog.Debugf("Skipping book as it doesn't match test book filter: %s", s.config.Sync.TestBookFilter)
			bookProcessed = false // Explicitly mark as not processed when skipping due to filter
			setOutcome(OutcomeSkipped, "book filter")
			// Don't return here, let the deferred function handle the counter
			return nil
		}
		bookLog.Debugf("Book matches test book filter, processing: %s", map[string]interface{}{
			"filter":  s.config.Sync.TestBookFilter,
			"dry_run": s.config.Sync.DryRun,
		})
	}

	// Saved history belongs to a previous mutation, independent of today's ABS
	// target. Repair it before missing-date, unread, and incremental guards.
	hadPendingDateRestoration := s.state.HasFinishedDateRestoration(book.ID)
	if s.config.Sync.DryRun && hadPendingDateRestoration {
		setOutcome(OutcomeWouldSync, "would restore Hardcover finished read dates")
	}
	if !s.config.Sync.DryRun {
		preservedDNF := false
		for userBookID, dates := range s.state.GetItemFinishedDateRestorations(book.ID) {
			id, err := strconv.ParseInt(userBookID, 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("invalid pending finished-date user book ID %q", userBookID)
			}
			deferred, err := s.recoverFinishedReadDates(ctx, id, dates)
			if err != nil {
				outcomeError = err
				setOutcome(OutcomeFailed, "failed to restore Hardcover finished history")
				return err
			}
			preservedDNF = preservedDNF || deferred
		}
		if preservedDNF {
			// A pending repair for a preserved DNF user book must remain eligible
			// for retry, but matching the current Audiobookshelf target would repeat
			// this work on every incremental run. Recovery fetched the status without
			// caching it, so the next attempt will observe a later DNF change.
			bookProcessed = false
			setOutcome(OutcomeSkipped, "preserved Hardcover DNF status during finished-date recovery")
			return nil
		}
	}

	// A missing completion date cannot be represented safely in Hardcover. In
	// particular, creating a FINISHED user book makes Hardcover create a read
	// dated today. Exclude these books before new matching, ownership, edition,
	// mismatch, read, or status work until a date is available. Restoring saved
	// history from a previous mutation above intentionally precedes this guard.
	// This is the single gate for undated finished books: nothing
	// downstream (findBookInHardcover, processFoundBook, HandleFinishedBook)
	// re-checks, and book.Progress is not modified after this point.
	progress := 0.0
	if book.Media.Duration > 0 {
		// For finished books, use 1.0 (100%) instead of CurrentTime/Duration
		// because Audiobookshelf sometimes reports CurrentTime as 0 for finished
		// books.
		if book.Progress.IsFinished {
			progress = 1.0
		} else {
			progress = book.Progress.CurrentTime / book.Media.Duration
		}
	}
	targetStatus := s.determineBookStatus(progress, book.Progress.IsFinished, book.Progress.FinishedAt)
	// Active-progress mode must reach the listening-session policy even when
	// ownership is disabled. For an undated finished book, still allow matching;
	// the active policy will suppress every reading-state write.
	activeDiscovery := s.config.Sync.ActiveProgressOnly
	if isFinishedWithoutFinishedAt(targetStatus, book.Progress.IsFinished, book.Progress.FinishedAt) && !activeDiscovery {
		bookProcessed = false
		setOutcome(OutcomeSkipped, "finished book has no Audiobookshelf finished_at")
		bookLog.Warn("Skipping Hardcover matching because Audiobookshelf finished_at is missing", nil)
		return nil
	}

	// Skip books that haven't been started unless ProcessUnreadBooks is true.
	// This must happen before any Hardcover lookup so that a broad library pass
	// doesn't spend API capacity (or create mismatch records) on books this
	// profile has opted out of processing.
	// Don't skip finished books even if CurrentTime is 0 (they have progress=1.0).
	if book.Progress.CurrentTime <= 0 && !s.config.Sync.ProcessUnreadBooks && !book.Progress.IsFinished && !activeDiscovery {
		bookLog.Debug("Skipping unstarted book before Hardcover lookup", map[string]interface{}{
			"current_time": book.Progress.CurrentTime,
			"book_id":      book.ID,
		})
		bookProcessed = false // Explicitly mark as not processed when skipping unread books
		setOutcome(OutcomeSkipped, "unread book")
		return nil
	}

	// Early filtering for incremental sync - check if book needs syncing
	if !s.config.Sync.ActiveProgressOnly && s.config.Sync.Incremental && !hadPendingDateRestoration {
		// Re-resolve association-free audiobooks before trusting a checkpoint.
		// Identifier matches keep progress checkpoints so an unchanged, freshly
		// resolved edition can skip writes at the post-match guard. A fallback
		// must still discover a mapping or ISBN that becomes available later.
		reResolveAudiobookIdentifiers := false
		if s.state != nil && book.ReadingFormat() == models.ReadingFormatAudiobook {
			if _, hasAssociation := s.state.GetAssociation(book.ID); !hasAssociation {
				_, validASIN := audnex.CanonicalASIN(book.Media.Metadata.ASIN)
				reResolveAudiobookIdentifiers = validASIN || len(isbnSearchCandidates(book.Media.Metadata.ISBN)) > 0
				if !reResolveAudiobookIdentifiers {
					s.state.InvalidateItemCheckpoints(book.ID)
				}
			}
		}

		// Calculate current progress and status
		currentProgress := 0.0
		if book.Media.Duration > 0 { // Ensure duration is not zero to avoid division by zero
			// For finished books, use 1.0 (100%) instead of CurrentTime/Duration
			// because Audiobookshelf sometimes reports CurrentTime as 0 for finished books
			if book.Progress.IsFinished {
				currentProgress = 1.0
			} else {
				currentProgress = book.Progress.CurrentTime / book.Media.Duration
			}
		}

		// Determine current status based on progress
		currentStatus := s.determineBookStatus(currentProgress, book.Progress.IsFinished, book.Progress.FinishedAt)

		// Create preliminary state key (we'll update it with edition ID later if found)
		preliminaryStateKey := book.ID

		// Check if this book needs syncing based on changes
		minChangeThreshold := 0.0
		if book.Media.Duration > 0 {
			// Convert seconds to progress ratio only if duration is valid
			minChangeThreshold = float64(s.config.Sync.MinChangeThreshold) / book.Media.Duration
		}

		if !reResolveAudiobookIdentifiers && !s.state.NeedsSync(preliminaryStateKey, currentProgress, currentStatus, minChangeThreshold) {
			bookLog.Debug("Skipping book - no significant changes since last sync", map[string]interface{}{
				"current_progress": currentProgress,
				"current_status":   currentStatus,
				"change_threshold": minChangeThreshold,
			})
			bookProcessed = false // Explicitly mark as not processed when skipping due to no changes
			if hcBook == nil {
				hcBook = s.savedAssociationHardcoverBook(book)
				if hcBook != nil {
					association, _ := s.state.GetAssociation(book.ID)
					matchMethod = savedAssociationMatchMethod(association)
				}
			}
			// Ownership is independent of reading progress. Reconcile it from the
			// saved association before the incremental no-change skip.
			s.reconcileSavedAssociationOwnership(ctx, book)
			setOutcome(OutcomeAlreadyCurrent, "incremental state is current")
			return nil
		}

		bookLog.Debug("Book needs syncing - changes detected", map[string]interface{}{
			"current_progress": currentProgress,
			"current_status":   currentStatus,
			"change_threshold": minChangeThreshold,
		})
	}

	// An audiobook below the minimum progress depends only on Audiobookshelf
	// data, so skip it before spending Hardcover requests on a match that cannot
	// be used, after opted-out unread audiobooks are skipped above. With unread
	// processing enabled, matching can report attention items even when there is
	// no want-to-read status to apply; the post-match guard skips status writes.
	// Ebooks keep the later post-match skip because their verified match and
	// ownership are saved even when the item is not synced. A saved match is shown
	// when one exists.
	if !s.config.Sync.ActiveProgressOnly && book.ReadingFormat() == models.ReadingFormatAudiobook && progress < s.config.Sync.MinimumProgress && progress > 0 {
		bookLog.Debug("Skipping audiobook below minimum progress before Hardcover lookup", map[string]interface{}{
			"progress":         progress,
			"minimum_progress": s.config.Sync.MinimumProgress,
		})
		bookProcessed = false
		hcBook = s.savedAssociationHardcoverBook(book)
		// Ownership is independent of reading progress. Reconcile it from the
		// saved association before the below-minimum skip.
		s.reconcileSavedAssociationOwnership(ctx, book)
		setOutcome(OutcomeSkipped, "below minimum progress threshold")
		return nil
	}

	// Find the book in Hardcover to get the edition ID
	var foundByASIN bool
	if s.state != nil {
		if association, exists := s.state.GetAssociation(book.ID); exists {
			associationReused = associationMatchesBook(association, book)
			savedMatchMethod = savedAssociationMatchMethod(association)
		}
	}
	// ISBN/title matches are checked again before mutation. Keep a newly found
	// ISBN out of local state until that second lookup has confirmed it.
	var asinResult *hardcover.ASINLookupResult
	var matchedISBN isbnCandidate
	hcBook, findErr, foundByASIN, asinResult = s.findBookInHardcoverWithMatchSource(ctx, book, associationWriteASINOnly, &matchedISBN)
	if findErr == nil && hcBook != nil {
		switch {
		case asinResult != nil:
			matchMethod = string(asinResult.MatchKind)
		case associationReused:
			matchMethod = savedMatchMethod
		case !foundByASIN && hcBook.EditionID != "":
			matchMethod = "isbn"
		}
	}
	if findErr != nil {
		if errors.Is(findErr, errAudibleImportAvailable) {
			setOutcome(OutcomeNeedsReview, mismatch.ReasonAudibleImportAvailable)
			s.recordBookOutcomeWithMatchMethod(book, OutcomeNeedsReview, mismatch.ReasonAudibleImportAvailable, nil, nil, "")
			s.publishAudibleImportAvailableMismatch(book)
			bookProcessed = true
			return nil
		}
		// Handle mismatch case (found by title/author)
		if errors.Is(findErr, errHardcoverTitleOnly) ||
			(hcBook != nil && errors.Is(findErr, errHardcoverLookupFailed)) {
			if errors.Is(findErr, errHardcoverLookupFailed) {
				outcomeError = findErr
				setOutcome(OutcomeFailed, "identifier lookup failed; title candidate requires review")
				// Publish the technical failure before optional enrichment.
				s.recordBookOutcomeWithMatchMethod(book, OutcomeFailed, outcomeReason, outcomeError, hcBook, matchMethod)
			} else {
				matchMethod = "title_author"
				setOutcome(OutcomeNeedsReview, "found by title/author only - manual verification required")
				// Publish the attention item before optional Hardcover enrichment.
				s.recordBookOutcomeWithMatchMethod(book, OutcomeNeedsReview, outcomeReason, nil, hcBook, matchMethod)
			}
			// Try to find the book by title/author to get the Hardcover book details
			if hcBook == nil {
				if enrichedBook, _ := s.findBookInHardcoverByTitleAuthor(ctx, book); enrichedBook != nil {
					hcBook = enrichedBook
				}
			}
			foundByTitleAuthor := hcBook != nil

			// Build cover URL if cover path is available
			coverURL := ""
			if book.Media.CoverPath != "" {
				coverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
			}

			mismatchReason := "Found by title/author only - manual verification required"
			if errors.Is(findErr, errHardcoverLookupFailed) {
				mismatchReason = outcomeReason
			}

			// Extract ISBN10 and ISBN13 from the ISBN
			isbn10, isbn13 := isbn.Split(book.Media.Metadata.ISBN)

			// Create mismatch with both Audiobookshelf and Hardcover details
			mismatchData := mismatch.BookMismatch{
				BookID:          book.ID,
				ABSItemID:       book.ID,
				Title:           book.Media.Metadata.Title,
				Subtitle:        book.Media.Metadata.Subtitle,
				Author:          book.Media.Metadata.AuthorName,
				Narrator:        book.Media.Metadata.NarratorName,
				ASIN:            book.Media.Metadata.ASIN,
				ISBN:            book.Media.Metadata.ISBN,
				ISBN10:          isbn10,
				ISBN13:          isbn13,
				Abridged:        book.Media.Metadata.Abridged,
				LibraryID:       book.LibraryID,
				PublishedYear:   book.Media.Metadata.PublishedYear,
				DurationSeconds: int(book.Media.Duration),
				CoverURL:        coverURL,
				Publisher:       book.Media.Metadata.Publisher,
				Reason:          mismatchReason,
				Timestamp:       time.Now().Unix(),
				CreatedAt:       time.Now(),
			}
			// An ebook item is exported as an ebook edition, as AddWithMetadata does;
			// an audiobook keeps its unset formats.
			if book.IsEbook() {
				mismatchData.MarkEbook()
			}

			// Add Hardcover book details if available
			if foundByTitleAuthor {
				// Map Hardcover book fields to the mismatch
				mismatchData.HardcoverBookID = hcBook.ID
				mismatchData.HardcoverTitle = hcBook.Title

				// Handle authors (join multiple authors with commas if present)
				if len(hcBook.Authors) > 0 {
					authors := make([]string, 0, len(hcBook.Authors))
					for _, author := range hcBook.Authors {
						authors = append(authors, author.Name)
					}
					authorString := strings.Join(authors, ", ")
					mismatchData.HardcoverAuthor = authorString
					bookLog.Debugf("Setting hardcover_author to: %s", authorString)
				}

				// Extract year from release date if available
				if hcBook.ReleaseDate != "" {
					if year, err := time.Parse("2006-01-02", hcBook.ReleaseDate); err == nil {
						yearStr := year.Format("2006")
						mismatchData.HardcoverPublishedYear = yearStr
						bookLog.Debugf("Setting hardcover_published_year to: %s", yearStr)
					}
				}

				if hcBook.CoverImageURL != "" {
					mismatchData.HardcoverCoverURL = hcBook.CoverImageURL
					bookLog.Debugf("Setting hardcover_cover_url to: %s", hcBook.CoverImageURL)
				}

				// Slug
				if hcBook.Slug != "" {
					mismatchData.HardcoverSlug = hcBook.Slug
					bookLog.Debugf("Setting hardcover_slug to: %s", hcBook.Slug)
				}

				// Only set Hardcover publisher when we have a confirmed edition match via identifiers (ASIN/ISBN)
				if hcBook.Publisher != "" {
					asinMatch := hcBook.EditionASIN != "" && mismatchData.ASIN != "" && strings.EqualFold(hcBook.EditionASIN, mismatchData.ASIN)
					isbnMatch := (hcBook.EditionISBN13 != "" && mismatchData.ISBN13 != "" && strings.EqualFold(hcBook.EditionISBN13, mismatchData.ISBN13)) ||
						(hcBook.EditionISBN10 != "" && mismatchData.ISBN10 != "" && strings.EqualFold(hcBook.EditionISBN10, mismatchData.ISBN10)) ||
						(hcBook.EditionISBN13 != "" && mismatchData.ISBN != "" && strings.EqualFold(hcBook.EditionISBN13, mismatchData.ISBN)) ||
						(hcBook.EditionISBN10 != "" && mismatchData.ISBN != "" && strings.EqualFold(hcBook.EditionISBN10, mismatchData.ISBN))
					if asinMatch || isbnMatch {
						mismatchData.HardcoverPublisher = hcBook.Publisher
						bookLog.Debugf("Setting hardcover_publisher to: %s (confirmed by identifiers)", hcBook.Publisher)
					} else {
						bookLog.Debug("Skipping hardcover_publisher: no confirmed edition identifier match", map[string]interface{}{
							"hc_edition_asin": hcBook.EditionASIN,
							"hc_isbn13":       hcBook.EditionISBN13,
							"hc_isbn10":       hcBook.EditionISBN10,
							"abs_asin":        mismatchData.ASIN,
							"abs_isbn":        mismatchData.ISBN,
							"abs_isbn13":      mismatchData.ISBN13,
							"abs_isbn10":      mismatchData.ISBN10,
						})
					}
				}

				// Add any available identifiers
				if hcBook.ASIN != "" {
					mismatchData.HardcoverASIN = hcBook.ASIN
					bookLog.Debugf("Setting hardcover_asin to: %s", hcBook.ASIN)
				}

				// Prefer ISBN13, fall back to ISBN10
				if hcBook.EditionISBN13 != "" {
					mismatchData.HardcoverISBN = hcBook.EditionISBN13
					bookLog.Debugf("Setting hardcover_isbn to: %s (ISBN-13)", hcBook.EditionISBN13)
				} else if hcBook.EditionISBN10 != "" {
					mismatchData.HardcoverISBN = hcBook.EditionISBN10
					bookLog.Debugf("Setting hardcover_isbn to: %s (ISBN-10)", hcBook.EditionISBN10)
				}

				bookLog.Debugf("Including Hardcover book details in mismatch: book_id=%s, title=%s, author=%s",
					hcBook.ID, hcBook.Title, mismatchData.HardcoverAuthor)
			} else {
				bookLog.Warnf("No Hardcover book details available for mismatch")
			}

			bookLog.Debug("Recording title/author mismatch", map[string]interface{}{
				"reason":              mismatchData.Reason,
				"hardcover_book_id":   mismatchData.HardcoverBookID,
				"hardcover_title":     mismatchData.HardcoverTitle,
				"hardcover_author":    mismatchData.HardcoverAuthor,
				"hardcover_book_slug": mismatchData.HardcoverSlug,
			})
			// Replace the initial lightweight record with any details already
			// available from the title/author candidate. The run collector below
			// remains separate from the live status snapshot.
			s.enrichAttentionCandidate(mismatchData)

			// Determine editionID from Hardcover result if available to improve enrichment accuracy
			edID := ""
			if hcBook != nil && hcBook.EditionID != "" {
				edID = hcBook.EditionID
			}

			// Keep an incomplete identifier lookup in the operator mismatch export
			// while its exclusive outcome remains a technical failure.
			if errors.Is(findErr, errHardcoverLookupFailed) {
				s.addMismatch(mismatchData)
			} else {
				// Preserve the existing enrichment path for completed title-only lookups.
				enrichedMismatch := s.addMismatchWithMetadata(
					mismatch.MediaMetadata{
						Title:         book.Media.Metadata.Title,
						Subtitle:      book.Media.Metadata.Subtitle,
						AuthorName:    book.Media.Metadata.AuthorName,
						NarratorName:  book.Media.Metadata.NarratorName,
						Publisher:     book.Media.Metadata.Publisher,
						PublishedYear: book.Media.Metadata.PublishedYear,
						ISBN:          book.Media.Metadata.ISBN,
						ASIN:          book.Media.Metadata.ASIN,
						CoverURL:      coverURL,
						Duration:      book.Media.Duration,
						LibraryID:     book.LibraryID,
						FolderID:      "",
						ReadingFormat: book.ReadingFormat(),
						Abridged:      book.Media.Metadata.Abridged,
					},
					book.ID,
					edID,
					"Found by title/author only - manual verification required",
					book.Media.Duration,
					book.ID,
					s.config.Audiobookshelf.AudnexusRegion,
				)
				enrichedMismatch.BookID = book.ID
				enrichedMismatch = mergeMissingCandidateDetails(enrichedMismatch, mismatchData)
				s.enrichAttentionCandidate(enrichedMismatch)
				if enrichedMismatch.HardcoverBookID != "" && hcBook != nil {
					enrichedHCBook := *hcBook
					enrichedHCBook.ID = enrichedMismatch.HardcoverBookID
					hcBook = &enrichedHCBook
				}
			}
			bookLog.Info("Book found by title/author - recorded as mismatch")

			// Set the book as processed
			bookProcessed = true

			// Return early as we don't need to process this book further
			return nil
		} else {
			outcomeError = findErr
			lookupOutcome := classifyBookLookupOutcome(findErr)
			reason := bookLookupOutcomeReason(book, findErr)
			setOutcome(lookupOutcome, reason)
			// Publish the lookup result before mismatch enrichment so status
			// readers observe the outcome and attention candidate atomically.
			s.recordBookOutcomeWithMatchMethod(book, lookupOutcome, reason, findErr, hcBook, matchMethod)
			bookLog.Warn("Book lookup did not produce a usable match", map[string]interface{}{
				"error": findErr.Error(),
			})
			bookProcessed = false
			return nil
		}
	} else if hcBook != nil {
		// Book was found successfully
		bookProcessed = true
		if hcBook.EditionID != "" {
			editionID = hcBook.EditionID
		}
		if book.ReadingFormat() == models.ReadingFormatAudiobook && matchMethod == "isbn" &&
			!associationReused && len(isbnSearchCandidates(book.Media.Metadata.ISBN)) > 0 {
			// Confirm fresh audiobook ISBN matches again before
			// mutation. Keep a value snapshot to ensure the second lookup still
			// identifies the same book and edition.
			firstMatch := *hcBook
			verifiedAudiobookISBNMatch = &firstMatch
			audiobookISBNVerificationRun = true
		}
	}

	// Create a composite key for state tracking: bookID:editionID
	stateKey = book.ID
	if editionID != "" {
		stateKey = fmt.Sprintf("%s:%s", book.ID, editionID)
	}

	// Add edition info to log context
	bookLog = bookLog.With(map[string]interface{}{
		"state_key": stateKey,
	})

	// Confirm a fresh durable ISBN match before the incremental no-op guard.
	// Save only the stable result; defer processFoundBook until the item is
	// eligible to update reading state.
	newEbookMatch := hcBook != nil && !foundByASIN && !associationReused && book.ReadingFormat() == models.ReadingFormatEbook
	newAudiobookISBNMatch := hcBook != nil && matchMethod == "isbn" && !associationReused &&
		book.ReadingFormat() == models.ReadingFormatAudiobook && strings.TrimSpace(book.Media.Metadata.ASIN) == ""
	if newEbookMatch || newAudiobookISBNMatch {
		durableISBNVerificationRun = true
		firstMatch := *hcBook
		var confirmedByASIN bool
		var confirmedASINResult *hardcover.ASINLookupResult
		if newAudiobookISBNMatch {
			hcBook, findErr = s.verifyAudiobookISBNMatch(ctx, matchedISBN, &firstMatch, book.ID)
		} else {
			hcBook, findErr, confirmedByASIN, confirmedASINResult = s.findBookInHardcoverWithASINMatch(ctx, book, associationWriteNone)
		}
		if newEbookMatch && findErr == nil && hcBook != nil && (firstMatch.ID != hcBook.ID || firstMatch.EditionID != hcBook.EditionID) {
			findErr = fmt.Errorf("%w: Hardcover match changed between lookups for ABS item %s", errHardcoverLookupFailed, book.ID)
		}
		if findErr != nil {
			postMatchVerificationFailed = true
		} else {
			verifiedDurableISBNMatch = hcBook
			if confirmedByASIN {
				s.recordVerifiedASINAssociation(book, confirmedASINResult)
			} else {
				s.recordVerifiedISBNAssociation(book, hcBook)
			}
		}
	}

	// Ebook ISBN matches reconcile after their stable confirmation. Audiobook
	// ISBN matches wait until the post-match skip guards pass, so an item that
	// remains needs-review does not mutate Hardcover ownership.
	if hasValidHardcoverOwnershipIDs(hcBook) && !postMatchVerificationFailed {
		if book.ReadingFormat() == models.ReadingFormatEbook {
			s.reconcileBookOwnership(ctx, hcBook, book)
			ownershipReconciled = true
		}
	}

	// Log start of processing
	bookLog.Debug("Starting to process book", nil)
	bookLog.Debug("Book details", map[string]interface{}{
		"book_id": book.ID,
		"title":   bookTitle,
		"author":  book.Media.Metadata.AuthorName,
	})

	// Check if we should skip this book based on incremental sync
	if !s.config.Sync.ActiveProgressOnly && s.config.Sync.Incremental && !postMatchVerificationFailed && !hadPendingDateRestoration {
		// Calculate current progress
		currentProgress := 0.0
		if book.Media.Duration > 0 {
			// For finished books, use 1.0 (100%) instead of CurrentTime/Duration
			// because Audiobookshelf sometimes reports CurrentTime as 0 for finished books
			if book.Progress.IsFinished {
				currentProgress = 1.0
			} else if book.Progress.CurrentTime > 0 {
				currentProgress = book.Progress.CurrentTime / book.Media.Duration
			}
		}

		// Get the last sync state for this book using the composite key
		bookState, exists := s.state.Books[stateKey]
		if exists && !s.config.Sync.DryRun {
			// Normalize legacy percentage values stored in state if necessary
			storedProgress := bookState.LastProgress
			if storedProgress > 1.0 {
				storedProgress = storedProgress / 100.0
			}

			// Check if progress has changed significantly (more than 1%)
			progressChanged := math.Abs(currentProgress-storedProgress) > 0.01

			// Check if status has changed
			currentStatus := s.determineBookStatus(currentProgress, book.Progress.IsFinished, book.Progress.FinishedAt)
			statusChanged := currentStatus != bookState.Status

			// Check if there's any activity that would require an update
			lastActivity := int64(0)
			if book.Progress.FinishedAt > 0 {
				lastActivity = book.Progress.FinishedAt / 1000 // ABS timestamps are in ms, state is in seconds
			} else if book.Progress.StartedAt > 0 {
				lastActivity = book.Progress.StartedAt / 1000
			}
			activityChanged := lastActivity > bookState.LastUpdated

			// If nothing has changed, skip this book
			if !progressChanged && !statusChanged && !activityChanged {
				bookLog.Debug("Skipping unchanged book in incremental sync mode", map[string]interface{}{
					"last_updated":     time.Unix(bookState.LastUpdated, 0).Format(time.RFC3339),
					"last_progress":    bookState.LastProgress,
					"current_progress": currentProgress,
					"last_status":      bookState.Status,
					"current_status":   currentStatus,
				})
				bookProcessed = false // Explicitly mark as not processed when skipping due to no changes
				// Ownership is independent of reading progress. Reconcile it from
				// the saved association before the incremental no-change skip.
				s.reconcileSavedAssociationOwnership(ctx, book)
				setOutcome(OutcomeAlreadyCurrent, "incremental state is current")
				return nil
			}

			bookLog.Debug("Processing changed book", map[string]interface{}{
				"progress_changed": progressChanged,
				"status_changed":   statusChanged,
				"activity_changed": activityChanged,
				"last_progress":    bookState.LastProgress,
				"current_progress": currentProgress,
				"last_status":      bookState.Status,
				"current_status":   currentStatus,
			})
		}
	}

	// Update logger with progress information
	bookLog = bookLog.With(map[string]interface{}{
		"progress":       progress,
		"current_time":   book.Progress.CurrentTime,
		"total_duration": book.Media.Duration,
		"is_finished":    book.Progress.IsFinished,
		"finished_at":    book.Progress.FinishedAt,
	})

	bookLog.Debug("Calculated book progress", nil)

	// Skip books below minimum progress threshold
	if !s.config.Sync.ActiveProgressOnly && !postMatchVerificationFailed && progress < s.config.Sync.MinimumProgress && progress > 0 {
		bookLog.Debug("Progress below minimum threshold, skipping update", map[string]interface{}{
			"progress":         progress,
			"minimum_progress": s.config.Sync.MinimumProgress,
		})
		bookProcessed = false
		setOutcome(OutcomeSkipped, "below minimum progress threshold")
		return nil
	}

	if !s.config.Sync.ActiveProgressOnly && !postMatchVerificationFailed && targetStatus == "" {
		setOutcome(OutcomeSkipped, "no Hardcover status required for current progress")
		return nil
	}

	// Log what we're going to do (regardless of dry-run)
	action := "skip"
	switch targetStatus {
	case "FINISHED":
		action = "mark as FINISHED"
	case "IN_PROGRESS":
		action = "update reading progress"
	case "WANT_TO_READ":
		if s.config.Sync.SyncWantToRead {
			action = "mark as WANT_TO_READ"
		} else {
			action = "skip (WANT_TO_READ sync disabled)"
		}
	}

	// Add optional fields to the logger
	logFields := map[string]interface{}{
		"action":       action,
		"status":       targetStatus,
		"progress":     progress,
		"current_time": book.Progress.CurrentTime,
		"duration":     book.Media.Duration,
		"is_finished":  book.Progress.IsFinished,
		"finished_at":  book.Progress.FinishedAt,
	}

	// Add optional fields if they exist
	if book.Media.Metadata.ASIN != "" {
		logFields["asin"] = book.Media.Metadata.ASIN
	}
	if book.Media.Metadata.ISBN != "" {
		logFields["isbn"] = book.Media.Metadata.ISBN
	}

	// Log the planned action with progress details
	bookLog.Debug("Processing book with calculated progress", logFields)

	// Use the target status determined earlier
	status := targetStatus

	bookLog.Debug("Determined book status", map[string]interface{}{
		"is_finished": book.Progress.IsFinished,
		"finished_at": book.Progress.FinishedAt,
		"progress":    progress,
		"status":      status,
	})

	// Preserve the established second lookup for ISBN/title matches, which
	// revalidates those results before mutation. An ASIN match is already
	// confirmed by the format-scoped lookup and must not depend on a positive
	// cache to avoid repeating the same external request.
	if durableISBNVerificationRun {
		if verifiedDurableISBNMatch != nil {
			hcBook, findErr = s.processFoundBook(ctx, verifiedDurableISBNMatch, book)
		}
	} else if audiobookISBNVerificationRun {
		hcBook, findErr = s.verifyAudiobookISBNMatch(ctx, matchedISBN, verifiedAudiobookISBNMatch, book.ID)
	} else if !foundByASIN {
		hcBook, findErr, _, _ = s.findBookInHardcoverWithASINMatch(ctx, book, associationWriteNone)
	}
	if findErr != nil {
		if errors.Is(findErr, errAudibleImportAvailable) {
			// A first ASIN response can carry a BookError with only a Hardcover
			// book ID. If the confirming lookup then conclusively misses, discard
			// that incomplete candidate and publish the same import opportunity as
			// the initial lookup path without title search or Audnex enrichment.
			hcBook = nil
			matchMethod = ""
			outcomeError = nil
			setOutcome(OutcomeNeedsReview, mismatch.ReasonAudibleImportAvailable)
			s.recordBookOutcomeWithMatchMethod(book, OutcomeNeedsReview, mismatch.ReasonAudibleImportAvailable, nil, nil, "")
			s.publishAudibleImportAvailableMismatch(book)
			bookProcessed = true
			return nil
		}
		outcomeError = findErr
		lookupOutcome := classifyBookLookupOutcome(findErr)
		reason := bookLookupOutcomeReason(book, findErr)
		setOutcome(lookupOutcome, reason)
		// This is the second lookup after the initial match. Publish the
		// conclusive or technical result before the synchronous mismatch
		// enrichment below, which may wait on Audnex.
		s.recordBookOutcomeWithMatchMethod(book, lookupOutcome, reason, findErr, hcBook, matchMethod)
		bookLog.Error("Error finding book in Hardcover, skipping", map[string]interface{}{
			"error": findErr,
		})

		// Build cover URL if cover path is available
		coverURL := ""
		if book.Media.CoverPath != "" {
			coverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
		}

		// Get book ID from hcBook if available, otherwise try to get from BookError
		bookID := ""
		editionID := ""
		if hcBook != nil {
			bookID = hcBook.ID
			editionID = hcBook.EditionID
		} else {
			// Check if this is a BookError with a book ID
			var bookErr *hardcover.BookError
			if findErr != nil && errors.As(findErr, &bookErr) && bookErr.BookID != "" {
				bookID = bookErr.BookID
				bookLog.Debug("Found book ID in BookError", map[string]interface{}{
					"book_id": bookID,
					"error":   bookErr.Error(),
				})
			}
		}

		// Record mismatch with error details
		enrichedMismatch := s.addMismatchWithMetadata(
			mismatch.MediaMetadata{
				Title:         book.Media.Metadata.Title,
				Subtitle:      book.Media.Metadata.Subtitle,
				AuthorName:    book.Media.Metadata.AuthorName,
				NarratorName:  book.Media.Metadata.NarratorName,
				Publisher:     book.Media.Metadata.Publisher,
				PublishedYear: book.Media.Metadata.PublishedYear,
				ISBN:          book.Media.Metadata.ISBN,
				ASIN:          book.Media.Metadata.ASIN,
				CoverURL:      coverURL,
				Duration:      book.Media.Duration,
				LibraryID:     book.LibraryID,
				FolderID:      "",
				ReadingFormat: book.ReadingFormat(),
				Abridged:      book.Media.Metadata.Abridged,
			},
			bookID,    // Use the book ID if available
			editionID, // Use the edition ID if available
			reason,
			book.Media.Duration,
			book.ID,
			s.config.Audiobookshelf.AudnexusRegion,
		)
		enrichedMismatch.BookID = book.ID
		if shouldPublishMismatchRecord(lookupOutcome, findErr) {
			s.enrichAttentionCandidate(enrichedMismatch)
		}
		// Keep the incremental checkpoint for this attempted item. The SKIPPED status
		// does not suppress a retry because the next run's target status differs;
		// the outcome record retains the more precise technical failure.
		if stateKey == "" {
			stateKey = book.ID
		}
		progressPct := 0.0
		if book.Media.Duration > 0 {
			progressPct = (book.Progress.CurrentTime / book.Media.Duration) * 100
		}
		if !s.config.Sync.DryRun {
			if updated := s.state.UpdateBook(stateKey, progressPct, "SKIPPED"); updated {
				s.state.SetHasProgressSeconds(stateKey)
				bookLog.Debug("Updated book state to SKIPPED", map[string]interface{}{
					"progress": progressPct,
				})
			}
		}
		// Ownership is independent of reading progress. Reconcile it from the
		// saved association before the lookup-failure skip.
		s.reconcileSavedAssociationOwnership(ctx, book)
		return ErrSkippedBook // Skip this book but continue with others
	}

	// Check if book was found but has no edition ID
	if hcBook != nil && hcBook.EditionID == "" {
		const reason = "book found without a verified edition"
		setOutcome(OutcomeNeedsReview, reason)
		// Publish the attention item before enrichment and mismatch-file export.
		s.recordBookOutcomeWithMatchMethod(book, OutcomeNeedsReview, reason, nil, hcBook, matchMethod)
		errMsg := "book found by title/author search but no edition ID available"
		bookLog.Warn(errMsg, map[string]interface{}{
			"book_id": hcBook.ID,
			"title":   hcBook.Title,
		})

		// Build cover URL if cover path is available
		coverURL := ""
		if book.Media.CoverPath != "" {
			coverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
		}

		// Record mismatch for book without edition
		enrichedMismatch := s.addMismatchWithMetadata(
			mismatch.MediaMetadata{
				Title:         book.Media.Metadata.Title,
				Subtitle:      book.Media.Metadata.Subtitle,
				AuthorName:    book.Media.Metadata.AuthorName,
				NarratorName:  book.Media.Metadata.NarratorName,
				Publisher:     book.Media.Metadata.Publisher,
				PublishedYear: book.Media.Metadata.PublishedYear,
				ISBN:          book.Media.Metadata.ISBN,
				ASIN:          book.Media.Metadata.ASIN,
				CoverURL:      coverURL,
				Duration:      book.Media.Duration,
				LibraryID:     book.LibraryID,
				FolderID:      "",
				ReadingFormat: book.ReadingFormat(),
				Abridged:      book.Media.Metadata.Abridged,
			},
			hcBook.ID, // Use the book ID we found
			"",        // No edition ID
			errMsg,
			book.Media.Duration,
			book.ID,
			s.config.Audiobookshelf.AudnexusRegion,
		)
		enrichedMismatch.BookID = book.ID
		s.enrichAttentionCandidate(enrichedMismatch)

		// Update the state to track this book with current progress
		progressPct := 0.0
		if book.Media.Duration > 0 {
			progressPct = (book.Progress.CurrentTime / book.Media.Duration) * 100
		}
		if !s.config.Sync.DryRun {
			if updated := s.state.UpdateBook(stateKey, progressPct, "NO_EDITION"); updated {
				s.state.SetHasProgressSeconds(stateKey)
				bookLog.Debug("Updated book state to NO_EDITION", map[string]interface{}{
					"progress": progressPct,
				})
			}
		}
		// Ownership is independent of reading progress when the active-progress
		// policy is enabled. Preserve legacy flag-off behavior otherwise.
		if s.config.Sync.ActiveProgressOnly && !ownershipReconciled {
			s.reconcileBookOwnership(ctx, hcBook, book)
			ownershipReconciled = true
		}
		return ErrSkippedBook
	}

	if hcBook == nil {
		const reason = "no suitable Hardcover book found"
		setOutcome(OutcomeNotFound, reason)
		// Keep the conclusive no-result visible even if the attention enrichment
		// and file-export path below is slow.
		s.recordBookOutcomeWithMatchMethod(book, OutcomeNotFound, reason, findErr, nil, matchMethod)
		errMsg := "could not find book in Hardcover"
		if book.Media.Metadata.Title == "" {
			errMsg = "book title is empty, cannot search by title/author"
		}
		bookLog.Error(errMsg, map[string]interface{}{
			"book_id": book.ID,
			"title":   book.Media.Metadata.Title,
			"author":  book.Media.Metadata.AuthorName,
			"isbn":    book.Media.Metadata.ISBN,
			"asin":    book.Media.Metadata.ASIN,
		})

		// Build cover URL if cover path is available
		coverURL := ""
		if book.Media.CoverPath != "" {
			coverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
		}

		// Initialize with empty IDs since hcBook is nil
		bookID := ""
		editionID := ""

		// Record mismatch for book not found
		s.addMismatchWithMetadata(
			mismatch.MediaMetadata{
				Title:         book.Media.Metadata.Title,
				Subtitle:      book.Media.Metadata.Subtitle,
				AuthorName:    book.Media.Metadata.AuthorName,
				NarratorName:  book.Media.Metadata.NarratorName,
				Publisher:     book.Media.Metadata.Publisher,
				PublishedYear: book.Media.Metadata.PublishedYear,
				ISBN:          book.Media.Metadata.ISBN,
				ASIN:          book.Media.Metadata.ASIN,
				CoverURL:      coverURL,
				Duration:      book.Media.Duration,
				LibraryID:     book.LibraryID,
				FolderID:      "",
				ReadingFormat: book.ReadingFormat(),
				Abridged:      book.Media.Metadata.Abridged,
			},
			bookID,    // Use the book ID if available
			editionID, // Use the edition ID if available
			errMsg,
			book.Media.Duration,
			book.ID,
			s.config.Audiobookshelf.AudnexusRegion,
		)

		// Preserve the incremental checkpoint while the outcome store carries the
		// conclusive not-found result.
		if stateKey == "" {
			stateKey = book.ID
		}
		progressPct := 0.0
		if book.Media.Duration > 0 {
			progressPct = (book.Progress.CurrentTime / book.Media.Duration) * 100
		}
		if !s.config.Sync.DryRun {
			if updated := s.state.UpdateBook(stateKey, progressPct, "NOT_FOUND"); updated {
				s.state.SetHasProgressSeconds(stateKey)
				bookLog.Debug("Updated book state to NOT_FOUND", map[string]interface{}{
					"progress": progressPct,
				})
			}
		}
		// Ownership is independent of reading progress. Reconcile it from the
		// saved association before the not-found skip.
		s.reconcileSavedAssociationOwnership(ctx, book)
		bookProcessed = false
		return nil
	}

	// Get or create a user book ID for this edition
	editionID = hcBook.EditionID
	if editionID == "" {
		editionID = hcBook.ID // Fall back to book ID if no edition ID
	}

	// Skip if we still don't have a valid edition ID
	if editionID == "" {
		const reason = "no edition ID or book ID available"
		setOutcome(OutcomeNeedsReview, reason)
		s.recordBookOutcomeWithMatchMethod(book, OutcomeNeedsReview, reason, nil, hcBook, matchMethod)
		errMsg := "no edition ID or book ID available"
		bookLog.Warn("Skipping user book ID creation: "+errMsg, nil)

		// Build cover URL if cover path is available
		coverURL := ""
		if book.Media.CoverPath != "" {
			coverURL = audiobookshelfCoverURL(s.config.Audiobookshelf.URL, book.ID)
		}

		// Get book ID from error if available
		var bookID string
		var bookErr *hardcover.BookError
		if findErr != nil && errors.As(findErr, &bookErr) && bookErr.BookID != "" {
			bookID = bookErr.BookID
			bookLog.Debug("Found book ID in BookError for missing edition", map[string]interface{}{
				"book_id": bookID,
			})
		} else if hcBook != nil {
			bookID = hcBook.ID
		}

		// Record mismatch with error details
		s.addMismatchWithMetadata(
			mismatch.MediaMetadata{
				Title:         book.Media.Metadata.Title,
				Subtitle:      book.Media.Metadata.Subtitle,
				AuthorName:    book.Media.Metadata.AuthorName,
				NarratorName:  book.Media.Metadata.NarratorName,
				Publisher:     book.Media.Metadata.Publisher,
				PublishedYear: book.Media.Metadata.PublishedYear,
				ISBN:          book.Media.Metadata.ISBN,
				ASIN:          book.Media.Metadata.ASIN,
				CoverURL:      coverURL,
				Duration:      book.Media.Duration,
				LibraryID:     book.LibraryID,
				FolderID:      "",
				ReadingFormat: book.ReadingFormat(),
				Abridged:      book.Media.Metadata.Abridged,
			},
			bookID,    // Use the book ID from BookError if available
			editionID, // Empty since we don't have an edition ID
			errMsg,
			book.Media.Duration,
			book.ID,
			s.config.Audiobookshelf.AudnexusRegion,
		)
		bookProcessed = true // Count as processed since we recorded a mismatch
		return nil
	}

	// Log the edition ID we're using
	bookLog.Debug("Looking up or creating user book ID for edition", map[string]interface{}{
		"edition_id": editionID,
	})

	// Reconcile ownership for other successful match paths after the result is
	// verified, including associations that bypass processFoundBook.
	if !ownershipReconciled {
		s.reconcileBookOwnership(ctx, hcBook, book)
	}

	// When active_progress_only is enabled, ownership is reconciled above but
	// reading state changes only under the fresh-session policy. Decide the
	// narrow mutation before any user book is created or any read/status
	// mutation is sent.
	activeDecision := s.decideActiveProgress(ctx, book, activeProgressUserID(userProgress), editionID, 0, status)
	if s.config.Sync.ActiveProgressOnly && !activeDecision.Allow {
		return nil
	}

	var userBookID int64
	newUserBookStart := false
	if activeDecision.ExistingUserBookID > 0 {
		// Use the read-only resolution; do not run the resolver, which can
		// rewrite user_book.edition_id.
		userBookID = activeDecision.ExistingUserBookID
	} else {
		resolverStatus := status
		if s.config.Sync.ActiveProgressOnly && activeDecision.StartNewRead {
			resolverStatus = "READING"
		}
		var err error
		userBookID, err = s.findOrCreateUserBookIDWithEdition(ctx, editionID, resolverStatus, verifiedEdition)
		if err == nil && s.config.Sync.ActiveProgressOnly && activeDecision.StartNewRead {
			if state, ok := ctx.Value(processBookUserBookCreationStateKey{}).(*processBookOwnershipState); ok && state != nil &&
				state.outcome == OutcomeSynced && state.reason == "created Hardcover user book" {
				newUserBookStart = true
			}
		}
		if err != nil {
			s.forgetConfirmedMissingEditionForError(ctx, book.ID, editionID, err)
			outcomeError = err
			if s.config.Sync.ActiveProgressOnly {
				setOutcome(OutcomeNeedsReview, "active progress only: user book or edition verification failed")
			} else {
				setOutcome(OutcomeFailed, "failed to get or create user book ID")
			}
			bookLog.Error("Failed to get or create user book ID", map[string]interface{}{
				"error":      err.Error(),
				"edition_id": editionID,
			})
			return fmt.Errorf("failed to get or create user book ID: %w", err)
		}
	}

	// A dry-run resolver represents a would-be user book with -1. Do not run
	// the policy against that sentinel or fall through to the legacy writer.
	if s.config.Sync.ActiveProgressOnly && s.config.Sync.DryRun && userBookID <= 0 {
		if activeDecision.StartNewRead {
			bookProcessed = true
			setOutcome(OutcomeWouldSync, "would create a user book and reading read from recent playback")
		}
		return nil
	}

	// A new user book was just created with READING status. Start its read
	// immediately instead of doing a second policy lookup that could fail and
	// leave a reading user book without the intended read.
	if s.config.Sync.ActiveProgressOnly && newUserBookStart {
		wrote, err := s.startActiveRead(ctx, book, userBookID, editionID, activeDecision.Session, 2)
		if err != nil {
			outcomeError = err
			setOutcome(OutcomeNeedsReview, "active progress only: failed to create the reading read")
			return fmt.Errorf("failed to start Hardcover read: %w", err)
		}
		if !wrote {
			setOutcome(OutcomeAlreadyCurrent, "active progress only: start was not applied")
			return nil
		}
		if !s.config.Sync.DryRun && activeDecision.Session.ID != "" {
			s.state.SetLastStartedSession(book.ID, activeDecision.Session.ID)
		}
		bookProcessed = true
		return nil
	}

	// Re-decide once the user book is resolved. With a concrete user book ID the
	// policy can read the remote status and decide whether an existing read may
	// continue with progress_seconds only. A non-Allow decision stops before any
	// read or status mutation.
	activeDecision = s.decideActiveProgress(ctx, book, activeProgressUserID(userProgress), editionID, userBookID, status)
	if s.config.Sync.ActiveProgressOnly && !activeDecision.Allow {
		return nil
	}

	// An existing unfinished read on the verified edition is advanced with
	// progress_seconds only. This bypasses the legacy handler, which could
	// rewind progress, set dates, close or replace a read, or change status.
	if s.config.Sync.ActiveProgressOnly && activeDecision.ContinueOpenRead {
		wrote, err := s.updateActiveReadProgressOnly(ctx, book, userBookID, editionID, activeDecision.Session)
		if err != nil {
			outcomeError = err
			setOutcome(OutcomeFailed, "failed to update Hardcover read progress")
			return fmt.Errorf("failed to update Hardcover read progress: %w", err)
		}
		if !wrote {
			setOutcome(OutcomeAlreadyCurrent, "active progress only: session position is not a material increase over read progress")
			return nil
		}
		bookProcessed = true
		return nil
	}

	// A verified new start creates the user book/read from the session itself,
	// never through the legacy status switch.
	if s.config.Sync.ActiveProgressOnly && activeDecision.StartNewRead {
		wrote, err := s.startActiveRead(ctx, book, userBookID, editionID, activeDecision.Session, activeDecision.UserBookStatusID)
		if err != nil {
			outcomeError = err
			setOutcome(OutcomeFailed, "failed to start Hardcover read")
			return fmt.Errorf("failed to start Hardcover read: %w", err)
		}
		if !wrote {
			setOutcome(OutcomeAlreadyCurrent, "active progress only: start was not applied")
			return nil
		}
		if !s.config.Sync.DryRun && activeDecision.Session.ID != "" {
			s.state.SetLastStartedSession(book.ID, activeDecision.Session.ID)
		}
		bookProcessed = true
		return nil
	}

	// Log the book we're processing
	editionIDStr := editionID // Keep original string for logging
	bookLog = bookLog.With(map[string]interface{}{
		"hardcover_id": hcBook.ID,
		"edition_id":   editionIDStr,
		"user_book_id": userBookID,
	})

	bookLog.Debug("Using user book ID for updates", map[string]interface{}{
		"user_book_id": userBookID,
	})

	// Handle progress update based on status
	switch status {
	case "FINISHED":
		// For finished books, we need to handle re-reads specially
		bookLog.Info("Processing finished book", map[string]interface{}{
			"status":   status,
			"progress": progress,
		})
		if err := s.HandleFinishedBook(ctx, book, editionID, userBookID); err != nil {
			s.forgetConfirmedMissingEditionForError(ctx, book.ID, "", err)
			outcomeError = err
			setOutcome(OutcomeFailed, "failed to handle finished book")
			bookLog.Error("Failed to handle finished book", map[string]interface{}{
				"error": err,
			})
			return fmt.Errorf("error handling finished book: %w", err)
		}
		bookProcessed = true
		bookLog.Info("Successfully processed finished book")

	case "IN_PROGRESS", "READING":
		// Handle in-progress book
		bookLog.Info("Processing in-progress book", map[string]interface{}{
			"status":   status,
			"progress": progress,
		})

		// Call handleInProgressBook to update the progress with the composite state key
		if err := s.handleInProgressBook(ctx, userBookID, book, stateKey); err != nil {
			s.forgetConfirmedMissingEditionForError(ctx, book.ID, "", err)
			outcomeError = err
			setOutcome(OutcomeFailed, "failed to handle in-progress book")
			bookLog.Error("Failed to handle in-progress book", map[string]interface{}{
				"error": err,
			})
			return fmt.Errorf("error handling in-progress book: %w", err)
		}
		bookLog.Info("Successfully processed in-progress book")
		bookProcessed = true
		return nil

	case "WANT_TO_READ":
		// Handle want to read books - update status to WANT_TO_READ (StatusID 1)
		bookLog.Info("Processing want to read book", map[string]interface{}{
			"status": status,
		})

		// Only update if SyncWantToRead is enabled
		if !s.config.Sync.SyncWantToRead {
			bookLog.Info("Skipping want to read book - SyncWantToRead is disabled", nil)
			bookProcessed = true
			setOutcome(OutcomeSkipped, "want-to-read synchronization disabled")
			return nil
		}

		if s.config.Sync.DryRun {
			bookProcessed = true
			setOutcome(OutcomeWouldSync, "would update Hardcover WANT_TO_READ status")
			return nil
		}

		// Update the book status to WANT_TO_READ in Hardcover
		err := s.hardcover.UpdateUserBookStatus(ctx, hardcover.UpdateUserBookStatusInput{
			ID:       userBookID,
			StatusID: 1, // 1 = WANT_TO_READ
		})
		if err != nil {
			outcomeError = err
			setOutcome(OutcomeFailed, "failed to update WANT_TO_READ status")
			bookLog.Error("Failed to update book status to WANT_TO_READ", map[string]interface{}{
				"error": err,
			})
			return fmt.Errorf("error updating book status: %w", err)
		}
		s.userBookCache.InvalidateByUserBook(int(userBookID))

		if !s.config.Sync.DryRun {
			// Update state with current progress and status only after the
			// Hardcover mutation is actually applied.
			progressPct := 0.0
			if book.Media.Duration > 0 {
				progressPct = (book.Progress.CurrentTime / book.Media.Duration) * 100
			}
			if updated := s.state.UpdateBook(stateKey, progressPct, "WANT_TO_READ"); updated {
				s.state.SetHasProgressSeconds(stateKey)
				bookLog.Debug("Updated book state to WANT_TO_READ", map[string]interface{}{
					"progress":  progressPct,
					"state_key": stateKey,
				})
			}
		}

		bookProcessed = true
		bookLog.Info("Successfully processed want to read book")
		return nil

	default:
		// For any other status, we still consider it processed successfully
		bookProcessed = true
		bookLog.Info("Successfully processed book with status", map[string]interface{}{
			"status": status,
		})
	}

	return nil
}

// createFinishedBookLogger creates a logger with context for the handleFinishedBook function
func (s *Service) createFinishedBookLogger(userBookID int64, editionID string, book models.AudiobookshelfBook) *logger.Logger {
	fields := map[string]interface{}{
		"user_book_id": userBookID,
		"edition_id":   editionID,
		"book_id":      book.ID,
		"dry_run":      s.config.Sync.DryRun,
	}

	// Add title from metadata if available
	if book.Media.Metadata.Title != "" {
		fields["title"] = book.Media.Metadata.Title
	}

	// Add progress information if available
	if book.Progress.CurrentTime > 0 || book.Progress.IsFinished || book.Progress.FinishedAt > 0 {
		fields["progress"] = book.Progress.CurrentTime
		fields["is_finished"] = book.Progress.IsFinished
		fields["finished_at"] = book.Progress.FinishedAt
	}

	// Add additional debugging info
	fields["book_type"] = fmt.Sprintf("%T", book)

	// Create a new logger with the fields
	return s.log.With(fields)
}

// HandleFinishedBook processes a book that has been marked as finished
func (s *Service) HandleFinishedBook(ctx context.Context, book models.AudiobookshelfBook, editionID string, userBookID int64) error {
	// Create a logger with context
	log := s.createFinishedBookLogger(userBookID, editionID, book)
	log.Debug("Handling finished book", nil)

	stateKey := book.ID
	if editionID != "" {
		stateKey = fmt.Sprintf("%s:%s", book.ID, editionID)
	}
	success := false
	defer func() {
		if !success || s.config.Sync.DryRun {
			return
		}
		if updated := s.state.UpdateBook(stateKey, 100.0, "FINISHED"); updated {
			log.Debug("Updated book state to FINISHED", map[string]interface{}{
				"state_key": stateKey,
				"progress":  100.0,
			})
		}
		// Also update with user book ID for tracking shared books
		s.state.UpdateBookWithUserBookID(stateKey, 100.0, "FINISHED", strconv.FormatInt(userBookID, 10))
		s.state.SetHasProgressSeconds(stateKey)
	}()

	// findOrCreateUserBookID uses -1 to represent a user book that would be
	// created in dry-run mode. It is never a real Hardcover ID.
	if s.config.Sync.DryRun && userBookID == -1 {
		reportProcessBookOutcome(ctx, OutcomeWouldSync, "would create and finish a new Hardcover user book")
		log.Info("[DRY-RUN] Would create user book and mark it as finished", map[string]interface{}{
			"edition_id": editionID,
		})
		return nil
	}

	// Check DNF status first — if the book is DNF, return without any mutations.
	userBookIDStr := strconv.FormatInt(userBookID, 10)
	var userBook *models.HardcoverBook
	var getUserBookErr error

	pendingDates, hasPendingDates := s.state.GetFinishedDateRestoration(userBookIDStr)
	if cachedUserBook, found := s.getUserBookSnapshot(ctx, int(userBookID)); found && !hasPendingDates {
		userBook = cachedUserBook
	} else {
		userBook, getUserBookErr = s.hardcover.GetUserBook(ctx, userBookIDStr)
		if getUserBookErr == nil && userBook != nil {
			setOperationUserBookSnapshot(ctx, int(userBookID), userBook)
			s.userBookCache.SetByUserBook(int(userBookID), userBook)
		}
	}
	if getUserBookErr != nil {
		if hasPendingDates && !s.config.Sync.DryRun && errors.Is(getUserBookErr, hardcover.ErrUserBookNotFound) {
			s.discardDeletedUserBookRestoration(ctx, userBookID)
		}
		log.Error("Failed to get current book status", map[string]interface{}{
			"error": getUserBookErr,
		})
		reportProcessBookOutcome(ctx, OutcomeFailed, "failed to get current Hardcover book status")
		return fmt.Errorf("failed to get current book status: %w", getUserBookErr)
	} else if userBook != nil {
		if s.config.Sync.PreserveDNF && s.isBookDNF(userBook) {
			reportProcessBookOutcome(ctx, OutcomeSkipped, "preserved Hardcover DNF status")
			log.Info("Book is marked as DNF in Hardcover, preserving DNF status and skipping sync", map[string]interface{}{
				"user_book_id":   userBookID,
				"book_status_id": userBook.BookStatusID,
				"title":          book.Media.Metadata.Title,
			})
			return nil
		}
	}

	// Repair the previous mutation's history, then process the current target.
	// In particular, a new unfinished reread must still be closed below.
	if hasPendingDates && !s.config.Sync.DryRun {
		preservedDNF, err := s.recoverFinishedReadDates(ctx, userBookID, pendingDates)
		if err != nil {
			return err
		}
		if preservedDNF {
			reportProcessBookOutcome(ctx, OutcomeSkipped, "preserved Hardcover DNF status during finished-date recovery")
			return nil
		}
	}

	// --- STEP 1: Process reads FIRST (insert/update read record) ---
	// Insert the read record BEFORE setting the book status to FINISHED.
	// This prevents Hardcover from auto-creating a blank finished read row
	// as a side effect of the status transition.

	s.debugRequestIntent(log, "Fetching read statuses from Hardcover", map[string]interface{}{
		"user_book_id": userBookID,
	})

	readStatuses, err := s.getUserBookReads(ctx, userBookID)

	if err != nil {
		reportProcessBookOutcome(ctx, OutcomeFailed, "failed to load Hardcover read statuses")
		log.Error("Failed to get read statuses", map[string]interface{}{
			"error": err,
		})
		return fmt.Errorf("error getting read statuses: %w", err)
	}

	log.Debug("Received read statuses from Hardcover", map[string]interface{}{
		"count": len(readStatuses),
	})

	// Look for the most recent unfinished read and check for existing finished reads
	var latestUnfinishedRead *hardcover.UserBookRead
	hasFinishedRead := false

	for i, read := range readStatuses {
		if read.FinishedAt != nil && *read.FinishedAt != "" {
			hasFinishedRead = true
		}
		if (read.FinishedAt == nil || *read.FinishedAt == "") && latestUnfinishedRead == nil {
			latestUnfinishedRead = &readStatuses[i]
		}
	}

	log.Debug("Finished processing read statuses", map[string]interface{}{
		"has_unfinished_read": latestUnfinishedRead != nil,
		"has_finished_read":   hasFinishedRead,
		"book_id":             book.ID,
		"title":               book.Media.Metadata.Title,
	})

	// Dry runs may inspect remote state to explain the planned action, but they
	// must never close/insert reads or update status. Keep this decision after
	// the read lookup so an already-current finished item remains distinguishable
	// from one that would require a mutation.
	if s.config.Sync.DryRun {
		if hasPendingDates {
			reportProcessBookOutcome(ctx, OutcomeWouldSync, "would restore Hardcover finished read dates")
		} else if book.Progress.FinishedAt <= 0 {
			reportProcessBookOutcome(ctx, OutcomeSkipped, "finished read has no Audiobookshelf finished_at")
		} else if latestUnfinishedRead == nil && hasFinishedRead && userBook != nil && userBook.BookStatusID == 3 {
			reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "Hardcover already has finished read and status")
		} else {
			reportProcessBookOutcome(ctx, OutcomeWouldSync, "would update Hardcover finished read or status")
		}
		return nil
	}

	intendedDates := make(map[int64]string)
	for _, read := range readStatuses {
		date, err := canonicalFinishedReadDate(read.FinishedAt)
		if err != nil {
			return fmt.Errorf("snapshot finished date for read %d: %w", read.ID, err)
		}
		intendedDates[read.ID] = date
	}
	needsStatusUpdate := true
	// A FINISHED transition can overwrite the latest read's completion date.
	// The individual read dates are restored and verified after this mutation.
	finishedDate := ""
	if book.Progress.FinishedAt > 0 {
		finishedDate = time.Unix(book.Progress.FinishedAt/1000, 0).Format("2006-01-02")
	}

	if latestUnfinishedRead != nil {
		// Close the unfinished read and mark as finished.
		if book.Progress.FinishedAt <= 0 {
			reportProcessBookOutcome(ctx, OutcomeSkipped, "finished read has no Audiobookshelf finished_at")
			log.Warn("Audiobookshelf marks book finished but finished_at is missing; skipping unfinished-read closure to avoid synthetic dates", map[string]interface{}{
				"read_id":           latestUnfinishedRead.ID,
				"has_finished_read": hasFinishedRead,
			})
			return nil
		}

		updateObj := map[string]interface{}{
			"finished_at": finishedDate,
			"progress":    100.0,
		}

		if latestUnfinishedRead.ProgressSeconds != nil {
			updateObj["progress_seconds"] = *latestUnfinishedRead.ProgressSeconds
		} else if book.Media.Duration > 0 {
			updateObj["progress_seconds"] = int(book.Media.Duration)
		}

		if latestUnfinishedRead.StartedAt != nil && *latestUnfinishedRead.StartedAt != "" {
			updateObj["started_at"] = *latestUnfinishedRead.StartedAt
		} else if book.Progress.StartedAt > 0 {
			updateObj["started_at"] = time.Unix(book.Progress.StartedAt/1000, 0).Format("2006-01-02")
		} else {
			updateObj["started_at"] = finishedDate
		}

		if latestUnfinishedRead.EditionID != nil {
			updateObj["edition_id"] = *latestUnfinishedRead.EditionID
		}

		s.debugRequestIntent(s.log, "Updating existing read status to mark as finished", map[string]interface{}{
			"id":          latestUnfinishedRead.ID,
			"progress":    updateObj["progress"],
			"started_at":  updateObj["started_at"],
			"finished_at": updateObj["finished_at"],
		})

		_, err = s.hardcover.UpdateUserBookRead(ctx, hardcover.UpdateUserBookReadInput{
			ID:     latestUnfinishedRead.ID,
			Object: updateObj,
		})

		if err != nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to close Hardcover unfinished read")
			log.Error("Failed to update existing read status", map[string]interface{}{
				"error":   err.Error(),
				"read_id": latestUnfinishedRead.ID,
			})
			return fmt.Errorf("error updating read status: %w", withEditionBoundMutation(err, editionID))
		}

		intendedDates[latestUnfinishedRead.ID] = finishedDate
		log.Info("Updated existing read status to mark as finished", map[string]interface{}{
			"read_id": latestUnfinishedRead.ID,
		})
		reportProcessBookOutcome(ctx, OutcomeSynced, "closed Hardcover unfinished read")
	} else if !hasFinishedRead {
		// No reads at all — create a new finished read.
		if book.Progress.FinishedAt <= 0 {
			reportProcessBookOutcome(ctx, OutcomeSkipped, "finished read has no Audiobookshelf finished_at")
			log.Warn("Skipping finished-read creation because Audiobookshelf finished_at is missing", map[string]interface{}{
				"user_book_id": userBookID,
				"book_id":      book.ID,
			})
			return nil
		}

		var startedAt string
		if book.Progress.StartedAt > 0 {
			startedAt = time.Unix(book.Progress.StartedAt/1000, 0).Format("2006-01-02")
		} else {
			startedAt = finishedDate
		}

		var finalProgressSeconds int
		if book.Progress.CurrentTime > 0 {
			finalProgressSeconds = int(book.Progress.CurrentTime)
		} else if book.Media.Duration > 0 {
			finalProgressSeconds = int(book.Media.Duration)
		} else {
			finalProgressSeconds = 3600
		}

		var insertedReadID int
		insertedReadID, err = s.hardcover.InsertUserBookRead(ctx, hardcover.InsertUserBookReadInput{
			UserBookID: userBookID,
			DatesRead: hardcover.DatesReadInput{
				FinishedAt:      &finishedDate,
				StartedAt:       &startedAt,
				ProgressSeconds: &finalProgressSeconds,
			},
		})

		if err != nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to create Hardcover finished read")
			log.Error("Failed to create new read record", map[string]interface{}{
				"error": err.Error(),
			})
			return fmt.Errorf("error creating new read record: %w", withEditionBoundMutation(err, editionID))
		}

		if insertedReadID <= 0 {
			return fmt.Errorf("created finished read returned no valid read ID")
		}
		intendedDates[int64(insertedReadID)] = finishedDate
		log.Info("Successfully created new read record")
		reportProcessBookOutcome(ctx, OutcomeSynced, "created Hardcover finished read")
	} else {
		// Book already has finished reads — no new read to create.
		// Only update status if it's not already FINISHED.
		if userBook != nil && userBook.BookStatusID == 3 {
			reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "Hardcover already has finished read and status")
			log.Info("Book already has FINISHED status and finished reads, nothing to do", map[string]interface{}{
				"book_id": book.ID,
				"title":   book.Media.Metadata.Title,
			})
			needsStatusUpdate = false
		} else {
			log.Debug("Book has finished reads but status is not FINISHED; will update status", map[string]interface{}{
				"book_id": book.ID,
				"title":   book.Media.Metadata.Title,
			})
		}
	}

	// --- STEP 2: Update status to FINISHED SECOND ---
	// Now that the read record is in place, set the book status to FINISHED.
	if needsStatusUpdate {
		// Persist the original history before Hardcover can overwrite it. A failed
		// checkpoint must leave the status mutation unapplied.
		s.state.SetFinishedDateRestoration(userBookIDStr, book.ID, intendedDates)
		if err := s.state.Save(s.statePath); err != nil {
			return fmt.Errorf("persist finished-date restoration intent: %w", err)
		}
		s.debugRequestIntent(log, "Updating book status to FINISHED", map[string]interface{}{
			"user_book_id": userBookID,
		})

		statusErr := s.hardcover.UpdateUserBookStatus(ctx, hardcover.UpdateUserBookStatusInput{
			ID:     userBookID,
			Status: "FINISHED",
		})

		if statusErr != nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to update Hardcover finished status")
			log.Error("Failed to update book status to FINISHED", map[string]interface{}{
				"error": statusErr,
			})
			return fmt.Errorf("error updating book status to FINISHED: %w", statusErr)
		} else {
			if s.config.Sync.DryRun {
				reportProcessBookOutcome(ctx, OutcomeWouldSync, "would update Hardcover finished status")
			} else {
				reportProcessBookOutcome(ctx, OutcomeSynced, "updated Hardcover finished status")
			}
			s.userBookCache.InvalidateByUserBook(int(userBookID))
			log.Info("Successfully updated book status to FINISHED", nil)

			if err := s.restoreFinishedReadDates(ctx, userBookID, intendedDates); err != nil {
				return err
			}
			s.state.ClearFinishedDateRestoration(userBookIDStr)
			s.deleteBlankReads(ctx, userBookID, log, intendedDates)
		}
	}
	success = true
	if !needsStatusUpdate {
		reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "Hardcover finished status already current")
	}

	return nil
}

// recoverFinishedReadDates restores a previous mutation's history without
// changing the user-book status. It returns true when DNF preservation deferred
// recovery, so callers can skip the current target without losing the intent.
func (s *Service) recoverFinishedReadDates(ctx context.Context, userBookID int64, dates map[int64]string) (bool, error) {
	userBookIDStr := strconv.FormatInt(userBookID, 10)
	userBook, err := s.hardcover.GetUserBook(ctx, userBookIDStr)
	if err != nil {
		if errors.Is(err, hardcover.ErrUserBookNotFound) {
			s.discardDeletedUserBookRestoration(ctx, userBookID)
			return false, nil
		}
		return false, fmt.Errorf("get user book for finished-date recovery: %w", err)
	}
	if userBook == nil {
		return false, fmt.Errorf("cannot restore finished dates: Hardcover user book is missing")
	}
	if s.config.Sync.PreserveDNF && s.isBookDNF(userBook) {
		return true, nil
	}
	if err := s.restoreFinishedReadDates(ctx, userBookID, dates); err != nil {
		return false, err
	}
	s.state.ClearFinishedDateRestoration(userBookIDStr)
	s.userBookCache.InvalidateByUserBook(int(userBookID))
	setOperationUserBookSnapshot(ctx, int(userBookID), userBook)
	reportProcessBookOutcome(ctx, OutcomeSynced, "restored Hardcover finished read dates")
	return false, nil
}

// canonicalFinishedReadDate keeps the calendar date in the supplied timezone.
// Empty values represent an unfinished read, including legacy persisted intents.
func canonicalFinishedReadDate(value *string) (string, error) {
	if value == nil || *value == "" {
		return "", nil
	}
	if parsed, err := time.Parse("2006-01-02", *value); err == nil {
		return parsed.Format("2006-01-02"), nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, *value)
	if err != nil {
		return "", fmt.Errorf("invalid finished_at %q: %w", *value, err)
	}
	return parsed.Format("2006-01-02"), nil
}

func (s *Service) discardDeletedUserBookRestoration(ctx context.Context, userBookID int64) {
	s.hardcover.ClearUserBookCache()
	s.state.ClearFinishedDateRestoration(strconv.FormatInt(userBookID, 10))
	s.userBookCache.InvalidateByUserBook(int(userBookID))
	if snapshots := operationUserBookSnapshotsFromContext(ctx); snapshots != nil {
		snapshots.mu.Lock()
		delete(snapshots.userBooks, int(userBookID))
		snapshots.mu.Unlock()
	}
	s.log.Warn("Discarding finished-date restoration for deleted user book", map[string]interface{}{"user_book_id": userBookID})
}

// restoreFinishedReadDates repairs only the snapshotted read IDs. Hardcover's
// aggregate last_read_date may update asynchronously; individual reads are the
// immediate correctness boundary for checkpointing a finished synchronization.
func (s *Service) restoreFinishedReadDates(ctx context.Context, userBookID int64, intended map[int64]string) error {
	effective := make(map[int64]string, len(intended))
	for id, date := range intended {
		canonical, err := canonicalFinishedReadDate(&date)
		if err != nil {
			return fmt.Errorf("restore finished date for read %d: %w", id, err)
		}
		effective[id] = canonical
	}
	reads, err := s.hardcover.GetUserBookReads(ctx, hardcover.GetUserBookReadsInput{UserBookID: userBookID})
	if err != nil {
		return fmt.Errorf("load finished reads for restoration: %w", err)
	}
	byID := make(map[int64]hardcover.UserBookRead, len(reads))
	for _, read := range reads {
		byID[read.ID] = read
	}
	missing := false
	for id := range effective {
		if _, ok := byID[id]; !ok {
			missing = true
		}
	}
	if missing {
		// Confirm absence in two successful unfiltered queries before discarding
		// intent. Do not recreate history a user removed.
		confirmed, err := s.hardcover.GetUserBookReads(ctx, hardcover.GetUserBookReadsInput{UserBookID: userBookID})
		if err != nil {
			return fmt.Errorf("confirm missing finished reads: %w", err)
		}
		initialByID := byID
		byID = make(map[int64]hardcover.UserBookRead, len(confirmed))
		for _, read := range confirmed {
			byID[read.ID] = read
		}
		for id := range effective {
			if _, ok := byID[id]; !ok {
				if _, wasPresent := initialByID[id]; wasPresent {
					return fmt.Errorf("finished read %d disappeared during deletion confirmation", id)
				}
				delete(effective, id)
				s.log.Warn("Skipping deleted read during finished-date restoration", map[string]interface{}{"read_id": id, "user_book_id": userBookID})
			}
		}
	}
	wrote := false
	for id, date := range effective {
		read := byID[id]
		actual, err := canonicalFinishedReadDate(read.FinishedAt)
		if err != nil {
			return fmt.Errorf("read finished date for read %d: %w", id, err)
		}
		if actual == date {
			continue
		}
		var finishedAt interface{}
		if date != "" {
			finishedAt = date
		}
		if _, err := s.hardcover.UpdateUserBookRead(ctx, hardcover.UpdateUserBookReadInput{ID: id, Object: map[string]interface{}{"finished_at": finishedAt}}); err != nil {
			return fmt.Errorf("restore finished date for read %d: %w", id, err)
		}
		wrote = true
	}
	if !wrote {
		return nil // The successful readback already verified every surviving intent.
	}
	verified, err := s.hardcover.GetUserBookReads(ctx, hardcover.GetUserBookReadsInput{UserBookID: userBookID})
	if err != nil {
		return fmt.Errorf("verify restored finished reads: %w", err)
	}
	for _, read := range verified {
		if date, ok := effective[read.ID]; ok {
			actual, err := canonicalFinishedReadDate(read.FinishedAt)
			if err != nil {
				return fmt.Errorf("verify finished date for read %d: %w", read.ID, err)
			}
			if actual == date {
				delete(effective, read.ID)
			}
		}
	}
	if len(effective) > 0 {
		return fmt.Errorf("finished read dates failed verification for user book %d", userBookID)
	}
	return nil
}

// handleInProgressBook processes a book that is currently in progress
// stateKey is the composite key used to track state for this book (bookID:editionID)
func (s *Service) handleInProgressBook(ctx context.Context, userBookID int64, book models.AudiobookshelfBook, stateKey string) error {
	// Initialize logger context
	bookTitle := book.Media.Metadata.Title
	logCtx := map[string]interface{}{
		"function":     "handleInProgressBook",
		"user_book_id": userBookID,
		"book_id":      book.ID,
	}

	// Add title and author if available
	if bookTitle != "" {
		logCtx["title"] = bookTitle
	}
	if book.Media.Metadata.AuthorName != "" {
		logCtx["author"] = book.Media.Metadata.AuthorName
	}

	// Create a logger with context
	log := s.log.With(logCtx)

	log.Info("Processing in-progress book", nil)

	// -1 is the dry-run sentinel from findOrCreateUserBookID. It must not be
	// sent through read/status APIs because it is not a remote user-book ID.
	if s.config.Sync.DryRun && userBookID == -1 {
		reportProcessBookOutcome(ctx, OutcomeWouldSync, "would create and update an in-progress Hardcover user book")
		log.Info("[DRY-RUN] Would create user book and update in-progress progress", nil)
		return nil
	}

	// Get current book status from Hardcover
	// Try cache first
	var hcBook *models.HardcoverBook
	var err error

	if cachedUserBook, found := s.getUserBookSnapshot(ctx, int(userBookID)); found {
		log.Debug("User book found in cache", map[string]interface{}{
			"user_book_id": userBookID,
		})
		hcBook = cachedUserBook
	} else {
		// Not in cache, fetch from API
		hcBook, err = s.hardcover.GetUserBook(ctx, strconv.FormatInt(userBookID, 10))
		if err == nil && hcBook != nil {
			// Cache the result
			setOperationUserBookSnapshot(ctx, int(userBookID), hcBook)
			s.userBookCache.SetByUserBook(int(userBookID), hcBook)
			log.Debug("User book cached", map[string]interface{}{
				"user_book_id": userBookID,
			})
		}
	}
	if err != nil {
		errCtx := make(map[string]interface{}, len(logCtx)+1)
		errCtx["error"] = err.Error()
		s.log.With(errCtx).Error("Failed to get current book status from Hardcover", nil)
		reportProcessBookOutcome(ctx, OutcomeFailed, "failed to get current Hardcover book status")
		return fmt.Errorf("failed to get current book status: %w", err)
	}
	if hcBook != nil && hcBook.BookStatusID == 0 {
		// An unavailable status must be fetched again on the next attempt.
		s.userBookCache.InvalidateByUserBook(int(userBookID))
	}

	// Check if the book is marked as DNF in Hardcover
	if s.config.Sync.PreserveDNF && s.isBookDNF(hcBook) {
		reportProcessBookOutcome(ctx, OutcomeSkipped, "preserved Hardcover DNF status")
		log.Info("Book is marked as DNF in Hardcover, preserving DNF status and skipping sync", map[string]interface{}{
			"user_book_id":   userBookID,
			"book_status_id": hcBook.BookStatusID,
			"title":          book.Media.Metadata.Title,
		})
		return nil
	}

	// Get all reads for this user book — fetch once and reuse throughout the function
	// to avoid multiple redundant API calls.
	readStatuses, err := s.getUserBookReads(ctx, userBookID)
	if err != nil {
		errCtx := make(map[string]interface{}, len(logCtx)+1)
		errCtx["error"] = err.Error()
		s.log.With(errCtx).Error("Failed to get current read status from Hardcover", nil)
		reportProcessBookOutcome(ctx, OutcomeFailed, "failed to get current Hardcover read status")
		return fmt.Errorf("failed to get current read status: %w", err)
	}

	desiredStatusID := 2 // 2 = Currently Reading
	desiredStatus := "IN_PROGRESS"
	if book.Progress.IsFinished {
		desiredStatusID = 3 // 3 = Completed
		desiredStatus = "FINISHED"
	}
	statusNeedsReconcile := func() bool {
		// A zero status is unavailable in some API responses, so it cannot
		// establish that a transition is required.
		return hcBook != nil && hcBook.BookStatusID > 0 && hcBook.BookStatusID != desiredStatusID
	}
	clearProgressUpdateCache := func() {
		bookCacheKey := fmt.Sprintf("%s:%d", book.ID, userBookID)
		s.lastProgressMutex.Lock()
		delete(s.lastProgressUpdates, bookCacheKey)
		s.lastProgressMutex.Unlock()
	}
	reconcileBookStatus := func() error {
		if !statusNeedsReconcile() {
			return nil
		}

		err := s.hardcover.UpdateUserBookStatus(ctx, hardcover.UpdateUserBookStatusInput{
			ID:       userBookID,
			StatusID: desiredStatusID,
		})
		if err != nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to reconcile Hardcover book status")
			clearProgressUpdateCache()
			log.With(map[string]interface{}{"error": err.Error()}).Error("Failed to reconcile book status")
			return fmt.Errorf("failed to reconcile book status to %s: %w", desiredStatus, err)
		}

		s.userBookCache.InvalidateByUserBook(int(userBookID))
		s.deleteBlankReads(ctx, userBookID, log)
		reportProcessBookOutcome(ctx, OutcomeSynced, "reconciled Hardcover book status")
		return nil
	}

	// Add progress information to log context
	logCtx["current_time_sec"] = book.Progress.CurrentTime
	logCtx["is_finished"] = book.Progress.IsFinished
	logCtx["started_at"] = book.Progress.StartedAt
	logCtx["finished_at"] = book.Progress.FinishedAt
	logCtx["duration_seconds"] = book.Media.Duration

	// Add current Hardcover progress to log context
	// Note: HardcoverBook doesn't have a Progress field, so we'll skip this for now
	// We'll log the book ID and title for debugging
	if hcBook != nil {
		logCtx["hardcover_book_id"] = hcBook.ID
		logCtx["hardcover_title"] = hcBook.Title
	}

	// Determine the target edition for this sync pass so we do not accidentally
	// update reads tied to another format/edition (for example, physical reads).
	var targetEditionID *int64
	if parts := strings.Split(stateKey, ":"); len(parts) == 2 {
		if parsed, parseErr := strconv.ParseInt(parts[1], 10, 64); parseErr == nil {
			targetEditionID = &parsed
		}
	}
	if targetEditionID == nil && hcBook != nil && hcBook.EditionID != "" {
		if parsed, parseErr := strconv.ParseInt(hcBook.EditionID, 10, 64); parseErr == nil {
			targetEditionID = &parsed
		}
	}
	targetEditionMutationID := ""
	if targetEditionID != nil {
		targetEditionMutationID = strconv.FormatInt(*targetEditionID, 10)
	}
	var userBookEditionID *int64
	if hcBook != nil && hcBook.EditionID != "" {
		if parsed, parseErr := strconv.ParseInt(hcBook.EditionID, 10, 64); parseErr == nil {
			userBookEditionID = &parsed
		}
	}
	if targetEditionID != nil {
		logCtx["target_edition_id"] = *targetEditionID
	}

	readMatchesTargetEdition := func(read *hardcover.UserBookRead) bool {
		if targetEditionID == nil {
			return true
		}
		return read != nil && read.EditionID != nil && *read.EditionID == *targetEditionID
	}
	normalizeProgress := func(progress float64) float64 {
		if progress > 1.0 {
			return progress / 100.0
		}
		if progress < 0 {
			return 0
		}
		return progress
	}

	priorState, priorStateExists := s.state.GetBookState(stateKey)
	if !priorStateExists {
		baseStateKey := strings.SplitN(stateKey, ":", 2)[0]
		if baseStateKey != "" {
			priorState, priorStateExists = s.state.GetBookState(baseStateKey)
		}
	}

	// Calculate progress percentage if we have duration
	progressPct := 0.0
	if book.Media.Duration > 0 {
		progressPct = (book.Progress.CurrentTime / book.Media.Duration) * 100
		logCtx["progress_percent"] = fmt.Sprintf("%.1f%%", progressPct)
	}

	// Create logger with all context
	log = s.log.With(logCtx)
	updateSyncState := func() {
		if s.config.Sync.DryRun {
			return
		}
		if s.state.UpdateBook(stateKey, progressPct, desiredStatus) {
			log.Debug("Updated book state", map[string]interface{}{
				"progress":  progressPct,
				"status":    desiredStatus,
				"state_key": stateKey,
			})
		}
		s.state.SetHasProgressSeconds(stateKey)
	}
	selectReadStatuses := func() (*hardcover.UserBookRead, *hardcover.UserBookRead, []*hardcover.UserBookRead) {
		// Find the most appropriate read status to update and identify any duplicates
		var readStatusToUpdate *hardcover.UserBookRead
		var mostRecentRead *hardcover.UserBookRead
		var mostRecentTime time.Time
		var duplicateUnfinishedReads []*hardcover.UserBookRead
		var nilEditionUnfinishedReads []*hardcover.UserBookRead
		var fallbackUserBookEditionReads []*hardcover.UserBookRead

		// First pass: identify all unfinished reads and find the one with most progress
		for i := range readStatuses {
			read := &readStatuses[i]

			isUnfinished := read.FinishedAt == nil || *read.FinishedAt == ""

			if !readMatchesTargetEdition(read) {
				if userBookEditionID != nil && isUnfinished && read.EditionID != nil && *read.EditionID == *userBookEditionID {
					fallbackUserBookEditionReads = append(fallbackUserBookEditionReads, read)
				}
				if targetEditionID != nil && isUnfinished && read.EditionID == nil {
					nilEditionUnfinishedReads = append(nilEditionUnfinishedReads, read)
				}
				continue
			}

			// Track all unfinished reads
			if isUnfinished {
				if readStatusToUpdate == nil {
					// First unfinished read we find becomes our primary
					readStatusToUpdate = read
				} else {
					// Any additional unfinished reads are duplicates
					// Compare progress and use the one with the highest progress as primary
					var currentProgress, newProgress float64

					if readStatusToUpdate.ProgressSeconds != nil {
						currentProgress = float64(*readStatusToUpdate.ProgressSeconds)
					} else {
						currentProgress = readStatusToUpdate.Progress
					}

					if read.ProgressSeconds != nil {
						newProgress = float64(*read.ProgressSeconds)
					} else {
						newProgress = read.Progress
					}

					log.Warn("Found duplicate unfinished read entry", map[string]interface{}{
						"current_read_id":    readStatusToUpdate.ID,
						"current_progress":   currentProgress,
						"duplicate_read_id":  read.ID,
						"duplicate_progress": newProgress,
					})

					// If the new one has higher progress, swap them
					if newProgress > currentProgress {
						duplicateUnfinishedReads = append(duplicateUnfinishedReads, readStatusToUpdate)
						readStatusToUpdate = read
					} else {
						duplicateUnfinishedReads = append(duplicateUnfinishedReads, read)
					}
				}
			} else {
				// Track the most recent finished read as a fallback for potential re-reads
				finishedTime, err := time.Parse("2006-01-02", *read.FinishedAt)
				if err == nil && (mostRecentRead == nil || finishedTime.After(mostRecentTime)) {
					mostRecentTime = finishedTime
					mostRecentRead = read
				}
			}
		}

		if readStatusToUpdate == nil && len(nilEditionUnfinishedReads) > 0 {
			best := nilEditionUnfinishedReads[0]
			bestProgress := 0.0
			if best.ProgressSeconds != nil {
				bestProgress = float64(*best.ProgressSeconds)
			} else {
				bestProgress = best.Progress
			}

			for i := 1; i < len(nilEditionUnfinishedReads); i++ {
				candidate := nilEditionUnfinishedReads[i]
				candidateProgress := 0.0
				if candidate.ProgressSeconds != nil {
					candidateProgress = float64(*candidate.ProgressSeconds)
				} else {
					candidateProgress = candidate.Progress
				}
				if candidateProgress > bestProgress {
					best = candidate
					bestProgress = candidateProgress
				}
			}

			readStatusToUpdate = best
			log.Warn("No unfinished read matched target edition; using unfinished read with nil edition_id", map[string]interface{}{
				"read_id":           best.ID,
				"target_edition_id": targetEditionID,
				"read_progress":     bestProgress,
			})
		} else if readStatusToUpdate != nil && len(nilEditionUnfinishedReads) > 0 {
			duplicateUnfinishedReads = append(duplicateUnfinishedReads, nilEditionUnfinishedReads...)
			log.Warn("Found unfinished reads with nil edition_id alongside a target-edition unfinished read; marking nil-edition rows as duplicates", map[string]interface{}{
				"target_read_id":         readStatusToUpdate.ID,
				"nil_edition_duplicates": len(nilEditionUnfinishedReads),
			})
		}

		if readStatusToUpdate == nil && len(fallbackUserBookEditionReads) > 0 {
			best := fallbackUserBookEditionReads[0]
			bestProgress := 0.0
			if best.ProgressSeconds != nil {
				bestProgress = float64(*best.ProgressSeconds)
			} else {
				bestProgress = best.Progress
			}

			for i := 1; i < len(fallbackUserBookEditionReads); i++ {
				candidate := fallbackUserBookEditionReads[i]
				candidateProgress := 0.0
				if candidate.ProgressSeconds != nil {
					candidateProgress = float64(*candidate.ProgressSeconds)
				} else {
					candidateProgress = candidate.Progress
				}
				if candidateProgress > bestProgress {
					best = candidate
					bestProgress = candidateProgress
				}
			}

			readStatusToUpdate = best
			log.Warn("Target edition does not match user_book edition; falling back to unfinished read on user_book edition", map[string]interface{}{
				"target_edition_id":    targetEditionID,
				"user_book_edition_id": userBookEditionID,
				"read_id":              best.ID,
				"read_progress":        bestProgress,
			})
		}
		return readStatusToUpdate, mostRecentRead, duplicateUnfinishedReads
	}
	findStaleRereadDate := func(read *hardcover.UserBookRead) (string, bool) {
		if book.Progress.IsFinished || read == nil || read.StartedAt == nil || *read.StartedAt == "" {
			return "", false
		}

		existingStartedAt := *read.StartedAt
		if len(existingStartedAt) > 10 {
			existingStartedAt = existingStartedAt[:10]
		}

		latestFinishedReadDate := ""
		for i := range readStatuses {
			finishedRead := &readStatuses[i]
			if finishedRead.FinishedAt == nil || *finishedRead.FinishedAt == "" {
				continue
			}
			// Reads without an edition are physical/manual reads and must not
			// influence stale detection for an audio edition.
			if finishedRead.EditionID == nil {
				continue
			}
			if targetEditionID != nil && *finishedRead.EditionID != *targetEditionID {
				continue
			}
			finishedDate := *finishedRead.FinishedAt
			if len(finishedDate) > 10 {
				finishedDate = finishedDate[:10]
			}
			if _, parseErr := time.Parse("2006-01-02", finishedDate); parseErr != nil {
				continue
			}
			// Ignore the zero-progress row created by stale-reread cleanup on the
			// current day so it cannot trigger another split on the next run.
			isZeroProgressClosed := (finishedRead.ProgressSeconds == nil || *finishedRead.ProgressSeconds == 0) &&
				finishedRead.Progress == 0 &&
				finishedRead.StartedAt != nil && finishedRead.FinishedAt != nil &&
				*finishedRead.StartedAt == *finishedRead.FinishedAt
			if isZeroProgressClosed && finishedDate == time.Now().Format("2006-01-02") {
				continue
			}
			if finishedDate > latestFinishedReadDate {
				latestFinishedReadDate = finishedDate
			}
		}

		return latestFinishedReadDate, latestFinishedReadDate != "" && existingStartedAt < latestFinishedReadDate
	}

	determineDryRunOutcome := func() {
		if hcBook == nil || hcBook.BookStatusID == 0 {
			reportProcessBookOutcome(ctx, OutcomeFailed, "Hardcover status unavailable during dry-run")
			return
		}
		needsMutation := statusNeedsReconcile()
		if !needsMutation && book.Progress.CurrentTime > 0 {
			read, _, _ := selectReadStatuses()
			if read == nil {
				needsMutation = true
			} else {
				_, staleReread := findStaleRereadDate(read)
				if staleReread {
					needsMutation = true
				}
				var currentProgress float64
				if read.ProgressSeconds != nil {
					currentProgress = float64(*read.ProgressSeconds)
				} else {
					currentProgress = read.Progress
				}
				threshold := 60.0
				if currentProgress < 60 || book.Progress.CurrentTime < 60 {
					threshold = 10
				}
				if !staleReread && (read.ProgressSeconds == nil || currentProgress <= 0 || math.Abs(book.Progress.CurrentTime-currentProgress) >= threshold) {
					needsMutation = true
				}
			}
		}
		if needsMutation {
			reportProcessBookOutcome(ctx, OutcomeWouldSync, "would update Hardcover progress or status")
		} else {
			reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "Hardcover progress and status already current")
		}
	}

	// In dry-run mode, log that we're in dry-run and continue with checks
	if s.config.Sync.DryRun {
		determineDryRunOutcome()
		logCtx["action"] = "dry_run_skipped"
		logCtx["reason"] = "dry-run mode is enabled"
		s.log.With(logCtx).Info("Dry-run mode: skipping update", nil)
		return nil
	}

	// Log the current progress from Audiobookshelf
	dbgCtx := make(map[string]interface{}, len(logCtx)+4)
	for k, v := range logCtx {
		dbgCtx[k] = v
	}
	dbgCtx["abs_progress"] = book.Progress.CurrentTime
	dbgCtx["started_at"] = book.Progress.StartedAt
	dbgCtx["finished_at"] = book.Progress.FinishedAt
	dbgCtx["is_finished"] = book.Progress.IsFinished
	log.Debug("Current progress from Audiobookshelf", dbgCtx)

	// Check if we have progress to report
	if book.Progress.CurrentTime <= 0 {
		reportProcessBookOutcome(ctx, OutcomeSkipped, "no progress to update")
		log.Info("No progress to update (current time is 0)", nil)
		return nil
	}

	// Check if we've recently updated this book's progress
	bookCacheKey := fmt.Sprintf("%s:%d", book.ID, userBookID)
	s.lastProgressMutex.RLock()
	lastUpdate, exists := s.lastProgressUpdates[bookCacheKey]
	s.lastProgressMutex.RUnlock()

	// If we've updated this book in the last 5 minutes and the progress is very similar (within 5 seconds),
	// skip the update to prevent unnecessary API calls
	if exists && time.Since(lastUpdate.timestamp) < 5*time.Minute {
		progressDiff := math.Abs(book.Progress.CurrentTime - lastUpdate.progress)
		if progressDiff < 5.0 {
			logCtx["last_update_time"] = lastUpdate.timestamp
			logCtx["last_progress"] = lastUpdate.progress
			logCtx["progress_diff"] = progressDiff
			if hcBook == nil || hcBook.BookStatusID == 0 {
				reportProcessBookOutcome(ctx, OutcomeFailed, "Hardcover status unavailable while verifying recent progress")
				log.Warn("Skipping update - Hardcover status is unavailable", logCtx)
				return nil
			}
			if !statusNeedsReconcile() {
				reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "recent Hardcover progress update is current")
				log.Info("Skipping update - recently updated with similar progress", logCtx)
				return nil
			}
			log.Debug("Recent progress update has stale book status; verifying read before reconciliation", logCtx)
		}
	}

	readStatusToUpdate, mostRecentRead, duplicateUnfinishedReads := selectReadStatuses()

	// If we found duplicates, clean them up
	if len(duplicateUnfinishedReads) > 0 {
		log.Warn(fmt.Sprintf("Found %d duplicate unfinished read entries; keeping highest-progress read and skipping duplicate close to avoid false finished history", len(duplicateUnfinishedReads)), nil)
	}

	latestFinishedReadDate := ""

	// If no read status found at all, we'll create a new one
	if readStatusToUpdate == nil && mostRecentRead == nil {
		log.Debug("No existing read status found, will create a new one", logCtx)
	} else {
		// Only use unfinished reads for updates - don't update finished reads for rereads
		if readStatusToUpdate == nil && mostRecentRead != nil {
			// Check if the most recent read is finished
			if mostRecentRead.FinishedAt != nil && *mostRecentRead.FinishedAt != "" {
				// This is a reread scenario - create a new read instead of updating the finished one
				log.Debug("Book has only finished reads but shows new progress - creating new read for reread", map[string]interface{}{
					"most_recent_finished_at": *mostRecentRead.FinishedAt,
					"current_progress":        book.Progress.CurrentTime,
				})
				// Set readStatusToUpdate to nil so we create a new read
				readStatusToUpdate = nil
			} else {
				// Most recent read is unfinished, we can update it
				readStatusToUpdate = mostRecentRead
				logCtx["using_most_recent_read"] = true
			}
		}

		// Log which read status we're using
		if readStatusToUpdate != nil {
			logCtx["read_status_id"] = readStatusToUpdate.ID
			// Use ProgressSeconds if available. If missing, convert percentage progress
			// when possible and force a sync so Hardcover gets canonical progress_seconds.
			var hcProgressSeconds float64
			missingProgressSeconds := false
			if readStatusToUpdate.ProgressSeconds != nil {
				hcProgressSeconds = float64(*readStatusToUpdate.ProgressSeconds)
				logCtx["existing_progress_seconds"] = hcProgressSeconds
				logCtx["progress_source"] = "progress_seconds"
			} else {
				missingProgressSeconds = true
				if readStatusToUpdate.Progress > 0 && book.Media.Duration > 0 {
					hcProgressSeconds = (readStatusToUpdate.Progress / 100.0) * book.Media.Duration
					logCtx["progress_source"] = "progress_pct_converted"
				} else {
					hcProgressSeconds = 0
					logCtx["progress_source"] = "missing_progress_seconds"
				}
				logCtx["existing_progress_seconds"] = hcProgressSeconds
			}
			if readStatusToUpdate.FinishedAt != nil {
				logCtx["read_status_finished_at"] = *readStatusToUpdate.FinishedAt
			}

			// Calculate progress difference in both absolute seconds and percentage
			progressDiff := math.Abs(float64(book.Progress.CurrentTime - hcProgressSeconds))
			minDiff := 60.0 // 60 second minimum difference to trigger an update (increased from 30s)
			forceSyncFromZero := hcProgressSeconds <= 0 && book.Progress.CurrentTime > 0
			forceSyncMissingProgress := missingProgressSeconds && book.Progress.CurrentTime > 0
			forceSync := forceSyncFromZero || forceSyncMissingProgress
			splitRereadFromStaleUnfinished := false
			latestFinishedReadDate = ""

			if !book.Progress.IsFinished && readStatusToUpdate.StartedAt != nil && *readStatusToUpdate.StartedAt != "" {
				existingStartedAt := *readStatusToUpdate.StartedAt
				if len(existingStartedAt) > 10 {
					existingStartedAt = existingStartedAt[:10]
				}

				latestFinishedReadDate, splitRereadFromStaleUnfinished = findStaleRereadDate(readStatusToUpdate)
				// Strictly-less-than: a read whose started_at already equals the latest
				// finished date is one we just split on a prior cycle (finished_at is
				// stamped with today's date). Using <= here re-matches that same read
				// every subsequent cycle, closing and recreating it in an infinite loop
				// for any book that stays in progress across multiple sync runs.
				if splitRereadFromStaleUnfinished {
					logCtx["existing_started_at"] = existingStartedAt
					logCtx["latest_finished_read_at"] = latestFinishedReadDate
				}
			}

			if splitRereadFromStaleUnfinished {
				closeObj := map[string]interface{}{
					"finished_at": latestFinishedReadDate,
				}
				if readStatusToUpdate.StartedAt != nil && *readStatusToUpdate.StartedAt != "" {
					closeObj["started_at"] = *readStatusToUpdate.StartedAt
				}
				if readStatusToUpdate.ProgressSeconds != nil {
					closeObj["progress_seconds"] = *readStatusToUpdate.ProgressSeconds
				}
				if readStatusToUpdate.EditionID != nil {
					closeObj["edition_id"] = *readStatusToUpdate.EditionID
				}

				_, closeErr := s.hardcover.UpdateUserBookRead(ctx, hardcover.UpdateUserBookReadInput{
					ID:     readStatusToUpdate.ID,
					Object: closeObj,
				})
				if closeErr != nil {
					reportProcessBookOutcome(ctx, OutcomeFailed, "failed to close stale unfinished reread")
					log.With(map[string]interface{}{
						"read_id": readStatusToUpdate.ID,
						"error":   closeErr.Error(),
					}).Error("Failed to close stale unfinished reread")
					return fmt.Errorf("failed to close stale unfinished reread: %w", withEditionBoundMutation(closeErr, targetEditionMutationID))
				}

				log.Debug("Closed stale unfinished reread, creating a new active read", map[string]interface{}{
					"closed_read_id":          readStatusToUpdate.ID,
					"closed_finished_at":      latestFinishedReadDate,
					"existing_started_at":     logCtx["existing_started_at"],
					"latest_finished_read_at": latestFinishedReadDate,
				})
				reportProcessBookOutcome(ctx, OutcomeSynced, "closed stale unfinished reread")

				// Continue via create path below.
				readStatusToUpdate = nil
			}

			// Calculate progress percentage difference if we have duration
			var progressPctDiff float64
			if book.Media.Duration > 0 {
				hcProgressPct := (hcProgressSeconds / book.Media.Duration) * 100
				absProgressPct := (book.Progress.CurrentTime / book.Media.Duration) * 100
				progressPctDiff = math.Abs(hcProgressPct - absProgressPct)
				logCtx["existing_progress_pct"] = fmt.Sprintf("%.1f%%", hcProgressPct)
				logCtx["progress_pct_diff"] = fmt.Sprintf("%.1f%%", progressPctDiff)
			}

			// If progress is very small, be more lenient
			if hcProgressSeconds < 60 || book.Progress.CurrentTime < 60 {
				minDiff = 10.0 // 10 second threshold for new/small progress
			}
			handleSkippedProgressUpdate := func(shouldUpdateSyncState bool) error {
				// Status reconciliation is independent of progress, but a threshold
				// skip must not checkpoint progress that was never written to Hardcover.
				if !statusNeedsReconcile() {
					if hcBook == nil || hcBook.BookStatusID == 0 {
						reportProcessBookOutcome(ctx, OutcomeFailed, "Hardcover status unavailable while checking progress")
						return nil
					}
					// A no-op can advance local state only when Hardcover returned a
					// concrete status matching the progress/read snapshot we verified.
					if shouldUpdateSyncState && hcBook != nil && hcBook.BookStatusID == desiredStatusID {
						updateSyncState()
						reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "Hardcover progress and status already current")
					} else if !shouldUpdateSyncState {
						reportProcessBookOutcome(ctx, OutcomeSkipped, "progress difference below threshold")
					}
					return nil
				}
				if err := reconcileBookStatus(); err != nil {
					return err
				}
				if shouldUpdateSyncState {
					updateSyncState()
				}
				return nil
			}

			if readStatusToUpdate == nil {
				log.Debug("Proceeding to create a new read for reread session", logCtx)
			} else if forceSync {
				if forceSyncMissingProgress {
					logCtx["force_sync_reason"] = "hardcover_progress_seconds_missing"
					log.Debug("Hardcover unfinished read is missing progress_seconds, forcing update", logCtx)
				} else {
					logCtx["force_sync_reason"] = "hardcover_progress_seconds_is_zero"
					log.Debug("Hardcover progress is zero while ABS has progress, forcing update", logCtx)
				}
			} else {
				// If progress is nearly the same (within 1 second), skip update regardless of threshold
				if progressDiff < 1.0 {
					logCtx["progress_diff_seconds"] = fmt.Sprintf("%.2f", progressDiff)
					log.Info("Progress is identical or nearly identical, skipping update", logCtx)
					return handleSkippedProgressUpdate(true)
				}
			}

			logCtx["progress_diff_seconds"] = fmt.Sprintf("%.2f", progressDiff)
			logCtx["min_diff_seconds"] = minDiff

			// Skip update if progress difference is below threshold
			if readStatusToUpdate != nil && !forceSync && progressDiff < minDiff {
				log.Info("Progress difference below threshold, skipping update", logCtx)
				return handleSkippedProgressUpdate(false)
			}

			if latestFinishedReadDate != "" {
				logCtx["latest_finished_read_at"] = latestFinishedReadDate
			}

			// Warn about extremely large progress differences (> 1 hour)
			if progressDiff > 3600 {
				logCtx["progress_diff_hours"] = fmt.Sprintf("%.2f", progressDiff/3600)
				logCtx["abs_progress_time"] = time.Duration(int64(book.Progress.CurrentTime) * int64(time.Second)).String()
				logCtx["hc_progress_time"] = time.Duration(int64(hcProgressSeconds) * int64(time.Second)).String()
				log.Warn("Extremely large progress difference detected. Possible book mapping or sync issue.", logCtx)
			}

			log.Debug("Significant progress difference detected, will update", logCtx)
		}
	}

	// Prepare the update object with progress
	updateObj := map[string]interface{}{
		"progress_seconds": int64(book.Progress.CurrentTime),
	}

	// For started_at, we need to be careful:
	// - If this is an existing read that's being updated, preserve the existing started_at
	// - Only set started_at if we're creating a new read or if the existing one doesn't have it
	if readStatusToUpdate != nil && readStatusToUpdate.StartedAt != nil && *readStatusToUpdate.StartedAt != "" {
		existingStartedAt := *readStatusToUpdate.StartedAt
		if len(existingStartedAt) > 10 {
			existingStartedAt = existingStartedAt[:10]
		}

		if latestFinishedReadDate != "" && existingStartedAt < latestFinishedReadDate {
			// Stale reread start date: refresh start date for the active unfinished read.
			newStartedAt := time.Now().Format("2006-01-02")
			if book.Progress.StartedAt > 0 {
				absStartedAt := time.Unix(book.Progress.StartedAt/1000, 0).Format("2006-01-02")
				if absStartedAt > latestFinishedReadDate {
					newStartedAt = absStartedAt
				}
			}
			updateObj["started_at"] = newStartedAt
			log.Debug("Detected stale started_at on unfinished reread; refreshing started_at", map[string]interface{}{
				"existing_started_at":     existingStartedAt,
				"latest_finished_read_at": latestFinishedReadDate,
				"new_started_at":          newStartedAt,
			})
		} else {
			// Preserve the existing started_at from Hardcover to avoid unnecessary churn.
			updateObj["started_at"] = *readStatusToUpdate.StartedAt
			log.Debug("Preserving existing started_at from Hardcover", map[string]interface{}{
				"existing_started_at": *readStatusToUpdate.StartedAt,
			})
		}
	} else if book.Progress.StartedAt > 0 {
		// Only use ABS started_at for new reads or if no started_at exists
		startedAt := time.Unix(book.Progress.StartedAt/1000, 0).Format("2006-01-02")
		updateObj["started_at"] = startedAt
	}

	// Handle finished status
	if book.Progress.IsFinished && book.Progress.FinishedAt > 0 {
		finishedAt := time.Unix(book.Progress.FinishedAt/1000, 0).Format("2006-01-02")
		updateObj["finished_at"] = finishedAt
	} else if readStatusToUpdate != nil && readStatusToUpdate.FinishedAt != nil {
		// If the book is not finished in ABS but was finished in Hardcover, mark it as in-progress
		updateObj["finished_at"] = nil
	}

	// Check if the book is marked as finished in both systems
	isFinishedInABS := book.Progress.IsFinished
	// HardcoverBook doesn't have a Status field, so we'll assume it's not finished
	// We'll need to get this information from the read status instead
	isFinishedInHC := false
	if readStatusToUpdate != nil && readStatusToUpdate.FinishedAt != nil && *readStatusToUpdate.FinishedAt != "" {
		isFinishedInHC = true
	} else if readStatusToUpdate == nil && mostRecentRead != nil && mostRecentRead.FinishedAt != nil && *mostRecentRead.FinishedAt != "" {
		isFinishedInHC = true
	}

	// If the book is marked as finished in both systems, we don't need to update anything
	if isFinishedInABS && isFinishedInHC {
		log.Info("Book is already marked as finished in both systems, skipping update", logCtx)
		if statusNeedsReconcile() {
			if err := reconcileBookStatus(); err != nil {
				return err
			}
			updateSyncState()
		} else if hcBook != nil && hcBook.BookStatusID == desiredStatusID {
			// A concrete matching status confirms that the remote snapshot is
			// synchronized, so record it locally even though no mutation was needed.
			updateSyncState()
			reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "Hardcover read and status already current")
		} else {
			reportProcessBookOutcome(ctx, OutcomeFailed, "Hardcover status unavailable while checking finished book")
		}
		return nil
	}

	// If we have a read status to update, update it
	if readStatusToUpdate != nil {
		logCtx["existing_read_status_id"] = readStatusToUpdate.ID

		// Use ProgressSeconds if available, otherwise fall back to Progress field
		var hcProgressSeconds float64
		if readStatusToUpdate.ProgressSeconds != nil {
			hcProgressSeconds = float64(*readStatusToUpdate.ProgressSeconds)
		} else {
			hcProgressSeconds = readStatusToUpdate.Progress
		}
		logCtx["existing_progress"] = hcProgressSeconds

		if readStatusToUpdate.FinishedAt != nil {
			logCtx["existing_finished_at"] = *readStatusToUpdate.FinishedAt
		}

		// Format the finished date from Audiobookshelf
		absFinishedAt := ""
		if book.Progress.FinishedAt > 0 {
			t := time.Unix(book.Progress.FinishedAt/1000, 0)
			absFinishedAt = t.Format("2006-01-02")
		}

		// If the book is marked as finished in ABS
		if book.Progress.IsFinished && book.Progress.FinishedAt > 0 {
			// If the existing status is not finished, or has a different finished date
			if readStatusToUpdate.FinishedAt == nil || *readStatusToUpdate.FinishedAt == "" ||
				*readStatusToUpdate.FinishedAt != absFinishedAt {

				// Update the existing read status with the new finished date
				updateObj["finished_at"] = absFinishedAt
				logCtx["abs_finished_date"] = absFinishedAt
				if readStatusToUpdate.FinishedAt != nil {
					logCtx["hardcover_finished_date"] = *readStatusToUpdate.FinishedAt
				}
				log.Debug("Updating existing read status with new finished date", logCtx)
			} else {
				// If the existing status is already finished with the same date, skip update
				log.Info("Skipping update - existing read status is already marked as finished with the same date", logCtx)
				return nil
			}
		} else {
			// Progress difference was already checked above, so we can proceed with the update
			// Get the values from the log context to avoid undefined variables
			pDiff, _ := logCtx["progress_diff_seconds"].(string)
			mDiff, _ := logCtx["min_diff_seconds"].(float64)
			log.Debug(fmt.Sprintf("Updating existing read status - progress difference (%s) >= min threshold (%.2f)", pDiff, mDiff), logCtx)
		}

		// EditionID removed from update to prevent edition switching
		// The read is already linked to the user book, we shouldn't change its edition

		// Update the read with the current progress
		updateInput := hardcover.UpdateUserBookReadInput{
			ID:     readStatusToUpdate.ID,
			Object: updateObj,
		}

		logCtx["update_input"] = updateInput
		log.Debug("Updating existing read status", logCtx)

		_, err = s.hardcover.UpdateUserBookRead(ctx, updateInput)
		if err != nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to update Hardcover read status")
			errCtx := map[string]interface{}{
				"read_id": readStatusToUpdate.ID,
				"error":   err.Error(),
			}
			log.With(errCtx).Error("Failed to update progress")
			return fmt.Errorf("failed to update progress: %w", withEditionBoundMutation(err, targetEditionMutationID))
		}

		if s.config.Sync.DryRun {
			log.Info("Successfully simulated read status update in Hardcover", logCtx)
		} else {
			log.Info("Successfully updated read status in Hardcover", logCtx)
		}
		reportProcessBookOutcome(ctx, OutcomeSynced, "updated Hardcover read progress")

		if err := reconcileBookStatus(); err != nil {
			return err
		}
		if hcBook == nil || hcBook.BookStatusID == 0 {
			// The read update succeeded, but we cannot verify the book status.
			// Leave state unadvanced and clear the recent-progress guard so the
			// next run checks Hardcover again without repeating the mutation.
			clearProgressUpdateCache()
			log.Info("Book status unavailable after read update; leaving sync state retryable", nil)
			return nil
		}

		// Update the sync state only after every required Hardcover mutation has
		// succeeded. This keeps a failed status transition retryable next run.
		updateSyncState()
		bookCacheKey := fmt.Sprintf("%s:%d", book.ID, userBookID)
		s.lastProgressMutex.Lock()
		s.lastProgressUpdates[bookCacheKey] = progressUpdateInfo{
			timestamp: time.Now(),
			progress:  book.Progress.CurrentTime,
		}
		s.lastProgressMutex.Unlock()
	} else {
		// Create a new read status since none exists
		progressSeconds := int(book.Progress.CurrentTime)
		createObj := hardcover.DatesReadInput{
			ProgressSeconds: &progressSeconds,
		}

		// For the start date, we need to determine if this is a reread
		// If we have a mostRecentRead that's finished, this is a reread - use current date
		// Otherwise, use the date from Audiobookshelf
		if mostRecentRead != nil && mostRecentRead.FinishedAt != nil && *mostRecentRead.FinishedAt != "" {
			// This is a reread. Prefer ABS started_at when it's newer than the latest
			// finished read date, otherwise fall back to today's date.
			newStartedAt := time.Now().Format("2006-01-02")
			latestFinishedDate := *mostRecentRead.FinishedAt
			if len(latestFinishedDate) > 10 {
				latestFinishedDate = latestFinishedDate[:10]
			}
			if book.Progress.StartedAt > 0 {
				absStartedAt := time.Unix(book.Progress.StartedAt/1000, 0).Format("2006-01-02")
				if latestFinishedDate == "" || absStartedAt > latestFinishedDate {
					newStartedAt = absStartedAt
				}
			}
			createObj.StartedAt = &newStartedAt
			log.Debug("Creating new read status for reread", map[string]interface{}{
				"original_read_id":        mostRecentRead.ID,
				"latest_finished_read_at": latestFinishedDate,
				"abs_started_at_ms":       book.Progress.StartedAt,
				"new_started_at":          newStartedAt,
			})
			// For rereads, don't set finished_at even if the book is marked as finished in ABS
			// The finished_at should be set only when the user actually finishes this reading session
		} else {
			// This is a first read - use the date from Audiobookshelf
			if book.Progress.StartedAt > 0 {
				startedAtTime := time.Unix(book.Progress.StartedAt/1000, 0)
				startedAt := startedAtTime.Format("2006-01-02")

				// If ABS reports an old started_at but recent sync state indicates
				// a likely restarted session, prefer today's date to avoid creating
				// a new read entry anchored to stale history.
				if priorStateExists {
					currentProgressNorm := 0.0
					if book.Media.Duration > 0 {
						currentProgressNorm = normalizeProgress(book.Progress.CurrentTime / book.Media.Duration)
					}
					priorProgressNorm := normalizeProgress(priorState.LastProgress)
					likelyRestart := priorState.Status == "FINISHED" ||
						(priorState.Status == "IN_PROGRESS" && priorProgressNorm > currentProgressNorm+0.15)
					recentlyObserved := priorState.LastUpdated > 0 && time.Since(time.Unix(priorState.LastUpdated, 0)) < (30*24*time.Hour)
					staleABSStart := time.Since(startedAtTime) > (120 * 24 * time.Hour)

					if likelyRestart && recentlyObserved && staleABSStart {
						startedAt = time.Now().Format("2006-01-02")
						log.Warn("ABS started_at appears stale for a likely restarted session; using today's date for new read", map[string]interface{}{
							"abs_started_at":         startedAtTime.Format("2006-01-02"),
							"replacement_started_at": startedAt,
							"prior_status":           priorState.Status,
							"prior_progress":         priorProgressNorm,
							"current_progress":       currentProgressNorm,
						})
					}
				}

				createObj.StartedAt = &startedAt
			}
			// Only set finished_at for first reads, not for rereads
			if book.Progress.IsFinished && book.Progress.FinishedAt > 0 {
				finishedAt := time.Unix(book.Progress.FinishedAt/1000, 0).Format("2006-01-02")
				createObj.FinishedAt = &finishedAt
			}
		}

		// Get the edition ID from the user book
		// Try cache first. Keep the outer value in sync because status
		// reconciliation below uses the same current user-book snapshot.
		var creationHCBook *models.HardcoverBook
		var creationErr error

		if cachedUserBook, found := s.getUserBookSnapshot(ctx, int(userBookID)); found {
			log.Debug("User book found in cache for read status creation", map[string]interface{}{
				"user_book_id": userBookID,
			})
			creationHCBook = cachedUserBook
		} else {
			// Not in cache, fetch from API
			creationHCBook, creationErr = s.hardcover.GetUserBook(ctx, strconv.FormatInt(userBookID, 10))
			if creationErr == nil && creationHCBook != nil {
				// Cache the result
				setOperationUserBookSnapshot(ctx, int(userBookID), creationHCBook)
				s.userBookCache.SetByUserBook(int(userBookID), creationHCBook)
				log.Debug("User book cached for read status creation", map[string]interface{}{
					"user_book_id": userBookID,
				})
			}
		}
		if creationErr != nil || creationHCBook == nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to load Hardcover user book for read creation")
			errMsg := "User book not found"
			if creationErr != nil {
				errMsg = fmt.Sprintf("Failed to get user book: %v", creationErr)
			}
			errCtx := map[string]interface{}{"error": errMsg}
			log.With(errCtx).Error("Cannot create read status without user book")
			return fmt.Errorf("cannot create read status: %s", errMsg)
		}
		hcBook = creationHCBook

		if hcBook.EditionID != "" {
			if eid, convErr := strconv.ParseInt(hcBook.EditionID, 10, 64); convErr == nil && eid != 0 {
				createObj.EditionID = &eid
			}
		}

		// Insert the new read status FIRST before setting the book status to
		// IN_PROGRESS. This prevents Hardcover from auto-creating a blank
		// unfinished read row as a side effect of the status change, which
		// would otherwise result in duplicate reads on subsequent syncs.
		// Per-run guard to avoid duplicate inserts for the same userBookID
		// Cross-run idempotency guard: if prior sync state already shows nearly the
		// same in-progress progress, avoid inserting a duplicate read when the API
		// snapshot temporarily appears empty.
		if priorStateExists && priorState.Status == "IN_PROGRESS" && priorState.LastUpdated > 0 {
			priorProgress := normalizeProgress(priorState.LastProgress)
			currentProgress := 0.0
			if book.Media.Duration > 0 {
				currentProgress = normalizeProgress(book.Progress.CurrentTime / book.Media.Duration)
			}
			progressDelta := math.Abs(currentProgress - priorProgress)
			recentlySynced := time.Since(time.Unix(priorState.LastUpdated, 0)) < (24 * time.Hour)

			if currentProgress > 0 && priorProgress > 0 && progressDelta < 0.005 && recentlySynced {
				log.Warn("Skipping read creation because prior sync state already has nearly identical in-progress progress", map[string]interface{}{
					"user_book_id":             userBookID,
					"prior_progress":           priorProgress,
					"current_progress":         currentProgress,
					"progress_delta":           progressDelta,
					"prior_state_last_updated": priorState.LastUpdated,
				})
				reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "prior sync state already has current progress")
				return nil
			}
		}

		// Per-run guard to avoid duplicate inserts for the same userBookID
		s.createdReadsMutex.Lock()
		if _, exists := s.createdReadsThisRun[userBookID]; exists {
			s.createdReadsMutex.Unlock()
			log.Warn("Per-run guard: read already created for this userBookID during this sync run; skipping insert", map[string]interface{}{
				"user_book_id": userBookID,
			})
			reportProcessBookOutcome(ctx, OutcomeAlreadyCurrent, "read was already created in this sync run")
			return nil
		}
		s.createdReadsThisRun[userBookID] = struct{}{}
		s.createdReadsMutex.Unlock()

		_, err = s.hardcover.InsertUserBookRead(ctx, hardcover.InsertUserBookReadInput{
			UserBookID: userBookID,
			DatesRead:  createObj,
		})

		if err != nil {
			reportProcessBookOutcome(ctx, OutcomeFailed, "failed to create Hardcover read status")
			// Roll back guard on failure so a retry can occur
			s.createdReadsMutex.Lock()
			delete(s.createdReadsThisRun, userBookID)
			s.createdReadsMutex.Unlock()
			errCtx := map[string]interface{}{"error": err.Error()}
			log.With(errCtx).Error("Failed to create read status in Hardcover")
			return fmt.Errorf("failed to create read status in Hardcover: %w", withEditionBoundMutation(err, targetEditionMutationID))
		}

		if s.config.Sync.DryRun {
			log.Info("Successfully simulated read status creation in Hardcover", nil)
		} else {
			log.Info("Successfully created new read status in Hardcover", nil)
		}
		reportProcessBookOutcome(ctx, OutcomeSynced, "created Hardcover read progress")

		// Set the book status after inserting the read, so HC does not auto-create
		// a blank row as a side effect. Reconcile stale statuses for rereads too.
		currentStatusID := 0
		if hcBook != nil {
			currentStatusID = hcBook.BookStatusID
		}
		if statusNeedsReconcile() {
			if err := reconcileBookStatus(); err != nil {
				return err
			}
		} else if currentStatusID == 0 {
			// Preserve the existing behavior for responses without a status:
			// inserting a read is followed by the desired status transition.
			if err := s.hardcover.UpdateUserBookStatus(ctx, hardcover.UpdateUserBookStatusInput{
				ID:       userBookID,
				StatusID: desiredStatusID,
			}); err != nil {
				reportProcessBookOutcome(ctx, OutcomeFailed, "failed to set Hardcover status after read creation")
				log.With(map[string]interface{}{
					"error":          err.Error(),
					"desired_status": desiredStatus,
				}).Error("Failed to set desired book status after read creation")
				return fmt.Errorf("failed to set %s status after read creation: %w", desiredStatus, err)
			}
			reportProcessBookOutcome(ctx, OutcomeSynced, "updated Hardcover status after read creation")
			s.userBookCache.InvalidateByUserBook(int(userBookID))
			s.deleteBlankReads(ctx, userBookID, log)
		}

		// Update the sync state only after every required Hardcover mutation has
		// succeeded. This keeps a failed status transition retryable next run.
		updateSyncState()

		return nil
	}
	// Ensure function returns nil when update path completes without earlier returns
	return nil
}

// deleteBlankReads detects and deletes auto-created blank read rows that Hardcover
// can create as a side effect of status transitions. Blank reads have no progress,
// no progress_seconds, and no finished_at timestamp. Optional protected IDs
// preserve pre-existing blank history snapshotted before a FINISHED transition.
func (s *Service) deleteBlankReads(ctx context.Context, userBookID int64, log *logger.Logger, protected ...map[int64]string) {
	allReads, refetchErr := s.hardcover.GetUserBookReads(ctx, hardcover.GetUserBookReadsInput{
		UserBookID: userBookID,
	})
	if refetchErr != nil {
		log.With(map[string]interface{}{"error": refetchErr.Error()}).Warn("Failed to check for blank reads after status transition")
		return
	}
	for i := range allReads {
		read := &allReads[i]
		if len(protected) > 0 {
			if _, exists := protected[0][read.ID]; exists {
				continue
			}
		}
		if read.ProgressSeconds != nil {
			continue
		}
		if read.Progress > 0 {
			continue
		}
		if read.FinishedAt != nil && *read.FinishedAt != "" {
			continue
		}
		log.Warn("Deleting auto-created blank read after status transition", map[string]interface{}{
			"blank_read_id": read.ID,
			"user_book_id":  userBookID,
		})
		if delErr := s.hardcover.DeleteUserBookRead(ctx, read.ID); delErr != nil {
			log.With(map[string]interface{}{"error": delErr.Error()}).Warn("Failed to delete auto-created blank read")
		}
	}
}

// determineBookStatus determines the book status based on progress and finished status
func (s *Service) determineBookStatus(progress float64, isFinished bool, finishedAt int64) string {
	// If the book is marked as finished, return "FINISHED"
	if isFinished && finishedAt > 0 {
		return "FINISHED"
	}

	// If progress is 100% or more, consider it finished
	if progress >= 1.0 {
		return "FINISHED"
	}

	// If there's some progress but not finished, consider it in progress
	if progress > 0 {
		return "IN_PROGRESS"
	}

	// Only return WANT_TO_READ if sync_want_to_read is enabled
	if s.config.Sync.SyncWantToRead {
		return "WANT_TO_READ"
	}

	// If sync_want_to_read is disabled, return empty string for 0% progress books
	return ""
}

// isFinishedWithoutFinishedAt reports whether the book is explicitly finished
// or has a computed FINISHED status without supplying the completion date
// required to update Hardcover reading state safely.
func isFinishedWithoutFinishedAt(status string, isFinished bool, finishedAt int64) bool {
	return finishedAt <= 0 && (isFinished || status == "FINISHED")
}

// isBookDNF checks if the book is marked as DNF (Did Not Finish) in Hardcover
func (s *Service) isBookDNF(userBook *models.HardcoverBook) bool {
	if userBook == nil {
		return false
	}
	// DNF status ID is 5 according to Hardcover API documentation
	return userBook.BookStatusID == 5
}

// processFoundBook handles the common logic for processing a found book
func (s *Service) processFoundBook(ctx context.Context, hcBook *models.HardcoverBook, book models.AudiobookshelfBook) (*models.HardcoverBook, error) {
	if hcBook == nil {
		return nil, errors.New("book cannot be nil")
	}

	// Create base logger with common fields
	logCtx := map[string]interface{}{
		"title": book.Media.Metadata.Title,
	}

	// Add book-specific fields if available
	logCtx["book_id"] = hcBook.ID
	if hcBook.EditionID != "" {
		logCtx["edition_id"] = hcBook.EditionID
	}
	log := s.log.With(logCtx)

	// processBook reconciles ownership after the final match is confirmed. Keep
	// the existing behavior for callers that use processFoundBook directly.
	if _, inProcessBook := ctx.Value(processBookOwnershipStateKey{}).(*processBookOwnershipState); !inProcessBook {
		s.reconcileBookOwnership(ctx, hcBook, book)
	}

	// If we don't have an edition ID but have a book ID, try to get the first edition
	if (hcBook.EditionID == "" || hcBook.EditionID == "0") && hcBook.ID != "" {
		// Get edition details (caching is handled in the Hardcover client)
		edition, err := s.hardcover.GetEdition(ctx, hcBook.ID)

		if err != nil {
			log.Warn("Failed to get edition details, will try to continue with basic info", map[string]interface{}{
				"error": err.Error(),
			})
		} else if edition != nil {
			hcBook.EditionID = edition.ID
			hcBook.EditionASIN = edition.ASIN
			hcBook.EditionISBN10 = edition.ISBN10
			hcBook.EditionISBN13 = edition.ISBN13
			log.Debug("Retrieved edition details", map[string]interface{}{
				"edition_id": hcBook.EditionID,
				"isbn10":     hcBook.EditionISBN10,
				"isbn13":     hcBook.EditionISBN13,
				"asin":       hcBook.EditionASIN,
			})
		}
	}

	// The user book is resolved once by processBook after the final match is
	// verified and the skip guards have run. Resolving it here as well repeated
	// those requests and could create a user book for an item that is then skipped.
	log.Debug("Processed found book", map[string]interface{}{
		"book_id":    hcBook.ID,
		"edition_id": hcBook.EditionID,
	})

	return hcBook, nil
}

// reconcileBookOwnership checks the user's Owned list before marking the
// matched Hardcover edition as owned. processBook calls this once after its
// final match is confirmed; processFoundBook also uses it for direct callers.
func (s *Service) reconcileBookOwnership(ctx context.Context, hcBook *models.HardcoverBook, book models.AudiobookshelfBook) {
	if !s.config.Sync.SyncOwned || hcBook == nil || hcBook.EditionID == "" || hcBook.EditionID == "0" {
		return
	}

	log := s.log.With(map[string]interface{}{
		"title":      book.Media.Metadata.Title,
		"book_id":    hcBook.ID,
		"edition_id": hcBook.EditionID,
	})
	editionID, err := strconv.Atoi(hcBook.EditionID)
	if err != nil {
		log.Warn("Invalid edition ID format for marking as owned", map[string]interface{}{
			"edition_id": hcBook.EditionID,
			"error":      err.Error(),
		})
		return
	}

	// Check ownership using Hardcover BOOK ID, matching the client's Owned-list query.
	bookIDInt, err := strconv.Atoi(hcBook.ID)
	if err != nil {
		log.Warn("Invalid book ID format for ownership check", map[string]interface{}{
			"book_id": hcBook.ID,
			"error":   err.Error(),
		})
		return
	}
	// Ownership rarely changes, so a recent confirmation for this saved match
	// replaces the per-sync check until the configured recheck interval expires.
	tokenFingerprint := ownershipTokenFingerprint(s.config.Hardcover.Token)
	recheckDays := s.config.Sync.OwnershipRecheckDays
	recheckInterval := time.Duration(recheckDays) * 24 * time.Hour
	if recheckDays > 0 && s.state != nil && s.state.OwnershipVerifiedSince(book.ID, hcBook.ID, hcBook.EditionID, tokenFingerprint, time.Now().Add(-recheckInterval)) {
		log.Debug("Skipping ownership check: recently verified for this saved match", nil)
		return
	}
	isOwned, err := s.hardcover.CheckBookOwnership(ctx, bookIDInt)
	if err != nil {
		reportProcessBookOwnership(ctx, OutcomeFailed, "failed to verify Hardcover ownership", err)
		log.Warn("Failed to check book ownership status", map[string]interface{}{
			"book_id":    bookIDInt,
			"edition_id": editionID,
			"error":      err.Error(),
		})
		return
	}
	if isOwned {
		log.Debug("Book is already marked as owned", map[string]interface{}{
			"book_id":    bookIDInt,
			"edition_id": editionID,
		})
		s.rememberOwnershipVerified(book, hcBook)
		return
	}

	if s.config.Sync.DryRun {
		reportProcessBookOwnership(ctx, OutcomeWouldSync, "would mark Hardcover edition as owned", nil)
		log.Info("[DRY-RUN] Would mark edition as owned", map[string]interface{}{
			"book_id":    bookIDInt,
			"edition_id": editionID,
		})
		return
	}

	if err := s.hardcover.MarkEditionAsOwned(ctx, editionID); err != nil {
		reportProcessBookOwnership(ctx, OutcomeFailed, "failed to mark Hardcover edition as owned", err)
		log.Warn("Failed to mark edition as owned", map[string]interface{}{
			"edition_id": editionID,
			"error":      err.Error(),
		})
		return
	}

	s.rememberOwnershipVerified(book, hcBook)
	reportProcessBookOwnership(ctx, OutcomeSynced, "marked Hardcover edition as owned", nil)
	log.Info("Successfully marked edition as owned", map[string]interface{}{
		"book_id":    bookIDInt,
		"edition_id": editionID,
	})
}

// rememberOwnershipVerified saves that the matched book and edition are on the
// Owned list. Dry runs persist nothing, and only a saved association can carry it.
func (s *Service) rememberOwnershipVerified(book models.AudiobookshelfBook, hcBook *models.HardcoverBook) {
	if s.state == nil || s.config.Sync.DryRun {
		return
	}
	s.state.RecordOwnershipVerified(book.ID, hcBook.ID, hcBook.EditionID, ownershipTokenFingerprint(s.config.Hardcover.Token), time.Now())
}

func ownershipTokenFingerprint(token string) string {
	if token == "" {
		return ""
	}
	fingerprint := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", fingerprint[:])
}

func hasValidHardcoverOwnershipIDs(hcBook *models.HardcoverBook) bool {
	if hcBook == nil {
		return false
	}
	bookID, bookErr := strconv.Atoi(hcBook.ID)
	editionID, editionErr := strconv.Atoi(hcBook.EditionID)
	return bookErr == nil && bookID > 0 && editionErr == nil && editionID > 0
}

// calculateTitleSimilarity returns a similarity score between two titles
// The score ranges from 0 (completely different) to 1 (exact match)
// It uses a combination of techniques to calculate similarity
func calculateTitleSimilarity(title1, title2 string) float64 {
	// Normalize both titles to lowercase
	title1 = strings.ToLower(title1)
	title2 = strings.ToLower(title2)

	// Remove common punctuation and normalize spaces
	title1 = normalizeTitle(title1)
	title2 = normalizeTitle(title2)

	// Check for exact match after normalization
	if title1 == title2 {
		return 1.0
	}

	// If one title is fully contained in the other, that's a strong signal
	if strings.Contains(title1, title2) || strings.Contains(title2, title1) {
		// Calculate length ratio to prefer closer length matches
		len1 := float64(len(title1))
		len2 := float64(len(title2))
		lenRatio := math.Min(len1, len2) / math.Max(len1, len2)

		// Return high score (0.8-0.9) based on length ratio
		return 0.8 + (0.1 * lenRatio)
	}

	// Split into words for word-based comparison
	words1 := strings.Fields(title1)
	words2 := strings.Fields(title2)

	// Count matching words
	matchCount := 0
	for _, word1 := range words1 {
		for _, word2 := range words2 {
			if word1 == word2 && len(word1) > 2 { // Only count matches for words longer than 2 chars
				matchCount++
				break
			}
		}
	}

	// Calculate word match ratio
	totalUniqueWords := len(getUniqueWords(append(words1, words2...)))
	wordMatchRatio := float64(matchCount) / float64(totalUniqueWords)

	// Return a score that considers word matches
	return math.Min(0.7, wordMatchRatio) // Cap at 0.7 to ensure exact/contained matches rank higher
}

// normalizeTitle removes punctuation and normalizes spaces in a title
func normalizeTitle(title string) string {
	// Remove punctuation
	var sb strings.Builder
	for _, r := range title {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}

	// Normalize spaces
	normalized := strings.Join(strings.Fields(sb.String()), " ")
	return normalized
}

// getUniqueWords returns a slice of unique words from the input words
func getUniqueWords(words []string) []string {
	wordSet := make(map[string]struct{})
	for _, word := range words {
		wordSet[word] = struct{}{}
	}

	unique := make([]string, 0, len(wordSet))
	for word := range wordSet {
		unique = append(unique, word)
	}

	return unique
}

// findBookInHardcoverByTitleAuthor searches for a book in Hardcover by title and author
// This should only be used for mismatch handling when a book can't be found by ASIN/ISBN
// Note: This function intentionally does not call GetEdition with the book ID after finding a match.
// While we have the capability to get edition details, we deliberately avoid it here because:
// 1. GetEdition expects an edition ID, not a book ID
// 2. Using a book ID with GetEdition would always fail or return incorrect data
// 3. For our sync purposes, minimal book data is sufficient when no edition is found
// If a caller truly needs edition details, they should handle that separately after receiving
// the book information returned by this function.
func (s *Service) findBookInHardcoverByTitleAuthor(ctx context.Context, book models.AudiobookshelfBook) (*models.HardcoverBook, error) {
	// Normalize title and author for better matching
	title := strings.TrimSpace(book.Media.Metadata.Title)
	author := strings.TrimSpace(book.Media.Metadata.AuthorName)

	// Create a logger with search context
	logCtx := map[string]interface{}{
		"search_method": "title_author",
		"title":         title,
		"author":        author,
	}
	log := s.log.With(logCtx)

	s.debugRequestIntent(log, "Searching for book by title and author", nil)

	// Build search query with title and author if available
	searchQuery := title
	if author != "" {
		searchQuery = fmt.Sprintf("%s %s", title, author)
	}

	// Update logger with query
	log = log.With(map[string]interface{}{
		"query": searchQuery,
	})

	// Search for books using the search API
	searchResults, err := s.hardcover.SearchBooks(ctx, searchQuery, "")
	if err != nil {
		log.Error("Failed to search for books", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("%w: failed to search for books: %w", errHardcoverLookupFailed, err)
	}

	if len(searchResults) == 0 {
		log.Debug("No books found matching search query", nil)
		return nil, fmt.Errorf("%w: no books found matching search query: %s", errHardcoverBookNotFound, searchQuery)
	}

	// Check if the original title contains "summary" to avoid filtering in that case
	titleHasSummary := strings.Contains(strings.ToLower(title), "summary")

	// Get the best result based on filtering and similarity scoring
	var bestMatch *models.HardcoverBook
	var highestScore float64
	var matchDetails []string

	// Log number of results found
	log.Debug("Search returned multiple results, will apply filtering and scoring", map[string]interface{}{
		"result_count": len(searchResults),
	})

	// Calculate scores for each result and find the best match
	for _, result := range searchResults {
		resultTitle := result.Title
		resultLower := strings.ToLower(resultTitle)

		// Skip results that contain "Summary" if original doesn't (summary books are less relevant)
		if !titleHasSummary && (strings.Contains(resultLower, "summary of") ||
			strings.Contains(resultLower, "summary:") ||
			strings.HasPrefix(resultLower, "summary ")) {
			log.Debug("Skipping summary book", map[string]interface{}{
				"title": resultTitle,
				"id":    result.ID,
			})
			continue
		}

		// Calculate similarity score
		score := calculateTitleSimilarity(title, resultTitle)

		// Boost score if author matches
		if author != "" && strings.Contains(strings.ToLower(resultTitle), strings.ToLower(author)) {
			score += 0.1 // Boost score for author match in title
			if score > 1.0 {
				score = 1.0 // Cap at 1.0
			}
		}

		// Track match details for logging
		matchDetails = append(matchDetails, fmt.Sprintf("%s (ID: %s, Score: %.2f)",
			resultTitle, result.ID, score))

		// Update best match if score is higher
		if score > highestScore {
			highestScore = score
			bestMatch = &models.HardcoverBook{
				ID:           result.ID,
				Title:        resultTitle,
				Slug:         result.Slug,
				BookStatusID: 0, // Will be set when we get the full book details
				// Include additional details from search result
				Authors:       result.Authors,
				Publisher:     result.Publisher,
				ReleaseDate:   result.ReleaseDate,
				CoverImageURL: result.CoverImageURL,
				ASIN:          result.ASIN,
				EditionISBN13: result.EditionISBN13,
				EditionISBN10: result.EditionISBN10,
			}
		}
	}

	// Log all match details for debugging
	log.Debug("Match scores for all results", map[string]interface{}{
		"matches": matchDetails,
	})

	// If no match found after filtering, fall back to first result
	if bestMatch == nil && len(searchResults) > 0 {
		log.Warn("No best match found after filtering, falling back to first result", nil)
		firstResult := searchResults[0]
		bestMatch = &models.HardcoverBook{
			ID:           firstResult.ID,
			Title:        firstResult.Title,
			BookStatusID: 0,
			// Include additional details from search result
			Authors:       firstResult.Authors,
			Publisher:     firstResult.Publisher,
			ReleaseDate:   firstResult.ReleaseDate,
			CoverImageURL: firstResult.CoverImageURL,
			ASIN:          firstResult.ASIN,
			EditionISBN13: firstResult.EditionISBN13,
			EditionISBN10: firstResult.EditionISBN10,
		}
	}

	// Add best match details to logger
	// Safety check before dereferencing bestMatch to satisfy staticcheck
	if bestMatch == nil {
		return nil, fmt.Errorf("%w: no matching books found", errHardcoverBookNotFound)
	}

	log = log.With(map[string]interface{}{
		"book_id":    bestMatch.ID,
		"book_title": bestMatch.Title,
		"score":      highestScore,
	})

	log.Debug("Selected best matching book based on title similarity", map[string]interface{}{
		"original_title": title,
		"match_title":    bestMatch.Title,
		"match_score":    highestScore,
	})

	// Log the best match details
	log.Debug("Found best matching book by title/author", map[string]interface{}{
		"book_id":    bestMatch.ID,
		"title":      bestMatch.Title,
		"author":     bestMatch.Authors,
		"similarity": highestScore,
	})

	// Attempt to enrich with full book details (especially authors) via GetBookByID
	// This does NOT change the mismatch semantics; we still return an error below.
	// The search document may carry authors, cover, slug, and release date. Keep
	// the full-book request when any required display metadata is missing or its
	// date cannot produce the published year shown in attention records.
	if bestMatch.ID != "" && (len(bestMatch.Authors) == 0 || bestMatch.CoverImageURL == "" || bestMatch.Slug == "" || !isUsableHardcoverReleaseDate(bestMatch.ReleaseDate)) {
		if fullBook, err := s.hardcover.GetBookByID(ctx, bestMatch.ID); err == nil && fullBook != nil {
			// Only overwrite or supplement fields that are safe and helpful for display
			if len(fullBook.Authors) > 0 {
				bestMatch.Authors = fullBook.Authors
			}
			if bestMatch.CoverImageURL == "" && fullBook.CoverImageURL != "" {
				bestMatch.CoverImageURL = fullBook.CoverImageURL
			}
			if bestMatch.Slug == "" {
				bestMatch.Slug = fullBook.Slug
			}
			// Prefer a concrete publisher/release date if search lacked them
			if bestMatch.Publisher == "" && fullBook.Publisher != "" {
				bestMatch.Publisher = fullBook.Publisher
			}
			if !isUsableHardcoverReleaseDate(bestMatch.ReleaseDate) && fullBook.ReleaseDate != "" {
				bestMatch.ReleaseDate = fullBook.ReleaseDate
			}
			log.Debug("Enriched title/author search result with GetBookByID", map[string]interface{}{
				"enriched_authors": len(bestMatch.Authors),
			})
		} else if err != nil {
			log.Debug("GetBookByID enrichment failed (continuing with search data)", map[string]interface{}{
				"error": err.Error(),
			})
		}
	}

	// Return the book data we have from search results
	return bestMatch, errHardcoverTitleOnly
}

func isUsableHardcoverReleaseDate(releaseDate string) bool {
	_, err := time.Parse("2006-01-02", releaseDate)
	return err == nil
}

// isbnCandidate is one identifier lookup: a normalized ISBN searched in either
// the ISBN-13 or the ISBN-10 field of Hardcover editions.
type isbnCandidate struct {
	value string
	is13  bool
}

func (c isbnCandidate) label() string {
	if c.is13 {
		return "ISBN-13"
	}
	return "ISBN-10"
}

func (s *Service) lookupBookByISBN(ctx context.Context, candidate isbnCandidate) (*models.HardcoverBook, error) {
	if candidate.is13 {
		return s.hardcover.SearchBookByISBN13(ctx, candidate.value)
	}
	return s.hardcover.SearchBookByISBN10(ctx, candidate.value)
}

// verifyAudiobookISBNMatch confirms the identifier that produced the first
// match, preserving the original candidate for diagnostics on failure.
func (s *Service) verifyAudiobookISBNMatch(ctx context.Context, candidate isbnCandidate, firstMatch *models.HardcoverBook, absItemID string) (*models.HardcoverBook, error) {
	confirmed, err := s.lookupBookByISBN(ctx, candidate)
	if err != nil {
		return firstMatch, fmt.Errorf("%w: %s verification for ABS item %s: %w", errHardcoverLookupFailed, candidate.label(), absItemID, err)
	}
	if confirmed == nil {
		return firstMatch, fmt.Errorf("%w: audiobook ISBN match disappeared between lookups for ABS item %s", errHardcoverLookupFailed, absItemID)
	}
	if confirmed.ID != firstMatch.ID || confirmed.EditionID != firstMatch.EditionID {
		return firstMatch, fmt.Errorf("%w: audiobook ISBN match changed between lookups for ABS item %s", errHardcoverLookupFailed, absItemID)
	}
	return confirmed, nil
}

// isbnSearchCandidates lists the ISBN lookups for an Audiobookshelf ISBN value,
// in the order they are tried: the form the item has, then its derived
// counterpart (when the checksum is valid and one exists), each searched in its
// own field. A value that does not parse as an ISBN keeps the historical
// behavior of searching the normalized string in both fields. An empty result
// means the item has no usable ISBN.
func isbnSearchCandidates(raw string) []isbnCandidate {
	parsed, ok := isbn.Parse(raw)
	if !ok {
		normalized := isbn.Normalize(raw)
		if normalized == "" {
			return nil
		}
		return []isbnCandidate{{value: normalized, is13: true}, {value: normalized}}
	}
	given := isbnCandidate{value: parsed.Given, is13: parsed.Is13}
	if parsed.Counterpart == "" {
		return []isbnCandidate{given}
	}
	return []isbnCandidate{given, {value: parsed.Counterpart, is13: !parsed.Is13}}
}

func associationMatchesBook(association state.Association, book models.AudiobookshelfBook) bool {
	if association.ABSItemID != book.ID || !strings.EqualFold(strings.TrimSpace(association.ReadingFormat), book.ReadingFormat()) {
		return false
	}
	asin, isbn10, isbn13 := state.SourceIdentifiers(book.Media.Metadata.ASIN, book.Media.Metadata.ISBN)
	return strings.EqualFold(strings.TrimSpace(association.SourceASIN), strings.TrimSpace(asin)) &&
		isbn.Normalize(association.SourceISBN10) == isbn.Normalize(isbn10) &&
		isbn.Normalize(association.SourceISBN13) == isbn.Normalize(isbn13)
}

// savedAssociationMatchMethod describes the recorded origin without treating a
// saved association as a fresh identifier fallback eligible for Audible import.
func savedAssociationMatchMethod(association state.Association) string {
	provenance := strings.ToLower(strings.TrimSpace(association.Provenance))
	switch provenance {
	case "isbn", string(hardcover.ASINMatchEditionASIN), string(hardcover.ASINMatchAudibleMapping):
		return "saved_" + provenance
	case "api_isbn", "api_edition_asin":
		return "saved_" + strings.TrimPrefix(provenance, "api_")
	case "audible_import_unanchored":
		return "saved_audible_mapping"
	}
	if strings.HasPrefix(provenance, "api_regional_") || strings.HasPrefix(provenance, "cli_regional_") {
		return "saved_audible_mapping"
	}
	for _, prefix := range []string{"api_ebook_", "api_audiobook_", "cli_ebook_", "cli_audiobook_"} {
		if strings.HasPrefix(provenance, prefix) {
			switch strings.TrimPrefix(provenance, prefix) {
			case "existing", "reused", "created", "inserted":
				submittedASIN := association.SourceASIN
				if association.Correction != "" {
					submittedASIN = association.Correction
				}
				return "saved_" + state.EditionIdentifierProvenance(association.ReadingFormat, submittedASIN)
			}
		}
	}
	return "saved_match"
}

func (s *Service) forgetConfirmedMissingEdition(ctx context.Context, itemID, editionID string) bool {
	if s.config.Sync.DryRun || s.state == nil {
		return false
	}
	association, exists := s.state.GetAssociation(itemID)
	if !exists || association.HardcoverEditionID != editionID {
		return false
	}
	_, err := s.hardcover.GetEditionUncached(ctx, editionID)
	if !errors.Is(err, models.ErrEditionNotFound) {
		return false
	}
	_, removed := s.state.RemoveAssociation(itemID)
	if removed {
		s.log.Warn("Removed confirmed association to a missing Hardcover edition", map[string]interface{}{
			"book_id":    itemID,
			"edition_id": editionID,
		})
	}
	return removed
}

func (s *Service) forgetConfirmedMissingEditionForError(ctx context.Context, itemID, fallbackEditionID string, err error) {
	if errors.Is(err, models.ErrEditionNotFound) && fallbackEditionID != "" {
		s.forgetConfirmedMissingEdition(ctx, itemID, fallbackEditionID)
		return
	}

	var mutationErr *editionBoundMutationError
	if errors.As(err, &mutationErr) {
		s.forgetConfirmedMissingEdition(ctx, itemID, mutationErr.editionID)
	}
}

// recordVerifiedASINAssociation persists a durable association for the two
// ASIN match kinds that are trustworthy enough to remember across syncs: an
// audiobook's exact regional Audible book_mappings match, and an ebook's
// exact editions.asin match. A temporary editions.asin fallback for an
// audiobook (used only while no regional mapping exists) stays ephemeral and
// is re-resolved on every sync, so it is deliberately excluded here.
func (s *Service) recordVerifiedASINAssociation(book models.AudiobookshelfBook, result *hardcover.ASINLookupResult) {
	if s.config.Sync.DryRun || result == nil || result.Book == nil {
		return
	}
	format := book.ReadingFormat()
	switch {
	case format == models.ReadingFormatAudiobook && result.MatchKind == hardcover.ASINMatchAudibleMapping:
		if strings.TrimSpace(result.RegionalExternalID) == "" {
			return
		}
	case format == models.ReadingFormatEbook && result.MatchKind == hardcover.ASINMatchEditionASIN:
		// Widened case: an ebook's editions.asin match is exact (no regional
		// ambiguity like Audible mappings), so it is safe to remember.
	default:
		return
	}
	if s.state == nil || result.Book.ID == "" || result.Book.EditionID == "" {
		return
	}
	asin, isbn10, isbn13 := state.SourceIdentifiers(book.Media.Metadata.ASIN, book.Media.Metadata.ISBN)
	if strings.TrimSpace(asin) == "" {
		return
	}
	association := state.Association{
		ABSItemID:          book.ID,
		SourceASIN:         asin,
		SourceISBN10:       isbn10,
		SourceISBN13:       isbn13,
		RegionalExternalID: result.RegionalExternalID,
		HardcoverBookID:    result.Book.ID,
		HardcoverEditionID: result.Book.EditionID,
		ReadingFormat:      format,
		Provenance:         string(result.MatchKind),
	}
	if err := s.state.SetAssociation(association); err != nil {
		s.log.Warn("Failed to stage verified ASIN association", map[string]interface{}{
			"book_id": book.ID,
			"error":   err.Error(),
		})
	}
}

// recordVerifiedISBNAssociation persists an exact ISBN match for ebooks and
// audiobooks without an ASIN. Audiobooks with an ASIN remain eligible to discover
// a regional Audible mapping on a later sync.
func (s *Service) recordVerifiedISBNAssociation(book models.AudiobookshelfBook, hcBook *models.HardcoverBook) {
	if s.config.Sync.DryRun || hcBook == nil {
		return
	}
	format := book.ReadingFormat()
	if format != models.ReadingFormatEbook && (format != models.ReadingFormatAudiobook || strings.TrimSpace(book.Media.Metadata.ASIN) != "") {
		return
	}
	if s.state == nil || hcBook.ID == "" || hcBook.EditionID == "" {
		return
	}
	asin, isbn10, isbn13 := state.SourceIdentifiers(book.Media.Metadata.ASIN, book.Media.Metadata.ISBN)
	if strings.TrimSpace(isbn10) == "" && strings.TrimSpace(isbn13) == "" {
		return
	}
	association := state.Association{
		ABSItemID:          book.ID,
		SourceASIN:         asin,
		SourceISBN10:       isbn10,
		SourceISBN13:       isbn13,
		HardcoverBookID:    hcBook.ID,
		HardcoverEditionID: hcBook.EditionID,
		ReadingFormat:      book.ReadingFormat(),
		Provenance:         "isbn",
	}
	if err := s.state.SetAssociation(association); err != nil {
		s.log.Warn("Failed to stage verified ISBN association", map[string]interface{}{
			"book_id": book.ID,
			"error":   err.Error(),
		})
	}
}

func (s *Service) lookupBookByASIN(ctx context.Context, asin string) (*models.HardcoverBook, *hardcover.ASINLookupResult, error) {
	asinContext := hardcover.WithAudnexRegion(ctx, s.config.Audiobookshelf.AudnexusRegion)
	if lookupClient, ok := s.hardcover.(interface {
		SearchBookByASINResult(context.Context, string) (*hardcover.ASINLookupResult, error)
	}); ok {
		result, err := lookupClient.SearchBookByASINResult(asinContext, asin)
		if err != nil || result == nil {
			return nil, result, err
		}
		return result.Book, result, nil
	}
	book, err := s.hardcover.SearchBookByASIN(asinContext, asin)
	return book, nil, err
}

// findBookInHardcover finds a book in Hardcover by various methods
// It tries ASIN first, then the given ISBN form and its valid counterpart.
// Audiobooks with a usable ASIN then try editions.asin before offering Audible
// import. Other identifier misses fall back to title/author search.
// Callers must carry the item's reading format on ctx via hardcover.WithReadingFormat.
func (s *Service) findBookInHardcover(ctx context.Context, book models.AudiobookshelfBook) (*models.HardcoverBook, error) {
	hcBook, err, _, _ := s.findBookInHardcoverWithASINMatch(ctx, book, associationWriteAll)
	return hcBook, err
}

type associationWriteMode uint8

const (
	associationWriteAll associationWriteMode = iota
	associationWriteASINOnly
	associationWriteNone
)

func (s *Service) findBookInHardcoverWithASINMatch(ctx context.Context, book models.AudiobookshelfBook, writeMode associationWriteMode) (*models.HardcoverBook, error, bool, *hardcover.ASINLookupResult) {
	return s.findBookInHardcoverWithMatchSource(ctx, book, writeMode, nil)
}

// findBookInHardcoverWithMatchSource optionally records the exact ISBN lookup
// that found a complete match, so audiobook confirmation need not repeat ASIN
// lookups or ISBN candidates that previously missed.
func (s *Service) findBookInHardcoverWithMatchSource(ctx context.Context, book models.AudiobookshelfBook, writeMode associationWriteMode, matchedISBN *isbnCandidate) (*models.HardcoverBook, error, bool, *hardcover.ASINLookupResult) {
	var lookupErr error
	// Create a logger with book context
	logCtx := map[string]interface{}{
		"book_id": book.ID,
		"title":   book.Media.Metadata.Title,
		"author":  book.Media.Metadata.AuthorName,
	}

	// Add ASIN and ISBN to logger if available
	if book.Media.Metadata.ASIN != "" {
		logCtx["asin"] = book.Media.Metadata.ASIN
	}
	if book.Media.Metadata.ISBN != "" {
		logCtx["isbn"] = book.Media.Metadata.ISBN
	}

	log := s.log.With(logCtx)

	// A confirmed local mapping wins before external identifier discovery, but
	// only while Audiobookshelf still reports the identifiers and format that
	// were present when the mapping was confirmed. This remains after the
	// incremental progress/status filter in processBook, so identifier-only
	// edits do not force matching.
	if s.state != nil {
		if association, exists := s.state.GetAssociation(book.ID); exists {
			if associationMatchesBook(association, book) {
				return &models.HardcoverBook{
					ID:        association.HardcoverBookID,
					EditionID: association.HardcoverEditionID,
				}, nil, false, nil
			}
			if !s.config.Sync.DryRun {
				// The old identifiers no longer justify this match. If the new
				// lookup fails, leave the item retryable without restoring it.
				s.state.RemoveAssociation(book.ID)
			}
			log.Info("Discarded stale Hardcover association after Audiobookshelf identifiers changed", nil)
		}
	}

	// Audiobooks prefer a regional Audible mapping, then ISBN, and use the
	// edition ASIN only as a final identifier fallback. Ebooks keep their
	// historical ASIN/ISBN behavior. Malformed audiobook ASINs are not searched.
	format := book.ReadingFormat()
	rawASIN := strings.TrimSpace(book.Media.Metadata.ASIN)
	canonicalASIN, validASIN := audnex.CanonicalASIN(rawASIN)
	searchASIN := rawASIN
	if format == models.ReadingFormatAudiobook {
		if !validASIN {
			searchASIN = ""
		} else {
			searchASIN = canonicalASIN
		}
	}

	// 1. First try to find by ASIN if available
	if asin := searchASIN; asin != "" {
		s.debugRequestIntent(log, fmt.Sprintf("Searching for book by ASIN: %s", asin), nil)

		hcBook, asinResult, err := s.lookupBookByASIN(ctx, asin)
		if err != nil {
			if errors.Is(err, hardcover.ErrASINLookupConflict) {
				return nil, fmt.Errorf("conflicting Audible ASIN mappings: %w", err), false, nil
			}
			// Check if this is a BookError with a book ID
			var bookErr *hardcover.BookError
			if errors.As(err, &bookErr) && bookErr.BookID != "" {
				log.Debug("Found book ID in BookError", map[string]interface{}{
					"book_id": bookErr.BookID,
					"error":   bookErr.Error(),
				})
				// Create a minimal book with just the ID
				return &models.HardcoverBook{
					ID: bookErr.BookID,
				}, nil, false, nil
			}
			lookupErr = fmt.Errorf("%w: ASIN lookup: %w", errHardcoverLookupFailed, err)
			log.Warn(fmt.Sprintf("Search by ASIN failed: %v", err), nil)
		} else if hcBook != nil {
			if writeMode != associationWriteNone {
				s.recordVerifiedASINAssociation(book, asinResult)
			}
			// The user book is resolved once by processBook after this match is
			// verified and the skip guards have run.
			s.log.Debug("Found book by ASIN", map[string]interface{}{
				"book_id":    hcBook.ID,
				"edition_id": hcBook.EditionID,
			})

			return hcBook, nil, true, asinResult
		}
	}

	// A failed mapping lookup is not a conclusive miss. Do not hide it with a
	// lower-priority audiobook identifier or turn it into an import opportunity.
	if format == models.ReadingFormatAudiobook && lookupErr != nil {
		return nil, lookupErr, false, nil
	}

	// 2. Search the given ISBN form and its valid counterpart. Audiobook ISBN
	// matches with an ASIN remain ephemeral so a regional mapping can replace them.
	if format == models.ReadingFormatEbook || format == models.ReadingFormatAudiobook {
		if candidates := isbnSearchCandidates(book.Media.Metadata.ISBN); len(candidates) > 0 {
			s.debugRequestIntent(log, fmt.Sprintf("Searching for book by ISBN: %s", book.Media.Metadata.ISBN), nil)

			for _, candidate := range candidates {
				hcBook, err := s.lookupBookByISBN(ctx, candidate)
				if err != nil {
					// Check if this is a BookError with a book ID
					var bookErr *hardcover.BookError
					if errors.As(err, &bookErr) {
						if candidate.is13 {
							log.Debug("Found book ID in BookError from ISBN-13 search", map[string]interface{}{
								"book_id": bookErr.BookID,
								"error":   bookErr.Error(),
							})
							// Create a minimal book with just the ID
							return &models.HardcoverBook{
								ID: bookErr.BookID,
							}, bookErr, false, nil
						}
						if bookErr.BookID != "" {
							log.Debug("Found book ID in BookError from ISBN-10 search", map[string]interface{}{
								"book_id": bookErr.BookID,
								"error":   bookErr.Error(),
							})
							// Create a minimal book with just the ID
							return &models.HardcoverBook{
								ID: bookErr.BookID,
							}, nil, false, nil
						}
					}
					if lookupErr == nil {
						lookupErr = fmt.Errorf("%w: %s lookup: %w", errHardcoverLookupFailed, candidate.label(), err)
					}
					log.Warn(fmt.Sprintf("Search by %s failed, will try other identifiers or methods: %v", candidate.label(), err), nil)
				} else if hcBook != nil {
					if matchedISBN != nil {
						*matchedISBN = candidate
					}
					if writeMode == associationWriteAll {
						s.recordVerifiedISBNAssociation(book, hcBook)
					}
					if writeMode != associationWriteAll {
						return hcBook, nil, false, nil
					}
					foundBook, err := s.processFoundBook(ctx, hcBook, book)
					return foundBook, err, false, nil
				}
			}

			log.Warn("Failed to find book by ISBN, will try other methods", map[string]interface{}{
				"title":  book.Media.Metadata.Title,
				"author": book.Media.Metadata.AuthorName,
				"isbn":   book.Media.Metadata.ISBN,
				"asin":   book.Media.Metadata.ASIN,
			})
			// Don't return here - fall through to try title/author search.
		}
	}

	// 3. Only after mapping and ISBN misses may an audiobook use editions.asin.
	// Keep the result ephemeral so a future regional mapping takes precedence.
	if format == models.ReadingFormatAudiobook && validASIN {
		if lookupErr != nil {
			return nil, lookupErr, false, nil
		}
		result, err := s.hardcover.SearchBookByEditionASINResult(ctx, canonicalASIN)
		if err != nil {
			return nil, fmt.Errorf("%w: edition ASIN fallback: %w", errHardcoverLookupFailed, err), false, nil
		}
		if result != nil && result.Book != nil {
			return result.Book, nil, true, result
		}
		return nil, errAudibleImportAvailable, false, nil
	}

	// 4. If we get here, we couldn't find the book by ASIN or ISBN, try title/author search
	if book.Media.Metadata.Title != "" && book.Media.Metadata.AuthorName != "" {
		s.debugRequestIntent(log, "Trying title/author search after ASIN/ISBN search failed", map[string]interface{}{
			"search_method": "title_author",
			"title":         book.Media.Metadata.Title,
			"author":        book.Media.Metadata.AuthorName,
		})

		hcBook, err := s.findBookInHardcoverByTitleAuthor(ctx, book)
		if err != nil {
			log.Warn("Title/author search failed or edition not found", map[string]interface{}{
				"search_method": "title_author",
				"title":         book.Media.Metadata.Title,
				"author":        book.Media.Metadata.AuthorName,
				"error":         err.Error(),
			})
			if errors.Is(err, errHardcoverTitleOnly) {
				// Preserve the candidate so mismatch reporting can include its
				// Hardcover metadata while keeping it out of automatic mutation.
				if lookupErr != nil {
					return hcBook, lookupErr, false, nil
				}
				return hcBook, errHardcoverTitleOnly, false, nil
			}
			if lookupErr != nil {
				return nil, errors.Join(lookupErr, err), false, nil
			}
			return nil, err, false, nil
		}

		// If we get here, we found a book by title/author - this is a mismatch case
		log.Debug("Book found by title/author search - will be treated as mismatch", map[string]interface{}{
			"book_id": hcBook.ID,
			"title":   hcBook.Title,
		})
		if lookupErr != nil {
			return hcBook, lookupErr, false, nil
		}
		return hcBook, errHardcoverTitleOnly, false, nil
	}

	log.Warn("Book not found in Hardcover by any search method", map[string]interface{}{
		"book_id": book.ID,
		"title":   book.Media.Metadata.Title,
		"author":  book.Media.Metadata.AuthorName,
		"isbn":    book.Media.Metadata.ISBN,
		"asin":    book.Media.Metadata.ASIN,
	})

	// Return a specific error that indicates this is a potential mismatch
	if lookupErr != nil {
		return nil, lookupErr, false, nil
	}
	return nil, fmt.Errorf("%w: book not found by ASIN/ISBN or title/author", errHardcoverBookNotFound), false, nil
}
