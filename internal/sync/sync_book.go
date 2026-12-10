package sync

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/mismatch"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

// activeProgressWindow is the playback window used by the active_progress_only
// policy: the longer of 24 hours and the effective profile sync interval.
func activeProgressWindow(cfg *config.Config) time.Duration {
	interval := time.Duration(0)
	if cfg != nil {
		interval = cfg.Sync.SyncInterval
	}
	if interval < 24*time.Hour {
		interval = 24 * time.Hour
	}
	return interval
}

// playbackEvidence is the fresh session evidence used when
// active_progress_only is enabled. It carries the qualifying session identity
// so a successful start can be checkpointed and replay-protected. HasProgress
// is true only when the latest qualifying session shows positive listening
// time at a positive playhead position inside the playback window.
type playbackEvidence struct {
	Session             models.AudiobookshelfListeningSession
	HasProgress         bool
	ProgressUnavailable bool
}

// recentListeningSessions fetches and caches the ABS listening-session window
// for the current run. The window is the policy's playback window. The fetch
// uses GetListeningSessions, the endpoint that actually carries sessions; the
// stock /api/me response does not contain listeningSessions.
func (s *Service) recentListeningSessions(ctx context.Context) ([]models.AudiobookshelfListeningSession, error) {
	s.listeningSessionWindowMu.Lock()
	defer s.listeningSessionWindowMu.Unlock()
	if s.listeningSessionWindowFetc {
		return s.listeningSessionWindow, s.listeningSessionWindowErr
	}
	s.listeningSessionWindowFetc = true

	window := s.activeProgressWindow
	if window <= 0 {
		window = 24 * time.Hour
	}
	cutoff := time.Now().Add(-window)
	if s.audiobookshelf == nil {
		s.listeningSessionWindowErr = errors.New("audiobookshelf client is unavailable")
		return nil, s.listeningSessionWindowErr
	}
	sessions, err := s.audiobookshelf.GetListeningSessions(ctx, cutoff)
	if err != nil {
		s.listeningSessionWindowErr = err
		return nil, err
	}
	s.listeningSessionWindow = sessions
	return sessions, nil
}

// resetListeningSessionWindow clears the per-run session cache. It must run at
// a run boundary so a later run does not reuse a failed or canceled fetch.
func (s *Service) resetListeningSessionWindow() {
	s.listeningSessionWindowMu.Lock()
	defer s.listeningSessionWindowMu.Unlock()
	s.listeningSessionWindow = nil
	s.listeningSessionWindowErr = nil
	s.listeningSessionWindowFetc = false
}

// freshPlaybackEvidence returns the latest listening session for the book that
// carries positive-time playback inside the policy's window. Sessions are
// filtered by item, the authenticated ABS user, positive listening time, a
// positive playhead, and a timestamp inside the window and not in the future. Imported /api/me media progress never authorizes a
// new read. When session data cannot be fetched or is absent, the evidence is
// empty and authorizes nothing.
func (s *Service) freshPlaybackEvidence(ctx context.Context, book models.AudiobookshelfBook, userID string) playbackEvidence {
	if userID == "" {
		return playbackEvidence{ProgressUnavailable: true}
	}
	sessions, err := s.recentListeningSessions(ctx)
	if err != nil {
		return playbackEvidence{ProgressUnavailable: true}
	}
	window := s.activeProgressWindow
	if window <= 0 {
		window = 24 * time.Hour
	}
	now := time.Now()
	cutoff := now.Add(-window)

	var best *models.AudiobookshelfListeningSession
	for i := range sessions {
		session := &sessions[i]
		if session.LibraryItemID != book.ID || session.UserID != userID {
			continue
		}
		if session.TimeListening <= 0 || session.CurrentTime <= 0 {
			continue
		}
		updatedAt := time.UnixMilli(session.UpdatedAt)
		if updatedAt.Before(cutoff) || updatedAt.After(now) {
			continue
		}
		if best == nil || session.UpdatedAt > best.UpdatedAt {
			best = session
		}
	}
	if best == nil {
		return playbackEvidence{}
	}
	return playbackEvidence{Session: *best, HasProgress: true}
}

// readMatchesVerifiedEdition reports whether the read belongs to the verified
// target edition. When no target edition is known, any read is accepted.
func readMatchesVerifiedEdition(read *hardcover.UserBookRead, targetEditionID int64) bool {
	if targetEditionID <= 0 {
		return true
	}
	return read != nil && read.EditionID != nil && *read.EditionID == targetEditionID
}

