package hardcover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testGraphQLRequest struct {
	Query     string                 `json:"query"`
	Variables map[string]interface{} `json:"variables"`
}

func decodeTestGraphQLRequest(t *testing.T, r *http.Request) testGraphQLRequest {
	t.Helper()
	var request testGraphQLRequest
	require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
	return request
}

func writeGraphQLData(t *testing.T, w http.ResponseWriter, data map[string]interface{}) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(w).Encode(map[string]interface{}{"data": data}))
}

func TestCurrentUserAccessorsShareQuery(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := decodeTestGraphQLRequest(t, r)
		mu.Lock()
		queries = append(queries, request.Query)
		mu.Unlock()
		writeGraphQLData(t, w, map[string]interface{}{
			"me": []map[string]interface{}{{"id": 7}},
		})
	}))
	defer server.Close()
	client := CreateTestClient(server)
	ctx := context.Background()

	userID, err := client.GetCurrentUser(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, userID)

	userID, err = client.GetCurrentUserID(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, userID)

	userID, err = client.GetCurrentUserID(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, userID)

	userID, err = client.GetCurrentUser(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, userID)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, queries, 3, "cached accessor must not re-fetch")
	for _, query := range queries {
		assert.Equal(t, currentUserQuery, query)
	}
}

func TestCurrentUserAccessorsRejectMalformedData(t *testing.T) {
	tests := []struct {
		name string
		data map[string]interface{}
	}{
		{name: "missing me", data: map[string]interface{}{}},
		{name: "empty me", data: map[string]interface{}{"me": []interface{}{}}},
		{name: "zero id", data: map[string]interface{}{"me": []map[string]interface{}{{"id": 0}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeGraphQLData(t, w, tt.data)
			}))
			defer server.Close()
			client := CreateTestClient(server)

			_, err := client.GetCurrentUser(context.Background())
			require.Error(t, err)
			_, err = client.GetCurrentUserID(context.Background())
			require.Error(t, err)
		})
	}
}

func TestGetUserBooksKeysetPaging(t *testing.T) {
	var mu sync.Mutex
	var afters []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := decodeTestGraphQLRequest(t, r)
		require.Contains(t, request.Query, "GetUserBooks")
		assert.Contains(t, request.Query, fmt.Sprintf("limit: %d", keysetPageSize))

		after := int(request.Variables["after"].(float64))
		mu.Lock()
		afters = append(afters, after)
		mu.Unlock()

		var rows []map[string]interface{}
		switch after {
		case 0:
			for id := 1; id <= 100; id++ {
				rows = append(rows, map[string]interface{}{"id": id, "book_id": id + 1000, "status_id": 1})
			}
		case 100:
			for id := 101; id <= 103; id++ {
				rows = append(rows, map[string]interface{}{"id": id, "book_id": id + 1000, "status_id": 1})
			}
		default:
			t.Errorf("unexpected after cursor %d", after)
			http.Error(w, "unexpected cursor", http.StatusInternalServerError)
			return
		}
		writeGraphQLData(t, w, map[string]interface{}{"user_books": rows})
	}))
	defer server.Close()

	rows, err := CreateTestClient(server).GetUserBooks(context.Background(), 7)
	require.NoError(t, err)
	require.Len(t, rows, 103)
	assert.Equal(t, 1, rows[0].ID)
	assert.Equal(t, 103, rows[len(rows)-1].ID)
	assert.Equal(t, []int{0, 100}, afters)
}

func TestGetUserBooksArrayShape(t *testing.T) {
	t.Run("empty first page is an empty owner dataset", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeGraphQLData(t, w, map[string]interface{}{"user_books": []interface{}{}})
		}))
		defer server.Close()

		rows, err := CreateTestClient(server).GetUserBooks(context.Background(), 7)
		require.NoError(t, err)
		require.Empty(t, rows)
	})

	t.Run("missing array is malformed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeGraphQLData(t, w, map[string]interface{}{})
		}))
		defer server.Close()

		_, err := CreateTestClient(server).GetUserBooks(context.Background(), 7)
		require.ErrorContains(t, err, "missing user_books array")
	})
}

func TestGetListBooksUsesScopedOwnership(t *testing.T) {
	t.Run("owned list pages rows", func(t *testing.T) {
		var mu sync.Mutex
		var ownershipQueries, listQueries int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request := decodeTestGraphQLRequest(t, r)
			switch {
			case containsAll(request.Query, "ListOwnedByUser", "id: {_eq: $list}", "limit: 1"):
				mu.Lock()
				ownershipQueries++
				mu.Unlock()
				writeGraphQLData(t, w, map[string]interface{}{
					"lists": []map[string]interface{}{{"id": 5}},
				})
			case containsAll(request.Query, "GetListBooks", fmt.Sprintf("limit: %d", keysetPageSize)):
				mu.Lock()
				listQueries++
				mu.Unlock()
				writeGraphQLData(t, w, map[string]interface{}{
					"list_books": []map[string]interface{}{
						{"id": 11, "book_id": 100, "list_id": 5, "position": 0},
						{"id": 12, "book_id": 101, "list_id": 5, "position": 1},
					},
				})
			default:
				t.Errorf("unexpected query: %s", request.Query)
				http.Error(w, "unexpected query", http.StatusInternalServerError)
			}
		}))
		defer server.Close()

		rows, err := CreateTestClient(server).GetListBooks(context.Background(), 7, 5)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		assert.Equal(t, 1, ownershipQueries)
		assert.Equal(t, 1, listQueries)
	})

	t.Run("not owned list makes no list query", func(t *testing.T) {
		var mu sync.Mutex
		var listQueries int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request := decodeTestGraphQLRequest(t, r)
			if containsAll(request.Query, "ListOwnedByUser") {
				writeGraphQLData(t, w, map[string]interface{}{
					"lists": []interface{}{},
				})
				return
			}
			mu.Lock()
			listQueries++
			mu.Unlock()
			t.Errorf("unexpected query: %s", request.Query)
			http.Error(w, "unexpected query", http.StatusInternalServerError)
		}))
		defer server.Close()

		_, err := CreateTestClient(server).GetListBooks(context.Background(), 7, 5)
		require.ErrorContains(t, err, "not owned")
		mu.Lock()
		defer mu.Unlock()
		assert.Zero(t, listQueries)
	})

	t.Run("empty list is legitimate", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request := decodeTestGraphQLRequest(t, r)
			if containsAll(request.Query, "ListOwnedByUser") {
				writeGraphQLData(t, w, map[string]interface{}{"lists": []map[string]interface{}{{"id": 5}}})
				return
			}
			writeGraphQLData(t, w, map[string]interface{}{"list_books": []interface{}{}})
		}))
		defer server.Close()

		rows, err := CreateTestClient(server).GetListBooks(context.Background(), 7, 5)
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("missing list_books array is malformed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request := decodeTestGraphQLRequest(t, r)
			if containsAll(request.Query, "ListOwnedByUser") {
				writeGraphQLData(t, w, map[string]interface{}{"lists": []map[string]interface{}{{"id": 5}}})
				return
			}
			writeGraphQLData(t, w, map[string]interface{}{})
		}))
		defer server.Close()

		_, err := CreateTestClient(server).GetListBooks(context.Background(), 7, 5)
		require.ErrorContains(t, err, "missing list_books array")
	})

	t.Run("missing ownership array is malformed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeGraphQLData(t, w, map[string]interface{}{})
		}))
		defer server.Close()

		_, err := CreateTestClient(server).GetListBooks(context.Background(), 7, 5)
		require.ErrorContains(t, err, "missing lists array")
	})
}

func containsAll(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}
