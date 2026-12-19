package audiobookshelf

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
)

const (
	apiPath = "/api"
)

// AudiobookshelfLibrary represents a library in Audiobookshelf
type AudiobookshelfLibrary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Client is a client for the Audiobookshelf API
type Client struct {
	baseURL string
	token   string
	client  *http.Client
	logger  *logger.Logger
}

// NewClientWithNetworkTrust creates an Audiobookshelf client with an explicit
// server-wide network trust policy. It validates the configured base URL and
// trust mode before the client can make requests.
func NewClientWithNetworkTrust(baseURL, token, networkTrust string) (*Client, error) {
	normalizedURL, err := ValidateBaseURL(baseURL, networkTrust)
	if err != nil {
		return nil, err
	}
	httpClient, err := newHTTPClient(normalizedURL, token, networkTrust)
	if err != nil {
		return nil, err
	}

	log := logger.Get()
	log = log.With(map[string]interface{}{
		"component": "audiobookshelf_client",
	})

	return &Client{
		baseURL: normalizedURL,
		token:   token,
		client:  httpClient,
		logger:  log,
	}, nil
}

// GetLibraries fetches all libraries from Audiobookshelf
func (c *Client) GetLibraries(ctx context.Context) ([]AudiobookshelfLibrary, error) {
	const endpoint = "/libraries"
	log := c.logger.With(map[string]interface{}{
		"endpoint": endpoint,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+apiPath+endpoint, nil)
	if err != nil {
		log.Error("Failed to create request", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		log.Error("Request failed", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("Failed to read response body", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("Unexpected status code", map[string]interface{}{
			"status": resp.StatusCode,
			"body":   string(body),
		})
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var result struct {
		Libraries []AudiobookshelfLibrary `json:"libraries"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		log.Error("Failed to decode response", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	log.Debug("Successfully fetched libraries", map[string]interface{}{
		"count": len(result.Libraries),
	})
	return result.Libraries, nil
}

// GetLibraryItems returns all library items from a specific Audiobookshelf library
func (c *Client) GetLibraryItems(ctx context.Context, libraryID string) ([]models.AudiobookshelfBook, error) {
	if libraryID == "" {
		return nil, fmt.Errorf("library ID is required")
	}
	endpoint := fmt.Sprintf("/libraries/%s/items?include=progress&minified=0", libraryID)
	log := c.logger.With(map[string]interface{}{
		"endpoint": endpoint,
	})

	// Build request
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+apiPath+endpoint, nil)
	if err != nil {
		log.Error("Failed to create request", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	// Execute request
	log.Debug("Fetching library items", nil)
	resp, err := c.client.Do(req)
	if err != nil {
		log.Error("Failed to fetch library items", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to fetch library items: %w", err)
	}
	defer resp.Body.Close()

	// Check status code
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		log.Error("Unexpected status code", map[string]interface{}{
			"status":   resp.StatusCode,
			"response": string(body),
		})
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	// Read the response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("Failed to read response body", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	// Save the raw response to a file for inspection
	logDir := "logs"

	// Ensure the logs directory exists
	log.Debug("Ensuring logs directory exists", map[string]interface{}{
		"path": logDir,
	})
	if err := os.MkdirAll(logDir, 0755); err != nil {
		log.Error("Failed to create logs directory, falling back to current directory", map[string]interface{}{
			"error": err.Error(),
			"path":  logDir,
		})
		// Use current directory if logs directory fails
		logDir = "."
	}

	logFile := filepath.Join(logDir, "audiobookshelf_response.json")

	// Save the response to file
	log.Debug("Saving API response to file", map[string]interface{}{
		"path": logFile,
	})
	if err := os.WriteFile(logFile, body, 0644); err != nil {
		log.Error("Failed to save API response to file", map[string]interface{}{
			"error": err.Error(),
			"path":  logFile,
		})
		// Try writing to /tmp as a last resort
		tmpFile := filepath.Join(os.TempDir(), "audiobookshelf_response.json")
		if writeErr := os.WriteFile(tmpFile, body, 0644); writeErr != nil {
			log.Error("Failed to save API response to temp file", map[string]interface{}{
				"error": writeErr.Error(),
				"path":  tmpFile,
			})
		} else {
			log.Debug("Saved raw API response to temp file", map[string]interface{}{
				"path": tmpFile,
			})
		}
	} else {
		log.Debug("Successfully saved raw API response to file", map[string]interface{}{
			"path": logFile,
		})
	}

	// Keep the full response available for troubleshooting without exposing it
	// during normal operation.
	log.Debug("Raw API response from Audiobookshelf", map[string]interface{}{
		"response": string(body),
	})

	// Save to a file in the current directory using absolute path
	absPath := "/tmp/audiobookshelf_raw_response.json"
	if err := os.WriteFile(absPath, body, 0644); err != nil {
		log.Error("Failed to save raw response to file", map[string]interface{}{
			"error": err.Error(),
			"path":  absPath,
		})
	} else {
		log.Debug("Saved raw response to file", map[string]interface{}{
			"path": absPath,
		})
	}

	// Also save to current working directory
	cwd, _ := os.Getwd()
	relPath := filepath.Join(cwd, "audiobookshelf_raw_response.json")
	if err := os.WriteFile(relPath, body, 0644); err != nil {
		log.Error("Failed to save raw response to current directory", map[string]interface{}{
			"error": err.Error(),
			"path":  relPath,
		})
	} else {
		log.Debug("Saved raw response to current directory", map[string]interface{}{
			"path": relPath,
		})
	}

	// Try to read back the file to verify it was written correctly
	if content, err := os.ReadFile(absPath); err != nil {
		log.Error("Failed to read back saved response file", map[string]interface{}{
			"error": err.Error(),
			"path":  absPath,
		})
	} else if !bytes.Equal(content, body) {
		log.Error("Saved file content does not match original response", map[string]interface{}{
			"path": absPath,
		})
	}

	// Log a sample of the response for debugging
	sampleSize := 500
	if len(body) < sampleSize {
		sampleSize = len(body)
	}
	log.Debug("Raw API response sample from Audiobookshelf", map[string]interface{}{
		"response_sample": string(body[:sampleSize]),
		"total_bytes":     len(body),
	})

	// First, unmarshal into a generic map to inspect the structure
	var rawResponse map[string]interface{}
	if err := json.Unmarshal(body, &rawResponse); err != nil {
		log.Error("Failed to unmarshal response", map[string]interface{}{
			"error":           err.Error(),
			"response_sample": string(body[:sampleSize]),
		})
		return nil, fmt.Errorf("failed to decode response into raw map: %w", err)
	}

	// Log the top-level keys in the response
	keys := make([]string, 0, len(rawResponse))
	for k := range rawResponse {
		keys = append(keys, k)
	}
	log.Debug("Top-level keys in API response", map[string]interface{}{
		"top_level_keys": keys,
	})

	// Check if we have a 'results' array
	resultsRaw, hasResults := rawResponse["results"]
	if !hasResults {
		log.Error("No 'results' key in API response", map[string]interface{}{
			"response": rawResponse,
		})
		return nil, fmt.Errorf("no 'results' key in API response")
	}

	// Log the type of the results value
	log.Debug("Type of results in API response", map[string]interface{}{
		"results_type": fmt.Sprintf("%T", resultsRaw),
	})

	// Try to unmarshal the results into our model
	resultsJSON, err := json.Marshal(resultsRaw)
	if err != nil {
		log.Error("Failed to marshal results", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to marshal results: %w", err)
	}

	var books []models.AudiobookshelfBook
	if err := json.Unmarshal(resultsJSON, &books); err != nil {
		log.Error("Failed to process library item", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to unmarshal results into books: %w", err)
	}

	// Log the first book's raw data for debugging
	if len(books) > 0 {
		firstBook := books[0]
		log.Debug("First book details from parsed response", map[string]interface{}{
			"first_book_id":     firstBook.ID,
			"first_book_title":  firstBook.Media.Metadata.Title,
			"first_book_author": firstBook.Media.Metadata.AuthorName,
		})

		// Log the raw JSON of the first book
		if bookJSON, err := json.MarshalIndent(firstBook, "", "  "); err == nil {
			log.Debug("First book raw JSON", map[string]interface{}{
				"first_book_json": string(bookJSON),
			})
		}
	}

	result := struct {
		Results []models.AudiobookshelfBook `json:"results"`
	}{
		Results: books,
	}

	log.Debug("Successfully fetched library items", map[string]interface{}{
		"count": len(result.Results),
	})

	// Log first book details for debugging
	if len(result.Results) > 0 {
		firstBook := result.Results[0]
		log.Debug("First book details", map[string]interface{}{
			"book_id": firstBook.ID,
			"title":   firstBook.Media.Metadata.Title,
			"author":  firstBook.Media.Metadata.AuthorName,
			"isbn":    firstBook.Media.Metadata.ISBN,
			"asin":    firstBook.Media.Metadata.ASIN,
		})
	}

	return result.Results, nil
}

// GetLibraryItemByID fetches the expanded Audiobookshelf item with its full
// metadata and media details.
func (c *Client) GetLibraryItemByID(ctx context.Context, itemID string) (*models.AudiobookshelfBook, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, fmt.Errorf("item ID is required")
	}

	endpoint := "/items/" + url.PathEscape(itemID)
	reqURL := c.baseURL + apiPath + endpoint + "?expanded=1"
	log := c.logger.With(map[string]interface{}{
		"endpoint": endpoint,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Audiobookshelf item request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		log.Error("Failed to fetch library item", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("failed to fetch Audiobookshelf item %q: %w", itemID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("Audiobookshelf returned status %d for item %q", resp.StatusCode, itemID)
	}

	var item models.AudiobookshelfBook
	if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
		return nil, fmt.Errorf("failed to decode Audiobookshelf item %q: %w", itemID, err)
	}
	if item.ID == "" {
		return nil, fmt.Errorf("Audiobookshelf returned an item without an ID for %q", itemID)
	}
	if item.ID != itemID {
		return nil, fmt.Errorf("Audiobookshelf returned item %q when %q was requested", item.ID, itemID)
	}
	return &item, nil
}

// GetUserProgress fetches the current user's progress data from Audiobookshelf
func (c *Client) GetUserProgress(ctx context.Context) (*models.AudiobookshelfUserProgress, error) {
	const endpoint = "/me"
	log := c.logger.With(map[string]interface{}{
		"endpoint": endpoint,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+apiPath+endpoint, nil)
	if err != nil {
		log.Error("Failed to create request in GetUserProgress", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		log.Error("Request failed in GetUserProgress", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("Failed to read response body in GetUserProgress", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("Unexpected status code in GetUserProgress", map[string]interface{}{
			"status":   resp.StatusCode,
			"response": string(body),
		})
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var progress models.AudiobookshelfUserProgress
	if err := json.Unmarshal(body, &progress); err != nil {
		log.Error("Failed to decode response in GetUserProgress", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	log.Debug("Successfully fetched user progress in GetUserProgress", map[string]interface{}{
		"media_progress_count":     len(progress.MediaProgress),
		"listening_sessions_count": len(progress.ListeningSessions),
	})

	return &progress, nil
}

// Collection represents a manual collection in Audiobookshelf.
type Collection struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	LibraryID string           `json:"libraryId"`
	Books     []CollectionBook `json:"books"`
}

// CollectionBook is a book reference within a collection.
type CollectionBook struct {
	ID string `json:"id"`
}

// LibraryItemsResponse is a validated paginated library items response.
// Express echoes query values, and some Audiobookshelf versions serialize the
// limit and page as JSON strings, so flexibleInt accepts either form.
type LibraryItemsResponse struct {
	Results []models.AudiobookshelfBook `json:"results"`
	Total   int                         `json:"total"`
	Limit   flexibleInt                 `json:"limit"`
	Page    flexibleInt                 `json:"page"`
}

type flexibleInt int

func (n *flexibleInt) UnmarshalJSON(data []byte) error {
	value := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if value == "" || value == "null" {
		*n = 0
		return nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("invalid integer %q", value)
	}
	*n = flexibleInt(parsed)
	return nil
}

// maxCollectionErrorBody bounds the response text quoted in a transport error.
const maxCollectionErrorBody = 4 << 10

// doCollectionRequest performs one Audiobookshelf HTTP request and decodes the
// JSON response. A nil result drains the body for status-only endpoints.
func (c *Client) doCollectionRequest(ctx context.Context, method, endpoint string, request, result any) error {
	var body io.Reader
	if request != nil {
		encoded, err := json.Marshal(request)
		if err != nil {
			return fmt.Errorf("failed to marshal request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+apiPath+endpoint, body)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if request != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxCollectionErrorBody))
		if len(respBody) == 0 {
			return fmt.Errorf("unexpected status code %d", resp.StatusCode)
		}
		return fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	if result == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

// batchCollectionBooks adds or removes books through the shared collection
// batch endpoints.
func (c *Client) batchCollectionBooks(ctx context.Context, collectionID, action string, bookIDs []string) error {
	if collectionID == "" {
		return fmt.Errorf("collection ID is required")
	}
	endpoint := fmt.Sprintf("/collections/%s/batch/%s", url.PathEscape(collectionID), action)
	log := c.logger.With(map[string]interface{}{"endpoint": endpoint})

	if err := c.doCollectionRequest(ctx, http.MethodPost, endpoint, map[string][]string{"books": bookIDs}, nil); err != nil {
		return err
	}

	log.Debug("Batch updated collection", map[string]interface{}{
		"collection": collectionID, "action": action, "count": len(bookIDs),
	})
	return nil
}

// GetCollections fetches all collections from Audiobookshelf.
func (c *Client) GetCollections(ctx context.Context) ([]Collection, error) {
	const endpoint = "/collections"
	log := c.logger.With(map[string]interface{}{"endpoint": endpoint})

	var result struct {
		Collections []Collection `json:"collections"`
	}
	if err := c.doCollectionRequest(ctx, http.MethodGet, endpoint, nil, &result); err != nil {
		return nil, err
	}
	if result.Collections == nil {
		return nil, fmt.Errorf("malformed collections response: missing collections array")
	}

	log.Debug("Fetched collections", map[string]interface{}{"count": len(result.Collections)})
	return result.Collections, nil
}

// GetCollection fetches a single collection with its books by ID.
func (c *Client) GetCollection(ctx context.Context, collectionID string) (*Collection, error) {
	if collectionID == "" {
		return nil, fmt.Errorf("collection ID is required")
	}
	endpoint := "/collections/" + url.PathEscape(collectionID)
	log := c.logger.With(map[string]interface{}{"endpoint": endpoint})

	var collection Collection
	if err := c.doCollectionRequest(ctx, http.MethodGet, endpoint, nil, &collection); err != nil {
		return nil, err
	}
	if collection.ID == "" {
		return nil, fmt.Errorf("collection %q returned without an ID", collectionID)
	}
	if collection.Books == nil {
		return nil, fmt.Errorf("malformed collection response: missing books array")
	}

	log.Debug("Fetched collection", map[string]interface{}{"id": collection.ID, "books": len(collection.Books)})
	return &collection, nil
}

// CreateCollection creates a new manual collection in the given library,
// optionally seeded with the given book IDs in order.
func (c *Client) CreateCollection(ctx context.Context, libraryID, name string, bookIDs []string) (*Collection, error) {
	const endpoint = "/collections"
	log := c.logger.With(map[string]interface{}{"endpoint": endpoint})

	if bookIDs == nil {
		bookIDs = []string{}
	}
	request := map[string]interface{}{"libraryId": libraryID, "name": name, "books": bookIDs}

	var collection Collection
	if err := c.doCollectionRequest(ctx, http.MethodPost, endpoint, request, &collection); err != nil {
		return nil, err
	}

	log.Debug("Created collection", map[string]interface{}{"id": collection.ID, "name": name})
	return &collection, nil
}

// BatchAddToCollection adds books to a collection.
func (c *Client) BatchAddToCollection(ctx context.Context, collectionID string, bookIDs []string) error {
	return c.batchCollectionBooks(ctx, collectionID, "add", bookIDs)
}

// BatchRemoveFromCollection removes books from a collection.
func (c *Client) BatchRemoveFromCollection(ctx context.Context, collectionID string, bookIDs []string) error {
	return c.batchCollectionBooks(ctx, collectionID, "remove", bookIDs)
}

// ReorderCollection replaces the full member list with the given IDs in order.
func (c *Client) ReorderCollection(ctx context.Context, collectionID string, bookIDs []string) error {
	if collectionID == "" {
		return fmt.Errorf("collection ID is required")
	}
	endpoint := "/collections/" + url.PathEscape(collectionID)
	log := c.logger.With(map[string]interface{}{"endpoint": endpoint})

	request := map[string][]string{"books": bookIDs}
	if err := c.doCollectionRequest(ctx, http.MethodPatch, endpoint, request, nil); err != nil {
		return err
	}

	log.Debug("Reordered collection", map[string]interface{}{"collection": collectionID, "count": len(bookIDs)})
	return nil
}

// GetLibraryItemsPaged fetches one page of library items with expanded
// metadata. It is the read-only catalog path: progress is not requested.
// A short or empty page is returned as-is; callers must compare the declared
// total rather than treating it as the end of the library.
func (c *Client) GetLibraryItemsPaged(ctx context.Context, libraryID string, limit, page int) (*LibraryItemsResponse, error) {
	if libraryID == "" {
		return nil, fmt.Errorf("library ID is required")
	}
	endpoint := fmt.Sprintf("/libraries/%s/items?minified=0&limit=%d&page=%d",
		url.PathEscape(libraryID), limit, page)
	log := c.logger.With(map[string]interface{}{"endpoint": endpoint})

	var result LibraryItemsResponse
	if err := c.doCollectionRequest(ctx, http.MethodGet, endpoint, nil, &result); err != nil {
		return nil, err
	}

	// A missing/null results array is malformed; an empty array is a legitimate
	// empty page that callers must compare against Total.
	if result.Results == nil {
		return nil, fmt.Errorf("malformed library items response: missing results array")
	}
	if result.Total < 0 {
		return nil, fmt.Errorf("invalid total %d in library items response", result.Total)
	}
	if int(result.Page) != page {
		return nil, fmt.Errorf("page mismatch: requested %d, got %d", page, int(result.Page))
	}

	log.Debug("Fetched paged library items", map[string]interface{}{
		"library": libraryID, "count": len(result.Results), "total": result.Total, "page": page,
	})
	return &result, nil
}

// listeningSessionsResponse is the paginated envelope of
// GET /api/me/listening-sessions. Sessions are sorted newest first and the
// endpoint serves them in pages of itemsPerPage. Captured against
// Audiobookshelf 2.37.1: page is zero-based, echoes the requested page, and
// since is ignored.
type listeningSessionsResponse struct {
	Sessions     []models.AudiobookshelfListeningSession `json:"sessions"`
	Total        flexibleInt                             `json:"total"`
	NumPages     flexibleInt                             `json:"numPages"`
	Page         flexibleInt                             `json:"page"`
	ItemsPerPage flexibleInt                             `json:"itemsPerPage"`
}

// maxListeningSessionPages bounds pagination so a server that keeps
// reporting pages cannot loop the client forever.
const maxListeningSessionPages = 100

// listeningSessionItemsPerPage is the page size requested for listening
// sessions. Audiobookshelf defaults to 10.
const listeningSessionItemsPerPage = 50

// listeningSessionFutureTolerance is the skew allowed on a session
// UpdatedAt before it is rejected as future evidence. Audiobookshelf
// timestamps come from client devices, so a small clock skew is expected.
const listeningSessionFutureTolerance = time.Minute

// GetListeningSessions fetches recent listening sessions from Audiobookshelf
// and returns the sessions themselves. The endpoint returns a paginated
// envelope with sessions sorted newest first; pages are followed until the
// last one is reached. Older Audiobookshelf versions return a bare array,
// which is accepted as a single page.
//
// The endpoint ignores the since parameter, so sessions are filtered
// client-side: a session is kept when UpdatedAt is at or after since and
// not more than one minute in the future. Paging stops once a page is
// wholly older than the cutoff.
func (c *Client) GetListeningSessions(ctx context.Context, since time.Time) ([]models.AudiobookshelfListeningSession, error) {
	const endpoint = "/me/listening-sessions"
	log := c.logger.With(map[string]interface{}{
		"endpoint": endpoint,
		"since":    since,
	})

	sinceMillis := since.UnixMilli()
	futureCutoffMillis := time.Now().Add(listeningSessionFutureTolerance).UnixMilli()

	var sessions []models.AudiobookshelfListeningSession
	for page := 0; ; page++ {
		if page >= maxListeningSessionPages {
			return nil, fmt.Errorf("listening sessions exceeded %d pages", maxListeningSessionPages)
		}

		// The endpoint documents itemsPerPage and page as its query
		// parameters. The since filter is not supported by the server,
		// so the parameter is kept for compatibility with the previous
		// request shape and filtering happens client-side.
		endpointWithParams := fmt.Sprintf("%s?since=%d&itemsPerPage=%d&page=%d",
			endpoint, since.Unix()*1000, listeningSessionItemsPerPage, page)

		var raw json.RawMessage
		if err := c.doCollectionRequest(ctx, http.MethodGet, endpointWithParams, nil, &raw); err != nil {
			log.Error("Failed to fetch listening sessions", map[string]interface{}{
				"page":  page,
				"error": err.Error(),
			})
			return nil, err
		}

		var envelope listeningSessionsResponse
		if err := json.Unmarshal(raw, &envelope); err != nil {
			// Older Audiobookshelf versions return a bare array of
			// sessions instead of the paginated envelope. Accept both
			// shapes so the client works against either server.
			var legacy []models.AudiobookshelfListeningSession
			if legacyErr := json.Unmarshal(raw, &legacy); legacyErr != nil {
				return nil, fmt.Errorf("failed to decode listening sessions: neither the paginated envelope nor a bare array: %w", err)
			}
			for _, session := range legacy {
				if listeningSessionInRange(session, sinceMillis, futureCutoffMillis) {
					sessions = append(sessions, session)
				}
			}
			break
		}

		// A missing or null sessions field is malformed; an explicitly
		// empty array is a legitimate empty page.
		if envelope.Sessions == nil {
			return nil, fmt.Errorf("malformed listening sessions response: missing sessions array")
		}

		// Validate the echoed page number before any cutoff or
		// last-page stop, so a malformed or mismatched page cannot
		// terminate pagination as success.
		if int(envelope.Page) != page {
			return nil, fmt.Errorf("page mismatch: requested %d, got %d", page, int(envelope.Page))
		}

		log.Debug("Fetched listening sessions page", map[string]interface{}{
			"page": page, "count": len(envelope.Sessions),
			"total": int(envelope.Total), "itemsPerPage": int(envelope.ItemsPerPage),
		})

		// Sessions arrive newest first. Keep the ones in range and stop
		// once a page is wholly older than the cutoff.
		pageHasRecent := false
		for _, session := range envelope.Sessions {
			if session.UpdatedAt >= sinceMillis {
				pageHasRecent = true
			}
			if listeningSessionInRange(session, sinceMillis, futureCutoffMillis) {
				sessions = append(sessions, session)
			}
		}
		if !pageHasRecent {
			break
		}

		if int(envelope.NumPages) == 0 || page+1 >= int(envelope.NumPages) {
			break
		}
	}

	log.Debug("Successfully fetched listening sessions", map[string]interface{}{
		"count": len(sessions),
	})

	return sessions, nil
}

// listeningSessionInRange reports whether a session belongs to the recent
// window: UpdatedAt at or after sinceMillis and not more than a minute in
// the future. Audiobookshelf sends timestamps in Unix milliseconds.
func listeningSessionInRange(session models.AudiobookshelfListeningSession, sinceMillis, futureCutoffMillis int64) bool {
	return session.UpdatedAt >= sinceMillis && session.UpdatedAt <= futureCutoffMillis
}
