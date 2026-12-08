package audiobookshelf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestClient(t testing.TB, baseURL, token string) *Client {
	t.Helper()
	client, err := NewClientWithNetworkTrust(baseURL, token, NetworkTrustAllowPrivate)
	require.NoError(t, err)
	return client
}

func TestGetLibraries(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       []AudiobookshelfLibrary
		wantErr    bool
	}{
		{
			name:       "successful response",
			statusCode: http.StatusOK,
			body:       `{"libraries":[{"id":"1","name":"Library 1"},{"id":"2","name":"Library 2"}]}`,
			want: []AudiobookshelfLibrary{
				{ID: "1", Name: "Library 1"},
				{ID: "2", Name: "Library 2"},
			},
		},
		{
			name:       "server error",
			statusCode: http.StatusInternalServerError,
			body:       `{}`,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/libraries", r.URL.Path)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			client := newTestClient(t, server.URL, "test-token")
			libraries, err := client.GetLibraries(context.Background())

			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, libraries)
		})
	}
}

func TestGetLibraryItems(t *testing.T) {
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/libraries/1/items", r.URL.Path)
		assert.Equal(t, "progress", r.URL.Query().Get("include"))
		assert.Equal(t, "0", r.URL.Query().Get("minified"))
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"id":"book1","media":{"metadata":{"title":"Test Book","authorName":"Test Author"}}}],"total":1}`))
	}))
	defer server.Close()

	items, err := newTestClient(t, server.URL, "test-token").GetLibraryItems(context.Background(), "1")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "book1", items[0].ID)
	assert.Equal(t, "Test Book", items[0].Media.Metadata.Title)
	assert.Equal(t, "Test Author", items[0].Media.Metadata.AuthorName)
}

func TestGetLibraryItemByIDExpandedMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/items/li_123", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("expanded"))
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"li_123",
			"libraryId":"lib_1",
			"mediaType":"book",
			"media":{
				"metadata":{
					"title":"A Book",
					"subtitle":"An Expanded Record",
					"authorName":"Ada Author",
					"narratorName":"Nora Narrator",
					"publishedDate":"2024-02-03",
					"publishedYear":"2024",
					"asin":"B012345678",
					"isbn":"9781234567890",
					"language":"eng"
				},
				"duration":0,
				"audioFiles":[{"exclude":false}],
				"ebookFile":{},
				"ebookFormat":"EPUB"
			}
		}`))
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, "test-token")
	item, err := client.GetLibraryItemByID(context.Background(), "li_123")
	require.NoError(t, err)
	require.NotNil(t, item)
	assert.Equal(t, "li_123", item.ID)
	assert.Equal(t, "A Book", item.Media.Metadata.Title)
	assert.Equal(t, "An Expanded Record", item.Media.Metadata.Subtitle)
	assert.Equal(t, "Ada Author", item.Media.Metadata.AuthorName)
	assert.Equal(t, "Nora Narrator", item.Media.Metadata.NarratorName)
	assert.Equal(t, "2024-02-03", item.Media.Metadata.PublishedDate)
	assert.Equal(t, "2024", item.Media.Metadata.PublishedYear)
	assert.Equal(t, "B012345678", item.Media.Metadata.ASIN)
	assert.Equal(t, "9781234567890", item.Media.Metadata.ISBN)
	assert.Equal(t, "eng", item.Media.Metadata.Language)
	assert.False(t, item.IsEbook(), "expanded audio files should identify audiobook media")

	ebookJSON := `{"id":"li_ebook","mediaType":"book","media":{"metadata":{"title":"An Ebook"},"ebookFile":{},"ebookFormat":"EPUB"}}`
	ebookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ebookJSON))
	}))
	defer ebookServer.Close()
	ebook, err := newTestClient(t, ebookServer.URL, "test-token").GetLibraryItemByID(context.Background(), "li_ebook")
	require.NoError(t, err)
	assert.True(t, ebook.IsEbook(), "expanded ebook file metadata should identify ebook-only media")
}

func TestGetLibraryItemByIDErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		itemID  string
		wantErr string
	}{
		{
			name:    "not found",
			status:  http.StatusNotFound,
			body:    `{}`,
			itemID:  "li_missing",
			wantErr: "status 404",
		},
		{
			name:    "malformed response",
			status:  http.StatusOK,
			body:    `{"id":`,
			itemID:  "li_123",
			wantErr: "failed to decode",
		},
		{
			name:    "response item differs from requested ID",
			status:  http.StatusOK,
			body:    `{"id":"li_other"}`,
			itemID:  "li_123",
			wantErr: "when \"li_123\" was requested",
		},
		{
			name:    "response has no item ID",
			status:  http.StatusOK,
			body:    `{"mediaType":"book"}`,
			itemID:  "li_123",
			wantErr: "without an ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			item, err := newTestClient(t, server.URL, "test-token").GetLibraryItemByID(context.Background(), tt.itemID)
			require.Nil(t, item)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}

	t.Run("empty item ID", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			requests.Add(1)
		}))
		defer server.Close()

		item, err := newTestClient(t, server.URL, "test-token").GetLibraryItemByID(context.Background(), " \t ")
		require.Nil(t, item)
		require.Error(t, err)
		assert.Zero(t, requests.Load(), "blank item IDs must be rejected before an HTTP request")
	})
}

func TestGetLibraryItemByIDCancellation(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newTestClient(t, server.URL, "test-token")
	done := make(chan error, 1)
	go func() {
		_, err := client.GetLibraryItemByID(ctx, "li_123")
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the Audiobookshelf server")
	}
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
		require.True(t, errors.Is(err, context.Canceled), "expected wrapped cancellation error, got %v", err)
	case <-time.After(time.Second):
		t.Fatal("request did not return after its context was canceled")
	}
}

func TestGetUserProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/me", r.URL.Path)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"user1","username":"testuser","mediaProgress":[{"id":"progress1","libraryItemId":"item1","userId":"user1","isFinished":false,"progress":0.5,"currentTime":1800,"duration":3600,"startedAt":1699996400,"lastUpdate":1700000000,"timeListening":1800}],"listeningSessions":[{"id":"session1","userId":"user1","libraryItemId":"item1","mediaType":"book","mediaMetadata":{"title":"Test Book","author":"Test Author"},"duration":3600,"currentTime":1800,"progress":0.5,"isFinished":false,"startedAt":1699996400,"updatedAt":1700000000}]}`))
	}))
	defer server.Close()

	progress, err := newTestClient(t, server.URL, "test-token").GetUserProgress(context.Background())
	require.NoError(t, err)
	require.NotNil(t, progress)
	assert.Equal(t, "user1", progress.ID)
	require.Len(t, progress.MediaProgress, 1)
	assert.Equal(t, "progress1", progress.MediaProgress[0].ID)
	assert.Equal(t, 0.5, progress.MediaProgress[0].Progress)
	require.Len(t, progress.ListeningSessions, 1)
	assert.Equal(t, "session1", progress.ListeningSessions[0].ID)
	assert.Equal(t, "Test Book", progress.ListeningSessions[0].MediaMetadata.Title)
}

// listeningSessionBody builds one session entry in the real Audiobookshelf
// shape. Timestamps are Unix milliseconds.
func listeningSessionBody(id, libraryItemID string, updatedAtMillis int64) string {
	return fmt.Sprintf(
		`{"id":%q,"userId":"user1","libraryItemId":%q,"mediaType":"book",`+
			`"mediaMetadata":{"title":"Book %s","authorName":"Test Author"},`+
			`"duration":3600,"currentTime":1800,"timeListening":1800,`+
			`"startedAt":%d,"updatedAt":%d}`,
		id, libraryItemID, libraryItemID, updatedAtMillis-3600000, updatedAtMillis,
	)
}