// normalizeProgressFraction converts legacy percentage values to the canonical
// 0.0-1.0 fraction used by Hardcover reads.
func normalizeProgressFraction(progress float64) float64 {
	if progress > 1.0 {
		return progress / 100.0
	}
	if progress < 0 {
		return 0
	}
	return progress
}

// readProgressSeconds returns a read's position in seconds. A read with no
// progress_seconds may carry a fraction in Progress; convert that fraction with
// the audiobook duration. When neither value gives a verified position, the
// caller must skip the write rather than compare seconds to a fraction.
func readProgressSeconds(read *hardcover.UserBookRead, duration float64) (float64, bool) {
	if read == nil {
		return 0, false
	}
	if read.ProgressSeconds != nil {
		return float64(*read.ProgressSeconds), true
	}
	if read.Progress < 0 || duration <= 0 {
		return 0, false
	}
	progress := normalizeProgressFraction(read.Progress)
	if progress > 1.0 {
		return 0, false
	}
	if progress == 0 {
		return 0, true
	}
	return progress * duration, true
}

// activeProgressThresholdSeconds mirrors the legacy minimum update threshold:
// at least 60 seconds and at least one percent of the audiobook. Dry run and
// live sync use the same value.
func activeProgressThresholdSeconds(duration float64) float64 {
	threshold := 60.0
	if duration > 0 {
		if percent := duration * 0.01; percent > threshold {
			threshold = percent
		}
	}
	return threshold
}

// openReadOnVerifiedEdition returns the unfinished read for the verified target
// edition, choosing the read with the most progress when several exist. Reads
// from another edition are never selected, so a mismatched edition cannot
// inherit progress.
func openReadOnVerifiedEdition(reads []hardcover.UserBookRead, targetEditionID int64, duration float64) *hardcover.UserBookRead {
	var selected *hardcover.UserBookRead
	selectedProgress := math.Inf(-1)
	for i := range reads {
		read := &reads[i]
		if read.FinishedAt != nil && *read.FinishedAt != "" {
			continue
		}
		if !readMatchesVerifiedEdition(read, targetEditionID) {
			continue
		}
		progress := 0.0
		if value, ok := readProgressSeconds(read, duration); ok {
			progress = value
		} else {
			progress = read.Progress
		}
		if progress >= selectedProgress {
			selected = read
			selectedProgress = progress
		}
	}
	return selected
}

func setOutcomeForActiveProgress(ctx context.Context, outcome SyncOutcome, reason string) {
	reportProcessBookOutcome(ctx, outcome, reason)
}

// existingUserBookInfo resolves an existing Hardcover user book for a verified
// edition without creating or changing anything. It returns found=false when
// no user book exists.
type existingUserBookInfo struct {
	ID        int64
	EditionID string
	StatusID  int
}

// findExistingUserBookInfo is read-only and must not call the mutating
// findOrCreateUserBookIDWithEdition resolver.
func (s *Service) findExistingUserBookInfo(ctx context.Context, targetEditionID int64) (existingUserBookInfo, bool, error) {
	if targetEditionID <= 0 {
		return existingUserBookInfo{}, false, errors.New("verified edition is required")
	}
	if s.hardcover == nil {
		return existingUserBookInfo{}, false, errors.New("hardcover client is unavailable")
	}
	edition, err := s.hardcover.GetEdition(ctx, strconv.FormatInt(targetEditionID, 10))
	if err != nil {
		return existingUserBookInfo{}, false, fmt.Errorf("failed to read verified edition: %w", err)
	}
	if edition == nil {
		return existingUserBookInfo{}, false, errors.New("verified edition lookup returned no edition")
	}
	bookID, err := strconv.ParseInt(edition.BookID, 10, 64)
	if err != nil || bookID <= 0 {
		return existingUserBookInfo{}, false, fmt.Errorf("invalid verified edition book id %q", edition.BookID)
	}
	existingUserBookID, err := s.findExistingUserBookForBook(ctx, bookID)
	if err != nil {
		return existingUserBookInfo{}, false, fmt.Errorf("failed to find existing user book: %w", err)
	}
	if existingUserBookID <= 0 {
		return existingUserBookInfo{}, false, nil
	}
	userBook, err := s.hardcover.GetUserBook(ctx, strconv.FormatInt(existingUserBookID, 10))
	if err != nil {
		return existingUserBookInfo{}, false, fmt.Errorf("failed to read existing user book: %w", err)
	}
	if userBook == nil {
		return existingUserBookInfo{}, false, fmt.Errorf("existing user book %d was not returned", existingUserBookID)
	}
	if userBook.EditionID == "" {
		return existingUserBookInfo{}, false, errors.New("existing user book has no edition")
	}
	setOperationUserBookSnapshot(ctx, int(existingUserBookID), userBook)
	if s.userBookCache != nil {
		s.userBookCache.SetByUserBook(int(existingUserBookID), userBook)
	}
	return existingUserBookInfo{ID: existingUserBookID, EditionID: userBook.EditionID, StatusID: userBook.BookStatusID}, true, nil
}

