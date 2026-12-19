package models

// AudiobookshelfListeningSession represents one listening session returned
// by the Audiobookshelf /api/me/listening-sessions endpoint. Sessions are
// sorted newest first. StartedAt and UpdatedAt are Unix milliseconds.
// This endpoint's projection omits progress and isFinished; callers that
// need the book's completion state must use GetUserProgress.
type AudiobookshelfListeningSession struct {
	ID            string                        `json:"id"`
	UserID        string                        `json:"userId"`
	LibraryItemID string                        `json:"libraryItemId"`
	MediaType     string                        `json:"mediaType"`
	MediaMetadata AudiobookshelfSessionMetadata `json:"mediaMetadata"`
	Duration      float64                       `json:"duration"`
	CurrentTime   float64                       `json:"currentTime"`
	TimeListening float64                       `json:"timeListening"`
	StartedAt     int64                         `json:"startedAt"`
	UpdatedAt     int64                         `json:"updatedAt"`
}

// AudiobookshelfSessionMetadata carries the session's book metadata. The
// author may appear under authorName, author, or the authors array,
// depending on the Audiobookshelf version. The decoder leaves all three
// as raw values; it does not derive one from the others.
type AudiobookshelfSessionMetadata struct {
	Title      string                        `json:"title"`
	AuthorName string                        `json:"authorName"`
	Author     string                        `json:"author"`
	Authors    []AudiobookshelfSessionAuthor `json:"authors"`
}

// AudiobookshelfSessionAuthor is one entry of the authors array.
type AudiobookshelfSessionAuthor struct {
	Name string `json:"name"`
}