func TestGetListeningSessions(t *testing.T) {
	// The real endpoint returns a paginated envelope with a sessions array
	// and pagination metadata. Sessions carry the full playback record:
	// id, user, library item, listening time, and timestamps.
	fixtureBody, err := os.ReadFile(filepath.Join("testdata", "listening_sessions.json"))
	require.NoError(t, err)

	tests := []struct {
		name    string
		body    string
		wantLen int
		wantErr bool
	}{
		{
			name:    "paginated envelope with sessions",
			body:    string(fixtureBody),
			wantLen: 2,
		},
		{
			name:    "empty sessions array is legitimate",
			body:    `{"total":0,"numPages":0,"page":0,"itemsPerPage":10,"sessions":[]}`,
			wantLen: 0,
		},
		{
			name:    "object without sessions envelope is malformed",
			body:    `{"error":"nope"}`,
			wantErr: true,
		},
		{
			name:    "missing sessions array with metadata is malformed",
			body:    `{"total":50,"numPages":2,"page":0,"itemsPerPage":50}`,
			wantErr: true,
		},
		{
			name:    "null sessions array is malformed",
			body:    `{"total":50,"numPages":2,"page":0,"itemsPerPage":50,"sessions":null}`,
			wantErr: true,
		},
		{
			name:    "mismatched echoed page number is rejected",
			body:    `{"total":50,"numPages":2,"page":1,"itemsPerPage":50,"sessions":[]}`,
			wantErr: true,
		},
		{
			name: "bare array is accepted for older servers",
			body: `[` + listeningSessionBody("session1", "book1", 1700000000000) + `]`,
			// The legacy shape is filtered the same way as the envelope.
			// The session is recent enough to pass the since cutoff.
			wantLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// since is far enough in the past that the fixture sessions
			// (updatedAt 1700000000000) are within range.
			since := time.Unix(1_699_999_000, 0)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/me/listening-sessions", r.URL.Path)
				assert.Equal(t, "1699999000000", r.URL.Query().Get("since"))
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			sessions, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, sessions, tt.wantLen)
		})
	}

	// Verify the fixture session record is preserved field by field, not
	// collapsed to a book.
	t.Run("fixture session fields are preserved", func(t *testing.T) {
		since := time.Unix(1_699_999_000, 0)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixtureBody)
		}))
		defer server.Close()

		sessions, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
		require.NoError(t, err)
		require.Len(t, sessions, 2)

		session := sessions[0]
		assert.Equal(t, "session1", session.ID)
		assert.Equal(t, "user1", session.UserID)
		assert.Equal(t, "book1", session.LibraryItemID)
		assert.Equal(t, "book", session.MediaType)
		assert.Equal(t, "Test Book", session.MediaMetadata.Title)
		assert.Equal(t, "Test Author", session.MediaMetadata.AuthorName)
		assert.Equal(t, 3600.0, session.Duration)
		assert.Equal(t, 1800.0, session.CurrentTime)
		assert.Equal(t, 1800.0, session.TimeListening)
		assert.Equal(t, int64(1699996400000), session.StartedAt)
		assert.Equal(t, int64(1700000000000), session.UpdatedAt)

		// The second fixture session uses the authors array form.
		second := sessions[1]
		assert.Equal(t, "session2", second.ID)
		assert.Equal(t, "book2", second.LibraryItemID)
		assert.Equal(t, "Second Book", second.MediaMetadata.Title)
		require.Len(t, second.MediaMetadata.Authors, 1)
		assert.Equal(t, "Another Author", second.MediaMetadata.Authors[0].Name)
	})
}

func TestGetListeningSessionsPaginates(t *testing.T) {
	// Sessions arrive newest first. The client follows pages until the
	// last one, preserving order.
	var pages int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		assert.Equal(t, "/api/me/listening-sessions", r.URL.Path)
		assert.Equal(t, "50", r.URL.Query().Get("itemsPerPage"))
		w.Header().Set("Content-Type", "application/json")

		switch pages {
		case 1:
			assert.Equal(t, "0", r.URL.Query().Get("page"))
			_, _ = w.Write([]byte(`{"total":2,"numPages":2,"page":0,"itemsPerPage":1,` +
				`"sessions":[` + listeningSessionBody("s1", "book1", 1700000002000) + `]}`))
		case 2:
			assert.Equal(t, "1", r.URL.Query().Get("page"))
			_, _ = w.Write([]byte(`{"total":2,"numPages":2,"page":1,"itemsPerPage":1,` +
				`"sessions":[` + listeningSessionBody("s2", "book2", 1700000001000) + `]}`))
		default:
			t.Fatalf("unexpected extra page request %d", pages)
		}
	}))
	defer server.Close()

	since := time.Unix(1_699_999_000, 0)
	sessions, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
	require.NoError(t, err)
	require.Len(t, sessions, 2)
	assert.Equal(t, "s1", sessions[0].ID)
	assert.Equal(t, "Book book1", sessions[0].MediaMetadata.Title)
	assert.Equal(t, "s2", sessions[1].ID)
	assert.Equal(t, "Book book2", sessions[1].MediaMetadata.Title)
	assert.Equal(t, 2, pages)
}

