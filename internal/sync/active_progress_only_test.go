package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// activeProgressTestASIN is a valid 10-character ASIN so the audiobook matching
// path searches it.
const activeProgressTestASIN = "B0ACTIVE01"

// activeProgressTestUser is the authenticated ABS user the session evidence is
// matched against.
const activeProgressTestUser = "user1"

// activeProgressBook builds an audiobook item with a valid ASIN and no ISBN, so
// the first lookup uses the ASIN path and the result is a single verified match.
func activeProgressBook(id string) models.AudiobookshelfBook {
	book := *toAudiobookshelfBook(createTestBook(id, "Active Progress Book", "Test Author", activeProgressTestASIN, ""))
	book.MediaType = "book"
	book.Media.Duration = 3600
	return book
}

// activeProgressSession builds one qualifying listening session for the item.
// TimeListening and CurrentTime are both positive so the session is real
// playback evidence, not a seek-only playhead.
func activeProgressSession(libraryItemID, sessionID string, currentTime, timeListening float64, updatedAt time.Time) models.AudiobookshelfListeningSession {
	return models.AudiobookshelfListeningSession{
		ID:            sessionID,
		UserID:        activeProgressTestUser,
		LibraryItemID: libraryItemID,
		MediaType:     "book",
		Duration:      3600,
		CurrentTime:   currentTime,
		TimeListening: timeListening,
		StartedAt:     updatedAt.Add(-time.Hour).UnixMilli(),
		UpdatedAt:     updatedAt.UnixMilli(),
	}
}

// activeProgressUserProgress builds a /api/me response carrying the item's
// media progress. Session evidence comes from the session provider, not this
// response.
func activeProgressUserProgress(libraryItemID string, mediaCurrentTime float64) *models.AudiobookshelfUserProgress {
	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	addMediaProgress(up, libraryItemID, mediaCurrentTime, 0, time.Now().Unix())
	return up
}

// activeProgressFinishedUserProgress builds a /api/me response whose media
// progress marks the item finished with a completion timestamp.
func activeProgressFinishedUserProgress(libraryItemID string, currentTime, finishedAt int64) *models.AudiobookshelfUserProgress {
	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	up.MediaProgress = append(up.MediaProgress, struct {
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
	}{
		LibraryItemID: libraryItemID,
		IsFinished:    true,
		CurrentTime:   float64(currentTime),
		FinishedAt:    finishedAt,
		LastUpdate:    finishedAt / 1000,
	})
	return up
}

func enableActiveProgressOnly(svc *Service) {
	svc.config.Sync.ActiveProgressOnly = true
	svc.config.Sync.Incremental = false
	svc.config.Sync.SyncWantToRead = true
	svc.config.Sync.ProcessUnreadBooks = true
	svc.config.Sync.SyncOwned = true
	svc.activeProgressWindow = 24 * time.Hour
}

// TestActiveProgressOnlyFlagOffKeepsLegacyBehavior confirms the flag defaults to
// off and an in-progress item still creates a read and Currently Reading status
// through the legacy path.
func TestActiveProgressOnlyFlagOffKeepsLegacyBehavior(t *testing.T) {
	svc, client := createTestService()
	svc.config.Sync.Incremental = false
	svc.config.Sync.SyncWantToRead = true
	svc.config.Sync.ProcessUnreadBooks = true
	svc.config.Sync.SyncOwned = false
	svc.activeProgressWindow = 24 * time.Hour
	require.False(t, svc.config.Sync.ActiveProgressOnly)

	book := activeProgressBook("legacy-in-progress")
	book.Progress.CurrentTime = 1800
	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("GetUserBookID", mock.Anything, 902).Return(0, nil).Once()
	client.On("CreateUserBook", mock.Anything, "902", "IN_PROGRESS").Return("903", nil).Once()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 1}, nil).Once()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{}, nil).Once()
	client.On("InsertUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.InsertUserBookReadInput) bool {
		return input.UserBookID == 903
	})).Return(501, nil).Once()
	client.On("UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 2}).Return(nil).Once()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{}, nil).Maybe()

	up := activeProgressUserProgress(book.ID, 1800)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertCalled(t, "UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 2})
}

// TestActiveProgressOnlyFinishedIsOwnershipOnly confirms a finished item is
// reconciled for ownership but never creates or closes a read or changes status.
func TestActiveProgressOnlyFinishedIsOwnershipOnly(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{}, nil).Maybe()

	book := activeProgressBook("finished-ownership")
	book.Progress.IsFinished = true
	book.Progress.FinishedAt = time.Now().UnixMilli()
	book.Progress.CurrentTime = book.Media.Duration

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	client.On("CheckBookOwnership", mock.Anything, 901).Return(false, nil).Once()
	client.On("MarkEditionAsOwned", mock.Anything, 902).Return(nil).Once()

	up := activeProgressFinishedUserProgress(book.ID, int64(book.Media.Duration), book.Progress.FinishedAt)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "MarkEditionAsOwned", mock.Anything, 902)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "CreateUserBook", mock.Anything, mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyUnreadIsNotWantToRead confirms an unread matched book is