func mostRecentFinishedRead(reads []hardcover.UserBookRead, targetEditionID int64) *hardcover.UserBookRead {
	var mostRecent *hardcover.UserBookRead
	var mostRecentTime time.Time
	for i := range reads {
		read := &reads[i]
		if read.FinishedAt == nil || *read.FinishedAt == "" {
			continue
		}
		if !readMatchesVerifiedEdition(read, targetEditionID) {
			continue
		}
		finishedTime, err := time.Parse("2006-01-02", *read.FinishedAt)
		if err != nil {
			continue
		}
		if mostRecent == nil || finishedTime.After(mostRecentTime) {
			mostRecent = read
			mostRecentTime = finishedTime
		}
	}
	return mostRecent
}

type operationUserBookSnapshotKey struct{}

type operationUserBookSnapshots struct {
	mu        sync.RWMutex
	userBooks map[int]*models.HardcoverBook
	// reads holds a user book's reads fetched in the same request as the user
	// book, before any mutation in this operation. Each entry is used once.
	reads map[int][]hardcover.UserBookRead
}

func withOperationUserBookSnapshots(ctx context.Context) context.Context {
	return context.WithValue(ctx, operationUserBookSnapshotKey{}, &operationUserBookSnapshots{
		userBooks: make(map[int]*models.HardcoverBook),
		reads:     make(map[int][]hardcover.UserBookRead),
	})
}

func setOperationUserBookReadsSnapshot(ctx context.Context, userBookID int, reads []hardcover.UserBookRead) {
	if snapshots := operationUserBookSnapshotsFromContext(ctx); snapshots != nil {
		snapshots.mu.Lock()
		snapshots.reads[userBookID] = reads
		snapshots.mu.Unlock()
	}
}

// takeOperationUserBookReadsSnapshot returns and removes the reads fetched
// together with the user book, so a later call in the same operation reads fresh.
func takeOperationUserBookReadsSnapshot(ctx context.Context, userBookID int) ([]hardcover.UserBookRead, bool) {
	snapshots := operationUserBookSnapshotsFromContext(ctx)
	if snapshots == nil {
		return nil, false
	}
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	reads, found := snapshots.reads[userBookID]
	delete(snapshots.reads, userBookID)
	return reads, found
}

// hardcoverUserBookWithReadsClient is implemented by the concrete client, which
// can return a user book and its reads in one request.
type hardcoverUserBookWithReadsClient interface {
	GetUserBookWithReads(context.Context, string) (*models.HardcoverBook, []hardcover.UserBookRead, error)
}

// getUserBookReads returns a user book's reads, using the copy fetched together
// with the user book when this operation has one and requesting them otherwise.
func (s *Service) getUserBookReads(ctx context.Context, userBookID int64) ([]hardcover.UserBookRead, error) {
	if reads, found := takeOperationUserBookReadsSnapshot(ctx, int(userBookID)); found {
		return reads, nil
	}
	return s.hardcover.GetUserBookReads(ctx, hardcover.GetUserBookReadsInput{UserBookID: userBookID})
}

func operationUserBookSnapshotsFromContext(ctx context.Context) *operationUserBookSnapshots {
	if ctx == nil {
		return nil
	}
	snapshots, _ := ctx.Value(operationUserBookSnapshotKey{}).(*operationUserBookSnapshots)
	return snapshots
}

func (s *Service) getUserBookSnapshot(ctx context.Context, userBookID int) (*models.HardcoverBook, bool) {
	if snapshots := operationUserBookSnapshotsFromContext(ctx); snapshots != nil {
		snapshots.mu.RLock()
		book, found := snapshots.userBooks[userBookID]
		snapshots.mu.RUnlock()
		if found {
			return book, true
		}
	}
	if s.userBookCache == nil {
		return nil, false
	}
	return s.userBookCache.GetByUserBook(userBookID)
}

func setOperationUserBookSnapshot(ctx context.Context, userBookID int, book *models.HardcoverBook) {
	if snapshots := operationUserBookSnapshotsFromContext(ctx); snapshots != nil && book != nil {
		snapshots.mu.Lock()
		snapshots.userBooks[userBookID] = book
		snapshots.mu.Unlock()
	}
}

