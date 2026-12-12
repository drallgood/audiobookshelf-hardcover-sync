package hardcover

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/audnexregion"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
)

// asinLookupBook is the book context that travels with a matched edition.
type asinLookupBook struct {
	ID           interface{} `json:"id"`
	Title        string      `json:"title"`
	BookStatusID int         `json:"book_status_id"`
	CanonicalID  interface{} `json:"canonical_id"`
}

// asinLookupEdition is one edition row returned by the editions root query. For
// an audiobook mapping lookup it also carries the edition's Audible mappings so
// candidates can still be validated and de-duplicated in Go.
type asinLookupEdition struct {
	ID              interface{}         `json:"id"`
	ASIN            *string             `json:"asin"`
	ISBN13          *string             `json:"isbn_13"`
	ISBN10          *string             `json:"isbn_10"`
	ReadingFormatID *int                `json:"reading_format_id"`
	BookMappings    []asinLookupMapping `json:"book_mappings"`
	Book            asinLookupBook      `json:"book"`
}

// asinLookupMappingRow is one book_mappings row with its edition context. The
// mappings root query returns these directly instead of filtering books through
// a nested editions relationship.
type asinLookupMappingRow struct {
	ExternalID string             `json:"external_id"`
	Platform   asinLookupPlatform `json:"platform"`
	Edition    *asinLookupEdition `json:"edition"`
}

type asinLookupPlatform struct {
	Name string `json:"name"`
}

type asinLookupMapping struct {
	ExternalID string             `json:"external_id"`
	Platform   asinLookupPlatform `json:"platform"`
}

type asinLookupCandidate struct {
	bookID   string
	book     asinLookupBook
	edition  asinLookupBookEdition
	identity string
}

// asinLookupBookEdition is kept separate so candidate values remain simple to
// compare while the raw response types above stay local to this API package.
type asinLookupBookEdition struct {
	id           string
	asin         string
	isbn13       string
	isbn10       string
	bookMappings []asinLookupMapping
}

// SearchBookByASINResult finds an edition by exact ASIN criteria and reports
// whether the result came from editions.asin or a regional Audible mapping.
// An audiobook matches only through a regional Audible mapping; editions.asin
// matches ebooks alone.
func (c *Client) SearchBookByASINResult(ctx context.Context, asin string) (*ASINLookupResult, error) {
	return c.searchBookByASINResult(ctx, asin, false)
}

// SearchBookByEditionASINResult finds an edition by its exact editions.asin
// value, including for audiobooks. The requested reading format is scoped from
// ctx in the same way as SearchBookByASINResult.
func (c *Client) SearchBookByEditionASINResult(ctx context.Context, asin string) (*ASINLookupResult, error) {
	return c.searchBookByASINResult(ctx, asin, true)
}

func (c *Client) searchBookByASINResult(ctx context.Context, asin string, editionASINOnly bool) (*ASINLookupResult, error) {
	if asin == "" {
		return nil, fmt.Errorf("ASIN cannot be empty")
	}
	if c.logger == nil {
		c.logger = logger.Get()
	}

	formatID := readingFormatIDFromCtx(ctx)
	mappingLookup := formatID == models.ReadingFormatID("audiobook") && !editionASINOnly
	query, variables := asinLookupQuery(asin, formatID, editionASINOnly)

	var response struct {
		Editions []asinLookupEdition    `json:"editions"`
		Mappings []asinLookupMappingRow `json:"book_mappings"`
	}
	if err := c.GraphQLQuery(ctx, query, variables, &response); err != nil {
		if editionASINOnly {
			return nil, fmt.Errorf("failed to search book by edition ASIN: %w", err)
		}
		return nil, fmt.Errorf("failed to search book by ASIN: %w", err)
	}

	candidates := make([]asinLookupCandidate, 0, 1)
	if mappingLookup {
		if response.Mappings == nil {
			return nil, fmt.Errorf("invalid ASIN response: book_mappings field is missing")
		}
		for _, row := range response.Mappings {
			if row.Edition == nil {
				continue
			}
			candidate, err := asinLookupCandidateFromEdition(*row.Edition, formatID)
			if err != nil {
				return nil, err
			}
			if candidate == nil {
				continue
			}
			if exactAudibleMappingID(asin, candidate.edition.bookMappings) != "" {
				candidates = append(candidates, *candidate)
			}
		}
	} else {
		if response.Editions == nil {
			return nil, fmt.Errorf("invalid ASIN response: editions field is missing")
		}
		for _, edition := range response.Editions {
			candidate, err := asinLookupCandidateFromEdition(edition, formatID)
			if err != nil {
				return nil, err
			}
			if candidate == nil {
				continue
			}
			if candidate.edition.asin == asin {
				candidates = append(candidates, *candidate)
			}
		}
	}

	candidate, err := uniqueASINLookupCandidate(asin, candidates)
	if err != nil || candidate == nil {
		return nil, err
	}
	result := &ASINLookupResult{
		Book:      asinLookupHardcoverBook(candidate),
		MatchKind: ASINMatchEditionASIN,
	}
	if mappingLookup {
		result.MatchKind = ASINMatchAudibleMapping
		result.RegionalExternalID = exactAudibleMappingID(asin, candidate.edition.bookMappings)
	}
	return result, nil
}