// still marked Owned when sync_want_to_read and process_unread_books are off,
// and is never marked Want to Read.
func TestActiveProgressOnlyUnreadIsNotWantToRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.SyncWantToRead = false
	svc.config.Sync.ProcessUnreadBooks = false
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{}, nil).Maybe()

	book := activeProgressBook("unread-not-wanted")
	book.Progress.CurrentTime = 0
	book.Progress.IsFinished = false

	// The unread skip happens before any Hardcover lookup, so ownership can only
	// be reconciled from a saved association. Record the verified match first.
	require.NoError(t, svc.state.SetAssociation(state.Association{
		ABSItemID:          book.ID,
		SourceASIN:         activeProgressTestASIN,
		HardcoverBookID:    "901",
		HardcoverEditionID: "902",
		ReadingFormat:      models.ReadingFormatAudiobook,
		Provenance:         string(hardcover.ASINMatchEditionASIN),
	}))

	client.On("CheckBookOwnership", mock.Anything, 901).Return(false, nil).Once()
	client.On("MarkEditionAsOwned", mock.Anything, 902).Return(nil).Once()

	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "MarkEditionAsOwned", mock.Anything, 902)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "CreateUserBook", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyUnreadMarksWantToRead confirms the active-progress
// policy still allows the existing status-only Want to Read path for a
// genuinely unread item when that setting is enabled. No read is created.
func TestActiveProgressOnlyUnreadMarksWantToRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.SyncWantToRead = true
	svc.config.Sync.ProcessUnreadBooks = true
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{}, nil).Maybe()

	book := activeProgressBook("unread-want-to-read")
	book.Progress.CurrentTime = 0
	book.Progress.IsFinished = false

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Maybe()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 1}, nil).Maybe()
	client.On("UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 1}).Return(nil).Once()

	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 1})
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
}

// TestActiveProgressOnlyUnreadDoesNotMarkWantToReadWhenUnreadDisabled confirms
// Want to Read sync alone does not bypass the unread-processing setting.
func TestActiveProgressOnlyUnreadDoesNotMarkWantToReadWhenUnreadDisabled(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.SyncWantToRead = true
	svc.config.Sync.ProcessUnreadBooks = false
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{}, nil).Maybe()

	book := activeProgressBook("unread-want-to-read-disabled")
	book.Progress.CurrentTime = 0
	book.Progress.IsFinished = false

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Maybe()

	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
}