// BookResyncResult is the final outcome of a single-book resync.
type BookResyncResult struct {
	Outcome SyncOutcome `json:"outcome"`
	Reason  string      `json:"reason,omitempty"`
	Error   string      `json:"error,omitempty"`
}

// SyncBook synchronizes one Audiobookshelf item through the same per-book path
// a full sync uses, so progress, ownership, finished-state, checkpoint, and
// dry-run mutation boundaries are unchanged.
//
// The caller must already hold the cross-process lock for statePath and must
// guarantee that no full sync is running for the same profile. syncState is the
// state loaded under that lock; it is checkpointed to statePath after the book
// unless the service is in dry run, in which case nothing is persisted.
func (s *Service) SyncBook(ctx context.Context, book models.AudiobookshelfBook, syncState *state.State, statePath string) (BookResyncResult, error) {
	return s.syncBook(ctx, book, nil, syncState, statePath)
}

// SyncBookWithEdition follows the same per-book sync path as SyncBook while
// reusing a fresh edition snapshot supplied by the operation that created the
// matching association. The snapshot must match the association in syncState.
func (s *Service) SyncBookWithEdition(ctx context.Context, book models.AudiobookshelfBook, verifiedEdition *models.Edition, syncState *state.State, statePath string) (BookResyncResult, error) {
	if err := validateResyncEdition(book, verifiedEdition, syncState); err != nil {
		return BookResyncResult{}, err
	}
	return s.syncBook(ctx, book, verifiedEdition, syncState, statePath)
}

func validateResyncEdition(book models.AudiobookshelfBook, edition *models.Edition, syncState *state.State) error {
	if book.ID == "" {
		return errors.New("audiobookshelf item ID is required")
	}
	if edition == nil {
		return errors.New("verified Hardcover edition is required")
	}
	if syncState == nil {
		return errors.New("sync state is required")
	}
	association, exists := syncState.GetAssociation(book.ID)
	if !exists {
		return fmt.Errorf("verified Hardcover edition has no saved association for Audiobookshelf item %s", book.ID)
	}
	if !associationMatchesBook(association, book) {
		return fmt.Errorf("verified Hardcover edition has no matching saved association for Audiobookshelf item %s", book.ID)
	}
	editionID, editionIDErr := strconv.Atoi(edition.ID)
	bookID, bookIDErr := strconv.Atoi(edition.BookID)
	formatID, formatIDErr := strconv.Atoi(edition.ReadingFormatID)
	if editionIDErr != nil || editionID <= 0 || bookIDErr != nil || bookID <= 0 || formatIDErr != nil ||
		(association.ReadingFormat != models.ReadingFormatAudiobook && association.ReadingFormat != models.ReadingFormatEbook) ||
		association.ABSItemID != book.ID || association.HardcoverEditionID != edition.ID || association.HardcoverBookID != edition.BookID ||
		formatID != models.ReadingFormatID(association.ReadingFormat) {
		return fmt.Errorf("verified Hardcover edition does not match the saved association for Audiobookshelf item %s", book.ID)
	}
	return nil
}

func (s *Service) syncBook(ctx context.Context, book models.AudiobookshelfBook, verifiedEdition *models.Edition, syncState *state.State, statePath string) (BookResyncResult, error) {
	if book.ID == "" {
		return BookResyncResult{}, errors.New("audiobookshelf item ID is required")
	}
	if syncState == nil {
		return BookResyncResult{}, errors.New("sync state is required")
	}
	if err := ctx.Err(); err != nil {
		return BookResyncResult{}, err
	}

	s.mismatchCollector = mismatch.NewCollector()
	s.beginOutcomeRun()
	s.state = syncState
	s.statePath = statePath
	s.hardcover.ClearUserBookCache()
	s.createdReadsMutex.Lock()
	s.createdReadsThisRun = make(map[int64]struct{})
	s.createdReadsMutex.Unlock()

	userProgress, err := s.audiobookshelf.GetUserProgress(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return BookResyncResult{}, ctxErr
		}
		if !hasReliableEmbeddedProgress(book) {
			return BookResyncResult{}, fmt.Errorf("failed to fetch user progress data: %w", err)
		}
		userProgress = nil
	}
	if err := ctx.Err(); err != nil {
		return BookResyncResult{}, err
	}

	processErr := s.processBookWithVerifiedEdition(ctx, book, userProgress, verifiedEdition)
	if checkpointErr := s.checkpointState(book.ID); checkpointErr != nil {
		return BookResyncResult{}, checkpointErr
	}
	if !s.config.Sync.DryRun {
		if cacheErr := s.userBookCache.Save(); cacheErr != nil {
			s.log.Warn("Failed to save persistent user book cache", map[string]interface{}{
				"error": cacheErr.Error(),
			})
		}
	}
	if err := ctx.Err(); err != nil {
		return BookResyncResult{}, err
	}

	s.runStateMutex.RLock()
	record, recorded := s.outcomeRecords[book.ID]
	s.runStateMutex.RUnlock()
	if !recorded {
		if processErr != nil {
			return BookResyncResult{}, fmt.Errorf("failed to sync book %s: %w", book.ID, processErr)
		}
		return BookResyncResult{}, fmt.Errorf("sync of book %s produced no outcome", book.ID)
	}
	return BookResyncResult{Outcome: record.Outcome, Reason: record.Reason, Error: record.Error}, nil
}

