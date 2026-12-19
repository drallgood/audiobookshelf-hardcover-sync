package collection

import (
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
)

// CatalogIndex maps normalized identifiers to ABS item IDs for matching.
type CatalogIndex struct {
	ASINKeys  map[string][]string
	ISBNKeys  map[string][]string
	TitleKeys map[string][]string
}

// listEditionEvidence carries optional exact-edition evidence for a custom
// list row whose list_books row has no explicitly selected edition.
type listEditionEvidence struct {
	workEditions       []hardcover.UserBookEdition
	workEditionsCapped bool
	ownerEdition       *hardcover.UserBookEdition
}

// NewCatalogIndex builds an index from playable library items.
func NewCatalogIndex(items []models.AudiobookshelfBook) *CatalogIndex {
	idx := &CatalogIndex{
		ASINKeys:  make(map[string][]string),
		ISBNKeys:  make(map[string][]string),
		TitleKeys: make(map[string][]string),
	}

	for _, item := range items {
		if !isPlayable(item) {
			continue
		}
		meta := item.Media.Metadata

		if asin := normalizeASIN(meta.ASIN); asin != "" {
			idx.ASINKeys[asin] = append(idx.ASINKeys[asin], item.ID)
		}
		if isbn := normalizeIdentifier(meta.ISBN); isbn != "" {
			idx.ISBNKeys[isbn] = append(idx.ISBNKeys[isbn], item.ID)
		}

		titles := metadataTitleVariants(meta.Title, meta.Subtitle)
		for _, author := range metadataAuthorVariants(meta.AuthorName) {
			for _, title := range titles {
				key := title + "\x00" + author
				idx.TitleKeys[key] = append(idx.TitleKeys[key], item.ID)
			}
		}
	}

	return idx
}

// MatchRow matches one Hardcover user_books row to an ABS item.
// Returns the matched item ID, or empty string if unresolved/ambiguous.
func (idx *CatalogIndex) MatchRow(row hardcover.UserBookRow, aliases map[string][]string) (string, bool) {
	if row.Edition != nil {
		if isAudiobookFormat(row.Edition.ReadingFormatID) {
			return idx.matchAudiobook(row, aliases)
		}
		if normalizeIdentifier(row.Edition.ASIN) != "" || normalizeIdentifier(row.Edition.ISBN10) != "" || normalizeIdentifier(row.Edition.ISBN13) != "" || len(row.Edition.BookMappings) > 0 {
			return "", false
		}
	}
	return idx.matchTitleAuthor(row)
}

// MatchUnselectedListRow matches a custom list row that has no explicitly
// selected list edition. Exact identifiers from the owner's edition hint and
// from the work's audio editions are accepted when they name exactly one local
// audiobook. A capped work-edition list is never treated as exhaustive. When
// exact identifiers name competing local recordings, they are returned so the
// caller can withhold the match and report the ambiguity; title/author is used
// only when no exact candidate exists.
func (idx *CatalogIndex) MatchUnselectedListRow(row hardcover.UserBookRow, evidence listEditionEvidence, aliases map[string][]string) (string, []string) {
	exact := make(map[string]bool)
	idx.addExactEditionMatches(exact, row.BookID, evidence.ownerEdition, aliases)
	if !evidence.workEditionsCapped {
		for i := range evidence.workEditions {
			idx.addExactEditionMatches(exact, row.BookID, &evidence.workEditions[i], aliases)
		}
	}

	if len(exact) == 1 {
		for id := range exact {
			return id, nil
		}
	}
	if len(exact) > 1 {
		ids := make([]string, 0, len(exact))
		for id := range exact {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return "", ids
	}

	itemID, ok := idx.matchTitleAuthor(row)
	if !ok {
		return "", nil
	}
	return itemID, nil
}

// addExactEditionMatches adds local audiobook IDs named by an edition's present
// identifiers. An identifier with no local match is ignored because the local
// catalogue may omit it; identifiers that do match must all point at the same
// item, and disagreements surface as multiple IDs in matches.
func (idx *CatalogIndex) addExactEditionMatches(matches map[string]bool, bookID int, edition *hardcover.UserBookEdition, aliases map[string][]string) {
	if edition == nil || !isAudiobookFormat(edition.ReadingFormatID) {
		return
	}

	// The destination map already deduplicates, so add index entries directly
	// instead of copying candidate slices or building temporary ID sets.
	add := func(ids []string) {
		for _, id := range ids {
			if id != "" {
				matches[id] = true
			}
		}
	}

	if asin := normalizeASIN(edition.ASIN); asin != "" {
		add(idx.ASINKeys[asin])
		if pair, ok := aliases[rowBookIDString(bookID)]; ok && len(pair) == 2 && normalizeASIN(pair[0]) == asin {
			add(idx.ASINKeys[normalizeASIN(pair[1])])
		}
	}
	if isbn10 := normalizeIdentifier(edition.ISBN10); isbn10 != "" {
		add(idx.ISBNKeys[isbn10])
		// Local libraries sometimes store the edition's ISBN-10 in the ABS ASIN
		// field. Only this custom-list fallback bridges that field.
		add(idx.ASINKeys[isbn10])
	}
	if isbn13 := normalizeIdentifier(edition.ISBN13); isbn13 != "" {
		add(idx.ISBNKeys[isbn13])
	}
	for _, mapping := range edition.BookMappings {
		platform := strings.ToLower(strings.TrimSpace(mapping.Platform.Name))
		if platform != "audible" && platform != "amazon" {
			continue
		}
		if externalID := normalizeASIN(mapping.ExternalID); externalID != "" {
			add(idx.ASINKeys[externalID])
		}
	}
}

func (idx *CatalogIndex) matchAudiobook(row hardcover.UserBookRow, aliases map[string][]string) (string, bool) {
	ed := row.Edition
	var resolved string
	hasIdentifier := false
	matchIdentifier := func(candidates []string) bool {
		if len(candidates) == 0 {
			return false
		}
		hasIdentifier = true
		if len(candidates) != 1 {
			return false
		}
		if resolved != "" && resolved != candidates[0] {
			return false
		}
		resolved = candidates[0]
		return true
	}
	lookup := func(index map[string][]string, key string) []string {
		return append([]string(nil), index[key]...)
	}

	if asin := normalizeASIN(ed.ASIN); asin != "" {
		candidates := lookup(idx.ASINKeys, asin)
		if pair, ok := aliases[rowBookIDString(row.BookID)]; ok && len(pair) == 2 && normalizeASIN(pair[0]) == asin {
			candidates = append(candidates, idx.ASINKeys[normalizeASIN(pair[1])]...)
		}
		if !matchIdentifier(uniqueIDs(candidates)) {
			return "", false
		}
	}
	for _, isbn := range []string{ed.ISBN10, ed.ISBN13} {
		if key := normalizeIdentifier(isbn); key != "" {
			if !matchIdentifier(uniqueIDs(lookup(idx.ISBNKeys, key))) {
				return "", false
			}
		}
	}
	for _, mapping := range ed.BookMappings {
		platform := strings.ToLower(strings.TrimSpace(mapping.Platform.Name))
		if platform != "audible" && platform != "amazon" {
			continue
		}
		if extID := normalizeASIN(mapping.ExternalID); extID != "" {
			if !matchIdentifier(uniqueIDs(lookup(idx.ASINKeys, extID))) {
				return "", false
			}
		}
	}

	if !hasIdentifier {
		return idx.matchTitleAuthor(row)
	}
	return resolved, resolved != ""
}

func uniqueIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	return unique
}

