package collection

import (
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/isbn"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
)

// Reasons reported in UnmatchedEntry.Reason describe why a source row could not
// be matched to a playable local item.
const (
	reasonPrintEdition        = "selected edition is not an audiobook format"
	reasonNoLocalRecording    = "selected audiobook edition identifiers are not in the library"
	reasonIdentifierAmbiguous = "an edition identifier matches more than one library item"
	reasonIdentifierConflict  = "edition identifiers resolve to different library items"
	reasonNoMatch             = "no matching audiobook found in the library"
	reasonNoTitleAuthorMatch  = "no audiobook matches the title and author"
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
// The returned reason is empty on a match; otherwise it explains why the row
// could not be resolved. An empty item ID with a reason is unresolved.
func (idx *CatalogIndex) MatchRow(row hardcover.UserBookRow, aliases map[string][]string) (string, string) {
	if row.Edition != nil {
		if isAudiobookFormat(row.Edition.ReadingFormatID) {
			return idx.matchAudiobook(row, aliases)
		}
		// A selected edition that names a non-audiobook format is a deliberate
		// format choice, so withhold the row rather than matching an audiobook
		// from its title and author. An edition with no format information at
		// all still falls back below.
		if row.Edition.ReadingFormatID != 0 || editionHasIdentifiers(row.Edition) {
			return "", reasonPrintEdition
		}
	}
	return matchTitleAuthorResult(idx, row)
}

// editionHasIdentifiers reports whether an edition names any recording or book
// identifier.
func editionHasIdentifiers(edition *hardcover.UserBookEdition) bool {
	return normalizeIdentifier(edition.ASIN) != "" ||
		normalizeIdentifier(edition.ISBN10) != "" ||
		normalizeIdentifier(edition.ISBN13) != "" ||
		len(edition.BookMappings) > 0
}

// MatchUnselectedListRow matches a custom list row that has no explicitly
// selected list edition. Exact identifiers from the owner's edition hint and
// from the work's audio editions are accepted when they name exactly one local
// audiobook. A capped work-edition list is never treated as exhaustive. When
// exact identifiers name competing local recordings, they are returned so the
// caller can withhold the match and report the ambiguity; title/author is used
// only when no exact candidate exists. The final string is a reason when the
// row could not be resolved without ambiguity.
func (idx *CatalogIndex) MatchUnselectedListRow(row hardcover.UserBookRow, evidence listEditionEvidence, aliases map[string][]string) (string, []string, string) {
	exact := make(map[string]bool)
	idx.addExactEditionMatches(exact, row.BookID, evidence.ownerEdition, aliases)
	if !evidence.workEditionsCapped {
		for i := range evidence.workEditions {
			idx.addExactEditionMatches(exact, row.BookID, &evidence.workEditions[i], aliases)
		}
	}

	if len(exact) == 1 {
		for id := range exact {
			return id, nil, ""
		}
	}
	if len(exact) > 1 {
		ids := make([]string, 0, len(exact))
		for id := range exact {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return "", ids, ""
	}

	itemID, reason := matchTitleAuthorResult(idx, row)
	return itemID, nil, reason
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
	for _, raw := range []string{edition.ISBN10, edition.ISBN13} {
		if normalizeIdentifier(raw) == "" {
			continue
		}
		add(idx.isbnCandidates(raw))
	}
	// Local libraries sometimes store the edition's ISBN-10 in the ABS ASIN
	// field. Only this custom-list fallback bridges that field.
	if isbn10 := normalizeIdentifier(edition.ISBN10); isbn10 != "" {
		add(idx.ASINKeys[isbn10])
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

// matchAudiobook matches a row whose explicitly selected edition is an
// audiobook. A recording identifier that has no local candidate is ignored
// because the local catalogue may store a different form or omit it entirely;
// identifiers that do resolve must agree, and a disagreement or an identifier
// that names several recordings withholds the row. When none of the edition's
// identifiers resolve locally the row is withheld rather than guessed from
// title and author, because the user selected a specific recording. An edition
// with no identifiers at all still falls back to title and author.
func (idx *CatalogIndex) matchAudiobook(row hardcover.UserBookRow, aliases map[string][]string) (string, string) {
	ed := row.Edition
	var resolved string
	present := false
	resolvedIdentifier := false
	reason := ""

	consider := func(candidates []string) bool {
		candidates = uniqueIDs(candidates)
		if len(candidates) == 0 {
			return true
		}
		resolvedIdentifier = true
		switch {
		case len(candidates) > 1:
			reason = reasonIdentifierAmbiguous
			return false
		case resolved != "" && resolved != candidates[0]:
			reason = reasonIdentifierConflict
			return false
		}
		resolved = candidates[0]
		return true
	}

	if asin := normalizeASIN(ed.ASIN); asin != "" {
		present = true
		candidates := append([]string(nil), idx.ASINKeys[asin]...)
		if pair, ok := aliases[rowBookIDString(row.BookID)]; ok && len(pair) == 2 && normalizeASIN(pair[0]) == asin {
			candidates = append(candidates, idx.ASINKeys[normalizeASIN(pair[1])]...)
		}
		if !consider(candidates) {
			return "", reason
		}
	}
	for _, raw := range []string{ed.ISBN10, ed.ISBN13} {
		if normalizeIdentifier(raw) == "" {
			continue
		}
		present = true
		if !consider(idx.isbnCandidates(raw)) {
			return "", reason
		}
	}
	for _, mapping := range ed.BookMappings {
		platform := strings.ToLower(strings.TrimSpace(mapping.Platform.Name))
		if platform != "audible" && platform != "amazon" {
			continue
		}
		if extID := normalizeASIN(mapping.ExternalID); extID != "" {
			present = true
			if !consider(idx.ASINKeys[extID]) {
				return "", reason
			}
		}
	}

	if resolvedIdentifier {
		return resolved, ""
	}
	if present {
		return "", reasonNoLocalRecording
	}
	return matchTitleAuthorResult(idx, row)
}

// isbnCandidates resolves a raw ISBN to local item IDs. It prefers the form the
// edition states and falls back to the derived ISBN-10/13 counterpart only when
// the stated form has no local candidate, so a library that stores the other
// form still resolves without turning an exact match into an ambiguity.
func (idx *CatalogIndex) isbnCandidates(raw string) []string {
	if normalized := normalizeIdentifier(raw); normalized != "" {
		if candidates := idx.ISBNKeys[normalized]; len(candidates) > 0 {
			return candidates
		}
	}
	if parsed, ok := isbn.Parse(raw); ok {
		for _, form := range []string{parsed.ISBN10(), parsed.ISBN13()} {
			if form == "" {
				continue
			}
			if candidates := idx.ISBNKeys[strings.ToLower(form)]; len(candidates) > 0 {
				return candidates
			}
		}
	}
	return nil
}

// matchTitleAuthorResult adapts matchTitleAuthor to the reason-returning
// contract shared by the explicit and unselected match paths.
func matchTitleAuthorResult(idx *CatalogIndex, row hardcover.UserBookRow) (string, string) {
	itemID, ok := idx.matchTitleAuthor(row)
	if !ok {
		return "", reasonNoTitleAuthorMatch
	}
	return itemID, ""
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