// activeProgressUserID returns the authenticated ABS user ID from the /api/me
// progress response, or an empty string when it is unavailable. Session
// evidence is only accepted for this user.
func activeProgressUserID(userProgress *models.AudiobookshelfUserProgress) string {
	if userProgress == nil {
		return ""
	}
	return userProgress.ID
}

// activeProgressDecision is the result of the active_progress_only policy for
// one item. It tells the caller whether to stop and, when reading state may be
// written, which narrow mutation to perform.
type activeProgressDecision struct {
	// Allow is true when the caller may proceed with the active or legacy
	// reading-state path. It is false for every ownership-only or no-write
	// decision.
	Allow bool
	// ExistingUserBookID is the read-only user-book resolution for an existing
	// item. When set, the caller must not run the mutating resolver.
	ExistingUserBookID int64
	// UserBookStatusID is the current Hardcover status of the resolved user
	// book, when known.
	UserBookStatusID int
	// ContinueOpenRead is true when an existing unfinished read on the verified
	// edition should be advanced with progress_seconds only.
	ContinueOpenRead bool
	// StartNewRead is true when fresh playback authorizes creating a user book
	// and a reading read for a genuinely new start.
	StartNewRead bool
	// Session is the qualifying session evidence carried into the decision.
	Session models.AudiobookshelfListeningSession
}

// activeProgressEditionRuntime returns the verified Hardcover edition's audio
// runtime in seconds. If Hardcover has no runtime, the Audiobookshelf recording
// length is used as the safe fallback.
func (s *Service) activeProgressEditionRuntime(ctx context.Context, editionID string, fallback float64) (float64, error) {
	if s.hardcover == nil {
		return 0, errors.New("hardcover client is unavailable")
	}
	edition, err := s.hardcover.GetEdition(ctx, editionID)
	if err != nil {
		return 0, fmt.Errorf("failed to read edition runtime: %w", err)
	}
	if edition == nil {
		return 0, errors.New("edition runtime lookup returned no edition")
	}
	if edition.AudioSeconds > 0 {
		return float64(edition.AudioSeconds), nil
	}
	return fallback, nil
}

