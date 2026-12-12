package hardcover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hasura/go-graphql-client"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/cache"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/isbn"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/util"
)

// Context key type for values this package passes on the context.
type ctxKey string

const ctxKeyAudnexRegion ctxKey = "hardcover_audnex_region"
const ctxKeyMinimumMutationBudget ctxKey = "hardcover_minimum_mutation_budget"

// ErrMutationInsufficientBudget indicates an opted-in mutation was stopped
// before any HTTP attempt because too little request time remained or admission
// was canceled while waiting.
var ErrMutationInsufficientBudget = errors.New("insufficient time remaining before Hardcover mutation")

// ErrMutationDailyQuotaLow marks an insufficient-budget mutation stopped while
// a non-exhausted daily quota was actively imposing its pacing delay.
var ErrMutationDailyQuotaLow = errors.New("Hardcover daily API quota is running low")

// ErrMutationDailyQuotaExhausted marks an insufficient-budget mutation stopped
// while Hardcover's exhausted daily quota was holding request admission.
var ErrMutationDailyQuotaExhausted = errors.New("Hardcover daily API quota is exhausted")

// ErrMutationOutcomeAmbiguous indicates an opted-in mutation could not proceed
// after an earlier HTTP attempt may already have reached Hardcover.
var ErrMutationOutcomeAmbiguous = errors.New("Hardcover mutation outcome is ambiguous")

// ErrMutationScopeDenied indicates Hardcover rejected a known catalogue write
// before executing the mutation.
var ErrMutationScopeDenied = errors.New("Hardcover catalogue mutation scope is denied")

var errInsertEditionMissingRequiredArgument = errors.New("insert_edition validation requires the book_id argument")
var errUpsertBookMissingRequiredArgument = errors.New("upsert_book validation requires the book argument")

// WithMinimumMutationBudget asks mutation requests made with ctx to require at
// least reserve time after rate-limit admission and immediately before sending.
// Contexts without this opt-in retain the client's established behavior.
func WithMinimumMutationBudget(ctx context.Context, reserve time.Duration) context.Context {
	if reserve <= 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyMinimumMutationBudget, reserve)
}

func minimumMutationBudgetFromContext(ctx context.Context) (time.Duration, bool) {
	reserve, ok := ctx.Value(ctxKeyMinimumMutationBudget).(time.Duration)
	return reserve, ok && reserve > 0
}

func mutationBudgetRemaining(ctx context.Context, reserve time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) >= reserve
}

func ambiguousMutationError(err error) error {
	if err == nil {
		return ErrMutationOutcomeAmbiguous
	}
	return fmt.Errorf("%w: %w", ErrMutationOutcomeAmbiguous, err)
}

type graphQLError struct {
	Message    string `json:"message"`
	Extensions struct {
		Code string          `json:"code"`
		Path json.RawMessage `json:"path"`
	} `json:"extensions"`
}

// knownMissingRequiredMutationArgument recognizes only the exact validation
// request and response used by a capability probe. A changed message, path,
// query, result shape, status, or error code stays ambiguous.
func knownMissingRequiredMutationArgument(op graphqlOperation, query string, statusCode int, data json.RawMessage, gqlErrors []graphQLError, expectedQuery, expectedMessage, expectedPath string) bool {
	if op != mutationOperation || query != expectedQuery || statusCode != http.StatusOK ||
		(len(data) > 0 && strings.TrimSpace(string(data)) != "null") || len(gqlErrors) != 1 {
		return false
	}
	var path string
	if json.Unmarshal(gqlErrors[0].Extensions.Path, &path) != nil || path != expectedPath {
		return false
	}
	return gqlErrors[0].Extensions.Code == "validation-failed" &&
		gqlErrors[0].Message == expectedMessage
}

func knownInsertEditionMissingRequiredArgument(op graphqlOperation, query string, statusCode int, data json.RawMessage, gqlErrors []graphQLError) bool {
	return knownMissingRequiredMutationArgument(op, query, statusCode, data, gqlErrors,
		insertEditionCapabilityProbeMutation,
		insertEditionCapabilityProbeMissingArgument,
		insertEditionCapabilityProbeMissingArgumentPath)
}

func knownUpsertBookMissingRequiredArgument(op graphqlOperation, query string, statusCode int, data json.RawMessage, gqlErrors []graphQLError) bool {
	return knownMissingRequiredMutationArgument(op, query, statusCode, data, gqlErrors,
		upsertBookCapabilityProbeMutation,
		upsertBookCapabilityProbeMissingArgument,
		upsertBookCapabilityProbeMissingArgumentPath)
}

// The observed catalogue-scope denial is an HTTP 403 rather than a GraphQL
// error. Recognize only this pre-execution response for the two create writes.
func knownMutationScopeHTTPDenial(op graphqlOperation, query string, statusCode int, body []byte) bool {
	if op != mutationOperation || statusCode != http.StatusForbidden ||
		(!strings.Contains(query, "insert_edition") && !strings.Contains(query, "upsert_book")) {
		return false
	}

	var denial map[string]string
	if json.Unmarshal(body, &denial) != nil || len(denial) != 3 {
		return false
	}
	return denial["error"] == "insufficient_scope" &&
		denial["scope"] == "write:catalog:append" &&
		denial["error_description"] == "Missing scopes: write:catalog:append"
}

// WithReadingFormat returns a context that carries the desired reading format string.
// Accepted values typically include "audiobook" and "ebook". Case-insensitive.
// When absent, client defaults to audiobook-only behavior for compatibility.
func WithReadingFormat(ctx context.Context, format string) context.Context {
	return models.WithReadingFormat(ctx, format)
}

// WithAudnexRegion returns a context that carries the configured Audnexus region.
func WithAudnexRegion(ctx context.Context, region string) context.Context {
	return context.WithValue(ctx, ctxKeyAudnexRegion, region)
}

func getAudnexRegionFromCtx(ctx context.Context) string {
	if region, ok := ctx.Value(ctxKeyAudnexRegion).(string); ok && region != "" {
		return region
	}
	return "us"
}

// readingFormatIDFromCtx maps the reading format carried by ctx to Hardcover's
// reading_format id, defaulting to audiobook when none (or an unknown one) is set.
func readingFormatIDFromCtx(ctx context.Context) int {
	format, _ := models.ReadingFormatFromContext(ctx)
	return models.ReadingFormatID(format)
}

// graphqlOperation is a helper type for GraphQL operations
type graphqlOperation string

// Constants for GraphQL operation types
const (
	queryOperation    graphqlOperation = "query"
	mutationOperation graphqlOperation = "mutation"
)

// GetUserBookResult represents the result of getting a user book
// This struct is used to return the result of GetUserBook method
type GetUserBookResult struct {
	ID        int64    `json:"id"`
	BookID    int64    `json:"book_id"`
	EditionID *int64   `json:"edition_id,omitempty"`
	Status    string   `json:"status"`
	Progress  *float64 `json:"progress,omitempty"`
}

// UpdateUserBookInput represents the input for updating a user book
type UpdateUserBookInput struct {
	ID        int64  `json:"id"`
	EditionID *int64 `json:"edition_id,omitempty"`
}

// Common errors
var (
	ErrBookNotFound       = errors.New("book not found")
	ErrUserBookNotFound   = errors.New("user book not found")
	ErrInvalidInput       = errors.New("invalid input")
	ErrASINLookupConflict = errors.New("ASIN lookup matched conflicting editions")
)

// ASINMatchKind identifies the Hardcover field that matched an ASIN lookup.
type ASINMatchKind string

const (
	// ASINMatchEditionASIN means the edition's asin field exactly matched.
	ASINMatchEditionASIN ASINMatchKind = "edition_asin"
	// ASINMatchAudibleMapping means an exact, region-suffixed Audible mapping matched.
	ASINMatchAudibleMapping ASINMatchKind = "audible_mapping"
)

// ASINLookupResult preserves both the matched book and the identifier source.
type ASINLookupResult struct {
	Book               *models.HardcoverBook
	MatchKind          ASINMatchKind
	RegionalExternalID string
}

const (
	// DefaultBaseURL is the default base URL for the Hardcover API
	DefaultBaseURL = "https://api.hardcover.app/v1/graphql"
	// DefaultTimeout is the default timeout for HTTP requests
	DefaultTimeout = 30 * time.Second
	// DefaultMaxRetries is the default number of retries for failed requests
	DefaultMaxRetries = 3
	// DefaultRetryDelay is the default delay between retries
	DefaultRetryDelay = 500 * time.Millisecond
)

// Default rate limiting configuration
const (
	// DefaultRateLimit is the default minimum time between requests.
	// Hardcover now enforces 30 requests/minute, so use 2s between requests.
	DefaultRateLimit = 2 * time.Second
	// DefaultMaxConcurrent is the default maximum concurrent requests
	DefaultMaxConcurrent = 1
)

// ClientConfig holds configuration for the Hardcover client
type ClientConfig struct {
	// BaseURL is the base URL for the API (default: DefaultBaseURL)
	BaseURL string
	// Timeout specifies a time limit for requests (default: DefaultTimeout)
	Timeout time.Duration
	// MaxRetries specifies the maximum number of retries for failed requests (default: DefaultMaxRetries)
	MaxRetries int
	// RetryDelay specifies the delay between retries (default: DefaultRetryDelay)
	RetryDelay time.Duration
	// RateLimit specifies the minimum time between requests (default: from config or DefaultRateLimit)
	RateLimit time.Duration
	// MaxConcurrent specifies the maximum number of concurrent requests (default: from config or 3)
	MaxConcurrent int
	// RateLimiter optionally supplies a limiter shared with other profile clients.
	// When nil, the client creates one from RateLimit and MaxConcurrent.
	RateLimiter *util.RateLimiter
}

// headerAddingTransport is an http.RoundTripper that adds the required headers
// for authenticating with the Hardcover API.
type headerAddingTransport struct {
	token   string
	baseURL string
	rt      http.RoundTripper
}

// RoundTrip implements the http.RoundTripper interface.
func (t *headerAddingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+t.token)
	req.Header.Set("Content-Type", "application/json")
	return t.rt.RoundTrip(req)
}

// CacheTTL is the default time-to-live for cached items
const (
	// DefaultCacheTTL is the default TTL for cached items
	DefaultCacheTTL = 1 * time.Hour
	// UserBookIDCacheTTL is the TTL for user book ID cache entries
	UserBookIDCacheTTL = 24 * time.Hour
	// CurrentUserCacheTTL is the TTL for the current user cache entry
	CurrentUserCacheTTL = 1 * time.Hour
)

// Client represents a client for the Hardcover API
// Client represents a client for the Hardcover API
type Client struct {
	baseURL               string
	authToken             string
	dryRun                bool
	httpClient            *http.Client
	gqlClient             *graphql.Client
	logger                *logger.Logger
	currentUserID         int
	currentUserMutex      sync.RWMutex
	currentUserFetch      chan struct{}
	rateLimiter           *util.RateLimiter
	maxRetries            int
	retryDelay            time.Duration
	userBookIDCache       cache.Cache[int, int]             // editionID -> userBookID
	userBookByBookIDCache cache.Cache[int, int]             // bookID -> userBookID
	userCache             cache.Cache[string, any]          // Generic cache for user-specific data
	editionCache          cache.Cache[int, *models.Edition] // editionID -> Edition
}

// SetDryRun enables or disables mutation suppression for this client.
func (c *Client) SetDryRun(dryRun bool) {
	c.dryRun = dryRun
}

// DailyQuotaPaused reports whether request admission is waiting for the daily reset.
// It is used only to avoid logging request intent before admission.
func (c *Client) DailyQuotaPaused() bool {
	return c.rateLimiter != nil && c.rateLimiter.DailyQuotaPaused()
}

// debugRequestIntent logs that a request is about to be made. Log every
// pre-admission "about to request" message through this helper: while an
// exhausted daily quota holds requests, they are not being sent, so the message
// would be misleading. Logs written after the rate limiter admits a request do
// not need it.
func (c *Client) debugRequestIntent(log *logger.Logger, msg string, fields ...map[string]interface{}) {
	if c.DailyQuotaPaused() {
		return
	}
	log.Debug(msg, fields...)
}

func (c *Client) logSkippedMutation(operation string) {
	log := c.logger
	if log == nil {
		log = logger.Get()
	}
	log.Info("[DRY-RUN] Skipping Hardcover mutation", map[string]interface{}{
		"operation": operation,
	})
}

// GetAuthHeader returns the properly formatted Authorization header value
// This is a public method that can be used by other packages to get the auth header
func (c *Client) GetAuthHeader() string {
	// Ensure the token has the Bearer prefix
	authToken := strings.TrimSpace(c.authToken)
	if !strings.HasPrefix(authToken, "Bearer ") {
		authToken = "Bearer " + authToken
	}
	return authToken
}

// safeString is a helper function to safely get a string value from a string pointer
func safeString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// stringValue is a helper function to safely get a string value from a string pointer
func stringValue(s *string) string {
	return safeString(s)
}

// DefaultClientConfig returns the default configuration for the client
func DefaultClientConfig() *ClientConfig {
	return &ClientConfig{
		BaseURL:       DefaultBaseURL,
		Timeout:       DefaultTimeout,
		MaxRetries:    DefaultMaxRetries,
		RetryDelay:    DefaultRetryDelay,
		RateLimit:     DefaultRateLimit,     // Use hardcoded default
		MaxConcurrent: DefaultMaxConcurrent, // Use hardcoded default
	}
}

// NewClient creates a new Hardcover client with default configuration
func NewClient(token string, log *logger.Logger) *Client {
	return NewClientWithConfig(DefaultClientConfig(), token, log)
}

// NewClientWithConfig creates a new Hardcover client with custom configuration
func NewClientWithConfig(cfg *ClientConfig, token string, log *logger.Logger) *Client {
	if cfg == nil {
		cfg = DefaultClientConfig()
	}

	// Log the client configuration
	if log != nil {
		log.Debug("Creating new Hardcover client with config", map[string]interface{}{
			"base_url":    cfg.BaseURL,
			"timeout":     cfg.Timeout,
			"max_retries": cfg.MaxRetries,
			"retry_delay": cfg.RetryDelay,
		})
	} else {
		// If no logger is provided, create a default one
		log = logger.Get()
		log = log.With(map[string]interface{}{
			"component": "hardcover_client",
		})
	}

	// Create HTTP client with timeout
	httpClient := &http.Client{
		Timeout: cfg.Timeout,
	}

	// Reuse the profile's limiter when supplied, otherwise create one from config.
	rateLimiter := cfg.RateLimiter
	if rateLimiter == nil {
		rateLimiter = util.NewRateLimiter(cfg.RateLimit, cfg.MaxConcurrent, log)
	}

	// Create logger if not provided
	if log == nil {
		log = logger.Get()
	}

	// Log the logger configuration
	log.Debug("Logger initialized for Hardcover client", map[string]interface{}{
		"log_level": log.GetLevel().String(),
	})

	// Create a child logger with context
	childLogger := log
	if log != nil {
		childLogger = log.With(map[string]interface{}{
			"component": "hardcover_client",
		})
	}

	childLogger.Debug("Created child logger for Hardcover client", nil)

	// Create authenticated HTTP client with headers
	authClient := &http.Client{
		Transport: &headerAddingTransport{
			token:   token,
			baseURL: cfg.BaseURL,
			rt:      http.DefaultTransport,
		},
	}

	// Create GraphQL client with the authenticated HTTP client
	gqlClient := graphql.NewClient(cfg.BaseURL, authClient)

	// Create caches with appropriate TTLs
	userBookIDCache := cache.WithTTL[int, int](
		cache.NewMemoryCache[int, int](childLogger),
		UserBookIDCacheTTL,
	)

	userCache := cache.WithTTL[string, any](
		cache.NewMemoryCache[string, any](childLogger),
		DefaultCacheTTL,
	)

	// Create edition cache with 7-day TTL (editions change rarely)
	editionCache := cache.WithTTL[int, *models.Edition](
		cache.NewMemoryCache[int, *models.Edition](childLogger),
		7*24*time.Hour, // 7 days TTL
	)

	// Create book-ID-only user book cache (bookID -> userBookID) with same TTL as edition
	userBookByBookIDCache := cache.WithTTL[int, int](
		cache.NewMemoryCache[int, int](childLogger),
		UserBookIDCacheTTL,
	)

	// Create and return the client
	client := &Client{
		baseURL:               strings.TrimRight(cfg.BaseURL, "/"),
		authToken:             token,
		httpClient:            httpClient,
		gqlClient:             gqlClient,
		logger:                childLogger,
		rateLimiter:           rateLimiter,
		maxRetries:            cfg.MaxRetries,
		retryDelay:            cfg.RetryDelay,
		userBookIDCache:       userBookIDCache,
		userBookByBookIDCache: userBookByBookIDCache,
		userCache:             userCache,
		editionCache:          editionCache,
	}

	// Log client creation
	childLogger.Debug("Created new Hardcover client", nil)

	return client
}

// loggingRoundTripper is a custom http.RoundTripper that logs requests and responses
type loggingRoundTripper struct {
	logger *logger.Logger
	rt     http.RoundTripper
}

// RoundTrip implements the http.RoundTripper interface
func (l loggingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// Log the request with basic info
	l.logger.Debug("Sending request", map[string]interface{}{
		"method": req.Method,
		"url":    req.URL.String(),
	})

	// Make the request
	resp, err := l.rt.RoundTrip(req)
	if err != nil {
		l.logger.Error("Request failed", map[string]interface{}{
			"error":  err.Error(),
			"method": req.Method,
			"url":    req.URL.String(),
		})
		return nil, err
	}

	// Read the response body
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		l.logger.Error("Failed to read response body", map[string]interface{}{
			"error":  err.Error(),
			"method": req.Method,
			"url":    req.URL.String(),
		})
		return nil, err
	}

	// Log response with appropriate level
	logFields := map[string]interface{}{
		"status":          resp.StatusCode,
		"status_text":     resp.Status,
		"path":            req.URL.Path,
		"response_length": len(body),
	}

	if resp.StatusCode >= 400 {
		l.logger.Error("Received error response", logFields)
	} else {
		l.logger.Debug("Received response", logFields)
	}

	// Create a new response with the body since we've already read it
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// HTTPError represents an HTTP error response
type HTTPError struct {
	StatusCode int
	Body       []byte
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP error %d: %s", e.StatusCode, string(e.Body))
}

func isRetryableHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || (statusCode >= 500 && statusCode <= 599)
}

// GraphQLQuery executes a GraphQL query and unmarshals the response into the result parameter
func (c *Client) GraphQLQuery(ctx context.Context, query string, variables map[string]interface{}, result interface{}) error {
	if variables == nil {
		variables = make(map[string]interface{})
	}

	// Execute the query using the GraphQL client
	// The executeGraphQLOperation will handle the response structure properly
	return c.executeGraphQLOperation(ctx, queryOperation, query, variables, result)
}

// GraphQLMutation executes a GraphQL mutation and unmarshals the response into the result parameter
func (c *Client) GraphQLMutation(ctx context.Context, mutation string, variables map[string]interface{}, result interface{}) error {
	if c.dryRun {
		c.logSkippedMutation("GraphQLMutation")
		return nil
	}

	if variables == nil {
		variables = make(map[string]interface{})
	}

	// Execute the mutation using the GraphQL client
	// The executeGraphQLOperation will handle the response structure properly
	return c.executeGraphQLOperation(ctx, mutationOperation, mutation, variables, result)
}

// executeGraphQLOperation is a helper function that handles the common logic for executing GraphQL operations
func (c *Client) executeGraphQLOperation(ctx context.Context, op graphqlOperation, query string, variables map[string]interface{}, result interface{}) error {
	minimumMutationBudget, hasMinimumMutationBudget := minimumMutationBudgetFromContext(ctx)
	budgetedMutation := op == mutationOperation && hasMinimumMutationBudget

	// Preserve the configured client (including timeout, redirects, cookies, and
	// custom transport) while adding request/response logging around its
	// transport. Budgeted mutations disable redirects below to prevent a POST
	// replay. A few tests and callers construct Client values directly, so retain
	// a safe default when no HTTP client or transport is configured.
	httpClient := &http.Client{}
	if c.httpClient != nil {
		clientCopy := *c.httpClient
		httpClient = &clientCopy
	}
	if budgetedMutation {
		// A 307 or 308 redirect can replay the mutation body within one Do call.
		// Return redirects to the caller so a budgeted mutation makes one HTTP
		// attempt even when the configured client normally follows redirects.
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	httpClient.Transport = loggingRoundTripper{
		logger: c.logger,
		rt:     transport,
	}

	// Set the authorization header
	reqModifier := func(r *http.Request) {
		r.Header.Set("Authorization", c.GetAuthHeader())
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
	}

	// Execute the operation using the GraphQL client with retry logic
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			// Context-aware backoff delay
			select {
			case <-ctx.Done():
				return fmt.Errorf("retry canceled: %w", ctx.Err())
			case <-time.After(c.retryDelay * time.Duration(attempt)):
			}
		}

		// Create the request body
		reqBody := map[string]interface{}{
			"query":     query,
			"variables": variables,
		}

		jsonBody, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("failed to marshal request body: %w", err)
		}

		// Create a new request with the current context
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewBuffer(jsonBody))
		if err != nil {
			return fmt.Errorf("failed to create request: %w", err)
		}

		// Apply the request modifier to add auth headers
		reqModifier(req)

		// Apply pacing and acquire a permit for the active HTTP request.
		release, dailyQuotaWait, err := c.rateLimiter.AcquireWithDailyQuotaPacing(ctx)
		if err != nil {
			if budgetedMutation && ctx.Err() != nil {
				if errors.Is(err, util.ErrAdmissionWaitCanceled) {
					if c.rateLimiter.DailyQuotaPaused() {
						return fmt.Errorf("%w: daily request quota held admission before the mutation could be sent: %w: %w", ErrMutationInsufficientBudget, ErrMutationDailyQuotaExhausted, err)
					}
					if dailyQuotaWait {
						return fmt.Errorf("%w: daily request quota pacing ended before the mutation could be sent: %w: %w", ErrMutationInsufficientBudget, ErrMutationDailyQuotaLow, err)
					}
				}
				return fmt.Errorf("%w: rate-limit admission ended before the mutation could be sent: %w", ErrMutationInsufficientBudget, err)
			}
			return fmt.Errorf("rate limiter error: %w", err)
		}
		// Release the permit exactly once. The explicit calls below free it as
		// soon as the response is read; the deferred call covers a panic in the
		// request path so the permit is not lost.
		var releaseOnce sync.Once
		releasePermit := func() { releaseOnce.Do(release) }
		defer releasePermit()

		// These describe an admitted request, not one still waiting for a reset.
		c.logger.Debug("Executing GraphQL request", map[string]interface{}{
			"method":    req.Method,
			"url":       req.URL.String(),
			"operation": string(op),
			"query":     query,
			"variables": variables,
		})
		c.logger.Debug("GraphQL request body", map[string]interface{}{
			"body": string(jsonBody),
		})
		if budgetedMutation && !mutationBudgetRemaining(ctx, minimumMutationBudget) {
			releasePermit()
			if ctxErr := ctx.Err(); ctxErr != nil {
				if dailyQuotaWait {
					return fmt.Errorf("%w: daily request quota pacing consumed the mutation reserve: %w: %w", ErrMutationInsufficientBudget, ErrMutationDailyQuotaLow, ctxErr)
				}
				return fmt.Errorf("%w: required %s to remain before sending: %w", ErrMutationInsufficientBudget, minimumMutationBudget, ctxErr)
			}
			if dailyQuotaWait {
				return fmt.Errorf("%w: daily request quota pacing consumed the mutation reserve: %w", ErrMutationInsufficientBudget, ErrMutationDailyQuotaLow)
			}
			return fmt.Errorf("%w: required %s to remain before sending", ErrMutationInsufficientBudget, minimumMutationBudget)
		}

		// Execute the request
		resp, err := httpClient.Do(req)
		if err != nil {
			releasePermit()
			lastErr = fmt.Errorf("HTTP request failed: %w", err)
			c.logger.Error("GraphQL request failed", map[string]interface{}{
				"error":   lastErr.Error(),
				"attempt": attempt + 1,
			})
			if budgetedMutation {
				return ambiguousMutationError(lastErr)
			}
			continue
		}

		// Read the response body
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			releasePermit()
			lastErr = fmt.Errorf("failed to read response body: %w", err)
			c.logger.Error("Failed to read response body", map[string]interface{}{
				"error":   lastErr.Error(),
				"attempt": attempt + 1,
			})
			if budgetedMutation {
				return ambiguousMutationError(lastErr)
			}
			continue
		}

		// Log the response with raw body for debugging
		c.logger.Debug("Received GraphQL response", map[string]interface{}{
			"status":         resp.Status,
			"status_code":    resp.StatusCode,
			"content_length": resp.ContentLength,
			"raw_response":   string(body),
		})

		// Process rate limit headers from EVERY response so the rate limiter
		// can self-throttle proactively before hitting HTTP 429.
		c.rateLimiter.WithRateLimitHeaders(resp)
		releasePermit()
		if budgetedMutation && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return ambiguousMutationError(fmt.Errorf("mutation returned HTTP redirect status %d", resp.StatusCode))
		}

		// Check for HTTP errors
		if resp.StatusCode >= 400 {
			lastErr = &HTTPError{
				StatusCode: resp.StatusCode,
				Body:       body,
			}
			c.logger.Error("GraphQL request failed with HTTP error", map[string]interface{}{
				"error":   lastErr.Error(),
				"attempt": attempt + 1,
			})
			if budgetedMutation {
				if knownMutationScopeHTTPDenial(op, query, resp.StatusCode, body) {
					return fmt.Errorf("%w: %w", ErrMutationScopeDenied, lastErr)
				}
				return ambiguousMutationError(lastErr)
			}
			if !isRetryableHTTPStatus(resp.StatusCode) {
				return fmt.Errorf("non-retryable HTTP error: %w", lastErr)
			}

			continue
		}

		// First, try to parse as a standard GraphQL response with data/errors fields
		var gqlResp struct {
			Data   json.RawMessage `json:"data"`
			Errors []graphQLError  `json:"errors,omitempty"`
		}

		directUnmarshal := false
		if err := json.Unmarshal(body, &gqlResp); err != nil {
			// If we can't unmarshal into the standard format, try direct unmarshal for mutations
			c.logger.Debug("Failed to unmarshal as standard GraphQL response, trying direct unmarshal", map[string]interface{}{
				"error": err.Error(),
				"body":  string(body),
			})
			directUnmarshal = true
		}

		// Log the parsed response for debugging
		errorsJSON, _ := json.Marshal(gqlResp.Errors)
		dataJSON, _ := json.Marshal(gqlResp.Data)
		c.logger.Debug("Parsed GraphQL response", map[string]interface{}{
			"hasData":         len(gqlResp.Data) > 0,
			"data":            string(dataJSON),
			"dataIsEmpty":     len(gqlResp.Data) == 0,
			"hasErrors":       len(gqlResp.Errors) > 0,
			"errors":          string(errorsJSON),
			"directUnmarshal": directUnmarshal,
			"rawRequestBody":  string(jsonBody),
			"rawResponse":     string(body), // Log the raw response body
		})

		// Check for GraphQL errors
		if !directUnmarshal && len(gqlResp.Errors) > 0 {
			lastErr = fmt.Errorf("GraphQL error: %v", gqlResp.Errors[0].Message)
			if budgetedMutation {
				if knownInsertEditionMissingRequiredArgument(op, query, resp.StatusCode, gqlResp.Data, gqlResp.Errors) {
					return fmt.Errorf("%w: %w", errInsertEditionMissingRequiredArgument, lastErr)
				}
				if knownUpsertBookMissingRequiredArgument(op, query, resp.StatusCode, gqlResp.Data, gqlResp.Errors) {
					return fmt.Errorf("%w: %w", errUpsertBookMissingRequiredArgument, lastErr)
				}
			}
			c.logger.Error("GraphQL operation failed", map[string]interface{}{
				"error":   lastErr.Error(),
				"attempt": attempt + 1,
				"errors":  gqlResp.Errors,
			})
			if budgetedMutation {
				return ambiguousMutationError(lastErr)
			}
			continue
		}

		// If no result is expected, we're done
		if result == nil {
			return nil
		}

		// Handle direct unmarshal for mutations that don't follow the standard format
		if directUnmarshal {
			if err := json.Unmarshal(body, result); err != nil {
				lastErr = fmt.Errorf("failed to unmarshal direct GraphQL response: %w", err)
				c.logger.Error("Failed to unmarshal direct GraphQL response", map[string]interface{}{
					"error":   lastErr.Error(),
					"attempt": attempt + 1,
					"body":    string(body),
				})
				if budgetedMutation {
					return ambiguousMutationError(lastErr)
				}
				continue
			}
			return nil
		}

		// Handle standard GraphQL response with data field
		if len(gqlResp.Data) == 0 {
			lastErr = fmt.Errorf("empty data in GraphQL response")
			c.logger.Error("Empty data in GraphQL response", map[string]interface{}{
				"error":   lastErr.Error(),
				"attempt": attempt + 1,
			})
			if budgetedMutation {
				return ambiguousMutationError(lastErr)
			}
			continue
		}

		// Unmarshal the data into the result
		if err := json.Unmarshal(gqlResp.Data, result); err != nil {
			lastErr = fmt.Errorf("failed to unmarshal GraphQL data: %w", err)
			c.logger.Error("Failed to unmarshal GraphQL data", map[string]interface{}{
				"error":   lastErr.Error(),
				"attempt": attempt + 1,
				"data":    string(gqlResp.Data),
			})
			if budgetedMutation {
				return ambiguousMutationError(lastErr)
			}
			continue
		}

		return nil
	}

	// If we get here, all retry attempts failed
	if lastErr != nil {
		c.logger.Error("GraphQL operation failed after all retries", map[string]interface{}{
			"error":       lastErr.Error(),
			"operation":   string(op),
			"query":       query,
			"variables":   variables,
			"max_retries": c.maxRetries,
		})
	}
	return fmt.Errorf("failed after %d attempts: %w", c.maxRetries+1, lastErr)
}

// executeGraphQLQuery is a helper function to execute a GraphQL query
func (c *Client) executeGraphQLQuery(ctx context.Context, query string, variables map[string]interface{}, result interface{}) error {
	// Add detailed debugging
	log := logger.WithContext(map[string]interface{}{
		"method": "executeGraphQLQuery",
		"query":  query,
	})

	// Execute the query
	err := c.executeGraphQLOperation(ctx, queryOperation, query, variables, result)

	// Log the result for debugging
	log.Debug("GraphQL query result", map[string]interface{}{
		"error":  err,
		"result": fmt.Sprintf("%+v", result),
	})

	return err
}

// executeGraphQLMutation is a helper function to execute a GraphQL mutation
func (c *Client) executeGraphQLMutation(ctx context.Context, mutation string, variables map[string]interface{}, result interface{}) error {
	return c.executeGraphQLOperation(ctx, mutationOperation, mutation, variables, result)
}

const currentUserQuery = `query GetCurrentUserID { me { id } }`

// fetchCurrentUserID queries and validates the current user without reading or
// writing the cached value. Cached and fresh accessors share this decoding.
func (c *Client) fetchCurrentUserID(ctx context.Context) (int, error) {
	var resp struct {
		Me []struct {
			ID int `json:"id"`
		} `json:"me"`
	}

	if err := c.GraphQLQuery(ctx, currentUserQuery, nil, &resp); err != nil {
		return 0, fmt.Errorf("failed to get current user ID: %w", err)
	}
	if len(resp.Me) == 0 {
		return 0, fmt.Errorf("no user data returned from API")
	}
	userID := resp.Me[0].ID
	if userID == 0 {
		return 0, fmt.Errorf("received invalid user ID from API: %d", userID)
	}
	return userID, nil
}

// GetCurrentUserID gets the current user's ID from the Hardcover GraphQL API
// It returns the user ID from cache if available, otherwise fetches it from the API
// and caches it for future use. The function is safe for concurrent access.
func (c *Client) GetCurrentUserID(ctx context.Context) (int, error) {
	for {
		c.currentUserMutex.Lock()
		if c.currentUserID != 0 {
			userID := c.currentUserID
			c.currentUserMutex.Unlock()
			c.logger.Debug("Returning cached user ID", map[string]interface{}{
				"user_id": userID,
			})
			return userID, nil
		}
		if fetchDone := c.currentUserFetch; fetchDone != nil {
			c.currentUserMutex.Unlock()
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-fetchDone:
				// The fetch finished, successfully or not. Re-check the cache; after
				// a failure each waiter may start its own fetch, matching the
				// pre-existing behavior of retrying a failed lookup per caller.
				continue
			}
		}
		c.currentUserFetch = make(chan struct{})
		c.currentUserMutex.Unlock()
		break
	}

	// Always release waiters and clear the in-flight marker, even if the
	// request panics, so later callers can start a fresh fetch.
	fetchedUserID := 0
	defer func() {
		c.finishCurrentUserFetch(fetchedUserID)
	}()

	c.logger.Debug("User ID not in cache, fetching from Hardcover API", nil)

	userID, err := c.fetchCurrentUserID(ctx)
	if err != nil {
		return 0, err
	}

	fetchedUserID = userID

	c.logger.Debug("Successfully retrieved and cached current user ID from Hardcover", map[string]interface{}{
		"user_id": userID,
	})

	return userID, nil
}

func (c *Client) finishCurrentUserFetch(userID int) {
	c.currentUserMutex.Lock()
	c.currentUserID = userID
	fetchDone := c.currentUserFetch
	c.currentUserFetch = nil
	c.currentUserMutex.Unlock()
	close(fetchDone)
}

// SearchBookByISBN13 searches for a book in the Hardcover database by ISBN-13
// It's a convenience wrapper around searchBookByISBN with the correct field name
func (c *Client) SearchBookByISBN13(ctx context.Context, isbn13 string) (*models.HardcoverBook, error) {
	if isbn13 == "" {
		return nil, fmt.Errorf("ISBN-13 cannot be empty")
	}
	// Ensure the logger is initialized
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{
		"isbn13": isbn13,
		"method": "SearchBookByISBN13",
	})
	c.debugRequestIntent(log, "Searching for book by ISBN-13")
	return c.searchBookByISBN(ctx, "isbn_13", isbn13)
}

// SearchBookByISBN10 searches for a book in the Hardcover database by ISBN-10
func (c *Client) SearchBookByISBN10(ctx context.Context, isbn10 string) (*models.HardcoverBook, error) {
	return c.searchBookByISBN(ctx, "isbn_10", isbn10)
}

// SearchBooks searches for books by title and author
// Implements the HardcoverClientInterface
func (c *Client) SearchBooks(ctx context.Context, title, author string) ([]models.HardcoverBook, error) {
	// Use the existing SearchBooks method that takes a query string and limit
	results, err := c.searchBooksWithLimit(ctx, title, 10) // Default to 10 results
	if err != nil {
		return nil, err
	}

	log := c.logger.With(map[string]interface{}{
		"method": "SearchBooks",
		"title":  title,
		"author": author,
	})

	// Convert SearchResult to HardcoverBook, carrying slug through
	var books []models.HardcoverBook
	for _, r := range results {
		book := models.HardcoverBook{
			ID:            r.ID,
			Title:         r.Title,
			Slug:          r.Slug,
			ReleaseDate:   r.ReleaseDate,
			CoverImageURL: r.Image, // Populate cover from search response (document.image.url)
			Authors:       r.Authors,
		}
		if r.Slug != "" {
			log.Debug("Mapped slug from search result to book", map[string]interface{}{"book_id": r.ID, "slug": r.Slug})
		}
		books = append(books, book)
	}

	return books, nil
}