// TestActiveProgressOnlyExistingOpenReadAdvances confirms an existing unfinished
// read on the verified edition advances its progress_seconds only, with no date,
// status, or edition change.
func TestActiveProgressOnlyExistingOpenReadAdvances(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("existing-open-read", "session-1", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("existing-open-read")
	book.Progress.CurrentTime = 1800
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Once()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 2}, nil).Twice()
	// The policy reads the open read once to decide, and the continuation reads
	// it again to select the verified-edition read before writing progress.
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{
		{ID: 501, UserBookID: 903, Progress: 25, ProgressSeconds: intPointer(900), StartedAt: stringPointer("2026-01-01"), EditionID: int64Pointer(902)},
	}, nil).Times(2)
	// The continuation sends only progress_seconds; no date, status, or edition.
	client.On("UpdateUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.UpdateUserBookReadInput) bool {
		return input.ID == 501 && len(input.Object) == 1
	})).Return(true, nil).Once()

	up := activeProgressUserProgress(book.ID, 1800)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "UpdateUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.UpdateUserBookReadInput) bool {
		return input.ID == 501 && len(input.Object) == 1
	}))
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "CreateUserBook", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyNoSessionDoesNotCreateRead confirms an item with an
// existing Currently Reading user book but no open read and no fresh playback is
// not given a new read.
func TestActiveProgressOnlyNoSessionDoesNotCreateRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{}, nil).Maybe()

	book := activeProgressBook("no-session-no-create")
	book.Progress.CurrentTime = 1800

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Once()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 2}, nil).Twice()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{}, nil).Once()

	// Media progress alone must not authorize a new read.
	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	addMediaProgress(up, book.ID, 1800, 0, time.Now().Unix())
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeSkipped, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyFreshSessionCreatesRead confirms a verified new start
// with fresh positive-time playback creates a read and moves into Currently
// Reading, then checkpoints the session so the same playback cannot re-add a
// removed book.
func TestActiveProgressOnlyFreshSessionCreatesRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("fresh-session-create", "session-1", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("fresh-session-create")
	book.Progress.CurrentTime = 1800
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Once()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 2}, nil).Twice()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{}, nil).Once()
	client.On("InsertUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.InsertUserBookReadInput) bool {
		return input.UserBookID == 903
	})).Return(501, nil).Once()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{}, nil).Maybe()

	up := activeProgressUserProgress(book.ID, 1800)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "InsertUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.InsertUserBookReadInput) bool {
		return input.UserBookID == 903
	}))
	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
	// The successful start checkpoints the session identity for replay protection.
	sessionID, recorded := svc.state.LastStartedSession(book.ID)
	require.True(t, recorded)
	assert.Equal(t, "session-1", sessionID)
}

// TestActiveProgressOnlyWrongEditionDoesNotContinue confirms a user book on a
// different edition is not rewritten and progress is not continued against it.
func TestActiveProgressOnlyWrongEditionDoesNotContinue(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("wrong-edition", "session-1", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("wrong-edition")
	book.Progress.CurrentTime = 1800

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	// The existing user book is linked to a different edition (999).
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Once()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "999", BookStatusID: 2}, nil).Once()

	up := activeProgressUserProgress(book.ID, 1800)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "UpdateUserBookEdition", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeNeedsReview, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyEditionLookupErrorFailsClosed confirms a failed
// verification lookup blocks the resolver and every reading mutation.
func TestActiveProgressOnlyEditionLookupErrorFailsClosed(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.SyncOwned = false
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("edition-error", "session-1", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("edition-error")
	book.Progress.CurrentTime = 1800
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 0, nil }
	client.On("GetEdition", mock.Anything, "902").Return(nil, errors.New("edition lookup failed")).Maybe()

	up := activeProgressUserProgress(book.ID, 1800)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "GetUserBookID", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "CreateUserBook", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookEdition", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeNeedsReview, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyDryRunReportsWithoutWriting confirms a dry run reports
// the same decisions without sending any mutation and does not persist the
// session checkpoint.
func TestActiveProgressOnlyDryRunReportsWithoutWriting(t *testing.T) {
	cfg := createTestConfig(true)
	cfg.Sync.ActiveProgressOnly = true
	cfg.Sync.DryRun = true
	cfg.Sync.Incremental = false
	cfg.Sync.SyncWantToRead = true
	cfg.Sync.ProcessUnreadBooks = true
	svc, client := createTestServiceWithConfig(cfg)
	svc.state = state.NewState()
	svc.activeProgressWindow = 24 * time.Hour
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("dry-run", "session-1", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("dry-run")
	book.Progress.CurrentTime = 1800

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 0, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Once()
	client.On("GetUserBookID", mock.Anything, 902).Return(0, nil).Once()

	up := activeProgressUserProgress(book.ID, 1800)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "CreateUserBook", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	record := recordedOutcome(svc, book.ID)
	assert.Contains(t, []SyncOutcome{OutcomeWouldSync, OutcomeSynced}, record.Outcome)
	// A dry run must not persist the session checkpoint.
	_, recorded := svc.state.LastStartedSession(book.ID)
	assert.False(t, recorded, "dry run must not checkpoint the session")
}

// TestActiveProgressOnlyWindowUsesLongerOfIntervalAndDay confirms the playback
// window is the longer of 24 hours and the effective profile interval.
func TestActiveProgressOnlyWindowUsesLongerOfIntervalAndDay(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Sync.SyncInterval = 12 * time.Hour
	assert.Equal(t, 24*time.Hour, activeProgressWindow(cfg))

	cfg.Sync.SyncInterval = 48 * time.Hour
	assert.Equal(t, 48*time.Hour, activeProgressWindow(cfg))
}

func int64Pointer(v int64) *int64 {
	return &v
}

// TestActiveProgressOnlyReplayGuard confirms that a session already recorded as
// successfully started does not recreate a user book or read even when
// incremental sync is off and the Hardcover user book was removed.
func TestActiveProgressOnlyReplayGuard(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.Incremental = false
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("replay-guard", "session-1", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("replay-guard")
	book.Progress.CurrentTime = 1800
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	client.On("CheckBookOwnership", mock.Anything, 901).Return(false, nil).Once()
	client.On("MarkEditionAsOwned", mock.Anything, 902).Return(nil).Once()
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()

	up := activeProgressUserProgress(book.ID, 1800)

	// Record that the session was successfully started.
	svc.state.SetLastStartedSession(book.ID, "session-1")

	// Isolate replay from ownership reconciliation; ownership independence is
	// covered separately above.
	svc.config.Sync.SyncOwned = false

	// Run processBook with the same session. The replay guard must prevent
	// recreation even when incremental sync is off and the user book was removed.
	client.On("CheckBookOwnership", mock.Anything, 901).Return(false, nil).Once()
	client.On("MarkEditionAsOwned", mock.Anything, 902).Return(nil).Once()
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()

	// Simulate the user book being removed by returning no existing user book.
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 0, nil }

	require.NoError(t, svc.processBook(context.Background(), book, up))

	// Assert no user book or read was created.
	client.AssertNotCalled(t, "CreateUserBook", mock.Anything, mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeAlreadyCurrent, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyRecordedSessionAdvancesOpenRead confirms replay
// protection applies only to new-read creation. A session that was already
// applied to an existing open read can advance that read on a later run.
func TestActiveProgressOnlyRecordedSessionAdvancesOpenRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("recorded-continuation", "session-1", 2000, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("recorded-continuation")
	book.Progress.CurrentTime = 2000
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	editionID := int64(902)
	readProgress := 1000
	readID := int64(501)
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Maybe()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 2}, nil).Maybe()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{
		{ID: readID, EditionID: &editionID, ProgressSeconds: &readProgress},
	}, nil).Maybe()
	client.On("UpdateUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.UpdateUserBookReadInput) bool {
		return input.ID == readID && input.Object["progress_seconds"] == 2000
	})).Return(true, nil).Once()

	svc.state.SetLastStartedSession(book.ID, "session-1")
	up := activeProgressUserProgress(book.ID, 2000)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
	client.AssertCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
}