// decideActiveProgress runs the full active-progress policy and returns the
// narrow mutation to perform. It performs read-only lookups only; the caller
// performs the mutation. A decision with Allow=false and no ContinueOpenRead or
// StartNewRead means ownership-only or no write.
func (s *Service) decideActiveProgress(
	ctx context.Context,
	book models.AudiobookshelfBook,
	userID string,
	editionID string,
	userBookID int64,
	targetStatus string,
) activeProgressDecision {
	if !s.config.Sync.ActiveProgressOnly {
		return activeProgressDecision{Allow: true}
	}

	evidence := s.freshPlaybackEvidence(ctx, book, userID)
	targetEditionID, _ := strconv.ParseInt(editionID, 10, 64)
	if targetEditionID <= 0 {
		setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: verified edition is required")
		return activeProgressDecision{}
	}

	// Finished items, including a status computed as 100% finished, are
	// ownership-only. Honor the explicit Audiobookshelf finished flag even when
	// duration or finished_at metadata is incomplete. A pending finished-date
	// restoration may still replay before this gate, but no new status or read
	// mutation starts here.
	if book.Progress.IsFinished || targetStatus == "FINISHED" {
		setOutcomeForActiveProgress(ctx, OutcomeAlreadyCurrent, "active progress only: finished item is ownership-only")
		return activeProgressDecision{}
	}

	// Unread items never create or advance a reading read from imported
	// progress. They may still use the existing status-only Want to Read path
	// when unread processing and Want to Read sync are both enabled; that path
	// creates no read.
	if book.Progress.CurrentTime <= 0 && !evidence.HasProgress {
		if targetStatus == "WANT_TO_READ" && s.config.Sync.ProcessUnreadBooks {
			return activeProgressDecision{Allow: true}
		}
		return activeProgressDecision{}
	}

	if userBookID <= 0 {
		// Resolve an existing user book read-only. Do not run the mutating
		// resolver until the policy has decided whether a write is allowed.
		info, found, infoErr := s.findExistingUserBookInfo(ctx, targetEditionID)
		if infoErr != nil {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview,
				fmt.Sprintf("active progress only: edition verification failed: %v", infoErr))
			return activeProgressDecision{}
		}
		if found {
			userEditionID, parseErr := strconv.ParseInt(info.EditionID, 10, 64)
			if parseErr != nil {
				setOutcomeForActiveProgress(ctx, OutcomeNeedsReview,
					fmt.Sprintf("active progress only: invalid user book edition %q", info.EditionID))
				return activeProgressDecision{}
			}
			if userEditionID != targetEditionID {
				setOutcomeForActiveProgress(ctx, OutcomeNeedsReview,
					fmt.Sprintf("active progress only: edition mismatch (user book on edition %s); progress not continued", info.EditionID))
				return activeProgressDecision{}
			}
			return activeProgressDecision{Allow: true, ExistingUserBookID: info.ID, UserBookStatusID: info.StatusID}
		}
		// No existing user book: only fresh positive-time playback may create
		// one and move the book into Currently Reading.
		if !evidence.HasProgress {
			if evidence.ProgressUnavailable {
				setOutcomeForActiveProgress(ctx, OutcomeSkipped, "active progress only: session data unavailable; not creating a user book")
			} else {
				setOutcomeForActiveProgress(ctx, OutcomeSkipped, "active progress only: no recent playback; not creating a user book")
			}
			return activeProgressDecision{}
		}
		// Replay guard for a removed user book: if this exact session was
		// already started, do not recreate it.
		if s.state != nil && s.state.WasSessionStarted(book.ID, evidence.Session.ID) {
			setOutcomeForActiveProgress(ctx, OutcomeAlreadyCurrent, "active progress only: session already started; not replaying")
			return activeProgressDecision{}
		}
		runtime, runtimeErr := s.activeProgressEditionRuntime(ctx, editionID, book.Media.Duration)
		if runtimeErr != nil {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, fmt.Sprintf("active progress only: edition runtime unavailable: %v", runtimeErr))
			return activeProgressDecision{}
		}
		if runtime > 0 && evidence.Session.CurrentTime >= runtime {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: session is at or beyond the edition runtime")
			return activeProgressDecision{}
		}
		return activeProgressDecision{Allow: true, StartNewRead: true, Session: evidence.Session}
	}

	// An existing user book may be Finished or DNF. Reopen nothing and act on
	// no unknown status.
	var hcBook *models.HardcoverBook
	var found bool
	if cached, ok := s.getUserBookSnapshot(ctx, int(userBookID)); ok && cached != nil {
		hcBook = cached
		found = true
	} else {
		fetched, err := s.hardcover.GetUserBook(ctx, strconv.FormatInt(userBookID, 10))
		if err != nil {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: failed to read Hardcover book status")
			return activeProgressDecision{}
		}
		if fetched != nil {
			hcBook = fetched
			found = true
			setOperationUserBookSnapshot(ctx, int(userBookID), fetched)
			if s.userBookCache != nil {
				s.userBookCache.SetByUserBook(int(userBookID), fetched)
			}
		}
	}
	if !found || hcBook == nil || hcBook.BookStatusID == 0 {
		setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: Hardcover status unavailable; not acting on unknown status")
		return activeProgressDecision{}
	}
	if hcBook.BookStatusID == 3 || hcBook.BookStatusID == 5 {
		setOutcomeForActiveProgress(ctx, OutcomeSkipped, "active progress only: finished or DNF book is not reopened")
		return activeProgressDecision{}
	}

	// Only an unfinished read on the verified edition may continue. Other
	// editions are never rewritten or borrowed from.
	if targetEditionID > 0 && hcBook.EditionID != "" {
		if userEditionID, err := strconv.ParseInt(hcBook.EditionID, 10, 64); err == nil && userEditionID != targetEditionID {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: edition mismatch; progress not continued")
			return activeProgressDecision{}
		}
	}

	readStatuses, err := s.getUserBookReads(ctx, userBookID)
	if err != nil {
		setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: failed to read Hardcover reads")
		return activeProgressDecision{}
	}
	openRead := openReadOnVerifiedEdition(readStatuses, targetEditionID, book.Media.Duration)
	if openRead != nil {
		// Continue the existing open read with progress_seconds only, and only
		// when the session position is greater than the current read progress by
		// the same threshold live sync uses.
		if !evidence.HasProgress {
			setOutcomeForActiveProgress(ctx, OutcomeSkipped, "active progress only: no recent playback; progress not advanced")
			return activeProgressDecision{}
		}
		runtime, runtimeErr := s.activeProgressEditionRuntime(ctx, editionID, book.Media.Duration)
		if runtimeErr != nil {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, fmt.Sprintf("active progress only: edition runtime unavailable: %v", runtimeErr))
			return activeProgressDecision{}
		}
		currentProgress, comparable := readProgressSeconds(openRead, runtime)
		if !comparable {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: read progress is not comparable in seconds")
			return activeProgressDecision{}
		}
		if runtime > 0 && evidence.Session.CurrentTime >= runtime {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: session is at or beyond the edition runtime")
			return activeProgressDecision{}
		}
		if evidence.Session.CurrentTime <= currentProgress ||
			evidence.Session.CurrentTime-currentProgress < activeProgressThresholdSeconds(runtime) {
			setOutcomeForActiveProgress(ctx, OutcomeAlreadyCurrent, "active progress only: session position is not a material increase over read progress")
			return activeProgressDecision{}
		}
		return activeProgressDecision{Allow: true, ContinueOpenRead: true, Session: evidence.Session, UserBookStatusID: hcBook.BookStatusID}
	}

	// Replay guard: a session already recorded as successfully started must
	// not create a read, including when a finished history exists or the
	// Hardcover user book was removed. Check it before any StartNewRead path.
	if evidence.HasProgress && s.state != nil && s.state.WasSessionStarted(book.ID, evidence.Session.ID) {
		setOutcomeForActiveProgress(ctx, OutcomeAlreadyCurrent, "active progress only: session already started; not replaying")
		return activeProgressDecision{}
	}

	// A new reading read must not begin at or beyond the edition runtime.
	if evidence.HasProgress {
		runtime, runtimeErr := s.activeProgressEditionRuntime(ctx, editionID, book.Media.Duration)
		if runtimeErr != nil {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, fmt.Sprintf("active progress only: edition runtime unavailable: %v", runtimeErr))
			return activeProgressDecision{}
		}
		if runtime > 0 && evidence.Session.CurrentTime >= runtime {
			setOutcomeForActiveProgress(ctx, OutcomeNeedsReview, "active progress only: session is at or beyond the edition runtime")
			return activeProgressDecision{}
		}
	}

	if mostRecentFinished := mostRecentFinishedRead(readStatuses, targetEditionID); mostRecentFinished != nil {
		// A finished history is not reopened without fresh playback.
		if !evidence.HasProgress {
			setOutcomeForActiveProgress(ctx, OutcomeSkipped, "active progress only: finished history is not reopened without fresh playback")
			return activeProgressDecision{}
		}
		return activeProgressDecision{Allow: true, StartNewRead: true, Session: evidence.Session, UserBookStatusID: hcBook.BookStatusID}
	}

	if !evidence.HasProgress {
		setOutcomeForActiveProgress(ctx, OutcomeSkipped, "active progress only: no recent playback; not starting a new read")
		return activeProgressDecision{}
	}
	// Currently Reading without a matching open read: fresh playback is required
	// before moving into Currently Reading.
	return activeProgressDecision{Allow: true, StartNewRead: true, Session: evidence.Session, UserBookStatusID: hcBook.BookStatusID}
}

