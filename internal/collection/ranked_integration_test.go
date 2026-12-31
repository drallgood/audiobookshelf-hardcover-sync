package collection

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/audiobookshelf"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

// rankedMutation records one mutating Audiobookshelf request served by the
// fixture. Cloud-side reads are not recorded.
type rankedMutation struct {
	Kind         string // create, add, remove, patch
	CollectionID string
	LibraryID    string
	Name         string
	Books        []string
}

// rankedFixture is a mutable HTTP boundary for the ranked-list lifecycle:
// Audiobookshelf collections, catalogs, and libraries plus the owner-scoped
// Hardcover queries used by collection.Service.
type rankedFixture struct {
	t *testing.T

	server *httptest.Server

	absClient *audiobookshelf.Client
	hcClient  *hardcover.Client

	mu          sync.Mutex
	userID      int
	libraries   []audiobookshelf.AudiobookshelfLibrary
	catalog     map[string][]models.AudiobookshelfBook
	collections map[string]*audiobookshelf.Collection
	nextID      int
	lists       map[int]hardcover.ListInfo
	listBooks   map[int][]hardcover.ListBook
	userBooks   []hardcover.UserBookRow
	mutations   []rankedMutation
	onListBooks func(listID int)

	listBooksQuery    string
	listBooksRequests int
	unhandledQueries  []string

	destinationURL string
	dataDir        string
}

func newRankedFixture(t *testing.T) *rankedFixture {
	t.Helper()

	f := &rankedFixture{
		t:           t,
		userID:      42,
		libraries:   []audiobookshelf.AudiobookshelfLibrary{{ID: "lib-1", Name: "Audiobooks"}},
		catalog:     make(map[string][]models.AudiobookshelfBook),
		collections: make(map[string]*audiobookshelf.Collection),
		lists:       make(map[int]hardcover.ListInfo),
		listBooks:   make(map[int][]hardcover.ListBook),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/", f.handleABS)
	mux.HandleFunc("/", f.handleHardcover)

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)

	absClient, err := audiobookshelf.NewClientWithNetworkTrust(f.server.URL, "token", "allow_private")
	if err != nil {
		t.Fatalf("create ABS client: %v", err)
	}
	f.absClient = absClient

	hcCfg := hardcover.DefaultClientConfig()
	hcCfg.BaseURL = f.server.URL + "/graphql"
	// Keep fixture requests fast; production pacing is exercised elsewhere.
	hcCfg.RateLimit = time.Microsecond
	hcCfg.MaxRetries = 1
	hcCfg.RetryDelay = time.Millisecond
	f.hcClient = hardcover.NewClientWithConfig(hcCfg, "token", testLogger())

	// Ownership claims key on the configured destination URL and resolve their
	// registry under DataDir, so every fixture config carries both.
	f.setFixtureDestination(f.server.URL, t.TempDir())

	return f
}

func (f *rankedFixture) setFixtureDestination(url, dataDir string) {
	f.destinationURL = url
	f.dataDir = dataDir
}

func (f *rankedFixture) newService(cfg *config.Config) (*Service, *state.State) {
	cfg.Audiobookshelf.URL = f.destinationURL
	cfg.Paths.DataDir = f.dataDir
	st := state.NewState()
	svc := NewService(f.absClient, f.hcClient, cfg, Options{ProfileID: "test"}, testLogger())
	svc.RebindState(st)
	return svc, st
}

func (f *rankedFixture) addLibrary(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.libraries = append(f.libraries, audiobookshelf.AudiobookshelfLibrary{ID: id, Name: name})
}

func (f *rankedFixture) addItem(item models.AudiobookshelfBook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.catalog[item.LibraryID] = append(f.catalog[item.LibraryID], item)
}

func (f *rankedFixture) setUserBooks(rows ...hardcover.UserBookRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userBooks = rows
}

func (f *rankedFixture) setList(list hardcover.ListInfo, rows ...hardcover.ListBook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists[list.ID] = list
	f.listBooks[list.ID] = rows
}

func (f *rankedFixture) replaceListBooks(listID int, rows ...hardcover.ListBook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listBooks[listID] = rows
}

func (f *rankedFixture) removeList(listID int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.lists, listID)
	delete(f.listBooks, listID)
}

func (f *rankedFixture) seedCollection(id, name, libraryID string, books ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	col := &audiobookshelf.Collection{ID: id, Name: name, LibraryID: libraryID}
	for _, bookID := range books {
		col.Books = append(col.Books, audiobookshelf.CollectionBook{ID: bookID})
	}
	f.collections[id] = col
}

func (f *rankedFixture) setCollectionBooks(name string, books ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, col := range f.collections {
		if col.Name != name {
			continue
		}
		col.Books = make([]audiobookshelf.CollectionBook, 0, len(books))
		for _, bookID := range books {
			col.Books = append(col.Books, audiobookshelf.CollectionBook{ID: bookID})
		}
		return
	}
}

func (f *rankedFixture) collectionID(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, col := range f.collections {
		if col.Name == name {
			return id
		}
	}
	return ""
}

func (f *rankedFixture) collectionBooks(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, col := range f.collections {
		if col.Name == name {
			return rankedBookIDs(col.Books)
		}
	}
	return nil
}

func (f *rankedFixture) mutationSnapshot() []rankedMutation {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]rankedMutation, len(f.mutations))
	for i, m := range f.mutations {
		out[i] = m
		out[i].Books = append([]string(nil), m.Books...)
	}
	return out
}

func (f *rankedFixture) resetMutations() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations = nil
}

func (f *rankedFixture) listQuerySnapshot() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listBooksQuery, f.listBooksRequests
}

func (f *rankedFixture) unhandledQuerySnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.unhandledQueries...)
}