// TestActiveProgressOnlyStartDoesNotWriteWantToRead confirms a verified new
// start from a session sets Currently Reading, not Want to Read, even when the
// imported media progress is zero and Want to Read is enabled.
func TestActiveProgressOnlyStartDoesNotWriteWantToRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.SyncWantToRead = true
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("start-not-want", "session-2", 1800, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("start-not-want")
	book.Progress.CurrentTime = 0
	book.Progress.StartedAt = 0

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Maybe()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 1}, nil).Maybe()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{}, nil).Maybe()
	client.On("UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 2}).Return(nil).Once()
	client.On("InsertUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.InsertUserBookReadInput) bool {
		return input.UserBookID == 903 && input.DatesRead.ProgressSeconds != nil && *input.DatesRead.ProgressSeconds == 1800
	})).Return(502, nil).Once()

	up := activeProgressUserProgress(book.ID, 0)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
	client.AssertCalled(t, "UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 2})
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, hardcover.UpdateUserBookStatusInput{ID: 903, StatusID: 1})
	client.AssertCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
}

// TestActiveProgressOnlyNewUnreadStillMarksOwned confirms a new unread item
// with no saved association is matched and marked Owned even when unread
// processing and Want to Read are disabled; no reading state is written.
func TestActiveProgressOnlyNewUnreadStillMarksOwned(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.ProcessUnreadBooks = false
	svc.config.Sync.SyncWantToRead = false
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{}, nil).Maybe()

	book := activeProgressBook("new-unread-owned")
	book.Progress.CurrentTime = 0
	book.Progress.StartedAt = 0

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 0, nil }
	client.On("CheckBookOwnership", mock.Anything, 901).Return(false, nil).Once()
	client.On("MarkEditionAsOwned", mock.Anything, 902).Return(nil).Once()

	up := &models.AudiobookshelfUserProgress{ID: activeProgressTestUser}
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertCalled(t, "MarkEditionAsOwned", mock.Anything, 902)
	client.AssertNotCalled(t, "GetUserBookID", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeSynced, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveProgressOnlyThresholdUsesSeconds confirms a percentage-backed read
// is converted to seconds and the same 60-second/one-percent threshold applies
// in dry run, so a sub-threshold session does not report a planned write.
func TestActiveProgressOnlyThresholdUsesSeconds(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.config.Sync.DryRun = true
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("threshold-read", "session-threshold", 18180, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("threshold-read")
	book.Media.Duration = 36000
	book.Progress.CurrentTime = 18180
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	editionID := int64(902)
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Maybe()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 2}, nil).Maybe()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{
		{ID: 501, EditionID: &editionID, Progress: 0.5},
	}, nil).Maybe()

	up := activeProgressUserProgress(book.ID, 18180)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeAlreadyCurrent, recordedOutcome(svc, book.ID).Outcome)
}