// updateActiveReadProgressOnly advances the unfinished read on the verified
// edition with progress_seconds only. It sends no date, status, or edition
// field and never rewrites user_book.edition_id. It returns true when a write
// was sent.
func (s *Service) updateActiveReadProgressOnly(ctx context.Context, book models.AudiobookshelfBook, userBookID int64, editionID string, session models.AudiobookshelfListeningSession) (bool, error) {
	targetEditionID, _ := strconv.ParseInt(editionID, 10, 64)
	readStatuses, err := s.getUserBookReads(ctx, userBookID)
	if err != nil {
		return false, err
	}
	openRead := openReadOnVerifiedEdition(readStatuses, targetEditionID, book.Media.Duration)
	if openRead == nil {
		return false, nil
	}
	runtime, runtimeErr := s.activeProgressEditionRuntime(ctx, editionID, book.Media.Duration)
	if runtimeErr != nil {
		return false, runtimeErr
	}
	currentProgress, comparable := readProgressSeconds(openRead, runtime)
	if !comparable || (runtime > 0 && session.CurrentTime >= runtime) ||
		session.CurrentTime <= currentProgress ||
		session.CurrentTime-currentProgress < activeProgressThresholdSeconds(runtime) {
		return false, nil
	}
	if s.config.Sync.DryRun {
		reportProcessBookOutcome(ctx, OutcomeWouldSync, "would update Hardcover read progress_seconds")
		return true, nil
	}
	progressSeconds := int(session.CurrentTime)
	if _, err := s.hardcover.UpdateUserBookRead(ctx, hardcover.UpdateUserBookReadInput{
		ID:     openRead.ID,
		Object: map[string]interface{}{"progress_seconds": progressSeconds},
	}); err != nil {
		return false, err
	}
	reportProcessBookOutcome(ctx, OutcomeSynced, "updated Hardcover read progress_seconds")
	return true, nil
}