// GetBookByID retrieves a book and basic related details by its Hardcover book ID
// Implements the HardcoverClientInterface
func (c *Client) GetBookByID(ctx context.Context, bookID string) (*models.HardcoverBook, error) {
	if strings.TrimSpace(bookID) == "" {
		return nil, fmt.Errorf("bookID cannot be empty")
	}

	// Create logger with context
	log := c.logger.With(map[string]interface{}{
		"book_id": bookID,
		"method":  "GetBookByID",
	})

	// Convert to integer for GraphQL variable
	idInt, err := strconv.Atoi(bookID)
	if err != nil {
		log.Error("Invalid book ID format", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("invalid book ID: %s", bookID)
	}

	const query = `
	query GetBookByID($id: Int!, $format_id: Int!) {
	  books(where: { id: { _eq: $id } }, limit: 1) {
	    id
	    title
	    slug
	    book_status_id
	    canonical_id
	    image { url }
	    contributions(limit: 50) { contribution author { id name } }
	    book_series(order_by: [{ featured: desc }, { position: asc }], limit: 1) {
	      position
	      series { name }
	    }
	    editions(where: { reading_format_id: { _eq: $format_id } }, limit: 10) {
	      id
	      asin
	      isbn_13
	      isbn_10
	      reading_format_id
	      audio_seconds
	      publisher { name }
	      book_mappings {
	        external_id
	        platform { name }
	      }
	    }
	  }
	}`

	// Editions are restricted to the requested reading format (audiobook by
	// default); a book with no edition of that format gets no edition.
	formatID := readingFormatIDFromCtx(ctx)

	// Use a flexible raw map to be resilient to schema variations
	var raw map[string]interface{}
	if err := c.GraphQLQuery(ctx, query, map[string]interface{}{"id": idInt, "format_id": formatID}, &raw); err != nil {
		log.Error("Failed to fetch book by ID", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("failed to fetch book by ID: %w", err)
	}

	// Extract data section if present
	data, ok := raw["data"].(map[string]interface{})
	if !ok {
		data = raw
	}

	// Extract books array
	var booksArr []interface{}
	if v, ok := data["books"]; ok {
		if arr, ok := v.([]interface{}); ok {
			booksArr = arr
		}
	}

	if len(booksArr) == 0 {
		log.Warn("No book found for ID", nil)
		return nil, nil
	}

	bookObj, _ := booksArr[0].(map[string]interface{})
	if bookObj == nil {
		return nil, nil
	}

	hcBook := &models.HardcoverBook{}

	// ID
	switch v := bookObj["id"].(type) {
	case json.Number:
		hcBook.ID = v.String()
	case float64:
		hcBook.ID = strconv.FormatFloat(v, 'f', 0, 64)
	case int64:
		hcBook.ID = strconv.FormatInt(v, 10)
	case string:
		hcBook.ID = v
	}

	// Title
	if s, ok := bookObj["title"].(string); ok {
		hcBook.Title = s
	}

	// Slug
	if s, ok := bookObj["slug"].(string); ok {
		hcBook.Slug = s
		log.Debug("Parsed slug from GraphQL book", map[string]interface{}{"slug": hcBook.Slug})
	}

	// Book status
	switch v := bookObj["book_status_id"].(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			hcBook.BookStatusID = int(n)
		}
	case float64:
		hcBook.BookStatusID = int(v)
	}

	// Cover image (books.image.url)
	if img, ok := bookObj["image"].(map[string]interface{}); ok && img != nil {
		if s, ok := img["url"].(string); ok && s != "" {
			hcBook.CoverImageURL = s
		}
	}

	// Primary series (featured first) and the book's position within it.
	if memberships, ok := bookObj["book_series"].([]interface{}); ok && len(memberships) > 0 {
		if membership, ok := memberships[0].(map[string]interface{}); ok {
			if series, ok := membership["series"].(map[string]interface{}); ok {
				if name, ok := series["name"].(string); ok {
					hcBook.SeriesName = strings.TrimSpace(name)
				}
			}
			switch position := membership["position"].(type) {
			case json.Number:
				hcBook.SeriesNumber = position.String()
			case float64:
				hcBook.SeriesNumber = strconv.FormatFloat(position, 'f', -1, 64)
			case string:
				hcBook.SeriesNumber = strings.TrimSpace(position)
			}
		}
	}

	// Release date
	if s, ok := bookObj["release_date"].(string); ok {
		hcBook.ReleaseDate = s
	}

	// Publisher name (nested object)
	if pub, ok := bookObj["publisher"].(map[string]interface{}); ok {
		if name, ok := pub["name"].(string); ok {
			hcBook.Publisher = name
		}
	}

	// Contributors: derive authors/narrators from contributions.contribution
	if rel, ok := bookObj["contributions"].([]interface{}); ok {
		for _, item := range rel {
			m, _ := item.(map[string]interface{})
			if m == nil {
				continue
			}
			role, _ := m["contribution"].(string)
			var a map[string]interface{}
			if v, ok := m["author"].(map[string]interface{}); ok {
				a = v
			}
			if a == nil {
				continue
			}
			name, _ := a["name"].(string)
			if name == "" {
				continue
			}
			idStr := ""
			switch idv := a["id"].(type) {
			case json.Number:
				idStr = idv.String()
			case float64:
				idStr = strconv.FormatFloat(idv, 'f', 0, 64)
			case int64:
				idStr = strconv.FormatInt(idv, 10)
			case string:
				idStr = idv
			}
			// Classify by role (case-insensitive contains match)
			r := strings.ToLower(role)
			if strings.Contains(r, "author") {
				hcBook.Authors = append(hcBook.Authors, models.Author{ID: idStr, Name: name})
			} else if strings.Contains(r, "narrator") {
				hcBook.Narrators = append(hcBook.Narrators, models.Author{ID: idStr, Name: name})
			}
		}
	}

	// Editions - only an edition of the requested reading format is accepted
	var editions []interface{}
	if v, ok := bookObj["editions"].([]interface{}); ok {
		editions = v
	}
	var chosen map[string]interface{}
	for _, e := range editions {
		if em, ok := e.(map[string]interface{}); ok {
			if rf, ok := em["reading_format_id"].(float64); ok && int(rf) == formatID {
				chosen = em
				break
			}
		}
	}
	if chosen != nil {
		switch v := chosen["id"].(type) {
		case json.Number:
			hcBook.EditionID = v.String()
		case float64:
			hcBook.EditionID = strconv.FormatFloat(v, 'f', 0, 64)
		case int64:
			hcBook.EditionID = strconv.FormatInt(v, 10)
		case string:
			hcBook.EditionID = v
		}
		if s, ok := chosen["asin"].(string); ok {
			hcBook.EditionASIN = s
		}
		if hcBook.EditionASIN == "" {
			if bm, ok := chosen["book_mappings"].([]interface{}); ok {
				hcBook.EditionASIN = extractBookMappingsASIN(bm)
			}
		}
		if s, ok := chosen["isbn_13"].(string); ok {
			hcBook.EditionISBN13 = s
		}
		if s, ok := chosen["isbn_10"].(string); ok {
			hcBook.EditionISBN10 = s
		}
		if s, ok := chosen["release_date"].(string); ok {
			hcBook.ReleaseDate = s
		}
		if pub, ok := chosen["publisher"].(map[string]interface{}); ok {
			if name, ok := pub["name"].(string); ok {
				hcBook.Publisher = name
			}
		}
	}

	log.Debug("Fetched book by ID", map[string]interface{}{
		"resolved_book_id": hcBook.ID,
		"title":            hcBook.Title,
		"slug":             hcBook.Slug,
		"edition_id":       hcBook.EditionID,
		"has_cover":        hcBook.CoverImageURL != "",
		"series":           hcBook.SeriesName,
		"series_number":    hcBook.SeriesNumber,
	})

	return hcBook, nil
}

// GetUserBook gets user book information by ID
// Implements the HardcoverClientInterface
func (c *Client) GetUserBook(ctx context.Context, userBookID string) (*models.HardcoverBook, error) {
	book, _, err := c.getUserBook(ctx, userBookID, false)
	return book, err
}

// GetUserBookWithReads retrieves a user book and all of its reads, newest first,
// in one request. The reads are identical to GetUserBookReads without a status
// filter, so callers that need both avoid a second request.
func (c *Client) GetUserBookWithReads(ctx context.Context, userBookID string) (*models.HardcoverBook, []UserBookRead, error) {
	return c.getUserBook(ctx, userBookID, true)
}

const userBookFields = `
			id
			book_id
			status_id
			book {
				id
				title
			}
			edition_id
			edition {
				id
				asin
				isbn_13
				isbn_10
				book_mappings {
					external_id
					platform { name }
				}
			}`

const getUserBookQuery = `
	query GetUserBook($id: Int!) {
		user_books(
			where: {id: {_eq: $id}},
			limit: 1
		) {` + userBookFields + `
		}
	}`

const getUserBookWithReadsQuery = `
	query GetUserBookWithReads($id: Int!) {
		user_books(
			where: {id: {_eq: $id}},
			limit: 1
		) {` + userBookFields + `
			user_book_reads(order_by: { id: desc }) {
				id
				user_book_id
				progress
				progress_seconds
				started_at
				finished_at
				edition_id
			}
		}
	}`

func (c *Client) getUserBook(ctx context.Context, userBookID string, withReads bool) (*models.HardcoverBook, []UserBookRead, error) {
	// Create logger with context
	log := c.logger.With(map[string]interface{}{
		"user_book_id": userBookID,
		"method":       "GetUserBook",
	})

	// Convert userBookID to int for GraphQL variable
	userBookIDInt, err := strconv.Atoi(userBookID)
	if err != nil {
		log.Error("Invalid user book ID", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, nil, fmt.Errorf("invalid user book ID: %s", userBookID)
	}

	query := getUserBookQuery
	if withReads {
		query = getUserBookWithReadsQuery
	}

	// Prepare variables
	variables := map[string]interface{}{
		"id": userBookIDInt,
	}

	// Define a response structure that uses the array format
	var result struct {
		UserBooks []struct {
			ID       int `json:"id"`
			BookID   int `json:"book_id"`
			StatusID int `json:"status_id"`
			Book     struct {
				ID    int    `json:"id"`
				Title string `json:"title"`
			} `json:"book"`
			EditionID int `json:"edition_id"`
			Edition   struct {
				ID           int     `json:"id"`
				ASIN         *string `json:"asin"`
				ISBN13       *string `json:"isbn_13"`
				ISBN10       *string `json:"isbn_10"`
				BookMappings []struct {
					ExternalID string `json:"external_id"`
					Platform   struct {
						Name string `json:"name"`
					} `json:"platform"`
				} `json:"book_mappings"`
			} `json:"edition"`
			UserBookReads []UserBookRead `json:"user_book_reads"`
		} `json:"user_books"`
	}

	// Execute the query
	err = c.GraphQLQuery(ctx, query, variables, &result)
	if err != nil {
		log.Error("Failed to execute GraphQL query", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, nil, fmt.Errorf("failed to get user book: %w", err)
	}

	// Check if we got results
	if len(result.UserBooks) == 0 {
		log.Warn("User book not found", nil)
		return nil, nil, fmt.Errorf("%w with ID: %s", ErrUserBookNotFound, userBookID)
	}

	// Get the first (and only) user book
	userBook := result.UserBooks[0]

	// Create and populate the HardcoverBook model
	book := &models.HardcoverBook{
		ID:           strconv.Itoa(userBook.Book.ID),
		Title:        userBook.Book.Title,
		UserBookID:   userBookID,
		BookStatusID: userBook.StatusID,
		EditionID:    strconv.Itoa(userBook.EditionID),
	}

	// Set optional fields if they exist
	if userBook.Edition.ASIN != nil {
		book.EditionASIN = *userBook.Edition.ASIN
	}
	if book.EditionASIN == "" {
		for _, bm := range userBook.Edition.BookMappings {
			name := strings.ToLower(bm.Platform.Name)
			if name == "audible" || name == "amazon" {
				externalID := bm.ExternalID
				if idx := strings.LastIndex(externalID, ":"); idx > 0 {
					externalID = externalID[:idx]
				}
				book.EditionASIN = externalID
				break
			}
		}
	}
	if userBook.Edition.ISBN13 != nil {
		book.EditionISBN13 = *userBook.Edition.ISBN13
	}
	if userBook.Edition.ISBN10 != nil {
		book.EditionISBN10 = *userBook.Edition.ISBN10
	}

	log.Debug("Successfully retrieved user book", map[string]interface{}{
		"book_id":    book.ID,
		"title":      book.Title,
		"status_id":  book.BookStatusID,
		"edition_id": book.EditionID,
	})

	return book, userBook.UserBookReads, nil
}

// SaveToFile saves client state to a file (for mismatch package)
// Implements the HardcoverClientInterface
func (c *Client) SaveToFile(filepath string) error {
	// This is a no-op implementation since the client doesn't need to save state
	// The mismatch package will handle the actual file operations
	return nil
}

// AddWithMetadata adds a mismatch with metadata (for mismatch package)
// Implements the HardcoverClientInterface
func (c *Client) AddWithMetadata(key string, value interface{}, metadata map[string]interface{}) error {
	// This is a no-op implementation since the client doesn't need to track mismatches
	// The mismatch package will handle the actual mismatch tracking
	return nil
}

// extractBookMappingsASIN extracts an ASIN from book_mappings for Audible/Amazon platforms.
// Returns empty string if no matching mapping is found.
func extractBookMappingsASIN(mappings []interface{}) string {
	for _, m := range mappings {
		bm, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		platform, ok := bm["platform"].(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := platform["name"].(string)
		name = strings.ToLower(name)
		if name != "audible" && name != "amazon" {
			continue
		}
		externalID, _ := bm["external_id"].(string)
		if externalID == "" {
			continue
		}
		if idx := strings.LastIndex(externalID, ":"); idx > 0 {
			externalID = externalID[:idx]
		}
		return externalID
	}
	return ""
}

// SearchBookByASIN searches for a book in the Hardcover database by ASIN.
// It preserves the legacy configured-region lookup used by edition duplicate
// checks and mismatch export. Audiobook lookups match Audible mappings only;
// editions.asin is used for ebooks alone. Sync identity resolution uses SearchBookByASINResult.
func (c *Client) SearchBookByASIN(ctx context.Context, asin string) (*models.HardcoverBook, error) {
	if asin == "" {
		return nil, fmt.Errorf("ASIN cannot be empty")
	}
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{"asin": asin, "method": "SearchBookByASIN"})

	formatID := readingFormatIDFromCtx(ctx)
	edition, err := c.searchLegacyASINEdition(ctx, asin, formatID)
	if err != nil {
		log.Error("Failed to search book by ASIN", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("failed to search book by ASIN: %w", err)
	}
	if edition == nil {
		return nil, nil
	}

	bookID := asinScalarID(edition.Book.ID)
	editionID := asinScalarID(edition.ID)
	if bookID == "" {
		return nil, fmt.Errorf("invalid ASIN response: book is missing an ID")
	}
	if edition.Book.Title == "" {
		return nil, fmt.Errorf("invalid ASIN response: book is missing a title")
	}
	if editionID == "" {
		return nil, fmt.Errorf("invalid ASIN response: edition is missing an ID")
	}

	book := &models.HardcoverBook{
		ID: bookID, Title: edition.Book.Title, BookStatusID: edition.Book.BookStatusID,
		EditionID:     editionID,
		EditionASIN:   asinOptionalString(edition.ASIN),
		EditionISBN13: asinOptionalString(edition.ISBN13),
		EditionISBN10: asinOptionalString(edition.ISBN10),
	}
	if canonicalID := asinScalarID(edition.Book.CanonicalID); canonicalID != "" {
		if id, err := strconv.Atoi(canonicalID); err == nil {
			book.CanonicalID = &id
		}
	}
	if book.EditionASIN == "" {
		book.EditionASIN = extractASINFromLookupMappings(edition.BookMappings)
	}
	return book, nil
}

// searchLegacyASINEdition runs the legacy ASIN lookup used by mismatch export
// and edition duplicate checks. It roots at editions or book_mappings rather
// than books so Hardcover does not have to filter books through a nested
// editions relationship. Audiobooks use the configured region's Audible
// mapping; ebooks retain their bare editions.asin and mapping matches.
func (c *Client) searchLegacyASINEdition(ctx context.Context, asin string, formatID int) (*asinLookupEdition, error) {
	if formatID == models.ReadingFormatID("audiobook") {
		query := `
query BookByASIN($asin_us: String!, $format_id: Int!) {
  book_mappings(
    where: {
      _and: [
        {external_id: {_eq: $asin_us}},
        {platform: {name: {_eq: "Audible"}}},
        {edition: {reading_format_id: {_eq: $format_id}}}
      ]
    },
    limit: 1
  ) {
    edition {
      id
      asin
      isbn_13
      isbn_10
      reading_format_id
      book { id title book_status_id canonical_id }
      book_mappings { external_id platform { name } }
    }
  }
}`
		var response struct {
			Mappings []asinLookupMappingRow `json:"book_mappings"`
		}
		variables := map[string]interface{}{
			"asin_us":   asin + ":" + getAudnexRegionFromCtx(ctx),
			"format_id": formatID,
		}
		if err := c.GraphQLQuery(ctx, query, variables, &response); err != nil {
			return nil, err
		}
		if response.Mappings == nil {
			return nil, fmt.Errorf("invalid ASIN response: book_mappings field is missing")
		}
		for _, row := range response.Mappings {
			if row.Edition != nil {
				return row.Edition, nil
			}
		}
		return nil, nil
	}

	query := `
query BookByASIN($asin: String!, $asin_us: String!, $format_id: Int!) {
  editions(
    where: {
      _and: [
        {reading_format_id: {_eq: $format_id}},
        {_or: [
          {asin: {_eq: $asin}},
          {book_mappings: {external_id: {_eq: $asin}, platform: {name: {_eq: "Audible"}}}},
          {book_mappings: {external_id: {_eq: $asin_us}, platform: {name: {_eq: "Audible"}}}}
        ]}
      ]
    },
    limit: 1
  ) {
    id
    asin
    isbn_13
    isbn_10
    reading_format_id
    book { id title book_status_id canonical_id }
    book_mappings { external_id platform { name } }
  }
}`
	var response struct {
		Editions []asinLookupEdition `json:"editions"`
	}
	variables := map[string]interface{}{
		"asin":      asin,
		"asin_us":   asin + ":" + getAudnexRegionFromCtx(ctx),
		"format_id": formatID,
	}
	if err := c.GraphQLQuery(ctx, query, variables, &response); err != nil {
		return nil, err
	}
	if response.Editions == nil {
		return nil, fmt.Errorf("invalid ASIN response: editions field is missing")
	}
	if len(response.Editions) == 0 {
		return nil, nil
	}
	return &response.Editions[0], nil
}

func extractASINFromLookupMappings(mappings []asinLookupMapping) string {
	for _, mapping := range mappings {
		if !strings.EqualFold(mapping.Platform.Name, "audible") && !strings.EqualFold(mapping.Platform.Name, "amazon") {
			continue
		}
		if mapping.ExternalID == "" {
			continue
		}
		if index := strings.LastIndex(mapping.ExternalID, ":"); index > 0 {
			return mapping.ExternalID[:index]
		}
		return mapping.ExternalID
	}
	return ""
}

// searchBookByISBN is a helper function to search for a book by ISBN (13 or 10)
func (c *Client) searchBookByISBN(ctx context.Context, isbnField, rawISBN string) (*models.HardcoverBook, error) {
	// Normalize the ISBN (strip separators, uppercase a trailing X) with the
	// shared helper so every caller matches Hardcover's stored form.
	normalizedISBN := isbn.Normalize(rawISBN)
	if normalizedISBN == "" {
		return nil, fmt.Errorf("ISBN cannot be empty")
	}

	// Create logger with context
	log := c.logger.With(map[string]interface{}{
		"isbn":       rawISBN,
		"isbn_field": isbnField,
		"method":     "searchBookByISBN",
	})

	// Define the GraphQL query (always format-aware via numeric format_id, default to audiobook id=2)
	formatID := readingFormatIDFromCtx(ctx)
	query := fmt.Sprintf(`
    query BookByISBN($isbn: String!, $format_id: Int!) {
      books(
        where: { 
          editions: { 
            _and: [
              {%s: {_eq: $isbn}}, 
              {reading_format: {id: {_eq: $format_id}}}
            ]
          } 
        },
        limit: 1
      ) {
        id
        title
        book_status_id
        canonical_id
        editions(
          where: { 
            _and: [
              {%s: {_eq: $isbn}},
              {reading_format: {id: {_eq: $format_id}}}
            ]
          },
          limit: 1
        ) {
          id
          asin
          isbn_13
          isbn_10
          reading_format_id
          audio_seconds
          book_mappings {
            external_id
            platform { name }
          }
        }
      }
    }`, isbnField, isbnField)

	// Define the response structure to match the actual API response
	type Edition struct {
		ID              json.Number `json:"id"`
		ASIN            *string     `json:"asin"`
		ISBN13          *string     `json:"isbn_13"`
		ISBN10          *string     `json:"isbn_10"`
		ReadingFormatID *int        `json:"reading_format_id"`
		AudioSeconds    *int        `json:"audio_seconds"`
		BookMappings    []struct {
			ExternalID string `json:"external_id"`
			Platform   struct {
				Name string `json:"name"`
			} `json:"platform"`
		} `json:"book_mappings"`
	}

	type Book struct {
		ID           json.Number `json:"id"`
		Title        string      `json:"title"`
		BookStatusID int         `json:"book_status_id"`
		CanonicalID  *string     `json:"canonical_id"`
		Editions     []*Edition  `json:"editions"`
	}

	// The GraphQL response is already unwrapped by the client, so we expect just
	// the books array. Keep it raw until presence and shape are validated: a
	// missing or malformed books field is an API failure, not a not-found result.
	var rawResult struct {
		Books json.RawMessage `json:"books"`
	}

	// Execute the GraphQL query
	vars := map[string]interface{}{
		"isbn":      normalizedISBN,
		"format_id": formatID,
	}
	err := c.GraphQLQuery(ctx, query, vars, &rawResult)
	var books []*Book
	if err == nil {
		if len(rawResult.Books) == 0 || string(rawResult.Books) == "null" {
			err = fmt.Errorf("invalid ISBN response: books field is missing")
		} else if unmarshalErr := json.Unmarshal(rawResult.Books, &books); unmarshalErr != nil {
			err = fmt.Errorf("invalid ISBN response: books field: %w", unmarshalErr)
		}
	}

	// Debug: Log the result after unmarshaling
	resultJSON, _ := json.Marshal(rawResult)
	log.Debug("GraphQL query result", map[string]interface{}{
		"result":      string(resultJSON),
		"books_count": len(books),
	})

	if len(books) > 0 {
		book := books[0]
		if book == nil {
			err = fmt.Errorf("invalid ISBN response: book is null")
		}
		editionsCount := 0
		if book != nil && book.Editions != nil {
			editionsCount = len(book.Editions)
		}
		log.Debug("First book in result", map[string]interface{}{
			"book_id": func() string {
				if book == nil {
					return ""
				}
				return book.ID.String()
			}(),
			"title": func() string {
				if book == nil {
					return ""
				}
				return book.Title
			}(),
			"editions": editionsCount,
		})
		if editionsCount > 0 && book.Editions[0] != nil {
			edition := book.Editions[0]
			log.Debug("First edition", map[string]interface{}{
				"edition_id": edition.ID,
				"isbn_13":    edition.ISBN13,
				"isbn_10":    edition.ISBN10,
				"format_id":  edition.ReadingFormatID,
				"audio_secs": edition.AudioSeconds,
			})
		}
	}

	if err != nil {
		log.Error("Failed to search book by ISBN", map[string]interface{}{
			"error": err.Error(),
			"isbn":  rawISBN,
		})
		return nil, fmt.Errorf("failed to search book by ISBN: %w", err)
	}

	// Check if any books were found
	if len(books) == 0 {
		log.Debug("No books found with the given ISBN", map[string]interface{}{
			"isbn": rawISBN,
		})
		return nil, nil
	}

	bookData := books[0]
	if bookData.ID.String() == "" {
		return nil, fmt.Errorf("invalid ISBN response: book is missing an ID")
	}
	if bookData.Title == "" {
		return nil, fmt.Errorf("invalid ISBN response: book is missing a title")
	}

	// Check if we have any editions
	if len(bookData.Editions) == 0 {
		return nil, fmt.Errorf("invalid ISBN response: book %s has no editions", bookData.ID.String())
	}

	edition := bookData.Editions[0]
	if edition == nil || edition.ID.String() == "" {
		return nil, fmt.Errorf("invalid ISBN response: edition is missing an ID")
	}
	hcBook := &models.HardcoverBook{
		ID:           bookData.ID.String(),
		Title:        bookData.Title,
		EditionID:    edition.ID.String(),
		BookStatusID: bookData.BookStatusID,
	}

	// Handle optional CanonicalID
	if bookData.CanonicalID != nil && *bookData.CanonicalID != "" {
		// Convert string to int for CanonicalID field which expects *int
		canonicalID, err := strconv.Atoi(*bookData.CanonicalID)
		if err == nil {
			hcBook.CanonicalID = &canonicalID
		} else {
			log.Error("Failed to search book by ISBN", map[string]interface{}{
				"error": err.Error(),
				"isbn":  rawISBN,
			})
			log.Warn("Failed to parse canonical_id as integer", map[string]interface{}{
				"error":        err.Error(),
				"canonical_id": *bookData.CanonicalID,
			})
		}
	}

	// Set optional fields if they exist
	if edition.ASIN != nil && *edition.ASIN != "" {
		hcBook.EditionASIN = *edition.ASIN
	}
	if hcBook.EditionASIN == "" {
		for _, bm := range edition.BookMappings {
			name := strings.ToLower(bm.Platform.Name)
			if name == "audible" || name == "amazon" {
				externalID := bm.ExternalID
				if idx := strings.LastIndex(externalID, ":"); idx > 0 {
					externalID = externalID[:idx]
				}
				hcBook.EditionASIN = externalID
				break
			}
		}
	}
	if edition.ISBN13 != nil && *edition.ISBN13 != "" {
		hcBook.EditionISBN13 = *edition.ISBN13
	}
	if edition.ISBN10 != nil && *edition.ISBN10 != "" {
		hcBook.EditionISBN10 = *edition.ISBN10
	}

	log.Debug("Successfully found book by ISBN", map[string]interface{}{
		"book_id":    hcBook.ID,
		"edition_id": hcBook.EditionID,
	})

	return hcBook, nil
}

// searchBooksWithLimit searches for books in the Hardcover database using GraphQL with a limit
// This is a helper function for SearchBooks
func (c *Client) searchBooksWithLimit(ctx context.Context, query string, limit int) ([]models.SearchResult, error) {
	// Ensure the logger is initialized
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{
		"operation": "search_books",
		"query":     query,
	})

	// Define the GraphQL query
	searchQuery := `
		query SearchBooks($query: String!, $perPage: Int) {
			search(query: $query, per_page: $perPage) {
				error
				results
			}
		}`

	// Set up variables for the query
	variables := map[string]interface{}{
		"query":   query,
		"perPage": limit, // Honor requested limit
	}

	// Define the response structure
	var response struct {
		Search struct {
			Error   string          `json:"error"`
			Results json.RawMessage `json:"results"`
		} `json:"search"`
	}

	// Execute the GraphQL query
	c.debugRequestIntent(c.logger, "Searching for books using GraphQL", map[string]interface{}{
		"query": query,
	})
	err := c.GraphQLQuery(ctx, searchQuery, variables, &response)
	if err != nil {
		c.logger.Error("Failed to execute search query", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to execute search query: %w", err)
	}

	// Check for API-level errors
	if response.Search.Error != "" {
		errMsg := fmt.Sprintf("search API error: %s", response.Search.Error)
		c.logger.Error("Search API returned an error", map[string]interface{}{
			"error": response.Search.Error,
		})
		return nil, errors.New(errMsg)
	}

	// Log the raw response for debugging
	c.logger.Debug("Raw search response", map[string]interface{}{
		"raw_response": string(response.Search.Results),
	})

	// Parse the results
	var searchResults []models.SearchResult
	if len(response.Search.Results) > 0 {
		// Define the structure of the search results from the API
		var apiResponse struct {
			Hits []struct {
				Document struct {
					ID          string          `json:"id"`
					Title       string          `json:"title"`
					Slug        string          `json:"slug"`
					ReleaseDate json.RawMessage `json:"release_date"`
					Image       struct {
						URL string `json:"url"`
					} `json:"image"`
					Contributions json.RawMessage `json:"contributions"`
				} `json:"document"`
			} `json:"hits"`
		}

		// Try to unmarshal the API response
		if err := json.Unmarshal(response.Search.Results, &apiResponse); err != nil {
			log.Error("Failed to parse search results", map[string]interface{}{
				"error": err.Error(),
			})
			return nil, fmt.Errorf("failed to parse search results: %w", err)
		}

		// Process the search results
		for _, hit := range apiResponse.Hits {
			res := models.SearchResult{
				ID:          hit.Document.ID,
				Title:       hit.Document.Title,
				Type:        "book",
				Image:       hit.Document.Image.URL,
				Slug:        hit.Document.Slug,
				ReleaseDate: searchDocumentReleaseDate(hit.Document.ReleaseDate),
			}
			res.Authors = searchDocumentAuthors(hit.Document.Contributions)
			if res.Slug != "" {
				log.Debug("Parsed slug from search result", map[string]interface{}{"book_id": res.ID, "slug": res.Slug})
			}
			searchResults = append(searchResults, res)
		}
	}

	// Log the search results for debugging
	resultIDs := make([]string, 0, len(searchResults))
	for _, r := range searchResults {
		resultIDs = append(resultIDs, fmt.Sprintf("%s (%s)", r.ID, r.Title))
	}

	log.Debug("Successfully searched for books", map[string]interface{}{
		"count":   len(searchResults),
		"results": resultIDs,
	})

	if len(searchResults) > 0 {
		log.Debug("First search result details", map[string]interface{}{
			"id":    searchResults[0].ID,
			"title": searchResults[0].Title,
			"type":  searchResults[0].Type,
			"image": searchResults[0].Image,
		})
	}

	return searchResults, nil
}

// searchDocumentAuthors extracts authors from a search document's contributions
// using the same role rule as GetBookByID: only contributions whose role
// contains "author" count. It returns nil when the document has no usable
// contributions, so callers fall back to a full book lookup.
func searchDocumentAuthors(raw json.RawMessage) []models.Author {
	if len(raw) == 0 {
		return nil
	}
	var contributions []struct {
		Contribution *string `json:"contribution"`
		Author       struct {
			ID   json.RawMessage `json:"id"`
			Name string          `json:"name"`
		} `json:"author"`
	}
	if err := json.Unmarshal(raw, &contributions); err != nil {
		return nil
	}
	var authors []models.Author
	for _, contribution := range contributions {
		if contribution.Contribution == nil || contribution.Author.Name == "" ||
			!strings.Contains(strings.ToLower(*contribution.Contribution), "author") {
			continue
		}
		var authorID string
		if len(contribution.Author.ID) > 0 {
			// Search IDs may be strings, including nonnumeric identifiers, or
			// JSON numbers. Preserve either form without float conversion.
			if err := json.Unmarshal(contribution.Author.ID, &authorID); err != nil {
				var number json.Number
				if err := json.Unmarshal(contribution.Author.ID, &number); err != nil {
					return nil
				}
				authorID = number.String()
			}
		}
		authors = append(authors, models.Author{ID: authorID, Name: contribution.Author.Name})
	}
	return authors
}

func searchDocumentReleaseDate(raw json.RawMessage) string {
	var releaseDate string
	if err := json.Unmarshal(raw, &releaseDate); err != nil {
		return ""
	}
	return releaseDate
}

// DatesReadInput represents the input for date-related fields when creating or updating a user book read entry
type DatesReadInput struct {
	Action          *string `json:"action,omitempty"`
	EditionID       *int64  `json:"edition_id,omitempty"`
	FinishedAt      *string `json:"finished_at,omitempty"`
	ID              *int64  `json:"id,omitempty"`
	StartedAt       *string `json:"started_at,omitempty"`
	ProgressSeconds *int    `json:"progress_seconds,omitempty"`
	ReadingFormatID *int    `json:"reading_format_id,omitempty"`
}

// InsertUserBookReadInput represents the input for creating a new user book read entry
type InsertUserBookReadInput struct {
	UserBookID int64          `json:"user_book_id"`
	DatesRead  DatesReadInput `json:"user_book_read"`
}

// InsertUserBookRead creates a new user book read entry in Hardcover
func (c *Client) InsertUserBookRead(ctx context.Context, input InsertUserBookReadInput) (int, error) {
	if c.dryRun {
		c.logSkippedMutation("InsertUserBookRead")
		return 0, nil
	}

	const mutation = `
	mutation InsertUserBookRead($user_book_id: Int!, $user_book_read: DatesReadInput!) {
	  insert_user_book_read(
		user_book_id: $user_book_id,
		user_book_read: $user_book_read
	  ) {
		id
		error
	  }
	}`

	// Validate input
	if input.UserBookID == 0 {
		return 0, fmt.Errorf("%w: user_book_id is required", ErrInvalidInput)
	}

	// Prepare variables - only include fields that are supported by the API
	userBookRead := make(map[string]interface{})

	// Only include non-nil fields in the user_book_read object
	if input.DatesRead.EditionID != nil {
		userBookRead["edition_id"] = input.DatesRead.EditionID
	}
	if input.DatesRead.FinishedAt != nil {
		userBookRead["finished_at"] = input.DatesRead.FinishedAt
	}
	if input.DatesRead.ID != nil {
		userBookRead["id"] = input.DatesRead.ID
	}
	if input.DatesRead.StartedAt != nil {
		userBookRead["started_at"] = input.DatesRead.StartedAt
	}
	if input.DatesRead.ProgressSeconds != nil {
		userBookRead["progress_seconds"] = input.DatesRead.ProgressSeconds
	}
	if input.DatesRead.ReadingFormatID != nil {
		userBookRead["reading_format_id"] = input.DatesRead.ReadingFormatID
	}

	variables := map[string]interface{}{
		"user_book_id":   input.UserBookID,
		"user_book_read": userBookRead,
	}

	// Execute the mutation
	var result struct {
		InsertUserBookRead *struct {
			ID    int     `json:"id"`
			Error *string `json:"error"`
		} `json:"insert_user_book_read"`
	}

	if err := c.executeGraphQLQuery(ctx, mutation, variables, &result); err != nil {
		return 0, fmt.Errorf("failed to insert user book read: %w", err)
	}

	// Check if the response is null
	if result.InsertUserBookRead == nil {
		return 0, fmt.Errorf("failed to insert user book read: received null response")
	}

	// Check for errors in the response
	if result.InsertUserBookRead.Error != nil {
		return 0, fmt.Errorf("failed to insert user book read: %s", *result.InsertUserBookRead.Error)
	}

	return result.InsertUserBookRead.ID, nil
}

// UpdateUserBookStatusInput represents the input for updating a user book status
type UpdateUserBookStatusInput struct {
	ID       int64  `json:"id"`
	StatusID int    `json:"status_id"`
	Status   string `json:"status,omitempty"`
}

// UpdateUserBookStatus updates the status of a user book in Hardcover
func (c *Client) UpdateUserBookStatus(ctx context.Context, input UpdateUserBookStatusInput) error {
	if c.dryRun {
		c.logSkippedMutation("UpdateUserBookStatus")
		return nil
	}

	const mutation = `
	mutation UpdateUserBookStatus($id: Int!, $status_id: Int!) {
	  update_user_book(id: $id, object: { status_id: $status_id }) {
		id
		error
	  }
	}`

	// Validate input
	if input.ID == 0 {
		return fmt.Errorf("%w: id is required", ErrInvalidInput)
	}
	if input.StatusID == 0 && input.Status == "" {
		return fmt.Errorf("%w: either status_id or status is required", ErrInvalidInput)
	}

	// If status is provided but status_id is not, map the status to status_id
	if input.StatusID == 0 && input.Status != "" {
		switch strings.ToUpper(input.Status) {
		case "WANT_TO_READ":
			input.StatusID = 1
		case "READING":
			input.StatusID = 2
		case "READ", "FINISHED":
			input.StatusID = 3
		default:
			return fmt.Errorf("%w: invalid status: %s", ErrInvalidInput, input.Status)
		}
	}

	// Prepare variables
	variables := map[string]interface{}{
		"id":        input.ID,
		"status_id": input.StatusID,
	}

	// Execute the mutation
	var result struct {
		UpdateUserBook *struct {
			ID    int     `json:"id"`
			Error *string `json:"error"`
		} `json:"update_user_book"`
	}

	if err := c.executeGraphQLQuery(ctx, mutation, variables, &result); err != nil {
		return fmt.Errorf("failed to update user book status: %w", err)
	}

	// Check if the result is nil (user book not found)
	if result.UpdateUserBook == nil {
		return fmt.Errorf("failed to update user book status: user book not found")
	}

	// Check for errors in the response
	if result.UpdateUserBook.Error != nil {
		return fmt.Errorf("failed to update user book status: %s", *result.UpdateUserBook.Error)
	}

	return nil
}

// UpdateUserBookEdition updates the edition_id of a user book in Hardcover
func (c *Client) UpdateUserBookEdition(ctx context.Context, userBookID, editionID int) error {
	if c.dryRun {
		c.logSkippedMutation("UpdateUserBookEdition")
		return nil
	}

	const mutation = `
	mutation UpdateUserBookEdition($id: Int!, $edition_id: Int!) {
	  update_user_book(id: $id, object: { edition_id: $edition_id }) {
		id
		error
	  }
	}`

	var result struct {
		UpdateUserBook *struct {
			ID    int     `json:"id"`
			Error *string `json:"error"`
		} `json:"update_user_book"`
	}

	variables := map[string]interface{}{
		"id":         userBookID,
		"edition_id": editionID,
	}

	if err := c.executeGraphQLQuery(ctx, mutation, variables, &result); err != nil {
		return fmt.Errorf("failed to update user book edition: %w", err)
	}

	if result.UpdateUserBook == nil {
		return fmt.Errorf("failed to update user book edition: user book not found")
	}

	if result.UpdateUserBook.Error != nil {
		return fmt.Errorf("failed to update user book edition: %s", *result.UpdateUserBook.Error)
	}

	return nil
}

// GetUserBookReadsInput represents the input for querying user book reads
type GetUserBookReadsInput struct {
	UserBookID int64  `json:"user_book_id"`
	Status     string `json:"status,omitempty"` // "unfinished" or "finished"
}

// UserBookRead represents a user's reading progress for a book
type UserBookRead struct {
	ID              int64   `json:"id"`
	UserBookID      int64   `json:"user_book_id"`
	Progress        float64 `json:"progress"`
	ProgressSeconds *int    `json:"progress_seconds"`
	StartedAt       *string `json:"started_at"`
	FinishedAt      *string `json:"finished_at"`
	EditionID       *int64  `json:"edition_id"`
}

// GetUserBookReads retrieves the reading progress for a user book
func (c *Client) GetUserBookReads(ctx context.Context, input GetUserBookReadsInput) ([]UserBookRead, error) {
	// Validate input
	if input.UserBookID == 0 {
		return nil, fmt.Errorf("%w: user_book_id is required", ErrInvalidInput)
	}

	// If Status is empty, fetch all reads without filtering on finished_at
	if input.Status == "" {
		queryAll := `
        query GetUserBookReadsAll($user_book_id: Int!) {
          user_book_reads(
            where: { 
              user_book_id: { _eq: $user_book_id }
            },
            order_by: { id: desc }
          ) {
            id
            user_book_id
            progress
            progress_seconds
            started_at
            finished_at
            edition_id
          }
        }`

		variables := map[string]interface{}{
			"user_book_id": input.UserBookID,
		}

		var result struct {
			UserBookReads []UserBookRead `json:"user_book_reads"`
		}

		if err := c.executeGraphQLQuery(ctx, queryAll, variables, &result); err != nil {
			return nil, fmt.Errorf("failed to get user book reads: %w", err)
		}
		return result.UserBookReads, nil
	}

	// Otherwise, preserve existing behavior and filter by unfinished when requested
	queryFiltered := `
    query GetUserBookReads($user_book_id: Int!, $is_unfinished: Boolean) {
      user_book_reads(
        where: { 
          user_book_id: { _eq: $user_book_id },
          finished_at: { _is_null: $is_unfinished }
        },
        order_by: { id: desc }
      ) {
        id
        user_book_id
        progress
        progress_seconds
        started_at
        finished_at
        edition_id
      }
    }`

	// Determine if we're filtering for unfinished reads
	isUnfinished := input.Status == "unfinished"

	variables := map[string]interface{}{
		"user_book_id":  input.UserBookID,
		"is_unfinished": isUnfinished,
	}

	var result struct {
		UserBookReads []UserBookRead `json:"user_book_reads"`
	}

	if err := c.executeGraphQLQuery(ctx, queryFiltered, variables, &result); err != nil {
		return nil, fmt.Errorf("failed to get user book reads: %w", err)
	}

	return result.UserBookReads, nil
}

// GetCurrentUserIDResponse represents the response from the me query
type GetCurrentUserIDResponse struct {
	Data struct {
		Me []struct {
			ID       int    `json:"id"`
			Username string `json:"username"`
		} `json:"me"`
	} `json:"data"`
}

// RawGetCurrentUserIDResponse represents the raw response from the me query
type RawGetCurrentUserIDResponse struct {
	Data struct {
		Me []struct {
			ID       int    `json:"id"`
			Username string `json:"username"`
		} `json:"me"`
	} `json:"data"`
}

// MeQuery represents the GraphQL query for getting the current user
type MeQuery struct {
	Me []struct {
		ID       int    `json:"id"`
		Username string `json:"username"`
	} `json:"me"`
}

// CheckExistingFinishedReadInput represents the input for checking if a user book has any finished reads
type CheckExistingFinishedReadInput struct {
	UserBookID int `json:"user_book_id"`
}

// CheckExistingFinishedReadResult represents the result of checking for finished reads
type CheckExistingFinishedReadResult struct {
	HasFinishedRead bool    `json:"has_finished_read"`
	LastFinishedAt  *string `json:"last_finished_at,omitempty"`
}

// CheckExistingUserBookReadInput represents the input for checking an existing user book read
type CheckExistingUserBookReadInput struct {
	UserBookID int    `json:"user_book_id"`
	Date       string `json:"date"` // Format: YYYY-MM-DD
}

// ExistingUserBookRead represents an existing user book read entry
// with fields needed for updates
type ExistingUserBookRead struct {
	ID              int     `json:"id"`
	EditionID       *int    `json:"edition_id"`
	ReadingFormatID *int    `json:"reading_format_id"`
	ProgressSeconds *int    `json:"progress_seconds"`
	StartedAt       *string `json:"started_at"`
}

// CheckExistingUserBookReadResult represents the result of checking for an existing user book read
type CheckExistingUserBookReadResult struct {
	ID              int     `json:"id"`
	EditionID       *int    `json:"edition_id"`
	ReadingFormatID *int    `json:"reading_format_id"`
	ProgressSeconds *int    `json:"progress_seconds"`
	StartedAt       *string `json:"started_at"`
}

// UpdateUserBookReadInput represents the input for updating a user book read entry
type UpdateUserBookReadInput struct {
	ID     int64                  `json:"id"`
	Object map[string]interface{} `json:"object"`
}

// UpdateUserBookReadResponse represents the response from updating a user book read entry
type UpdateUserBookReadResponse struct {
	UpdateUserBookRead struct {
		Returning []struct {
			ID int64 `json:"id"`
		} `json:"returning"`
	} `json:"update_user_book_read"`
}

// CheckExistingUserBookRead checks if there's an existing user book read entry for the given date
func (c *Client) CheckExistingUserBookRead(ctx context.Context, input CheckExistingUserBookReadInput) (*CheckExistingUserBookReadResult, error) {
	log := logger.WithContext(map[string]interface{}{
		"method":       "CheckExistingUserBookRead",
		"user_book_id": input.UserBookID,
		"date":         input.Date,
	})

	// Define the GraphQL query
	const query = `
		query CheckExistingUserBookRead($userBookId: Int!, $date: date!) {
			user_book_reads(
				where: {
					user_book_id: {_eq: $userBookId},
					created_at: {_gte: $date, _lt: $date::date + interval '1 day'}
				},
				order_by: {created_at: desc},
				limit: 1
			) {
				id
				edition_id
				reading_format_id
				progress_seconds
				started_at
			}
		}`

	// Define the response structure
	var response struct {
		UserBookReads []struct {
			ID              int     `json:"id"`
			EditionID       *int    `json:"edition_id"`
			ReadingFormatID *int    `json:"reading_format_id"`
			ProgressSeconds *int    `json:"progress_seconds"`
			StartedAt       *string `json:"started_at"`
		} `json:"user_book_reads"`
	}

	vars := map[string]interface{}{
		"userBookId": input.UserBookID,
		"date":       input.Date,
	}

	// Execute the query
	err := c.executeGraphQLOperation(ctx, queryOperation, query, vars, &response)
	if err != nil {
		log.Error("Failed to execute GraphQL query", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to check for existing user book read: %w", err)
	}

	// Check if we found a matching user book read
	if len(response.UserBookReads) > 0 {
		read := response.UserBookReads[0]
		return &CheckExistingUserBookReadResult{
			ID:              read.ID,
			EditionID:       read.EditionID,
			ReadingFormatID: read.ReadingFormatID,
			ProgressSeconds: read.ProgressSeconds,
			StartedAt:       read.StartedAt,
		}, nil
	}

	log.Debug("No existing read entry found for today", nil)
	return nil, nil
}

// UpdateUserBookRead updates an existing user book read entry
func (c *Client) UpdateUserBookRead(ctx context.Context, input UpdateUserBookReadInput) (bool, error) {
	if c.dryRun {
		c.logSkippedMutation("UpdateUserBookRead")
		return true, nil
	}

	c.debugRequestIntent(c.logger, "Updating user book read", map[string]interface{}{
		"id":     input.ID,
		"object": input.Object,
	})

	// Convert the input to JSON for the mutation
	updateObj, err := json.Marshal(input.Object)
	if err != nil {
		c.logger.Error("Failed to marshal update object", map[string]interface{}{
			"error": err.Error(),
		})
		return false, fmt.Errorf("failed to marshal update object: %w", err)
	}

	// Define the mutation to match the legacy implementation
	mutation := `
		mutation UpdateUserBookRead($id: Int!, $object: DatesReadInput!) {
		  update_user_book_read(id: $id, object: $object) {
			id
			error
			user_book_read {
			  id
			  progress_seconds
			  started_at
			  finished_at
			}
		  }
		}`

	// Convert the update object to a DatesReadInput to ensure only valid fields are included
	var datesReadInput DatesReadInput
	if err := json.Unmarshal(updateObj, &datesReadInput); err != nil {
		c.logger.Error("Failed to unmarshal update object to DatesReadInput", map[string]interface{}{
			"error": err.Error(),
		})
		return false, fmt.Errorf("failed to unmarshal update object: %w", err)
	}

	// Convert back to a map to use in the GraphQL variables
	updateObjMap := make(map[string]interface{})
	if datesReadInput.Action != nil {
		updateObjMap["action"] = datesReadInput.Action
	}
	if datesReadInput.EditionID != nil {
		updateObjMap["edition_id"] = datesReadInput.EditionID
	}
	if _, provided := input.Object["finished_at"]; provided {
		// Explicit null reopens a read; an omitted field must leave it unchanged.
		updateObjMap["finished_at"] = datesReadInput.FinishedAt
	}
	if datesReadInput.ID != nil {
		updateObjMap["id"] = datesReadInput.ID
	}
	if datesReadInput.StartedAt != nil {
		updateObjMap["started_at"] = datesReadInput.StartedAt
	}
	if datesReadInput.ProgressSeconds != nil {
		updateObjMap["progress_seconds"] = datesReadInput.ProgressSeconds
	}

	// Define the result type
	var result struct {
		UpdateUserBookRead struct {
			ID           int     `json:"id"`
			Error        *string `json:"error"`
			UserBookRead *struct {
				ID              int     `json:"id"`
				ProgressSeconds int     `json:"progress_seconds"`
				StartedAt       string  `json:"started_at"`
				FinishedAt      *string `json:"finished_at"`
			} `json:"user_book_read"`
		} `json:"update_user_book_read"`
	}

	vars := map[string]interface{}{
		"id":     input.ID,
		"object": updateObjMap,
	}

	err = c.executeGraphQLMutation(ctx, mutation, vars, &result)
	if err != nil {
		c.logger.Error("Failed to execute update mutation", map[string]interface{}{
			"error": err.Error(),
		})
		return false, fmt.Errorf("failed to execute update mutation: %w", err)
	}

	// Check for errors in the response
	if result.UpdateUserBookRead.Error != nil {
		errMsg := *result.UpdateUserBookRead.Error
		c.logger.Error("Error in update_user_book_read response", map[string]interface{}{
			"error": errMsg,
		})
		return false, fmt.Errorf("update error: %s", errMsg)
	}

	// The API sometimes returns success with user_book_read: null
	// In this case, we'll assume the update was successful
	if result.UpdateUserBookRead.UserBookRead == nil {
		c.logger.Debug("Successfully updated user book read (no user_book_read in response but no error)", map[string]interface{}{
			"id": input.ID,
		})
		return true, nil
	}

	updatedID := result.UpdateUserBookRead.UserBookRead.ID
	c.logger.Debug("Successfully updated user book read entry", map[string]interface{}{
		"updated_id": updatedID,
	})

	return true, nil
}

// DeleteUserBookRead deletes a user book read entry by its ID.
func (c *Client) DeleteUserBookRead(ctx context.Context, id int64) error {
	if c.dryRun {
		c.logSkippedMutation("DeleteUserBookRead")
		return nil
	}

	const mutation = `
	mutation DeleteUserBookReadByID($id: Int!) {
	  delete_user_book_read(id: $id) {
		id
	  }
	}`

	variables := map[string]interface{}{
		"id": id,
	}

	var result struct {
		DeleteUserBookRead *struct {
			ID int64 `json:"id"`
		} `json:"delete_user_book_read"`
	}

	if err := c.executeGraphQLQuery(ctx, mutation, variables, &result); err != nil {
		return fmt.Errorf("failed to delete user book read: %w", err)
	}

	return nil
}

// GetEditionByISBN13 retrieves an edition by its ISBN-13
func (c *Client) GetEditionByISBN13(ctx context.Context, isbn13 string) (*models.Edition, error) {
	// First try to find the book by ISBN-13
	book, err := c.SearchBookByISBN13(ctx, isbn13)
	if err != nil {
		return nil, fmt.Errorf("failed to find book by ISBN-13: %w", err)
	}

	if book == nil || book.ID == "" {
		return nil, fmt.Errorf("%w: no book found with ISBN-13: %s", models.ErrEditionNotFound, isbn13)
	}

	// Check if we have an edition ID
	if book.EditionID == "" {
		return nil, fmt.Errorf("%w: no edition found for book with ID: %s", models.ErrEditionNotFound, book.ID)
	}

	// Create an Edition from the embedded fields in HardcoverBook
	edition := &models.Edition{
		ID:     book.EditionID,
		BookID: book.ID,
		Title:  book.Title,
		ASIN:   book.EditionASIN,
		ISBN13: book.EditionISBN13,
		ISBN10: book.EditionISBN10,
	}

	return edition, nil
}

// GetEditionByISBN10 retrieves an edition by its ISBN-10. It mirrors
// GetEditionByISBN13: the search is audiobook-format aware and returns the
// first matching book, and the edition's book is the book of that search hit.
func (c *Client) GetEditionByISBN10(ctx context.Context, isbn10 string) (*models.Edition, error) {
	book, err := c.SearchBookByISBN10(ctx, isbn10)
	if err != nil {
		return nil, fmt.Errorf("failed to find book by ISBN-10: %w", err)
	}

	if book == nil || book.ID == "" {
		return nil, fmt.Errorf("%w: no book found with ISBN-10: %s", models.ErrEditionNotFound, isbn10)
	}

	if book.EditionID == "" {
		return nil, fmt.Errorf("%w: no edition found for book with ID: %s", models.ErrEditionNotFound, book.ID)
	}

	return &models.Edition{
		ID:     book.EditionID,
		BookID: book.ID,
		Title:  book.Title,
		ASIN:   book.EditionASIN,
		ISBN13: book.EditionISBN13,
		ISBN10: book.EditionISBN10,
	}, nil
}

// GetEditionByASIN retrieves an edition by its ASIN
func (c *Client) GetEditionByASIN(ctx context.Context, asin string) (*models.Edition, error) {
	// Ensure the logger is initialized
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{
		"method": "GetEditionByASIN",
		"asin":   asin,
	})

	// First try to find the book by ASIN
	book, err := c.SearchBookByASIN(ctx, asin)
	if err != nil {
		return nil, fmt.Errorf("failed to find book by ASIN: %w", err)
	}

	if book == nil || book.ID == "" {
		return nil, fmt.Errorf("%w: no book found with ASIN: %s", models.ErrEditionNotFound, asin)
	}

	// Get the edition ID from the book's EditionID field
	editionID := book.EditionID
	log.Debug("Using edition ID from book", map[string]interface{}{
		"book_id":    book.ID,
		"edition_id": editionID,
	})

	// If no edition ID is available, return an error
	if editionID == "" {
		log.Error("No edition ID found in book data", map[string]interface{}{
			"book_id": book.ID,
			"asin":    asin,
		})
		return nil, fmt.Errorf("%w: no edition ID found for book with ASIN: %s", models.ErrEditionNotFound, asin)
	}

	// Then get the edition details
	edition, err := c.GetEdition(ctx, editionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get edition: %w", err)
	}

	return edition, nil
}

// GetEdition retrieves edition details including book_id for a given edition_id
func (c *Client) GetEdition(ctx context.Context, editionID string) (*models.Edition, error) {
	return c.getEdition(ctx, editionID, true)
}

// GetEditionUncached retrieves edition details from Hardcover without reading
// or writing the edition cache. Use it when the caller needs fresh existence
// confirmation after an earlier lookup.
func (c *Client) GetEditionUncached(ctx context.Context, editionID string) (*models.Edition, error) {
	return c.getEdition(ctx, editionID, false)
}

func (c *Client) getEdition(ctx context.Context, editionID string, useCache bool) (*models.Edition, error) {
	// Create logger with context
	log := logger.WithContext(map[string]interface{}{
		"edition_id": editionID,
		"method":     "GetEdition",
	})

	// Convert the edition ID to an integer
	editionIDInt, err := strconv.Atoi(editionID)
	if err != nil {
		log.Error("Invalid edition ID", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("invalid edition ID: %s", editionID)
	}

	// Check cache first
	if useCache && c.editionCache != nil {
		if cachedEdition, found := c.editionCache.Get(editionIDInt); found {
			log.Debug("Edition found in cache", map[string]interface{}{
				"edition_id": editionID,
				"book_id":    cachedEdition.BookID,
				"title":      cachedEdition.Title,
			})
			return cachedEdition, nil
		}
	}

	// Define the GraphQL query
	query := `
		query GetEdition($editionId: Int!) {
			editions(where: {id: {_eq: $editionId}}, limit: 1) {
				id
				book_id
				title
				isbn_10
				isbn_13
				asin
				release_date
				reading_format_id
				audio_seconds
				book_mappings {
					external_id
					platform { name }
				}
			}
		}`

	// Define the response structure that matches the GraphQL response
	// Note: The GraphQL client already parses out the 'data' field, so our struct
	// should match what's inside the data field
	var response struct {
		Editions []struct {
			ID              int     `json:"id"`
			BookID          int     `json:"book_id"`
			Title           *string `json:"title"`
			ISBN10          *string `json:"isbn_10"`
			ISBN13          *string `json:"isbn_13"`
			ASIN            *string `json:"asin"`
			ReleaseDate     *string `json:"release_date"`
			ReadingFormatID *int    `json:"reading_format_id"`
			AudioSeconds    *int    `json:"audio_seconds"`
			BookMappings    []struct {
				ExternalID string `json:"external_id"`
				Platform   struct {
					Name string `json:"name"`
				} `json:"platform"`
			} `json:"book_mappings"`
		} `json:"editions"`
	}

	// Execute the query
	err = c.GraphQLQuery(ctx, query, map[string]interface{}{
		"editionId": editionIDInt,
	}, &response)

	if err != nil {
		log.Error("Failed to execute GraphQL query", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to get edition: %w", err)
	}

	// Log raw response for debugging
	editionBytes, _ := json.Marshal(response)
	log.Debug("Raw response from GetEdition", map[string]interface{}{
		"response":       string(editionBytes),
		"data_present":   response.Editions != nil,
		"editions_count": len(response.Editions),
	})

	editions := response.Editions

	if len(editions) == 0 {
		log.Debug("Edition not found in response", map[string]interface{}{
			"edition_id": editionID,
		})
		return nil, fmt.Errorf("%w: %s", models.ErrEditionNotFound, editionID)
	}

	// Get the first edition
	edition := editions[0]

	// Log the raw edition data for debugging
	log.Debug("Retrieved edition details", map[string]interface{}{
		"id":                edition.ID,
		"book_id":           edition.BookID,
		"title":             safeString(edition.Title),
		"isbn_10":           safeString(edition.ISBN10),
		"isbn_13":           safeString(edition.ISBN13),
		"asin":              safeString(edition.ASIN),
		"release_date":      safeString(edition.ReleaseDate),
		"reading_format_id": edition.ReadingFormatID,
	})

	// Create the edition model
	editionModel := &models.Edition{
		ID:     strconv.Itoa(edition.ID),
		BookID: strconv.Itoa(edition.BookID),
	}

	// Handle optional fields
	if edition.Title != nil {
		editionModel.Title = *edition.Title
	}
	if edition.ISBN10 != nil {
		editionModel.ISBN10 = *edition.ISBN10
	}
	if edition.ISBN13 != nil {
		editionModel.ISBN13 = *edition.ISBN13
	}
	if edition.ASIN != nil {
		editionModel.ASIN = *edition.ASIN
	}
	editionModel.BookMappings = make([]models.BookMapping, len(edition.BookMappings))
	for i, bmRaw := range edition.BookMappings {
		editionModel.BookMappings[i] = models.BookMapping{
			ExternalID: bmRaw.ExternalID,
			Platform:   models.BookMappingPlatform{Name: bmRaw.Platform.Name},
		}
	}
	if editionModel.ASIN == "" {
		for _, bm := range edition.BookMappings {
			name := strings.ToLower(bm.Platform.Name)
			if name == "audible" || name == "amazon" {
				externalID := bm.ExternalID
				if idx := strings.LastIndex(externalID, ":"); idx > 0 {
					externalID = externalID[:idx]
				}
				editionModel.ASIN = externalID
				break
			}
		}
	}
	if edition.ReleaseDate != nil {
		editionModel.ReleaseDate = *edition.ReleaseDate
	}
	if edition.AudioSeconds != nil {
		editionModel.AudioSeconds = *edition.AudioSeconds
	}
	if edition.ReadingFormatID != nil {
		editionModel.ReadingFormatID = strconv.Itoa(*edition.ReadingFormatID)
	}

	log.Debug("Retrieved edition details", map[string]interface{}{
		"book_id": editionModel.BookID,
		"title":   editionModel.Title,
	})

	if useCache && c.editionCache != nil {
		// Store in cache for future requests
		c.editionCache.Set(editionIDInt, editionModel, 0) // Use default TTL (7 days)
		log.Debug("Edition cached", map[string]interface{}{
			"edition_id": editionID,
			"book_id":    editionModel.BookID,
			"title":      editionModel.Title,
		})
	}

	return editionModel, nil
}

// SearchPeople searches for people (authors or narrators) by name or ID
// Implements the HardcoverClient interface
func (c *Client) SearchPeople(ctx context.Context, name, personType string, limit int) ([]models.Author, error) {
	// Check if the input is a numeric ID
	if id, err := strconv.Atoi(name); err == nil {
		// If it's a numeric ID, try to fetch the person directly
		person, err := c.GetPersonByID(ctx, strconv.Itoa(id))
		if err == nil && person != nil {
			return []models.Author{*person}, nil
		}
	}
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{
		"operation": "search_people",
		"name":      name,
		"type":      personType,
	})

	c.debugRequestIntent(log, "Searching for person", map[string]interface{}{
		"name":  name,
		"type":  personType,
		"limit": limit,
	})

	// First, try a direct search by name using the authors query with exact match
	directQuery := `
	query SearchPeopleDirect($name: String!, $limit: Int) {
		authors(
			where: {
				state: {_eq: "active"}, 
				name: {_eq: $name}
				${personType === 'narrator' ? 'contributions: {contribution: {_eq: "Narrator"}}' : ''}
			}, 
			limit: $limit
		) {
			id
			name
			books_count
			canonical_id
		}
	}`

	// Build the query based on person type
	query := strings.ReplaceAll(directQuery, "${personType === 'narrator' ? 'contributions: {contribution: {_eq: \"Narrator\"}}' : ''}", "")
	if personType == "narrator" {
		query = strings.ReplaceAll(directQuery, "${personType === 'narrator' ? '", "")
		query = strings.ReplaceAll(query, "' : ''}", "")
	}

	variables := map[string]interface{}{
		"name":  name,
		"limit": limit,
	}

	// Define the direct search response structure
	var searchResponse struct {
		Authors []struct {
			ID          int     `json:"id"`
			Name        string  `json:"name"`
			BooksCount  int     `json:"books_count"`
			CanonicalID *string `json:"canonical_id"`
		} `json:"authors"`
	}

	// Log the search query for debugging
	c.debugRequestIntent(log, "Executing person search query", map[string]interface{}{
		"query":     query,
		"variables": variables,
	})

	// Execute the direct search query
	if err := c.GraphQLQuery(ctx, query, variables, &searchResponse); err != nil {
		log.Error("Failed to execute direct person search query", map[string]interface{}{
			"error": err,
		})
		return nil, fmt.Errorf("direct person search failed: %w", err)
	}

	// Log the search response for debugging
	log.Debug("Received direct search response", map[string]interface{}{
		"response": fmt.Sprintf("%+v", searchResponse),
	})

	// If no results, try a more specific narrator search
	if len(searchResponse.Authors) == 0 && personType == "narrator" {
		log.Debug("No results with direct search, trying narrator-specific search", nil)
		// Try a more specific query for narrators if the first one fails
		fallbackQuery := `
	query SearchNarrators($name: String!, $limit: Int) {
		authors(
			where: {
				state: {_eq: "active"}, 
				name: {_eq: $name},
				contributions: {contribution: {_eq: "Narrator"}}
			}, 
			limit: $limit
		) {
			id
			name
			books_count
			canonical_id
		}
	}`

		if err := c.GraphQLQuery(ctx, fallbackQuery, variables, &searchResponse); err != nil {
			log.Error("Failed to execute fallback person search query", map[string]interface{}{
				"error": err,
			})
			return nil, fmt.Errorf("fallback person search failed: %w", err)
		}

		log.Debug("Received fallback search response", map[string]interface{}{
			"response": fmt.Sprintf("%+v", searchResponse),
		})
	}

	// If still no results, return empty slice
	if len(searchResponse.Authors) == 0 {
		log.Debug("No results found for person search", map[string]interface{}{
			"name": name,
			"type": personType,
		})
		return []models.Author{}, nil
	}

	// Convert to the expected format
	authors := make([]models.Author, 0, len(searchResponse.Authors))
	for _, author := range searchResponse.Authors {
		authors = append(authors, models.Author{
			ID:        strconv.Itoa(author.ID),
			Name:      author.Name,
			BookCount: author.BooksCount,
		})
	}

	log.Debug("Found authors", map[string]interface{}{
		"count": len(authors),
		"type":  personType,
	})

	// Return the authors we found
	return authors, nil
}

// SearchAuthors searches for authors by name
func (c *Client) SearchAuthors(ctx context.Context, name string, limit int) ([]models.Author, error) {
	return c.SearchPeople(ctx, name, "author", limit)
}

// SearchNarrators searches for narrators by name
func (c *Client) SearchNarrators(ctx context.Context, name string, limit int) ([]models.Author, error) {
	return c.SearchPeople(ctx, name, "narrator", limit)
}

// SearchPublishers searches for publishers by name in the Hardcover database
func (c *Client) SearchPublishers(ctx context.Context, name string, limit int) ([]models.Publisher, error) {
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{
		"operation": "search_publishers",
		"name":      name,
		"limit":     limit,
	})

	// Define the GraphQL query
	// Note: Using _eq for exact match as _ilike is not supported by the API
	query := `
		query SearchPublishers($name: String!, $limit: Int!) {
			publishers(where: {name: {_eq: $name}}, limit: $limit) {
				id
				name
			}
		}
	`

	// Set up variables for the query
	variables := map[string]interface{}{
		"name":  name, // Using exact match, no pattern matching
		"limit": limit,
	}

	// Define a struct to hold the response
	type publisherResponse struct {
		Publishers []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"publishers"`
	}

	// Execute the query
	var resp publisherResponse
	err := c.GraphQLQuery(ctx, query, variables, &resp)
	if err != nil {
		log.Error("Failed to search for publishers", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to search for publishers: %w", err)
	}

	// Convert the result to the expected format
	publishers := make([]models.Publisher, 0, len(resp.Publishers))
	for _, p := range resp.Publishers {
		publishers = append(publishers, models.Publisher{
			ID:   strconv.Itoa(p.ID),
			Name: p.Name,
		})
	}

	log.Debug("Found publishers", map[string]interface{}{
		"count": len(publishers),
	})

	return publishers, nil
}

// GetPersonByID retrieves a person (author or narrator) by ID
func (c *Client) GetPersonByID(ctx context.Context, id string) (*models.Author, error) {
	if c.logger == nil {
		c.logger = logger.Get()
	}
	log := c.logger.With(map[string]interface{}{
		"method": "GetPersonByID",
		"id":     id,
	})

	// Validate input
	if id == "" {
		log.Error("Empty person ID provided", nil)
		return nil, errors.New("empty person ID provided")
	}

	// Parse ID to ensure it's a valid integer
	_, err := strconv.Atoi(id)
	if err != nil {
		log.Error("Invalid person ID format", map[string]interface{}{"error": err.Error()})
		return nil, fmt.Errorf("invalid person ID format: %w", err)
	}

	query := `
	query GetPerson($id: Int!) {
		authors(where: {id: {_eq: $id}}) {
			id
			name
		}
	}`

	// Set up variables
	variables := map[string]interface{}{
		"id": id,
	}

	// Define the response structure
	var response struct {
		Authors []struct {
			ID   json.Number `json:"id"` // Use json.Number to handle both numeric and string IDs
			Name string      `json:"name"`
		} `json:"authors"`
	}

	// Execute the query
	c.debugRequestIntent(log, "Fetching person details", map[string]interface{}{
		"id": id,
	})

	if err := c.GraphQLQuery(ctx, query, variables, &response); err != nil {
		log.Error("Failed to fetch person details", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to fetch person details: %w", err)
	}

	// Check if we got any results
	if len(response.Authors) == 0 {
		log.Warn("Person not found", map[string]interface{}{
			"id": id,
		})
		return nil, fmt.Errorf("person not found with ID: %s", id)
	}

	// Return the first result
	person := response.Authors[0]
	return &models.Author{
		ID:   person.ID.String(), // Convert json.Number to string
		Name: person.Name,
	}, nil
}

// GetUserBookID retrieves the user book ID for a given edition ID with caching
func (c *Client) GetUserBookID(ctx context.Context, editionID int) (int, error) {
	log := c.logger.With(map[string]interface{}{
		"editionID": editionID,
		"method":    "GetUserBookID",
	})

	// Check cache first
	if userBookID, exists := c.userBookIDCache.Get(editionID); exists {
		log.Debug("Found user book ID in cache", map[string]interface{}{
			"userBookID": userBookID,
		})
		return userBookID, nil
	}

	// Get the current user ID to filter by the correct user
	userID, err := c.GetCurrentUserID(ctx)
	if err != nil {
		log.Error("Failed to get current user ID", map[string]interface{}{
			"error":     err.Error(),
			"editionID": editionID,
		})
		return 0, fmt.Errorf("failed to get current user ID: %w", err)
	}

	// Get the edition to find the book ID
	edition, err := c.GetEdition(ctx, strconv.Itoa(editionID))
	if err != nil {
		log.Error("Failed to get edition details", map[string]interface{}{
			"error":     err.Error(),
			"editionID": editionID,
		})
		return 0, fmt.Errorf("failed to get edition details: %w", err)
	}
	return c.lookupUserBookIDForEdition(ctx, editionID, edition, userID)
}

// GetUserBookIDWithEdition uses an edition snapshot that the caller has already
// verified. It preserves positive user-book cache hits and performs a fresh
// existence check on a cache miss without retrieving the edition again.
func (c *Client) GetUserBookIDWithEdition(ctx context.Context, editionID int, edition *models.Edition) (int, error) {
	log := c.logger.With(map[string]interface{}{
		"editionID": editionID,
		"method":    "GetUserBookIDWithEdition",
	})
	if edition == nil || edition.ID != strconv.Itoa(editionID) {
		return 0, fmt.Errorf("verified edition does not match edition ID %d", editionID)
	}
	if userBookID, exists := c.userBookIDCache.Get(editionID); exists {
		return userBookID, nil
	}
	userID, err := c.GetCurrentUserID(ctx)
	if err != nil {
		log.Error("Failed to get current user ID", map[string]interface{}{"error": err.Error()})
		return 0, fmt.Errorf("failed to get current user ID: %w", err)
	}
	return c.lookupUserBookIDForEdition(ctx, editionID, edition, userID)
}

func (c *Client) lookupUserBookIDForEdition(ctx context.Context, editionID int, edition *models.Edition, userID int) (int, error) {
	if edition == nil {
		return 0, errors.New("hardcover returned no edition details")
	}
	log := c.logger.With(map[string]interface{}{
		"editionID": editionID,
		"method":    "GetUserBookID",
	})
	// Convert book ID to int
	bookID, err := strconv.Atoi(edition.BookID)
	if err != nil {
		log.Error("Invalid book ID format", map[string]interface{}{
			"error":   err.Error(),
			"book_id": edition.BookID,
		})
		return 0, fmt.Errorf("invalid book ID format: %w", err)
	}

	// First try to find by book ID AND edition ID (preferred method)
	userBookID, err := c.lookupUserBookByBookID(ctx, bookID, editionID, userID)
	if err != nil {
		log.Warn("Failed to lookup user book by book ID and edition ID", map[string]interface{}{
			"bookID":    bookID,
			"editionID": editionID,
			"userID":    userID,
			"error":     err.Error(),
		})
		return 0, fmt.Errorf("failed to lookup user book by book ID and edition ID: %w", err)
	}

	// If not found by book ID, fall back to edition ID (for backward compatibility)
	if userBookID == 0 {
		userBookID, err = c.lookupUserBookByEdition(ctx, editionID, userID)
		if err != nil {
			log.Warn("Failed to lookup user book by edition ID", map[string]interface{}{
				"editionID": editionID,
				"userID":    userID,
				"error":     err.Error(),
			})
			return 0, fmt.Errorf("failed to lookup user book by edition ID: %w", err)
		}

		if userBookID > 0 {
			log.Debug("Found user book by edition ID", map[string]interface{}{
				"editionID":  editionID,
				"userBookID": userBookID,
			})
		}
	} else {
		log.Debug("Found user book by book ID and edition ID", map[string]interface{}{
			"bookID":     bookID,
			"editionID":  editionID,
			"userBookID": userBookID,
		})
	}

	// Cache the result with default TTL if we found a user book
	if userBookID > 0 {
		c.userBookIDCache.Set(editionID, userBookID, UserBookIDCacheTTL)
	}

	return userBookID, nil
}

// LookupUserBookByBookIDOnly performs a lookup of a user book by book ID only (ignoring edition).
// Results are cached by bookID for the duration of the sync run to avoid redundant API calls.
func (c *Client) LookupUserBookByBookIDOnly(ctx context.Context, bookID, userID int) (int, error) {
	log := c.logger.With(map[string]interface{}{
		"bookID": bookID,
		"userID": userID,
		"method": "lookupUserBookByBookIDOnly",
	})

	// Check the cache first to avoid redundant API calls — the same book_id may be
	// queried many times per sync run across different code paths.
	if cached, found := c.userBookByBookIDCache.Get(bookID); found {
		log.Debug("User book lookup by book ID only served from cache", map[string]interface{}{
			"bookID":     bookID,
			"userBookID": cached,
		})
		return cached, nil
	}

	// Define the GraphQL query - look for user book with just book_id
	const query = `
	query GetUserBookByBookOnly($bookId: Int!, $userId: Int!) {
	  user_books(
		where: {
		  book_id: {_eq: $bookId},
		  user_id: {_eq: $userId}
		}, 
		limit: 1
	  ) {
		id
		book_id
		edition_id
	  }
	}`

	// Define the response structure
	var response struct {
		UserBooks []struct {
			ID        int `json:"id"`
			BookID    int `json:"book_id"`
			EditionID int `json:"edition_id"`
		} `json:"user_books"`
	}

	// Execute the query
	err := c.GraphQLQuery(ctx, query, map[string]interface{}{
		"bookId": bookID,
		"userId": userID,
	}, &response)

	if err != nil {
		errMsg := fmt.Sprintf("failed to query user books by book ID only: %v", err)
		log.Error(errMsg, map[string]interface{}{
			"error":  err.Error(),
			"bookID": bookID,
			"userID": userID,
		})
		return 0, errors.New(errMsg)
	}

	// Log the response
	log.Debug("User book lookup by book ID only response", map[string]interface{}{
		"bookID":      bookID,
		"userID":      userID,
		"resultCount": len(response.UserBooks),
	})

	if len(response.UserBooks) == 0 {
		// Cache the "not found" result (0) so repeated lookups for the same book
		// within one sync run don't each make an API call.
		c.userBookByBookIDCache.Set(bookID, 0, UserBookIDCacheTTL)
		return 0, nil
	}

	userBook := response.UserBooks[0]
	userBookID := userBook.ID

	log.Debug("Found user book by book ID only", map[string]interface{}{
		"userBookID": userBookID,
		"bookID":     userBook.BookID,
		"editionID":  userBook.EditionID,
	})

	// Cache the result so repeated calls for the same book within one sync run
	// are served locally without hitting the API again.
	c.userBookByBookIDCache.Set(bookID, userBookID, UserBookIDCacheTTL)

	return userBookID, nil
}

// ClearUserBookCache clears the user book ID caches (by edition and by book)
func (c *Client) ClearUserBookCache() {
	c.userBookIDCache.Clear()
	c.userBookByBookIDCache.Clear()
	c.logger.Debug("Cleared user book ID caches", nil)
}

// lookupUserBookByBookID performs a single lookup of a user book by book ID and edition ID
func (c *Client) lookupUserBookByBookID(ctx context.Context, bookID, editionID, userID int) (int, error) {
	log := c.logger.With(map[string]interface{}{
		"bookID":    bookID,
		"editionID": editionID,
		"userID":    userID,
		"method":    "lookupUserBookByBookID",
	})

	// Define the GraphQL query - look for user book with both book_id and edition_id
	const query = `
	query GetUserBookByBook($bookId: Int!, $editionId: Int!, $userId: Int!) {
	  user_books(
		where: {
		  book_id: {_eq: $bookId},
		  edition_id: {_eq: $editionId},
		  user_id: {_eq: $userId}
		}, 
		limit: 1
	  ) {
		id
		book_id
		edition_id
	  }
	}`

	// Define the response structure
	var response struct {
		UserBooks []struct {
			ID        int `json:"id"`
			BookID    int `json:"book_id"`
			EditionID int `json:"edition_id"`
		} `json:"user_books"`
	}

	// Execute the query
	err := c.GraphQLQuery(ctx, query, map[string]interface{}{
		"bookId":    bookID,
		"editionId": editionID,
		"userId":    userID,
	}, &response)

	if err != nil {
		errMsg := fmt.Sprintf("failed to query user books by book ID and edition ID: %v", err)
		log.Error(errMsg, map[string]interface{}{
			"error":     err.Error(),
			"bookID":    bookID,
			"editionID": editionID,
			"userID":    userID,
		})
		return 0, errors.New(errMsg)
	}

	// Log the response
	log.Debug("User book lookup by book ID and edition ID response", map[string]interface{}{
		"bookID":      bookID,
		"editionID":   editionID,
		"userID":      userID,
		"resultCount": len(response.UserBooks),
	})

	if len(response.UserBooks) == 0 {
		return 0, nil
	}

	userBook := response.UserBooks[0]
	userBookID := userBook.ID

	log.Debug("Found user book by book ID and edition ID", map[string]interface{}{
		"userBookID": userBookID,
		"bookID":     userBook.BookID,
		"editionID":  userBook.EditionID,
	})

	return userBookID, nil
}

// lookupUserBookByEdition performs a single lookup of a user book by edition ID
func (c *Client) lookupUserBookByEdition(ctx context.Context, editionID, userID int) (int, error) {
	log := c.logger.With(map[string]interface{}{
		"editionID": editionID,
		"userID":    userID,
		"method":    "lookupUserBookByEdition",
	})

	// Define the GraphQL query
	const query = `
	query GetUserBookByEdition($editionId: Int!, $userId: Int!) {
	  user_books(
		where: {
		  edition_id: {_eq: $editionId},
		  user_id: {_eq: $userId}
		}, 
		limit: 1
	  ) {
		id
		edition_id
	  }
	}`

	// Define the response structure
	var response struct {
		UserBooks []struct {
			ID        int `json:"id"`
			EditionID int `json:"edition_id"`
		} `json:"user_books"`
	}

	// Execute the query
	err := c.GraphQLQuery(ctx, query, map[string]interface{}{
		"editionId": editionID,
		"userId":    userID,
	}, &response)

	if err != nil {
		errMsg := fmt.Sprintf("failed to query user books: %v", err)
		log.Error(errMsg, map[string]interface{}{
			"error":     err.Error(),
			"editionID": editionID,
			"userID":    userID,
		})
		return 0, errors.New(errMsg)
	}

	// Log the response
	log.Debug("User book lookup response", map[string]interface{}{
		"editionID":    editionID,
		"userID":       userID,
		"resultCount":  len(response.UserBooks),
		"hasUserBooks": len(response.UserBooks) > 0,
	})

	if len(response.UserBooks) == 0 {
		return 0, nil
	}

	userBook := response.UserBooks[0]
	userBookID := userBook.ID

	log.Debug("Found user book", map[string]interface{}{
		"userBookID": userBookID,
		"editionID":  userBook.EditionID,
	})

	return userBookID, nil
}

// statusNameToID maps status names to their corresponding IDs in the database
var statusNameToID = map[string]int{
	"WANT_TO_READ":      1,
	"CURRENTLY_READING": 2,
	// Aliases for in-progress reading status
	"IN_PROGRESS": 2,
	"READING":     2,
	"READ":        3,
	"FINISHED":    3, // FINISHED is an alias for READ in the API
}

// CreateUserBook creates a new user book entry for the given edition ID and status.
func (c *Client) CreateUserBook(ctx context.Context, editionID, status string) (string, error) {
	if c.dryRun {
		c.logSkippedMutation("CreateUserBook")
		return "-1", nil
	}
	c.debugRequestIntent(c.logger, "Getting edition details for user book creation", map[string]interface{}{
		"editionID": editionID,
	})
	edition, err := c.GetEdition(ctx, editionID)
	if err != nil {
		c.logger.Error("Failed to get edition details", map[string]interface{}{
			"error":     err.Error(),
			"editionID": editionID,
		})
		return "", errors.New("failed to get edition details")
	}
	c.logger.Debug("Retrieved edition details", map[string]interface{}{
		"editionID": editionID,
		"bookID":    edition.BookID,
	})
	return c.createUserBookWithEdition(ctx, editionID, status, edition)
}

// CreateUserBookWithEdition inserts a user book using a verified edition
// snapshot so the caller does not need a second edition lookup.
func (c *Client) CreateUserBookWithEdition(ctx context.Context, editionID, status string, edition *models.Edition) (string, error) {
	if c.dryRun {
		c.logSkippedMutation("CreateUserBook")
		return "-1", nil
	}
	if edition == nil || edition.ID != editionID {
		return "", fmt.Errorf("verified edition does not match edition ID %s", editionID)
	}
	return c.createUserBookWithEdition(ctx, editionID, status, edition)
}

func (c *Client) createUserBookWithEdition(ctx context.Context, editionID, status string, edition *models.Edition) (string, error) {
	// Get status ID based on status string
	statusID, ok := statusNameToID[status]
	if !ok {
		return "", errors.New("invalid status: " + status)
	}

	// Convert editionID to integer for the mutation
	editionIDInt, err := strconv.Atoi(editionID)
	if err != nil {
		c.logger.Error("Invalid edition ID format", map[string]interface{}{
			"error":     err.Error(),
			"editionID": editionID,
		})
		return "", errors.New("invalid edition ID format")
	}

	// Convert bookID to integer for the mutation
	editionBookID, err := strconv.Atoi(edition.BookID)
	if err != nil {
		c.logger.Error("Invalid book ID format", map[string]interface{}{
			"error":   err.Error(),
			"book_id": edition.BookID,
		})
		return "", errors.New("invalid book ID format")
	}

	// Mutation to create a new user book with the required book_id field
	mutation := `
	mutation InsertUserBook($object: UserBookCreateInput!) {
	  insert_user_book(object: $object) {
		id
		user_book { 
		  id 
		  status_id 
		}
		error
	  }
	}`

	// Prepare the input object for the mutation
	input := map[string]interface{}{
		"object": map[string]interface{}{
			"edition_id": editionIDInt,
			"book_id":    editionBookID,
			"status_id":  statusID,
		},
	}

	// Execute the mutation
	var result struct {
		InsertUserBook struct {
			ID       int `json:"id"`
			UserBook struct {
				ID       int `json:"id"`
				StatusID int `json:"status_id"`
			} `json:"user_book"`
			Error *string `json:"error,omitempty"`
		} `json:"insert_user_book"`
	}

	err = c.GraphQLMutation(ctx, mutation, input, &result)
	if err != nil {
		errMsg := fmt.Sprintf("failed to create user book: %v", err)
		c.logger.Error(errMsg, map[string]interface{}{
			"error":     err.Error(),
			"editionID": editionIDInt,
			"bookID":    editionBookID,
			"statusID":  statusID,
		})
		return "", errors.New(errMsg)
	}

	if result.InsertUserBook.Error != nil {
		errMsg := fmt.Sprintf("failed to create user book: %s", *result.InsertUserBook.Error)
		c.logger.Error(errMsg, map[string]interface{}{
			"editionID": editionIDInt,
			"bookID":    editionBookID,
			"statusID":  statusID,
			"error":     *result.InsertUserBook.Error,
		})
		return "", errors.New(errMsg)
	}

	userBookID := strconv.Itoa(result.InsertUserBook.UserBook.ID)

	c.logger.Debug("Successfully created user book", map[string]interface{}{
		"userBookID":    result.InsertUserBook.UserBook.ID,
		"statusID":      result.InsertUserBook.UserBook.StatusID,
		"editionID":     editionIDInt,
		"bookID":        editionBookID,
		"status":        status,
		"statusName":    status,
		"statusNameID":  statusID,
		"mutationInput": input,
	})

	return userBookID, nil
}

// SearchByISBNResponse represents the response when searching for a book by ISBN
type SearchByISBNResponse struct {
	Books []struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		BookStatusID int    `json:"book_status_id"`
		CanonicalID  *int   `json:"canonical_id"`
		Editions     []struct {
			ID              string `json:"id"`
			ASIN            string `json:"asin"`
			ISBN13          string `json:"isbn_13"`
			ISBN10          string `json:"isbn_10"`
			ReadingFormatID *int   `json:"reading_format_id"`
			AudioSeconds    *int   `json:"audio_seconds"`
		} `json:"editions"`
	} `json:"books"`
}

// SearchByTitleAuthorResponse represents the response when searching for a book by title and author
type SearchByTitleAuthorResponse struct {
	Books []struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		BookStatusID int    `json:"book_status_id"`
		CanonicalID  *int   `json:"canonical_id"`
		Editions     []struct {
			ID              string `json:"id"`
			ASIN            string `json:"asin"`
			ISBN13          string `json:"isbn_13"`
			ISBN10          string `json:"isbn_10"`
			ReadingFormatID *int   `json:"reading_format_id"`
			AudioSeconds    *int   `json:"audio_seconds"`
		} `json:"editions"`
	} `json:"books"`
}

// CheckBookOwnershipData represents the lists data from the GraphQL response
type CheckBookOwnershipData struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	ListBooks []struct {
		ID        int  `json:"id"`
		BookID    int  `json:"book_id"`
		EditionID *int `json:"edition_id"`
	} `json:"list_books"`
}

// CheckBookOwnershipResponse represents the response from checking if a book is in the user's "Owned" list
type CheckBookOwnershipResponse struct {
	Lists []CheckBookOwnershipData `json:"lists"`
}

// CheckBookOwnership checks if a book is in the user's "Owned" list
func (c *Client) CheckBookOwnership(ctx context.Context, bookID int) (bool, error) {
	userID, err := c.GetCurrentUserID(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get current user ID: %w", err)
	}

	log := c.logger.With(map[string]interface{}{
		"bookID": bookID,
		"userID": userID,
		"method": "CheckBookOwnership",
	})

	query := `
	query CheckBookOwnership($userId: Int!, $bookId: Int!) {
	  lists(
		where: {
		  user_id: { _eq: $userId }
		  name: { _eq: "Owned" }
		  list_books: { book_id: { _eq: $bookId } }
		}
	  ) {
		id
		name
		list_books(where: { book_id: { _eq: $bookId } }) {
		  id
		  book_id
		  edition_id
		}
	  }
	}`

	var response CheckBookOwnershipResponse
	err = c.GraphQLQuery(ctx, query, map[string]interface{}{
		"userId": userID,
		"bookId": bookID,
	}, &response)

	if err != nil {
		log.Error("Failed to execute GraphQL query", map[string]interface{}{
			"error": err.Error(),
		})
		return false, fmt.Errorf("failed to check book ownership: %w", err)
	}

	// If we have a list with list_books, the book is owned
	owned := len(response.Lists) > 0 && len(response.Lists[0].ListBooks) > 0

	log.Debug("Checked book ownership status", map[string]interface{}{
		"is_owned": owned,
	})

	return owned, nil
}

// SearchBookByISBN searches for a book by its ISBN
func (c *Client) SearchBookByISBN(ctx context.Context, isbn string) (*models.HardcoverBook, error) {
	log := c.logger.With(map[string]interface{}{
		"isbn":   isbn,
		"method": "SearchBookByISBN",
	})

	// Try with ISBN-13 first, then ISBN-10 if needed
	isbnField := "isbn_13"
	if len(isbn) == 10 {
		isbnField = "isbn_10"
	}

	query := fmt.Sprintf(`
	query BookByISBN($identifier: String!) {
	  books(
	    where: { 
	      editions: { 
	        _and: [
	          { %s: { _eq: $identifier } },
	          { reading_format: { id: { _eq: 2 } } }
	        ]
	      } 
	    },
	    limit: 1
	  ) {
	    id
	    title
	    book_status_id
	    canonical_id
	    editions(
	      where: { 
	        _and: [
	          { %s: { _eq: $identifier } },
	          { reading_format: { id: { _eq: 2 } } }
	        ]
	      },
	      limit: 1
	    ) {
	      id
	      asin
	      isbn_13
	      isbn_10
	      reading_format_id
	      audio_seconds
	    }
	  }
	}`, isbnField, isbnField)

	var result SearchByISBNResponse
	err := c.GraphQLQuery(ctx, query, map[string]interface{}{
		"identifier": isbn,
	}, &result)

	if err != nil {
		log.Error("Failed to search book by ISBN", map[string]interface{}{
			"error": err.Error(),
		})
		return nil, fmt.Errorf("failed to search book by ISBN: %w", err)
	}

	if len(result.Books) == 0 || len(result.Books[0].Editions) == 0 {
		log.Debug("No book found with the specified ISBN", map[string]interface{}{})
		return nil, nil
	}

	bookData := result.Books[0]
	edition := bookData.Editions[0]

	hcBook := &models.HardcoverBook{
		ID:           bookData.ID,
		Title:        bookData.Title,
		EditionID:    edition.ID,
		BookStatusID: bookData.BookStatusID,
		CanonicalID:  bookData.CanonicalID,
	}

	// Set optional fields if they exist
	if edition.ASIN != "" {
		hcBook.EditionASIN = edition.ASIN
	}
	if edition.ISBN13 != "" {
		hcBook.EditionISBN13 = edition.ISBN13
	}
	if edition.ISBN10 != "" {
		hcBook.EditionISBN10 = edition.ISBN10
	}

	log.Debug("Successfully found book by ISBN", map[string]interface{}{
		"book_id":    bookData.ID,
		"edition_id": edition.ID,
	})

	return hcBook, nil
}

// SearchBookByTitleAuthor searches for a book by its title and author
func (c *Client) SearchBookByTitleAuthor(ctx context.Context, title, author string) (*models.HardcoverBook, error) {
	log := c.logger.With(map[string]interface{}{
		"title":  title,
		"author": author,
		"method": "SearchBookByTitleAuthor",
	})

	// Clean and prepare search terms
	cleanTitle := strings.TrimSpace(title)
	cleanAuthor := strings.TrimSpace(author)

	if cleanTitle == "" {
		return nil, fmt.Errorf("title cannot be empty")
	}

	// For exact matching, we need to ensure we're not using wildcards
	cleanTitle = strings.Trim(cleanTitle, "%")
	cleanAuthor = strings.Trim(cleanAuthor, "%")

	// Build the query dynamically based on available search terms
	query := `
	query BookByTitleAuthor($title: String!` + func() string {
		if cleanAuthor != "" {
			return `, $author: String!`
		}
		return ""
	}() + `) {
	  books(where: { 
	    _and: [
	      { title: { _eq: $title } }` +
		func() string {
			if cleanAuthor != "" {
				return `,
	      { authors: { name: { _eq: $author } } }`
			}
			return ""
		}() + `,
	      { editions: { reading_format: { id: { _eq: 2 } } } }
	    ]
	  }, limit: 5) {
	    id
	    title
	    book_status_id
	    canonical_id
	    editions(where: { reading_format: { id: { _eq: 2 } } }, limit: 1) {
	      id
	      asin
	      isbn_13
	      isbn_10
	      reading_format {
	        id
	      }
	    }
	  }
	}`

	// Prepare variables
	variables := map[string]interface{}{
		"title": cleanTitle,
	}

	// Only add author to variables if it's not empty
	if cleanAuthor != "" {
		variables["author"] = fmt.Sprintf("%%%s%%", cleanAuthor)
	}

	// Log the actual query being executed
	c.debugRequestIntent(log, "Executing GraphQL query", map[string]interface{}{
		"query":     query,
		"variables": variables,
	})

	// Execute the query
	var response struct {
		Books []struct {
			ID           string `json:"id"`
			Title        string `json:"title"`
			BookStatusID int    `json:"book_status_id"`
			CanonicalID  *int   `json:"canonical_id"`
			Editions     []struct {
				ID              string `json:"id"`
				ASIN            string `json:"asin"`
				ISBN13          string `json:"isbn_13"`
				ISBN10          string `json:"isbn_10"`
				ReadingFormatID *int   `json:"reading_format_id"`
			} `json:"editions"`
		} `json:"books"`
	}

	err := c.GraphQLQuery(ctx, query, variables, &response)
	if err != nil {
		log.Error("Failed to execute GraphQL query", map[string]interface{}{
			"error":     err.Error(),
			"query":     query,
			"variables": variables,
		})
		return nil, fmt.Errorf("failed to search for book by title and author: %w", err)
	}

	if len(response.Books) == 0 {
		log.Debug("No books found matching the criteria", map[string]interface{}{
			"title":  cleanTitle,
			"author": cleanAuthor,
		})
		return nil, nil
	}

	// Get the first book and its first edition
	bookData := response.Books[0]
	if len(bookData.Editions) == 0 {
		log.Warn("Book has no audio editions", map[string]interface{}{
			"book_id": bookData.ID,
		})
		return nil, nil
	}

	edition := bookData.Editions[0]

	hcBook := &models.HardcoverBook{
		ID:           bookData.ID,
		Title:        bookData.Title,
		EditionID:    edition.ID,
		BookStatusID: bookData.BookStatusID,
		CanonicalID:  bookData.CanonicalID,
	}

	// Set optional fields if they exist
	if edition.ASIN != "" {
		hcBook.EditionASIN = edition.ASIN
	}
	if edition.ISBN13 != "" {
		hcBook.EditionISBN13 = edition.ISBN13
	}
	if edition.ISBN10 != "" {
		hcBook.EditionISBN10 = edition.ISBN10
	}

	log.Debug("Successfully found book by title and author", map[string]interface{}{
		"book_id":    bookData.ID,
		"edition_id": edition.ID,
		"title":      bookData.Title,
	})

	return hcBook, nil
}

// MarkEditionAsOwned marks an edition as owned in the user's "Owned" list
func (c *Client) MarkEditionAsOwned(ctx context.Context, editionID int) error {
	if c.dryRun {
		c.logSkippedMutation("MarkEditionAsOwned")
		return nil
	}

	log := c.logger.With(map[string]interface{}{
		"edition_id": editionID,
		"method":     "MarkEditionAsOwned",
	})

	mutation := `
	mutation EditionOwned($id: Int!) {
	  ownership: edition_owned(id: $id) {
		id
		list_book {
		  id
		  book_id
		  edition_id
		}
	  }
	}`

	variables := map[string]interface{}{
		"id": editionID,
	}

	log.Debug("Marking edition as owned in Hardcover", map[string]interface{}{
		"edition_id": editionID,
	})

	var result struct {
		Data struct {
			Ownership struct {
				ID       *int `json:"id"`
				ListBook *struct {
					ID        int `json:"id"`
					BookID    int `json:"book_id"`
					EditionID int `json:"edition_id"`
				} `json:"list_book"`
			} `json:"ownership"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	err := c.GraphQLMutation(ctx, mutation, variables, &result)
	if err != nil {
		log.Error("Failed to execute GraphQL mutation", map[string]interface{}{
			"error": err.Error(),
		})
		return fmt.Errorf("failed to mark edition as owned: %w", err)
	}

	if len(result.Errors) > 0 {
		errMsgs := make([]string, 0, len(result.Errors))
		for _, e := range result.Errors {
			errMsgs = append(errMsgs, e.Message)
		}
		errMsg := fmt.Sprintf("graphql errors: %v", strings.Join(errMsgs, "; "))
		log.Error("GraphQL error marking edition as owned", map[string]interface{}{
			"error": errMsg,
		})
		return errors.New(errMsg)
	}

	log.Debug("Successfully marked edition as owned in Hardcover", map[string]interface{}{
		"edition_id": editionID,
	})

	return nil
}

// UpdateUserBook updates a user book
func (c *Client) UpdateUserBook(ctx context.Context, input UpdateUserBookInput) error {
	if c.dryRun {
		c.logSkippedMutation("UpdateUserBook")
		return nil
	}

	log := c.logger.With(map[string]interface{}{
		"method":     "UpdateUserBook",
		"id":         input.ID,
		"edition_id": input.EditionID,
	})

	// Define the GraphQL mutation
	const mutation = `
		mutation UpdateUserBook($id: Int!, $editionId: Int) {
			update_user_book_by_pk(
				pk_columns: {id: $id},
				_set: {edition_id: $editionId}
			) {
				id
				edition_id
			}
		}`

	// Execute the mutation
	var result struct {
		UpdateUserBookByPk *struct {
			ID        int  `json:"id"`
			EditionID *int `json:"edition_id"`
		} `json:"update_user_book_by_pk"`
	}

	var editionID *graphql.Int
	if input.EditionID != nil {
		temp := graphql.Int(*input.EditionID)
		editionID = &temp
	}

	vars := map[string]interface{}{
		"id":        graphql.Int(input.ID),
		"editionId": editionID,
	}

	err := c.executeGraphQLMutation(ctx, mutation, vars, &result)
	if err != nil {
		log.Error("Failed to execute GraphQL mutation", map[string]interface{}{
			"error": err.Error(),
		})
		return fmt.Errorf("failed to update user book: %w", err)
	}

	if result.UpdateUserBookByPk == nil {
		log.Warn("User book not found or not updated", map[string]interface{}{})
		return ErrUserBookNotFound
	}

	log.Debug("Successfully updated user book", map[string]interface{}{
		"id":         result.UpdateUserBookByPk.ID,
		"edition_id": result.UpdateUserBookByPk.EditionID,
	})

	return nil
}

// CheckExistingFinishedRead checks if a user book has any finished reads
func (c *Client) CheckExistingFinishedRead(ctx context.Context, input CheckExistingFinishedReadInput) (CheckExistingFinishedReadResult, error) {
	log := c.logger.With(map[string]interface{}{
		"method":       "CheckExistingFinishedRead",
		"user_book_id": input.UserBookID,
	})

	// Define the GraphQL query
	const query = `
		query CheckExistingFinishedRead($userBookId: Int!) {
			user_book_reads(where: {
				user_book_id: {_eq: $userBookId},
				progress: {_gte: 0.99}
			}, order_by: {finished_at: desc}, limit: 1) {
				finished_at
			}
		}`

	// Define the result structure
	var result struct {
		UserBookReads []struct {
			FinishedAt *string `json:"finished_at"`
		} `json:"user_book_reads"`
	}

	// Execute the query using the helper method
	err := c.executeGraphQLQuery(ctx, query, map[string]interface{}{
		"userBookId": input.UserBookID,
	}, &result)

	if err != nil {
		log.Error("Failed to execute GraphQL query", map[string]interface{}{
			"error": err.Error(),
		})
		return CheckExistingFinishedReadResult{}, fmt.Errorf("failed to execute GraphQL query: %w", err)
	}

	// Check if there are any finished reads
	hasFinishedRead := len(result.UserBookReads) > 0
	var lastFinishedAt *string
	if hasFinishedRead {
		lastFinishedAt = result.UserBookReads[0].FinishedAt
	}

	log.Debug("Checked for existing finished reads", map[string]interface{}{
		"has_finished_read": hasFinishedRead,
		"last_finished_at":  stringValue(lastFinishedAt),
	})

	return CheckExistingFinishedReadResult{
		HasFinishedRead: hasFinishedRead,
		LastFinishedAt:  lastFinishedAt,
	}, nil
}

// UserBookRow represents one row from the owner-scoped user_books query.
type UserBookRow struct {
	ID        int              `json:"id"`
	BookID    int              `json:"book_id"`
	StatusID  int              `json:"status_id"`
	DateAdded string           `json:"date_added"`
	Edition   *UserBookEdition `json:"edition"`
	Book      *UserBookBook    `json:"book"`
}

// UserBookEdition is the edition detail within a user_books row.
type UserBookEdition struct {
	ASIN            string            `json:"asin"`
	ISBN10          string            `json:"isbn_10"`
	ISBN13          string            `json:"isbn_13"`
	ReadingFormatID int               `json:"reading_format_id"`
	BookMappings    []UserBookMapping `json:"book_mappings"`
}

// UserBookMapping is one book_mappings entry on an edition.
type UserBookMapping struct {
	ExternalID string           `json:"external_id"`
	Platform   UserBookPlatform `json:"platform"`
}

// UserBookPlatform is the platform name within a book_mappings entry.
type UserBookPlatform struct {
	Name string `json:"name"`
}

// UserBookBook is the book detail within a user_books row.
type UserBookBook struct {
	Title         string                 `json:"title"`
	Contributions []UserBookContribution `json:"contributions"`
	// Editions carries the work's audiobook editions for manual list rows.
	// user_books rows do not request this projection.
	Editions []UserBookEdition `json:"editions,omitempty"`
	// EditionsCapped reports that Editions hit its query bound and is therefore
	// not a complete list of the work's audiobook editions.
	EditionsCapped bool `json:"-"`
}

// UserBookContribution is one contribution entry on a book.
type UserBookContribution struct {
	Contribution string         `json:"contribution"`
	Author       UserBookAuthor `json:"author"`
}

// UserBookAuthor is the author within a contribution.
type UserBookAuthor struct {
	Name string `json:"name"`
}

// keysetPageSize is the number of rows requested per keyset page. Every
// owner-scoped row query embeds it so the pager and the wire limit cannot drift.
const keysetPageSize = 100

// keysetMaxPages bounds keyset pagination so a misbehaving API cannot loop
// forever. Collection mirrors never approach this for real accounts.
const keysetMaxPages = 500

var getUserBooksQuery = fmt.Sprintf(`
	query GetUserBooks($user: Int!, $after: Int!) {
		user_books(
			where: {user_id: {_eq: $user}, id: {_gt: $after}}
			order_by: {id: asc}
			limit: %d
		) {
			id
			book_id
			status_id
			date_added
			edition {
				asin
				isbn_10
				isbn_13
				reading_format_id
				book_mappings {
					external_id
					platform { name }
				}
			}
			book {
				title
				contributions {
					contribution
					author { name }
				}
			}
		}
	}`, keysetPageSize)

// GetCurrentUser fetches the current user's ID without caching.
// Use this for fresh-owner rechecks where the cached value may be stale.
func (c *Client) GetCurrentUser(ctx context.Context) (int, error) {
	return c.fetchCurrentUserID(ctx)
}

// ListBook represents one row from the owner-scoped list_books query.
type ListBook struct {
	ID        int              `json:"id"`
	BookID    int              `json:"book_id"`
	ListID    int              `json:"list_id"`
	Position  *int             `json:"position"`
	DateAdded string           `json:"date_added"`
	Edition   *UserBookEdition `json:"edition"`
	Book      *UserBookBook    `json:"book"`
}

// getListBookAudioEditionsLimit bounds the per-work edition evidence returned
// inside each list_books page. One extra row is requested so a capped result is
// distinguishable from a work that has exactly the limit number of editions.
const getListBookAudioEditionsLimit = 100
const getListBookAudioEditionsQueryLimit = getListBookAudioEditionsLimit + 1

var getListBooksQuery = fmt.Sprintf(`
	query GetListBooks($list: Int!, $after: Int!) {
		list_books(
			where: {list_id: {_eq: $list}, id: {_gt: $after}}
			order_by: {id: asc}
			limit: %d
		) {
			id
			book_id
			list_id
			position
			date_added
			edition {
				asin
				isbn_10
				isbn_13
				reading_format_id
				book_mappings {
					external_id
					platform { name }
				}
			}
			book {
				title
				contributions {
					contribution
					author { name }
				}
				editions(
					where: {reading_format_id: {_in: [2, 3]}}
					order_by: {id: asc}
					limit: %d
				) {
					asin
					isbn_10
					isbn_13
					reading_format_id
					book_mappings {
						external_id
						platform { name }
					}
				}
			}
		}
	}`, keysetPageSize, getListBookAudioEditionsQueryLimit)

// limitListBookAudioEditions trims the one extra requested edition row and
// records that the returned evidence is incomplete. Matching must not treat a
// capped edition list as exhaustive.
func limitListBookAudioEditions(book *UserBookBook) {
	if book == nil || len(book.Editions) <= getListBookAudioEditionsLimit {
		return
	}
	book.Editions = book.Editions[:getListBookAudioEditionsLimit]
	book.EditionsCapped = true
}

// ListInfo represents one Hardcover manual list.
type ListInfo struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Ranked bool   `json:"ranked"`
}

const listOwnedByUserQuery = `query ListOwnedByUser($user: Int!, $list: Int!) {
	lists(where: {user_id: {_eq: $user}, id: {_eq: $list}}, limit: 1) {
		id
	}
}`

// ListOwnedByUser reports whether a manual list belongs to the given user. It
// asks for that exact list instead of fetching every list the user owns.
func (c *Client) ListOwnedByUser(ctx context.Context, userID, listID int) (bool, error) {
	if userID <= 0 || listID <= 0 {
		return false, fmt.Errorf("user ID and list ID are required")
	}
	var result struct {
		Lists *[]struct {
			ID int `json:"id"`
		} `json:"lists"`
	}
	if err := c.GraphQLQuery(ctx, listOwnedByUserQuery, map[string]interface{}{
		"user": userID,
		"list": listID,
	}, &result); err != nil {
		return false, fmt.Errorf("failed to check list ownership: %w", err)
	}
	if result.Lists == nil {
		return false, fmt.Errorf("malformed response: missing lists array")
	}
	switch len(*result.Lists) {
	case 0:
		return false, nil
	case 1:
		if (*result.Lists)[0].ID != listID {
			return false, fmt.Errorf("list ownership response returned list %d for list %d", (*result.Lists)[0].ID, listID)
		}
		return true, nil
	default:
		return false, fmt.Errorf("list ownership response returned %d rows", len(*result.Lists))
	}
}

// collectKeysetRows reads strictly increasing IDs until the final short page.
func collectKeysetRows[T any](
	ctx context.Context,
	label string,
	fetch func(context.Context, int) ([]T, error),
	id func(T) int,
) ([]T, error) {
	var all []T
	after := 0
	lastID := 0

	for page := range keysetMaxPages {
		batch, err := fetch(ctx, after)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch %s page %d: %w", label, page, err)
		}
		if len(batch) == 0 {
			return all, nil
		}

		for _, row := range batch {
			rowID := id(row)
			if rowID <= lastID {
				return nil, fmt.Errorf("%s not strictly ascending: row %d <= last %d", label, rowID, lastID)
			}
			lastID = rowID
		}

		all = append(all, batch...)
		if len(batch) < keysetPageSize {
			return all, nil
		}
		after = lastID
	}

	return nil, fmt.Errorf("%s pagination exceeded %d pages", label, keysetMaxPages)
}

// GetListBooks fetches all list_books rows for the given list using keyset
// pagination. Returns all rows with their positions. The caller uses position
// for ordering (ascending, with ID tie-break for null positions).
// The list must be owned by the given user.
func (c *Client) GetListBooks(ctx context.Context, userID, listID int) ([]ListBook, error) {
	owned, err := c.ListOwnedByUser(ctx, userID, listID)
	if err != nil {
		return nil, err
	}
	if !owned {
		return nil, fmt.Errorf("list %d not owned by user %d", listID, userID)
	}

	return collectKeysetRows(ctx, "list books", func(ctx context.Context, after int) ([]ListBook, error) {
		var result struct {
			ListBooks *[]ListBook `json:"list_books"`
		}
		if err := c.GraphQLQuery(ctx, getListBooksQuery, map[string]interface{}{
			"list":  listID,
			"after": after,
		}, &result); err != nil {
			return nil, err
		}
		if result.ListBooks == nil {
			return nil, fmt.Errorf("malformed response: missing list_books array")
		}

		batch := *result.ListBooks
		for i := range batch {
			limitListBookAudioEditions(batch[i].Book)
			if batch[i].ListID != listID || batch[i].BookID <= 0 {
				return nil, fmt.Errorf("invalid row %d for list %d", batch[i].ID, listID)
			}
		}
		return batch, nil
	}, func(row ListBook) int { return row.ID })
}

// GetUserBooks fetches all user_books rows for the given owner using keyset
// pagination. Returns all rows across all statuses. The caller derives the
// Want to Read subset (status_id == 1) from the result.
func (c *Client) GetUserBooks(ctx context.Context, userID int) ([]UserBookRow, error) {
	return collectKeysetRows(ctx, "user books", func(ctx context.Context, after int) ([]UserBookRow, error) {
		var result struct {
			UserBooks *[]UserBookRow `json:"user_books"`
		}
		if err := c.GraphQLQuery(ctx, getUserBooksQuery, map[string]interface{}{
			"user":  userID,
			"after": after,
		}, &result); err != nil {
			return nil, err
		}
		if result.UserBooks == nil {
			return nil, fmt.Errorf("malformed response: missing user_books array")
		}
		return *result.UserBooks, nil
	}, func(row UserBookRow) int { return row.ID })
}