// TestActiveStartReusesServerCreatedRead confirms a first start updates the
// read Hardcover creates with the Currently Reading status instead of inserting
// a duplicate read.
func TestActiveStartReusesServerCreatedRead(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	editionID := int64(902)
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2"}, nil).Maybe()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{
		{ID: 501, EditionID: &editionID, Progress: 0},
	}, nil).Maybe()
	client.On("UpdateUserBookRead", mock.Anything, mock.MatchedBy(func(input hardcover.UpdateUserBookReadInput) bool {
		return input.ID == 501 && input.Object["progress_seconds"] == 1800
	})).Return(true, nil).Once()

	book := activeProgressBook("server-created-read")
	session := activeProgressSession("server-created-read", "session-start", 1800, 900, time.Now())
	wrote, err := svc.startActiveRead(context.Background(), book, 903, "902", session, 2)
	require.NoError(t, err)
	require.True(t, wrote)
	client.AssertNotCalled(t, "InsertUserBookRead", mock.Anything, mock.Anything)
	client.AssertNotCalled(t, "UpdateUserBookStatus", mock.Anything, mock.Anything)
}

// TestActiveProgressOnlyEditionRuntimeBlocksFinish confirms a progress-only
// update is not sent when the session has reached the verified Hardcover
// edition's runtime, which would otherwise finish the read.
func TestActiveProgressOnlyEditionRuntimeBlocksFinish(t *testing.T) {
	svc, client := createTestService()
	enableActiveProgressOnly(svc)
	svc.audiobookshelf = &MockAudiobookshelfClient{}
	svc.audiobookshelf.(*MockAudiobookshelfClient).On("GetListeningSessions", mock.Anything, mock.Anything).
		Return([]models.AudiobookshelfListeningSession{
			activeProgressSession("runtime-finish", "session-runtime", 3000, 900, time.Now()),
		}, nil).Maybe()

	book := activeProgressBook("runtime-finish")
	book.Media.Duration = 3600
	book.Progress.CurrentTime = 3000
	book.Progress.StartedAt = time.Now().Add(-time.Hour).UnixMilli()

	svc.hardcover = &associationLookupClient{
		MockHardcoverClient: client,
		result: &hardcover.ASINLookupResult{
			Book:      &models.HardcoverBook{ID: "901", EditionID: "902"},
			MatchKind: hardcover.ASINMatchEditionASIN,
		},
	}
	editionID := int64(902)
	readProgress := 1000
	svc.findExistingUserBookForBookFunc = func(context.Context, int64) (int64, error) { return 903, nil }
	client.On("GetEdition", mock.Anything, "902").Return(&models.Edition{ID: "902", BookID: "901", ReadingFormatID: "2", AudioSeconds: 3000}, nil).Maybe()
	client.On("CheckBookOwnership", mock.Anything, 901).Return(true, nil).Maybe()
	client.On("GetUserBook", mock.Anything, "903").Return(&models.HardcoverBook{ID: "901", UserBookID: "903", EditionID: "902", BookStatusID: 2}, nil).Maybe()
	client.On("GetUserBookReads", mock.Anything, hardcover.GetUserBookReadsInput{UserBookID: 903}).Return([]hardcover.UserBookRead{
		{ID: 501, EditionID: &editionID, ProgressSeconds: &readProgress},
	}, nil).Maybe()

	up := activeProgressUserProgress(book.ID, 3000)
	require.NoError(t, svc.processBook(context.Background(), book, up))

	client.AssertNotCalled(t, "UpdateUserBookRead", mock.Anything, mock.Anything)
	assert.Equal(t, OutcomeNeedsReview, recordedOutcome(svc, book.ID).Outcome)
}