// startActiveRead creates a reading record from verified session evidence. It
// never uses the legacy status switch, imported media progress, or an
// unverified read. The user book must already be resolved for the verified
// edition.
func (s *Service) startActiveRead(
	ctx context.Context,
	book models.AudiobookshelfBook,
	userBookID int64,
	editionID string,
	session models.AudiobookshelfListeningSession,
	statusID int,
) (bool, error) {
	if s.config.Sync.DryRun {
		reportProcessBookOutcome(ctx, OutcomeWouldSync, "would create a reading read from recent playback")
		return true, nil
	}
	if userBookID <= 0 {
		return false, errors.New("active start requires a concrete user book")
	}
	targetEditionID, _ := strconv.ParseInt(editionID, 10, 64)
	runtime, runtimeErr := s.activeProgressEditionRuntime(ctx, editionID, book.Media.Duration)
	if runtimeErr != nil {
		return false, runtimeErr
	}
	if runtime > 0 && session.CurrentTime >= runtime {
		return false, nil
	}
	reads, err := s.getUserBookReads(ctx, userBookID)
	if err != nil {
		return false, fmt.Errorf("failed to read reads before starting: %w", err)
	}
	if openRead := openReadOnVerifiedEdition(reads, targetEditionID, book.Media.Duration); openRead != nil {
		// Hardcover can create a read when the user book is created as
		// Currently Reading. Reuse that read instead of inserting a duplicate.
		wrote, err := s.updateActiveReadProgressOnly(ctx, book, userBookID, editionID, session)
		if err != nil {
			return false, err
		}
		if !wrote {
			// The start itself succeeded even though the first position was
			// below the progress threshold. The caller must checkpoint it.
			reportProcessBookOutcome(ctx, OutcomeSynced, "reused Hardcover read from first start")
		}
		return true, nil
	}
	startedAt := ""
	switch {
	case session.StartedAt > 0:
		startedAt = time.UnixMilli(session.StartedAt).UTC().Format("2006-01-02")
	case session.UpdatedAt > 0:
		startedAt = time.UnixMilli(session.UpdatedAt).UTC().Format("2006-01-02")
	default:
		startedAt = time.Now().UTC().Format("2006-01-02")
	}
	progressSeconds := int(session.CurrentTime)
	datesRead := hardcover.DatesReadInput{
		ProgressSeconds: &progressSeconds,
		StartedAt:       &startedAt,
	}
	if targetEditionID, err := strconv.ParseInt(editionID, 10, 64); err == nil && targetEditionID > 0 {
		datesRead.EditionID = &targetEditionID
	}
	readID, err := s.hardcover.InsertUserBookRead(ctx, hardcover.InsertUserBookReadInput{
		UserBookID: userBookID,
		DatesRead:  datesRead,
	})
	if err != nil {
		return false, err
	}
	if readID <= 0 {
		return false, errors.New("created reading read returned no valid read ID")
	}
	if statusID != 2 {
		if err := s.hardcover.UpdateUserBookStatus(ctx, hardcover.UpdateUserBookStatusInput{ID: userBookID, StatusID: 2}); err != nil {
			// Roll the read back so a retry does not see an open read with a
			// non-reading status and skip the status transition forever.
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			deleteErr := s.hardcover.DeleteUserBookRead(rollbackCtx, int64(readID))
			cancel()
			if deleteErr != nil {
				return false, fmt.Errorf("failed to set reading status after read insert: %w (rollback also failed: %v)", err, deleteErr)
			}
			return false, fmt.Errorf("failed to set reading status after read insert: %w", err)
		}
	}
	reportProcessBookOutcome(ctx, OutcomeSynced, "created Hardcover reading read")
	return true, nil
}