// asinLookupCandidateFromEdition validates one edition row and converts it into
// a candidate. A nil candidate with a nil error means the row does not apply to
// the requested reading format.
func asinLookupCandidateFromEdition(edition asinLookupEdition, formatID int) (*asinLookupCandidate, error) {
	if edition.ReadingFormatID == nil || *edition.ReadingFormatID != formatID {
		return nil, nil
	}
	bookID := asinScalarID(edition.Book.ID)
	if bookID == "" || edition.Book.Title == "" {
		return nil, fmt.Errorf("invalid ASIN response: edition is missing its book ID or title")
	}
	editionID := asinScalarID(edition.ID)
	if editionID == "" {
		return nil, fmt.Errorf("invalid ASIN response: book %s has an edition without an ID", bookID)
	}
	return &asinLookupCandidate{
		bookID: bookID,
		book:   edition.Book,
		edition: asinLookupBookEdition{
			id:           editionID,
			asin:         asinOptionalString(edition.ASIN),
			isbn13:       asinOptionalString(edition.ISBN13),
			isbn10:       asinOptionalString(edition.ISBN10),
			bookMappings: edition.BookMappings,
		},
		identity: bookID + "/" + editionID,
	}, nil
}

func asinLookupQuery(asin string, formatID int, editionASINOnly bool) (string, map[string]interface{}) {
	if editionASINOnly {
		return asinLookupEditionQuery(asin, formatID, "BookByEditionASIN")
	}
	if formatID == models.ReadingFormatID("audiobook") {
		return asinLookupMappingQuery(asin, formatID, "BookByASIN")
	}
	return asinLookupEditionQuery(asin, formatID, "BookByASIN")
}

// asinLookupEditionQuery matches editions.asin directly, so the root is the
// editions table instead of books filtered through a nested editions
// relationship.
func asinLookupEditionQuery(asin string, formatID int, operationName string) (string, map[string]interface{}) {
	variables := map[string]interface{}{
		"asin":      asin,
		"format_id": formatID,
	}
	query := fmt.Sprintf(`
query %s($format_id: Int!, $asin: String!) {
  editions(where: {_and: [{reading_format_id: {_eq: $format_id}}, {asin: {_eq: $asin}}]}) {
    id
    asin
    isbn_13
    isbn_10
    reading_format_id
    book { id title book_status_id canonical_id }
  }
}`, operationName)
	return query, variables
}

// asinLookupMappingQuery matches exact regional Audible mappings. Rooting at
// book_mappings with a flat _in on external_id avoids the nested _or lookups
// that made the old books-rooted query slow.
func asinLookupMappingQuery(asin string, formatID int, operationName string) (string, map[string]interface{}) {
	regions := audnexregion.Regions()
	asins := make([]string, 0, len(regions))
	for _, region := range regions {
		asins = append(asins, asin+":"+region)
	}
	variables := map[string]interface{}{
		"asins":     asins,
		"format_id": formatID,
	}
	query := fmt.Sprintf(`
query %s($format_id: Int!, $asins: [String!]!) {
  book_mappings(where: {_and: [{external_id: {_in: $asins}}, {edition: {reading_format_id: {_eq: $format_id}}}]}) {
    external_id
    platform { name }
    edition {
      id
      asin
      isbn_13
      isbn_10
      reading_format_id
      book { id title book_status_id canonical_id }
      book_mappings(where: {external_id: {_in: $asins}}) { external_id platform { name } }
    }
  }
}`, operationName)
	return query, variables
}

func uniqueASINLookupCandidate(asin string, candidates []asinLookupCandidate) (*asinLookupCandidate, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	first := candidates[0]
	identities := map[string]struct{}{first.identity: {}}
	for _, candidate := range candidates[1:] {
		identities[candidate.identity] = struct{}{}
	}
	if len(identities) > 1 {
		conflicts := make([]string, 0, len(identities))
		for identity := range identities {
			conflicts = append(conflicts, identity)
		}
		sort.Strings(conflicts)
		return nil, fmt.Errorf("%w: ASIN %q matched %s", ErrASINLookupConflict, asin, strings.Join(conflicts, ", "))
	}
	return &first, nil
}

func exactAudibleMappingID(asin string, mappings []asinLookupMapping) string {
	for _, region := range audnexregion.Regions() {
		for _, mapping := range mappings {
			if !strings.EqualFold(mapping.Platform.Name, "Audible") {
				continue
			}
			if mapping.ExternalID == asin+":"+region {
				return mapping.ExternalID
			}
		}
	}
	return ""
}

func asinLookupHardcoverBook(candidate *asinLookupCandidate) *models.HardcoverBook {
	book := &models.HardcoverBook{
		ID: candidate.bookID, Title: candidate.book.Title,
		BookStatusID:  candidate.book.BookStatusID,
		EditionID:     candidate.edition.id,
		EditionASIN:   candidate.edition.asin,
		EditionISBN13: candidate.edition.isbn13,
		EditionISBN10: candidate.edition.isbn10,
	}
	if canonicalID := asinScalarID(candidate.book.CanonicalID); canonicalID != "" {
		if id, err := strconv.Atoi(canonicalID); err == nil {
			book.CanonicalID = &id
		}
	}
	if book.EditionASIN == "" {
		for _, mapping := range candidate.edition.bookMappings {
			if !strings.EqualFold(mapping.Platform.Name, "Audible") && !strings.EqualFold(mapping.Platform.Name, "Amazon") {
				continue
			}
			if idx := strings.LastIndex(mapping.ExternalID, ":"); idx > 0 {
				book.EditionASIN = mapping.ExternalID[:idx]
				break
			}
		}
	}
	return book
}

func asinScalarID(value interface{}) string {
	switch v := value.(type) {
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case string:
		return v
	default:
		return ""
	}
}

func asinOptionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