func (f *rankedFixture) setOnListBooks(hook func(listID int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onListBooks = hook
}

func (f *rankedFixture) handleABS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path

	switch {
	case r.Method == http.MethodGet && path == "/api/libraries":
		f.mu.Lock()
		libraries := append([]audiobookshelf.AudiobookshelfLibrary(nil), f.libraries...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"libraries": libraries})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/libraries/") && strings.HasSuffix(path, "/items"):
		libraryID := strings.TrimSuffix(strings.TrimPrefix(path, "/api/libraries/"), "/items")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		f.mu.Lock()
		items := append([]models.AudiobookshelfBook{}, f.catalog[libraryID]...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"results": items,
			"total":   len(items),
			"limit":   250,
			"page":    page,
		})
	case path == "/api/collections":
		switch r.Method {
		case http.MethodGet:
			f.mu.Lock()
			collections := make([]audiobookshelf.Collection, 0, len(f.collections))
			for _, col := range f.collections {
				collections = append(collections, *col)
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"collections": collections})
		case http.MethodPost:
			var req struct {
				LibraryID string   `json:"libraryId"`
				Name      string   `json:"name"`
				Books     []string `json:"books"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.nextID++
			id := fmt.Sprintf("ranked-col-%d", f.nextID)
			col := &audiobookshelf.Collection{ID: id, Name: req.Name, LibraryID: req.LibraryID}
			for _, bookID := range req.Books {
				col.Books = append(col.Books, audiobookshelf.CollectionBook{ID: bookID})
			}
			f.collections[id] = col
			f.mutations = append(f.mutations, rankedMutation{Kind: "create", CollectionID: id, LibraryID: req.LibraryID, Name: req.Name, Books: append([]string(nil), req.Books...)})
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(col)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	case strings.HasPrefix(path, "/api/collections/"):
		rest := strings.TrimPrefix(path, "/api/collections/")
		parts := strings.Split(rest, "/")
		id := parts[0]
		switch {
		case r.Method == http.MethodGet && len(parts) == 1:
			f.mu.Lock()
			col, ok := f.collections[id]
			f.mu.Unlock()
			if !ok {
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(col)
		case r.Method == http.MethodPatch && len(parts) == 1:
			var req struct {
				Books []string `json:"books"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			col, ok := f.collections[id]
			if !ok {
				f.mu.Unlock()
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
				return
			}
			col.Books = make([]audiobookshelf.CollectionBook, 0, len(req.Books))
			for _, bookID := range req.Books {
				col.Books = append(col.Books, audiobookshelf.CollectionBook{ID: bookID})
			}
			f.mutations = append(f.mutations, rankedMutation{Kind: "patch", CollectionID: id, Books: append([]string(nil), req.Books...)})
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(col)
		case r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "batch" && parts[2] == "add":
			var req struct {
				Books []string `json:"books"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			col, ok := f.collections[id]
			if !ok {
				f.mu.Unlock()
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
				return
			}
			for _, bookID := range req.Books {
				col.Books = append(col.Books, audiobookshelf.CollectionBook{ID: bookID})
			}
			f.mutations = append(f.mutations, rankedMutation{Kind: "add", CollectionID: id, Books: append([]string(nil), req.Books...)})
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "batch" && parts[2] == "remove":
			var req struct {
				Books []string `json:"books"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			removeSet := make(map[string]bool, len(req.Books))
			for _, bookID := range req.Books {
				removeSet[bookID] = true
			}
			f.mu.Lock()
			col, ok := f.collections[id]
			if !ok {
				f.mu.Unlock()
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
				return
			}
			kept := make([]audiobookshelf.CollectionBook, 0, len(col.Books))
			for _, book := range col.Books {
				if !removeSet[book.ID] {
					kept = append(kept, book)
				}
			}
			col.Books = kept
			f.mutations = append(f.mutations, rankedMutation{Kind: "remove", CollectionID: id, Books: append([]string(nil), req.Books...)})
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, "unsupported collection request", http.StatusNotFound)
		}
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *rankedFixture) handleHardcover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Query     string                 `json:"query"`
		Variables map[string]interface{} `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch {
	case strings.Contains(req.Query, "GetCurrentUser"):
		f.mu.Lock()
		userID := f.userID
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"me": []map[string]interface{}{{"id": userID}}},
		})
	case strings.Contains(req.Query, "GetUserBooks"):
		f.mu.Lock()
		rows := append([]hardcover.UserBookRow{}, f.userBooks...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"user_books": rows},
		})
	case strings.Contains(req.Query, "ListOwnedByUser"):
		listID := rankedVariableListID(req.Variables)
		f.mu.Lock()
		_, owned := f.lists[listID]
		f.mu.Unlock()
		lists := make([]hardcover.ListInfo, 0, 1)
		if owned {
			lists = append(lists, hardcover.ListInfo{ID: listID})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"lists": lists},
		})
	case strings.Contains(req.Query, "GetListBooks"):
		listID := rankedVariableListID(req.Variables)
		f.mu.Lock()
		f.listBooksQuery = req.Query
		f.listBooksRequests++
		hook := f.onListBooks
		f.mu.Unlock()
		if hook != nil {
			hook(listID)
		}
		f.mu.Lock()
		rows := append([]hardcover.ListBook{}, f.listBooks[listID]...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"list_books": rows},
		})

	default:
		f.mu.Lock()
		f.unhandledQueries = append(f.unhandledQueries, req.Query)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{}})
	}
}

func rankedVariableListID(variables map[string]interface{}) int {
	raw, ok := variables["list"]
	if !ok {
		return 0
	}
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

func rankedItem(id, asin string) models.AudiobookshelfBook {
	return rankedItemIn("lib-1", id, asin)
}

func rankedItemIn(libraryID, id, asin string) models.AudiobookshelfBook {
	var item models.AudiobookshelfBook
	item.ID = id
	item.LibraryID = libraryID
	item.MediaType = "book"
	item.Media.NumTracks = 1
	item.Media.Metadata.Title = "Title " + id
	item.Media.Metadata.AuthorName = "Author"
	item.Media.Metadata.ASIN = asin
	return item
}

func rankedEdition(asin string) *hardcover.UserBookEdition {
	return &hardcover.UserBookEdition{ASIN: asin, ReadingFormatID: 2}
}

func rankedUserBook(id, bookID int, dateAdded, asin string) hardcover.UserBookRow {
	return hardcover.UserBookRow{
		ID:        id,
		BookID:    bookID,
		StatusID:  1,
		DateAdded: dateAdded,
		Edition:   rankedEdition(asin),
		Book: &hardcover.UserBookBook{
			Title: "Title " + asin,
			Contributions: []hardcover.UserBookContribution{
				{Contribution: "author", Author: hardcover.UserBookAuthor{Name: "Author"}},
			},
		},
	}
}

func rankedListBook(id, listID, bookID, position int, asin string) hardcover.ListBook {
	pos := position
	return hardcover.ListBook{
		ID:        id,
		ListID:    listID,
		BookID:    bookID,
		Position:  &pos,
		DateAdded: "2024-01-01",
		Edition:   rankedEdition(asin),
		Book: &hardcover.UserBookBook{
			Title: "Title " + asin,
			Contributions: []hardcover.UserBookContribution{
				{Contribution: "author", Author: hardcover.UserBookAuthor{Name: "Author"}},
			},
		},
	}
}

func rankedNamedItem(id, asin, isbn, title, author string) models.AudiobookshelfBook {
	item := rankedItem(id, asin)
	item.Media.Metadata.ISBN = isbn
	item.Media.Metadata.Title = title
	item.Media.Metadata.AuthorName = author
	return item
}

func rankedAudioEdition(asin, isbn10, isbn13 string) hardcover.UserBookEdition {
	return hardcover.UserBookEdition{
		ASIN:            asin,
		ISBN10:          isbn10,
		ISBN13:          isbn13,
		ReadingFormatID: 2,
	}
}

func rankedUnselectedListBook(id, listID, bookID, position int, title string, editions ...hardcover.UserBookEdition) hardcover.ListBook {
	pos := position
	return hardcover.ListBook{
		ID:        id,
		ListID:    listID,
		BookID:    bookID,
		Position:  &pos,
		DateAdded: "2024-01-01",
		Book: &hardcover.UserBookBook{
			Title: title,
			Contributions: []hardcover.UserBookContribution{
				{Contribution: "author", Author: hardcover.UserBookAuthor{Name: "Author"}},
			},
			Editions: editions,
		},
	}
}

func rankedBookIDs(books []audiobookshelf.CollectionBook) []string {
	ids := make([]string, 0, len(books))
	for _, book := range books {
		ids = append(ids, book.ID)
	}
	return ids
}

func rankedConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.NewestFirst = false
	cfg.Sync.Collections.Targets = []config.CollectionTarget{
		{LibraryName: "Audiobooks", CollectionName: "Want to Read"},
	}
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}
	return cfg
}

func rankedTargetResult(t *testing.T, result *SyncResult, key string) TargetResult {
	t.Helper()
	if result == nil {
		t.Fatal("expected non-nil sync result")
	}
	for _, target := range result.Targets {
		if target.TargetKey == key {
			return target
		}
	}
	t.Fatalf("target %q not found in results: %+v", key, result.Targets)
	return TargetResult{}
}

func rankedAssertOrder(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: expected %v, got %v", label, want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: expected %v, got %v", label, want, got)
		}
	}
}

func rankedAssertSameSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: expected set %v, got %v", label, want, got)
	}
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		seen[id] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("%s: expected set %v, got %v", label, want, got)
		}
	}
}

func rankedAssertNoMembershipPlan(t *testing.T, label string, result *SyncResult) {
	t.Helper()
	if result == nil {
		t.Fatalf("%s: expected non-nil sync result", label)
	}
	for _, target := range result.Targets {
		if len(target.Added) != 0 {
			t.Errorf("%s: %s reported additions %v", label, target.TargetKey, target.Added)
		}
		if len(target.Removed) != 0 {
			t.Errorf("%s: %s reported removals %v", label, target.TargetKey, target.Removed)
		}
		if target.Error != "" {
			t.Errorf("%s: %s reported error: %s", label, target.TargetKey, target.Error)
		}
	}
}

func rankedFindMutation(mutations []rankedMutation, kind, collectionID string) (rankedMutation, bool) {
	for _, m := range mutations {
		if m.Kind == kind && m.CollectionID == collectionID {
			return m, true
		}
	}
	return rankedMutation{}, false
}

// TestRankedListHTTPFixture_PositionRankedLifecycle drives the full
// custom-list lifecycle through Service.Sync: initial creation ranked by
// list_books.position (including zero), order-only dry run with zero writes,
// order-only PATCH with unchanged membership, stale removal, and no-op reruns.
// The same saved edition appears in Want to Read and the list.
func TestRankedListHTTPFixture_PositionRankedLifecycle(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedItem("item-a", "A1"))
	f.addItem(rankedItem("item-b", "A2"))
	f.addItem(rankedItem("item-c", "A3"))
	f.setUserBooks(rankedUserBook(1, 100, "2024-01-01", "A1"))
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Favorites", Ranked: true},
		rankedListBook(11, 7, 101, 5, "A2"), // item-b
		rankedListBook(12, 7, 102, 0, "A3"), // item-c, zero position sorts first
		rankedListBook(13, 7, 100, 1, "A1"), // item-a, shared with Want to Read
	)

	cfg := rankedConfig()
	svc, _ := f.newService(cfg)
	ctx := context.Background()

	// Run 1: both collections are created. The custom-list collection must be
	// seeded in ascending position order, not Hardcover row-ID order.
	f.resetMutations()
	result, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("creation run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("creation run: unexpected result error: %s", result.Error)
	}

	rankedID := f.collectionID("Ranked Picks")
	if rankedID == "" {
		t.Fatal("creation run: Ranked Picks collection was not created")
	}
	rankedAssertOrder(t, "created Ranked Picks", f.collectionBooks("Ranked Picks"), []string{"item-c", "item-a", "item-b"})
	rankedAssertOrder(t, "created Want to Read", f.collectionBooks("Want to Read"), []string{"item-a"})

	createMutations := make([]rankedMutation, 0, 2)
	for _, m := range f.mutationSnapshot() {
		if m.Kind == "create" {
			createMutations = append(createMutations, m)
		}
	}
	if len(createMutations) != 2 {
		t.Fatalf("creation run: expected 2 create requests, got %+v", createMutations)
	}
	var rankedCreate *rankedMutation
	for i := range createMutations {
		if createMutations[i].Name == "Ranked Picks" {
			rankedCreate = &createMutations[i]
		}
	}
	if rankedCreate == nil {
		t.Fatalf("creation run: no create request for Ranked Picks: %+v", createMutations)
	}
	rankedAssertOrder(t, "Ranked Picks create body", rankedCreate.Books, []string{"item-c", "item-a", "item-b"})

	rankedResult := rankedTargetResult(t, result, "Audiobooks/Ranked Picks")
	rankedAssertSameSet(t, "Ranked Picks planned additions", rankedResult.Added, []string{"item-c", "item-a", "item-b"})
	if len(rankedResult.Removed) != 0 {
		t.Fatalf("creation run: unexpected removals %v", rankedResult.Removed)
	}
	// The same ABS item is a member of both sources' collections.
	if got := f.collectionBooks("Want to Read"); len(got) != 1 || got[0] != "item-a" {
		t.Fatalf("shared edition did not reach Want to Read: %v", got)
	}

	// Run 2: unchanged input must be a true no-op.
	f.resetMutations()
	noopResult, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("no-op run: unexpected error: %v", err)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("no-op run wrote to ABS: %+v", mutations)
	}
	rankedAssertNoMembershipPlan(t, "no-op run", noopResult)
	rankedAssertOrder(t, "after no-op", f.collectionBooks("Ranked Picks"), []string{"item-c", "item-a", "item-b"})

	// Run 3: positions change but membership does not. A dry run must plan the
	// resort without creating, adding, removing, or patching anything.
	f.replaceListBooks(7,
		rankedListBook(11, 7, 101, 0, "A2"), // item-b
		rankedListBook(12, 7, 102, 2, "A3"), // item-c
		rankedListBook(13, 7, 100, 1, "A1"), // item-a
	)
	cfg.Sync.DryRun = true
	f.resetMutations()
	dryResult, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("dry run: unexpected error: %v", err)
	}
	if dryResult.Error != "" {
		t.Fatalf("dry run: unexpected result error: %s", dryResult.Error)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("dry run wrote to ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "after dry run", f.collectionBooks("Ranked Picks"), []string{"item-c", "item-a", "item-b"})
	dryRanked := rankedTargetResult(t, dryResult, "Audiobooks/Ranked Picks")
	if !dryRanked.DryRun {
		t.Error("dry run: Ranked Picks result not marked dry_run")
	}
	if len(dryRanked.Added) != 0 || len(dryRanked.Removed) != 0 {
		t.Errorf("dry run: expected order-only plan, got added=%v removed=%v", dryRanked.Added, dryRanked.Removed)
	}
	rankedAssertOrder(t, "dry run planned order", dryRanked.OrderedIDs, []string{"item-b", "item-a", "item-c"})

	// Run 4: the same position-only change must apply exactly one ordered PATCH
	// and leave membership untouched.
	cfg.Sync.DryRun = false
	f.resetMutations()
	reorderResult, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("reorder run: unexpected error: %v", err)
	}
	if reorderResult.Error != "" {
		t.Fatalf("reorder run: unexpected result error: %s", reorderResult.Error)
	}
	mutations := f.mutationSnapshot()
	if len(mutations) != 1 {
		t.Fatalf("reorder run: expected exactly 1 mutation, got %+v", mutations)
	}
	if mutations[0].Kind != "patch" || mutations[0].CollectionID != rankedID {
		t.Fatalf("reorder run: expected PATCH on %s, got %+v", rankedID, mutations[0])
	}
	rankedAssertOrder(t, "reorder PATCH body", mutations[0].Books, []string{"item-b", "item-a", "item-c"})
	rankedAssertSameSet(t, "reorder membership", f.collectionBooks("Ranked Picks"), []string{"item-a", "item-b", "item-c"})
	rankedAssertOrder(t, "reordered Ranked Picks", f.collectionBooks("Ranked Picks"), []string{"item-b", "item-a", "item-c"})
	reorderRanked := rankedTargetResult(t, reorderResult, "Audiobooks/Ranked Picks")
	if len(reorderRanked.Added) != 0 || len(reorderRanked.Removed) != 0 {
		t.Errorf("reorder run: order-only update changed membership plan: added=%v removed=%v", reorderRanked.Added, reorderRanked.Removed)
	}
	rankedAssertOrder(t, "reported applied order", reorderRanked.OrderedIDs, []string{"item-b", "item-a", "item-c"})

	// Run 5: the applied order is stable.
	f.resetMutations()
	if _, err := svc.Sync(ctx); err != nil {
		t.Fatalf("post-reorder no-op: unexpected error: %v", err)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("post-reorder no-op wrote to ABS: %+v", mutations)
	}

	// Run 6: item-b leaves the list. Its verified binding authorizes removal;
	// the surviving members still follow ascending positions.
	f.replaceListBooks(7,
		rankedListBook(12, 7, 102, 0, "A3"), // item-c
		rankedListBook(13, 7, 100, 1, "A1"), // item-a
	)
	f.resetMutations()
	removeResult, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("removal run: unexpected error: %v", err)
	}
	if removeResult.Error != "" {
		t.Fatalf("removal run: unexpected result error: %s", removeResult.Error)
	}
	mutations = f.mutationSnapshot()
	if len(mutations) != 2 {
		t.Fatalf("removal run: expected remove and reorder only, got %+v", mutations)
	}
	removeMutation, ok := rankedFindMutation(mutations, "remove", rankedID)
	if !ok {
		t.Fatalf("removal run: expected batch remove, got %+v", mutations)
	}
	rankedAssertOrder(t, "removal body", removeMutation.Books, []string{"item-b"})
	patchAfterRemove, ok := rankedFindMutation(mutations, "patch", rankedID)
	if !ok {
		t.Fatalf("removal run: expected reorder after removal, got %+v", mutations)
	}
	rankedAssertOrder(t, "post-removal PATCH body", patchAfterRemove.Books, []string{"item-c", "item-a"})
	rankedAssertOrder(t, "after stale removal", f.collectionBooks("Ranked Picks"), []string{"item-c", "item-a"})
	removedRanked := rankedTargetResult(t, removeResult, "Audiobooks/Ranked Picks")
	if len(removedRanked.Removed) != 1 || removedRanked.Removed[0] != "item-b" {
		t.Fatalf("removal run: expected item-b removed, got %v", removedRanked.Removed)
	}
	if len(removedRanked.Added) != 0 {
		t.Fatalf("removal run: unexpected additions %v", removedRanked.Added)
	}

	// Run 7: final state converges to a no-op.
	f.resetMutations()
	if _, err := svc.Sync(ctx); err != nil {
		t.Fatalf("final no-op: unexpected error: %v", err)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("final no-op wrote to ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "final order", f.collectionBooks("Ranked Picks"), []string{"item-c", "item-a"})
}

// TestRankedListHTTPFixture_TwoLibraryRouting proves each source resolves and
// routes within its configured library: a Want to Read target in Audiobooks and
// a custom list in Second Library each receive only their own library's item.
func TestRankedListHTTPFixture_TwoLibraryRouting(t *testing.T) {
	f := newRankedFixture(t)
	f.addLibrary("lib-2", "Second Library")
	f.addItem(rankedItemIn("lib-1", "item-a", "A1"))
	f.addItem(rankedItemIn("lib-2", "item-e", "A2"))
	f.setUserBooks(rankedUserBook(1, 100, "2024-01-01", "A1"))
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Erotica", Ranked: true},
		rankedListBook(41, 7, 200, 0, "A2"), // item-e
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.NewestFirst = false
	cfg.Sync.Collections.Targets = []config.CollectionTarget{
		{LibraryName: "Audiobooks", CollectionName: "Want to Read"},
	}
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Second Library", CollectionName: "Ranked Picks"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("two-library run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("two-library run: unexpected result error: %s", result.Error)
	}

	rankedAssertOrder(t, "Audiobooks Want to Read", f.collectionBooks("Want to Read"), []string{"item-a"})
	rankedAssertOrder(t, "Second Library Ranked Picks", f.collectionBooks("Ranked Picks"), []string{"item-e"})

	for _, mutation := range f.mutationSnapshot() {
		if mutation.Kind != "create" {
			continue
		}
		switch mutation.Name {
		case "Want to Read":
			if mutation.LibraryID != "lib-1" {
				t.Errorf("Want to Read created in %q, want lib-1", mutation.LibraryID)
			}
			rankedAssertOrder(t, "Want to Read create body", mutation.Books, []string{"item-a"})
		case "Ranked Picks":
			if mutation.LibraryID != "lib-2" {
				t.Errorf("Ranked Picks created in %q, want lib-2", mutation.LibraryID)
			}
			rankedAssertOrder(t, "Ranked Picks create body", mutation.Books, []string{"item-e"})
		}
	}
	if got := f.collectionBooks("Want to Read"); len(got) != 1 || got[0] == "item-e" {
		t.Errorf("cross-library item routed into Want to Read: %v", got)
	}
	if got := f.collectionBooks("Ranked Picks"); len(got) != 1 || got[0] == "item-a" {
		t.Errorf("cross-library item routed into Ranked Picks: %v", got)
	}
}

// TestRankedListHTTPFixture_InaccessibleListCannotRemove proves an unauthorized
// or unknown list aborts before any ABS mutation. A successful first run
// establishes verified bindings; making the list inaccessible must not treat
// the failed read as an empty list and remove those members.
func TestRankedListHTTPFixture_InaccessibleListCannotRemove(t *testing.T) {
	f := newRankedFixture(t)
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))
	f.addItem(rankedItem("item-a", "A1"))
	f.addItem(rankedItem("item-b", "A2"))
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Favorites", Ranked: true},
		rankedListBook(31, 7, 100, 1, "A1"), // item-a
		rankedListBook(32, 7, 101, 0, "A2"), // item-b
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}

	svc, _ := f.newService(cfg)
	ctx := context.Background()

	// Establish the collection and verified bindings through the real pipeline.
	if result, err := svc.Sync(ctx); err != nil {
		t.Fatalf("baseline run: unexpected error: %v", err)
	} else if result.Error != "" {
		t.Fatalf("baseline run: unexpected result error: %s", result.Error)
	}
	rankedAssertOrder(t, "baseline order", f.collectionBooks("Ranked Picks"), []string{"item-b", "item-a"})

	// The list is no longer owned/visible. Its owner-scoped fetch must fail
	// closed instead of planning removals for every bound member.
	f.removeList(7)
	f.resetMutations()
	result, err := svc.Sync(ctx)
	if err == nil {
		t.Fatal("expected an error for an inaccessible list")
	}
	if result == nil {
		t.Fatal("expected non-nil sync result")
	}
	if result.Error == "" {
		t.Fatal("expected result error for an inaccessible list")
	}
	if !strings.Contains(result.Error, "not owned") {
		t.Fatalf("expected ownership failure in error, got %q", result.Error)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("inaccessible list mutated ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "inaccessible list membership", f.collectionBooks("Ranked Picks"), []string{"item-b", "item-a"})
}

// TestRankedListHTTPFixture_SameLengthMembershipDriftAborts changes the target
// collection to a different same-length membership after the list rows are
// fetched. The planned addition must not be applied, and no binding for the
// unapplied plan may be persisted.
func TestRankedListHTTPFixture_SameLengthMembershipDriftAborts(t *testing.T) {
	f := newRankedFixture(t)
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))
	f.addItem(rankedItem("item-a", "A1"))
	f.addItem(rankedItem("item-b", "A2"))
	f.addItem(rankedItem("item-c", "A3"))
	f.addItem(rankedItem("item-d", "A4"))
	f.seedCollection("col-rank", "Ranked Picks", "lib-1", "item-a", "item-b")
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Favorites", Ranked: true},
		rankedListBook(21, 7, 100, 0, "A1"), // item-a, existing member
		rankedListBook(22, 7, 102, 1, "A3"), // item-c, planned addition
	)

	var driftOnce sync.Once
	f.setOnListBooks(func(listID int) {
		if listID != 7 {
			return
		}
		driftOnce.Do(func() {
			// Simulate an external editor replacing item-b with item-d while
			// keeping the member count identical.
			f.setCollectionBooks("Ranked Picks", "item-a", "item-d")
		})
	})

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}

	svc, st := f.newService(cfg)

	f.resetMutations()
	result, err := svc.Sync(context.Background())
	errorText := ""
	if err != nil {
		errorText += err.Error()
	}
	if result == nil {
		t.Fatal("expected non-nil sync result")
	}
	errorText += " " + result.Error
	if strings.TrimSpace(errorText) == "" {
		t.Fatal("expected drift to be reported")
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("membership drift still mutated ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "drifted membership", f.collectionBooks("Ranked Picks"), []string{"item-a", "item-d"})
	for key, bookID := range st.GetCollectionBindings() {
		if bookID == 102 {
			t.Errorf("unapplied addition persisted binding %q for item-c", key)
		}
	}
}

// TestRankedListHTTPFixture_UnselectedEditionsResolveRealRecordings covers a
// custom-list row with no explicit edition. The work's audio editions carry the
// only exact evidence: an Audible ASIN whose local item has no ISBN, a numeric
// ISBN-10 stored in the local ASIN field, and an owner hint that does not
// resolve and therefore must not gate the match.
func TestRankedListHTTPFixture_UnselectedEditionsResolveRealRecordings(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-hunger", "B07HHH7L77", "", "The Hunger Games", "Suzanne Collins"))
	f.addItem(rankedNamedItem("item-catching", "1338589016", "", "Catching Fire", "Suzanne Collins"))
	f.addItem(rankedNamedItem("item-mockingjay", "1338589040", "", "Mockingjay", "Suzanne Collins"))

	// The owner selected an edition that does not match anything local. The
	// fallback may use it as a hint but cannot require it to resolve.
	f.setUserBooks(hardcover.UserBookRow{
		ID:        1,
		BookID:    88639,
		StatusID:  2,
		DateAdded: "2024-01-01",
		Edition:   &hardcover.UserBookEdition{ASIN: "B0OWNERMISS", ReadingFormatID: 2},
		Book:      &hardcover.UserBookBook{Title: "The Hunger Games"},
	})
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Reading Queue", Ranked: true},
		rankedUnselectedListBook(11, 7, 463683, 2, "Mockingjay",
			rankedAudioEdition("B07T43YYRY", "1338589040", "9781338589047"),
		),
		rankedUnselectedListBook(12, 7, 88639, 0, "The Hunger Games",
			rankedAudioEdition("B07HHH7L77", "1338334905", "9781338334906"),
			rankedAudioEdition("B07HHGVJC6", "", ""),
		),
		rankedUnselectedListBook(13, 7, 175780, 1, "Catching Fire",
			rankedAudioEdition("1338589016", "", ""),
		),
	)

	cfg := rankedConfig()
	cfg.Sync.Collections.Targets = nil
	svc, _ := f.newService(cfg)

	// The list query must carry bounded, format-filtered, deterministic edition
	// evidence inside the existing list_books request.
	query, requests := f.listQuerySnapshot()
	if query != "" {
		t.Fatal("unexpected list query before sync")
	}
	if requests != 0 {
		t.Fatalf("expected no list query before sync, got %d", requests)
	}

	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("unselected fallback run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("unselected fallback run: unexpected result error: %s", result.Error)
	}
	rankedAssertOrder(t, "fallback position order", f.collectionBooks("Ranked Picks"),
		[]string{"item-hunger", "item-catching", "item-mockingjay"})

	query, requests = f.listQuerySnapshot()
	if requests == 0 || query == "" {
		t.Fatal("expected the list query to be served")
	}
	for _, fragment := range []string{
		"editions(",
		"reading_format_id: {_in: [2, 3]}",
		"order_by: {id: asc}",
		"limit: 101",
	} {
		if !strings.Contains(query, fragment) {
			t.Errorf("list query missing %q", fragment)
		}
	}
	if unhandled := f.unhandledQuerySnapshot(); len(unhandled) != 0 {
		t.Fatalf("unselected fallback issued per-book Hardcover queries: %v", unhandled)
	}

	// Existing position ordering and idempotence are preserved after the
	// fallback path fills the collection.
	f.resetMutations()
	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatalf("fallback no-op run: unexpected error: %v", err)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("fallback no-op run wrote to ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "fallback order after no-op", f.collectionBooks("Ranked Picks"),
		[]string{"item-hunger", "item-catching", "item-mockingjay"})
}

// TestRankedListHTTPFixture_CompetingRecordingsWithheld proves exact edition
// identifiers that name different local audiobooks are ambiguity, not a match,
// and cannot be rescued by an older binding or title/author similarity.
func TestRankedListHTTPFixture_CompetingRecordingsWithheld(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-a", "B00COMPA", "", "Competing Recording A", "Someone"))
	f.addItem(rankedNamedItem("item-b", "B00COMPB", "", "Competing Recording B", "Someone"))
	f.seedCollection("col-rank", "Ranked Picks", "lib-1", "item-existing")
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Ranked Picks", Ranked: true},
		rankedUnselectedListBook(11, 7, 700, 0, "Competing Work",
			rankedAudioEdition("B00COMPA", "", ""),
			rankedAudioEdition("B00COMPB", "", ""),
		),
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("competing recordings run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("competing recordings run: unexpected result error: %s", result.Error)
	}
	target := rankedTargetResult(t, result, "Audiobooks/Ranked Picks")
	if len(target.Added) != 0 {
		t.Fatalf("competing recordings were added: %v", target.Added)
	}
	if len(target.Removed) != 0 {
		t.Fatalf("competing recordings caused removals: %v", target.Removed)
	}
	if len(target.Ambiguous) != 1 {
		t.Fatalf("expected one ambiguity entry, got %+v", target.Ambiguous)
	}
	rankedAssertSameSet(t, "competing local recordings", target.Ambiguous[0].ABSItemIDs,
		[]string{"item-a", "item-b"})
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("competing recordings mutated ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "competing recordings withheld", f.collectionBooks("Ranked Picks"),
		[]string{"item-existing"})
}

// TestRankedListHTTPFixture_ExplicitEditionMismatchWithheld proves an explicit
// list edition stays on the strict match path. Even when the work's audio
// editions and title/author would resolve, an explicit edition that names a
// non-local recording is withheld instead of falling through.
func TestRankedListHTTPFixture_ExplicitEditionMismatchWithheld(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-local", "B00LOCAL", "", "Same Title", "Author"))
	f.seedCollection("col-rank", "Ranked Picks", "lib-1", "item-existing")
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))

	explicit := rankedListBook(11, 7, 700, 0, "B00MISMATCH")
	explicit.Book.Title = "Same Title"
	explicit.Book.Editions = []hardcover.UserBookEdition{
		rankedAudioEdition("B00LOCAL", "", ""),
	}
	f.setList(hardcover.ListInfo{ID: 7, Name: "Ranked Picks", Ranked: true}, explicit)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("explicit mismatch run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("explicit mismatch run: unexpected result error: %s", result.Error)
	}
	target := rankedTargetResult(t, result, "Audiobooks/Ranked Picks")
	if len(target.Added) != 0 {
		t.Fatalf("explicit mismatch fell through to additions: %v", target.Added)
	}
	if target.Unmatched != 1 {
		t.Fatalf("expected the explicit mismatch to be unmatched, got %+v", target)
	}
	if len(target.UnmatchedEntries) != 1 {
		t.Fatalf("expected the report to name the unmatched row, got %+v", target.UnmatchedEntries)
	}
	if entry := target.UnmatchedEntries[0]; entry.HardcoverBookID != "700" || entry.HardcoverTitle != "Same Title" || entry.Reason == "" {
		t.Fatalf("unmatched entry missing book or reason: %+v", entry)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("explicit mismatch mutated ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "explicit mismatch withheld", f.collectionBooks("Ranked Picks"),
		[]string{"item-existing"})
}

// TestRankedListHTTPFixture_WantToReadEditionWithMissingIdentifierResolves
// covers the reported Want to Read gap: a selected audiobook edition that
// carries both an ISBN-10 and an ISBN-13 against a library item that stores
// only one ISBN form must still resolve through the identifiers that do match.
func TestRankedListHTTPFixture_WantToReadEditionWithMissingIdentifierResolves(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-hunger", "B07HHH7L77", "9781338334906", "The Hunger Games", "Suzanne Collins"))
	f.setUserBooks(hardcover.UserBookRow{
		ID:        1,
		BookID:    88639,
		StatusID:  1,
		DateAdded: "2024-01-01",
		Edition: &hardcover.UserBookEdition{
			ASIN:            "B07HHH7L77",
			ISBN10:          "1338334905",
			ISBN13:          "9781338334906",
			ReadingFormatID: 2,
		},
		Book: &hardcover.UserBookBook{Title: "The Hunger Games"},
	})

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = []config.CollectionTarget{
		{LibraryName: "Audiobooks", CollectionName: "Want to Read"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("both-ISBN want-to-read run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("both-ISBN want-to-read run: unexpected result error: %s", result.Error)
	}
	target := rankedTargetResult(t, result, "Audiobooks/Want to Read")
	if target.Unmatched != 0 {
		t.Fatalf("both-ISBN want-to-read row was unmatched: %+v", target.UnmatchedEntries)
	}
	rankedAssertOrder(t, "both-ISBN want-to-read", f.collectionBooks("Want to Read"), []string{"item-hunger"})
}

// TestRankedListHTTPFixture_UnselectedFallbackKeepsPositionOrder mixes the
// explicit-edition path and the unselected fallback path in one ranked list and
// proves both still order by list_books.position.
func TestRankedListHTTPFixture_UnselectedFallbackKeepsPositionOrder(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-a", "B00EXPLICITA", "", "Explicit A", "Author"))
	f.addItem(rankedNamedItem("item-b", "B00FALLBACKB", "", "Fallback B", "Author"))
	f.addItem(rankedNamedItem("item-c", "B00EXPLICITC", "", "Explicit C", "Author"))
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Mixed Picks", Ranked: true},
		rankedUnselectedListBook(11, 7, 102, 1, "Fallback B",
			rankedAudioEdition("B00FALLBACKB", "", ""),
		),
		rankedListBook(12, 7, 103, 0, "B00EXPLICITC"),
		rankedListBook(13, 7, 101, 2, "B00EXPLICITA"),
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Mixed Picks"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("mixed order run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("mixed order run: unexpected result error: %s", result.Error)
	}
	rankedAssertOrder(t, "mixed position order", f.collectionBooks("Mixed Picks"),
		[]string{"item-c", "item-b", "item-a"})
	create, ok := rankedFindMutation(f.mutationSnapshot(), "create", f.collectionID("Mixed Picks"))
	if !ok {
		t.Fatalf("expected a create request, got %+v", f.mutationSnapshot())
	}
	rankedAssertOrder(t, "mixed create order", create.Books,
		[]string{"item-c", "item-b", "item-a"})

	f.resetMutations()
	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatalf("mixed order no-op: unexpected error: %v", err)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("mixed order no-op wrote to ABS: %+v", mutations)
	}
}

// TestRankedListHTTPFixture_CappedEditionEvidenceWithheld proves a capped
// edition projection is not treated as exhaustive: a match visible inside the
// bound is withheld rather than assumed to be the work's only recording.
func TestRankedListHTTPFixture_CappedEditionEvidenceWithheld(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-cap", "B00CAPMATCH", "", "Capped Local", "Author"))
	f.seedCollection("col-rank", "Ranked Picks", "lib-1", "item-existing")
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))

	editions := make([]hardcover.UserBookEdition, 0, 101)
	editions = append(editions, rankedAudioEdition("B00CAPMATCH", "", ""))
	for i := 1; i < 101; i++ {
		editions = append(editions, rankedAudioEdition(fmt.Sprintf("B00CAP%03d", i), "", ""))
	}
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Ranked Picks", Ranked: true},
		rankedUnselectedListBook(11, 7, 700, 0, "Capped Work", editions...),
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("capped evidence run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("capped evidence run: unexpected result error: %s", result.Error)
	}
	target := rankedTargetResult(t, result, "Audiobooks/Ranked Picks")
	if len(target.Added) != 0 {
		t.Fatalf("capped edition evidence was treated as complete: %v", target.Added)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("capped evidence mutated ABS: %+v", mutations)
	}
	rankedAssertOrder(t, "capped evidence withheld", f.collectionBooks("Ranked Picks"),
		[]string{"item-existing"})
}

// TestRankedListHTTPFixture_OwnerEditionHintResolves proves an unselected list
// row can still use the owner's audiobook edition as exact evidence when the
// work projection has no usable editions.
func TestRankedListHTTPFixture_OwnerEditionHintResolves(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedNamedItem("item-hint", "B00OWNERMATCH", "", "Hint Work", "Author"))
	f.setUserBooks(hardcover.UserBookRow{
		ID:        1,
		BookID:    700,
		StatusID:  2,
		DateAdded: "2024-01-01",
		Edition:   &hardcover.UserBookEdition{ASIN: "B00OWNERMATCH", ReadingFormatID: 2},
		Book:      &hardcover.UserBookBook{Title: "Hint Work"},
	})
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Ranked Picks", Ranked: true},
		rankedUnselectedListBook(11, 7, 700, 0, "Hint Work"),
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Ranked Picks"},
	}

	svc, _ := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("owner hint run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("owner hint run: unexpected result error: %s", result.Error)
	}
	rankedAssertOrder(t, "owner hint match", f.collectionBooks("Ranked Picks"),
		[]string{"item-hint"})
}

// TestRankedListHTTPFixture_CrossTargetExactAmbiguityWithheld proves exact
// ambiguity is work-scoped across a source's configured targets. Two exact
// local recordings in one library must withhold a unique exact match in another
// library, and an unbound member must not be adopted as a binding for the
// ambiguous work.
func TestRankedListHTTPFixture_CrossTargetExactAmbiguityWithheld(t *testing.T) {
	f := newRankedFixture(t)
	f.addLibrary("lib-2", "Second Library")
	f.addItem(rankedNamedItem("item-a1", "B00CROSSA1", "", "Cross Target Work", "Author"))
	f.addItem(rankedNamedItem("item-a2", "B00CROSSA2", "", "Cross Target Work", "Author"))
	itemB := rankedNamedItem("item-b1", "B00CROSSB", "", "Cross Target Work", "Author")
	itemB.LibraryID = "lib-2"
	f.addItem(itemB)

	// The second library already contains its unique recording as an unbound
	// member, which the old adoption pass would have bound to the work.
	f.seedCollection("col-b", "Cross B", "lib-2", "item-b1")
	f.setUserBooks(rankedUserBook(1, 900, "2024-01-01", "unrelated-edition"))
	f.setList(
		hardcover.ListInfo{ID: 7, Name: "Cross Target", Ranked: true},
		rankedUnselectedListBook(11, 7, 700, 0, "Cross Target Work",
			rankedAudioEdition("B00CROSSA1", "", ""),
			rankedAudioEdition("B00CROSSA2", "", ""),
			rankedAudioEdition("B00CROSSB", "", ""),
		),
	)

	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = nil
	cfg.Sync.Collections.ListSources = []config.CollectionListSource{
		{ListID: 7, LibraryName: "Audiobooks", CollectionName: "Cross A"},
		{ListID: 7, LibraryName: "Second Library", CollectionName: "Cross B"},
	}

	svc, st := f.newService(cfg)
	f.resetMutations()
	result, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("cross-target ambiguity run: unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("cross-target ambiguity run: unexpected result error: %s", result.Error)
	}

	for _, key := range []string{"Audiobooks/Cross A", "Second Library/Cross B"} {
		target := rankedTargetResult(t, result, key)
		if len(target.Added) != 0 {
			t.Errorf("%s selected a recording despite cross-target ambiguity: %v", key, target.Added)
		}
		if len(target.Ambiguous) != 1 {
			t.Errorf("%s: expected one ambiguity entry, got %+v", key, target.Ambiguous)
			continue
		}
		rankedAssertSameSet(t, key+" ambiguity", target.Ambiguous[0].ABSItemIDs,
			[]string{"item-a1", "item-a2"})
	}

	if collectionID := f.collectionID("Cross A"); collectionID != "" {
		t.Errorf("ambiguous work created collection %q", collectionID)
	}
	rankedAssertOrder(t, "cross-target existing member", f.collectionBooks("Cross B"),
		[]string{"item-b1"})
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("cross-target ambiguity mutated ABS: %+v", mutations)
	}
	for key, bookID := range st.GetCollectionBindings() {
		if bookID == 700 {
			t.Errorf("ambiguous work adopted a durable binding %q", key)
		}
	}
}