func (idx *CatalogIndex) matchTitleAuthor(row hardcover.UserBookRow) (string, bool) {
	if row.Book == nil {
		return "", false
	}

	titles := metadataTitleVariants(row.Book.Title, "")
	if len(titles) == 0 {
		return "", false
	}

	found := make(map[string]bool)
	for _, contrib := range row.Book.Contributions {
		role := strings.ToLower(strings.TrimSpace(contrib.Contribution))
		writers := metadataAuthorVariants(contrib.Author.Name)
		if len(writers) == 0 {
			continue
		}
		// Only match author/writer roles (or empty role).
		if role != "" && role != "author" && role != "writer" {
			continue
		}
		for _, title := range titles {
			for _, writer := range writers {
				for _, id := range idx.TitleKeys[title+"\x00"+writer] {
					found[id] = true
				}
			}
		}
	}

	if len(found) == 1 {
		for id := range found {
			return id, true
		}
	}
	return "", false
}

func metadataTitleVariants(title, subtitle string) []string {
	base := foldMatchKey(title)
	sub := foldMatchKey(subtitle)
	if base == "" {
		return nil
	}
	variants := []string{base}
	if sub != "" {
		variants = append(variants, base+sub)
	}
	return variants
}

func metadataAuthorVariants(raw string) []string {
	parts := []string{strings.ToLower(raw)}
	for _, separator := range []string{";", "&", " and "} {
		var split []string
		for _, part := range parts {
			split = append(split, strings.Split(part, separator)...)
		}
		parts = split
	}
	seen := make(map[string]bool, len(parts))
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		name := foldMatchKey(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		result = append(result, name)
	}
	return result
}

// isPlayable checks whether an item is a playable audiobook.
func isPlayable(item models.AudiobookshelfBook) bool {
	if item.MediaType != "book" {
		return false
	}
	if item.IsMissing || item.IsInvalid {
		return false
	}
	if item.Media.NumTracks > 0 {
		return true
	}
	for _, file := range item.Media.AudioFiles {
		if !file.Exclude {
			return true
		}
	}
	return false
}

// isAudiobookFormat checks whether a reading_format_id is audiobook-relevant.
// Format 2 = Audio, Format 3 = Both (audiobook-relevant).
func isAudiobookFormat(formatID int) bool {
	return formatID == 2 || formatID == 3
}

// normalizeIdentifier normalizes an identifier for matching.
func normalizeIdentifier(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func normalizeASIN(raw string) string {
	asin := normalizeIdentifier(raw)
	if separator := strings.LastIndexByte(asin, ':'); separator > 0 {
		asin = asin[:separator]
	}
	return asin
}

// foldMatchKey normalizes a title for matching.
func foldMatchKey(raw string) string {
	raw = strings.TrimSpace(raw)
	var result strings.Builder
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			result.WriteRune(unicode.ToLower(r))
		}
	}
	return result.String()
}

// rowBookIDString converts a book ID to string for alias lookup.
func rowBookIDString(bookID int) string {
	if bookID == 0 {
		return ""
	}
	return strconv.Itoa(bookID)
}