func TestGetListeningSessionsFiltersSince(t *testing.T) {
	// The server ignores since and returns newest-first pages. The client
	// filters by UpdatedAt and stops once a page is wholly older.
	since := time.Unix(1_700_000_000, 0) // 1700000000000 ms
	var pages int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		w.Header().Set("Content-Type", "application/json")

		switch pages {
		case 1:
			// Newest session is in range; the second is older than since.
			_, _ = w.Write([]byte(`{"total":4,"numPages":2,"page":0,"itemsPerPage":2,` +
				`"sessions":[` +
				listeningSessionBody("fresh", "book1", 1700000005000) + `,` +
				listeningSessionBody("stale", "book2", 1699999999000) + `]}`))
		case 2:
			// Wholly older than the cutoff: paging must stop here.
			_, _ = w.Write([]byte(`{"total":4,"numPages":2,"page":1,"itemsPerPage":2,` +
				`"sessions":[` +
				listeningSessionBody("older", "book3", 1699999998000) + `,` +
				listeningSessionBody("oldest", "book4", 1699999997000) + `]}`))
		default:
			t.Fatalf("unexpected extra page request %d", pages)
		}
	}))
	defer server.Close()

	sessions, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, "fresh", sessions[0].ID)
	assert.Equal(t, int64(1700000005000), sessions[0].UpdatedAt)
	// Page 1 held one in-range session, so the client fetched page 2. Page
	// 2 was wholly older than the cutoff, so paging stopped there.
	assert.Equal(t, 2, pages)
}

func TestGetListeningSessionsStopsAtOldPage(t *testing.T) {
	// A wholly old page stops pagination even when it advertises more
	// pages. The third page must never be requested, proving the cutoff
	// stop rather than a last-page stop.
	since := time.Unix(1_700_000_000, 0) // 1700000000000 ms
	var pages int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		w.Header().Set("Content-Type", "application/json")

		switch pages {
		case 1:
			assert.Equal(t, "0", r.URL.Query().Get("page"))
			_, _ = w.Write([]byte(`{"total":6,"numPages":3,"page":0,"itemsPerPage":2,` +
				`"sessions":[` +
				listeningSessionBody("fresh", "book1", 1700000005000) + `,` +
				listeningSessionBody("stale", "book2", 1699999999000) + `]}`))
		case 2:
			assert.Equal(t, "1", r.URL.Query().Get("page"))
			// Wholly older than the cutoff, but numPages says a third
			// page exists. Paging must stop here.
			_, _ = w.Write([]byte(`{"total":6,"numPages":3,"page":1,"itemsPerPage":2,` +
				`"sessions":[` +
				listeningSessionBody("older", "book3", 1699999998000) + `,` +
				listeningSessionBody("oldest", "book4", 1699999997000) + `]}`))
		default:
			t.Fatalf("third page must never be requested, got page %d", pages)
		}
	}))
	defer server.Close()

	sessions, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, "fresh", sessions[0].ID)
	assert.Equal(t, 2, pages)
}

func TestGetListeningSessionsPageCap(t *testing.T) {
	// A server that keeps claiming more pages cannot loop the client
	// forever. The cap bounds the work and returns an error.
	var pages int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		w.Header().Set("Content-Type", "application/json")
		// Echo the requested page so the page-mismatch check does not
		// fire first. Always in range, always claiming more pages. Only
		// the cap can end this.
		requestedPage := r.URL.Query().Get("page")
		_, _ = w.Write([]byte(`{"total":1000000,"numPages":1000000,"page":` + requestedPage + `,"itemsPerPage":1,` +
			`"sessions":[` + listeningSessionBody("s", "book1", time.Now().UnixMilli()) + `]}`))
	}))
	defer server.Close()

	since := time.Unix(1_699_999_000, 0)
	_, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded")
	assert.Equal(t, maxListeningSessionPages, pages)
}

