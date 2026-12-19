package models

// HardcoverBook represents a book in the Hardcover API
type HardcoverBook struct {
	ID            string   `json:"id"`
	UserBookID    string   `json:"userBookId,omitempty"`
	EditionID     string   `json:"editionId,omitempty"`
	Title         string   `json:"title"`
	Slug          string   `json:"slug,omitempty"`
	Subtitle      string   `json:"subtitle,omitempty"`
	Authors       []Author `json:"authors,omitempty"`
	Narrators     []Author `json:"narrators,omitempty"`
	CoverImageURL string   `json:"coverImageUrl,omitempty"`
	Description   string   `json:"description,omitempty"`
	PageCount     int      `json:"pageCount,omitempty"`
	ReleaseDate   string   `json:"releaseDate,omitempty"`
	Publisher     string   `json:"publisher,omitempty"`
	ISBN          string   `json:"isbn,omitempty"`
	ASIN          string   `json:"asin,omitempty"`
	SeriesName    string   `json:"series_name,omitempty"`
	SeriesNumber  string   `json:"series_number,omitempty"`
	// Additional fields from GraphQL response
	BookStatusID int  `json:"book_status_id"`
	CanonicalID  *int `json:"canonical_id,omitempty"`
	// Fields for edition information
	EditionASIN   string `json:"edition_asin,omitempty"`
	EditionISBN13 string `json:"edition_isbn_13,omitempty"`
	EditionISBN10 string `json:"edition_isbn_10,omitempty"`
}

// Author represents an author or narrator in the Hardcover API
type Author struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	BookCount int    `json:"bookCount,omitempty"`
}

// ReadingProgress represents a user's reading progress in Hardcover
type ReadingProgress struct {
	BookID    string  `json:"bookId"`
	Progress  float64 `json:"progress"` // 0.0 to 1.0
	Status    string  `json:"status"`   // "WANT_TO_READ", "READING", "FINISHED"
	Owned     bool    `json:"owned"`
	UpdatedAt string  `json:"updatedAt,omitempty"`
}

// SearchResponse represents the response from the Hardcover search API
type SearchResponse struct {
	Results []SearchResult `json:"results"`
	Total   int            `json:"total"`
}

// SearchResult represents a single search result from the Hardcover API
type SearchResult struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Type  string `json:"type"` // "book", "author", etc.
	Slug  string `json:"slug,omitempty"`
	Image string `json:"image,omitempty"`
	// ReleaseDate is available only when the search document includes it.
	ReleaseDate string `json:"release_date,omitempty"`
	// Authors are taken from the search document's contributions when it
	// carries them, so callers can avoid a follow-up book lookup.
	Authors []Author `json:"authors,omitempty"`
}

// Edition represents a book edition in the Hardcover API
type Edition struct {
	ID              string        `json:"id"`
	BookID          string        `json:"book_id"`
	Title           string        `json:"title,omitempty"`
	ISBN10          string        `json:"isbn_10,omitempty"`
	ISBN13          string        `json:"isbn_13,omitempty"`
	ASIN            string        `json:"asin,omitempty"`
	ReleaseDate     string        `json:"release_date,omitempty"`
	ReadingFormatID string        `json:"reading_format_id,omitempty"`
	AudioSeconds    int           `json:"audio_seconds,omitempty"`
	BookMappings    []BookMapping `json:"book_mappings,omitempty"`
}

// BookMappingPlatform represents a platform in a book mapping
type BookMappingPlatform struct {
	Name string `json:"name"`
}

// BookMapping represents a book mapping entry in the Hardcover API
type BookMapping struct {
	ExternalID string              `json:"external_id"`
	Platform   BookMappingPlatform `json:"platform"`
}

// Publisher represents a publisher in the Hardcover API
type Publisher struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