func TestGetListeningSessionsBoundaryTimestamps(t *testing.T) {
	// A session exactly at since is kept. A session one minute in the
	// future is kept; one beyond that is rejected as future evidence.
	now := time.Now()
	since := now.Add(-time.Hour)

	tests := []struct {
		name        string
		updatedAt   time.Time
		wantPresent bool
	}{
		{
			name:        "session at the since cutoff is kept",
			updatedAt:   since,
			wantPresent: true,
		},
		{
			name:        "session one minute in the future is kept",
			updatedAt:   now.Add(time.Minute),
			wantPresent: true,
		},
		{
			name:        "session beyond the future tolerance is rejected",
			updatedAt:   now.Add(2 * time.Minute),
			wantPresent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"total":1,"numPages":1,"page":0,"itemsPerPage":10,` +
					`"sessions":[` + listeningSessionBody("s1", "book1", tt.updatedAt.UnixMilli()) + `]}`))
			}))
			defer server.Close()

			sessions, err := newTestClient(t, server.URL, "test-token").GetListeningSessions(context.Background(), since)
			require.NoError(t, err)
			if tt.wantPresent {
				require.Len(t, sessions, 1)
				assert.Equal(t, "s1", sessions[0].ID)
			} else {
				assert.Empty(t, sessions)
			}
		})
	}
}

func TestGetCollectionsArrayShape(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantLen     int
		wantMissing bool
	}{
		{
			name:    "empty array is legitimate",
			body:    `{"collections":[]}`,
			wantLen: 0,
		},
		{
			name:    "collection with empty books",
			body:    `{"collections":[{"id":"c1","name":"C","libraryId":"l1","books":[]}]}`,
			wantLen: 1,
		},
		{
			name:        "missing array is malformed",
			body:        `{}`,
			wantMissing: true,
		},
		{
			name:        "null array is malformed",
			body:        `{"collections":null}`,
			wantMissing: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/collections", r.URL.Path)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			collections, err := newTestClient(t, server.URL, "test-token").GetCollections(context.Background())
			if tt.wantMissing {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, collections)
			assert.Len(t, collections, tt.wantLen)
		})
	}
}

func TestGetCollectionArrayShape(t *testing.T) {
	t.Run("empty books array is legitimate", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/collections/c1", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","name":"C","libraryId":"l1","books":[]}`))
		}))
		defer server.Close()

		collection, err := newTestClient(t, server.URL, "test-token").GetCollection(context.Background(), "c1")
		require.NoError(t, err)
		require.NotNil(t, collection.Books)
		assert.Empty(t, collection.Books)
	})

	t.Run("missing books is malformed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","name":"C","libraryId":"l1"}`))
		}))
		defer server.Close()

		_, err := newTestClient(t, server.URL, "test-token").GetCollection(context.Background(), "c1")
		require.ErrorContains(t, err, "missing books array")
	})

	t.Run("empty ID is rejected before the request", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
		}))
		defer server.Close()

		_, err := newTestClient(t, server.URL, "test-token").GetCollection(context.Background(), "")
		require.Error(t, err)
		assert.Zero(t, requests.Load())
	})
}

func TestCollectionMutationsWire(t *testing.T) {
	tests := []struct {
		name       string
		call       func(*Client) error
		method     string
		path       string
		wantBooks  []string
		wantReturn string
	}{
		{
			name: "create",
			call: func(client *Client) error {
				created, err := client.CreateCollection(context.Background(), "lib1", "New", []string{"b1", "b2"})
				if err == nil {
					assert.Equal(t, "c-new", created.ID)
				}
				return err
			},
			method:    http.MethodPost,
			path:      "/api/collections",
			wantBooks: []string{"b1", "b2"},
		},
		{
			name: "batch add",
			call: func(client *Client) error {
				return client.BatchAddToCollection(context.Background(), "c1", []string{"b1"})
			},
			method:    http.MethodPost,
			path:      "/api/collections/c1/batch/add",
			wantBooks: []string{"b1"},
		},
		{
			name: "batch remove",
			call: func(client *Client) error {
				return client.BatchRemoveFromCollection(context.Background(), "c1", []string{"b2"})
			},
			method:    http.MethodPost,
			path:      "/api/collections/c1/batch/remove",
			wantBooks: []string{"b2"},
		},
		{
			name: "reorder",
			call: func(client *Client) error {
				return client.ReorderCollection(context.Background(), "c1", []string{"b2", "b1"})
			},
			method:    http.MethodPatch,
			path:      "/api/collections/c1",
			wantBooks: []string{"b2", "b1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.method, r.Method)
				assert.Equal(t, tt.path, r.URL.Path)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

				var request struct {
					LibraryID string   `json:"libraryId"`
					Name      string   `json:"name"`
					Books     []string `json:"books"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				assert.Equal(t, tt.wantBooks, request.Books)
				if tt.method == http.MethodPost && tt.path == "/api/collections" {
					assert.Equal(t, "lib1", request.LibraryID)
					assert.Equal(t, "New", request.Name)
				}

				w.Header().Set("Content-Type", "application/json")
				if tt.path == "/api/collections" {
					_, _ = w.Write([]byte(`{"id":"c-new","name":"New","libraryId":"lib1","books":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()

			require.NoError(t, tt.call(newTestClient(t, server.URL, "test-token")))
		})
	}

	t.Run("empty collection IDs are rejected before the request", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
		}))
		defer server.Close()
		client := newTestClient(t, server.URL, "test-token")

		require.Error(t, client.BatchAddToCollection(context.Background(), "", []string{"b1"}))
		require.Error(t, client.BatchRemoveFromCollection(context.Background(), "", []string{"b1"}))
		require.Error(t, client.ReorderCollection(context.Background(), "", []string{"b1"}))
		assert.Zero(t, requests.Load())
	})
}

func TestGetLibraryItemsPagedArrayShape(t *testing.T) {
	t.Run("successful page", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/libraries/lib1/items", r.URL.Path)
			assert.Equal(t, "0", r.URL.Query().Get("minified"))
			assert.Equal(t, "250", r.URL.Query().Get("limit"))
			assert.Equal(t, "0", r.URL.Query().Get("page"))
			assert.Empty(t, r.URL.Query().Get("include"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"id":"b1"}],"total":1,"limit":250,"page":0}`))
		}))
		defer server.Close()

		response, err := newTestClient(t, server.URL, "test-token").GetLibraryItemsPaged(context.Background(), "lib1", 250, 0)
		require.NoError(t, err)
		require.Len(t, response.Results, 1)
		assert.Equal(t, "b1", response.Results[0].ID)
		assert.Equal(t, 1, response.Total)
	})

	t.Run("quoted pagination values", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"id":"b1"}],"total":1,"limit":"250","page":"0"}`))
		}))
		defer server.Close()

		response, err := newTestClient(t, server.URL, "test-token").GetLibraryItemsPaged(context.Background(), "lib1", 250, 0)
		require.NoError(t, err)
		require.Len(t, response.Results, 1)
		assert.Equal(t, 1, response.Total)
	})

	t.Run("empty page before declared total is not treated as absence", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[],"total":10,"limit":250,"page":0}`))
		}))
		defer server.Close()

		response, err := newTestClient(t, server.URL, "test-token").GetLibraryItemsPaged(context.Background(), "lib1", 250, 0)
		require.NoError(t, err)
		require.NotNil(t, response.Results)
		assert.Empty(t, response.Results)
		assert.Equal(t, 10, response.Total)
	})

	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "missing results", body: `{"total":10,"limit":250,"page":0}`},
		{name: "null results", body: `{"results":null,"total":10,"limit":250,"page":0}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			_, err := newTestClient(t, server.URL, "test-token").GetLibraryItemsPaged(context.Background(), "lib1", 250, 0)
			require.ErrorContains(t, err, "missing results array")
		})
	}

	t.Run("page mismatch is rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[],"total":1,"limit":250,"page":3}`))
		}))
		defer server.Close()

		_, err := newTestClient(t, server.URL, "test-token").GetLibraryItemsPaged(context.Background(), "lib1", 250, 0)
		require.ErrorContains(t, err, "page mismatch")
	})
}
