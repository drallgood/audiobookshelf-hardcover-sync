package collection

import (
	"testing"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
)

func matchTestItem(id, asin, isbn string) models.AudiobookshelfBook {
	item := models.AudiobookshelfBook{ID: id, MediaType: "book"}
	item.Media.NumTracks = 1
	item.Media.Metadata.ASIN = asin
	item.Media.Metadata.ISBN = isbn
	item.Media.Metadata.Title = "Shared Title"
	item.Media.Metadata.AuthorName = "Shared Author"
	return item
}

func matchTestRow(bookID int, edition *hardcover.UserBookEdition) hardcover.UserBookRow {
	row := hardcover.UserBookRow{
		BookID:  bookID,
		Edition: edition,
		Book: &hardcover.UserBookBook{
			Title: "Shared Title",
			Contributions: []hardcover.UserBookContribution{
				{Contribution: "author", Author: hardcover.UserBookAuthor{Name: "Shared Author"}},
			},
		},
	}
	return row
}

func TestMatchRowIgnoresMissingIdentifiers(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-hunger", "B07HHH7L77", "9781338334906"),
	})

	// The edition carries an ASIN and both ISBN forms; the library stores the
	// ASIN and only the ISBN-13. The absent ISBN-10 must not reject the row.
	row := matchTestRow(88639, &hardcover.UserBookEdition{
		ASIN:            "B07HHH7L77",
		ISBN10:          "1338334905",
		ISBN13:          "9781338334906",
		ReadingFormatID: 2,
	})

	itemID, reason := idx.MatchRow(row, nil)
	if reason != "" {
		t.Fatalf("both-ISBN edition unexpected reason %q", reason)
	}
	if itemID != "item-hunger" {
		t.Fatalf("both-ISBN edition matched %q, want item-hunger", itemID)
	}
}

func TestMatchRowConvertsISBNForm(t *testing.T) {
	for _, tc := range []struct {
		name        string
		localISBN   string
		editionISBN string
	}{
		{name: "local ISBN-13, edition ISBN-10", localISBN: "9780306406157", editionISBN: "0306406152"},
		{name: "local ISBN-10, edition ISBN-13", localISBN: "0306406152", editionISBN: "9780306406157"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := NewCatalogIndex([]models.AudiobookshelfBook{
				matchTestItem("item-isbn", "", tc.localISBN),
			})
			row := matchTestRow(1, &hardcover.UserBookEdition{
				ISBN10:          tc.editionISBN,
				ReadingFormatID: 2,
			})
			itemID, reason := idx.MatchRow(row, nil)
			if reason != "" {
				t.Fatalf("unexpected reason %q", reason)
			}
			if itemID != "item-isbn" {
				t.Fatalf("ISBN form conversion matched %q, want item-isbn", itemID)
			}
		})
	}
}

func TestMatchRowPrefersExactISBNFormOverCounterpart(t *testing.T) {
	// The library holds the book twice, once per ISBN form. An edition that
	// states the ISBN-10 must match the item storing the ISBN-10 rather than
	// becoming ambiguous against the counterpart item.
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-ten", "", "0306406152"),
		matchTestItem("item-thirteen", "", "9780306406157"),
	})

	row := matchTestRow(1, &hardcover.UserBookEdition{ISBN10: "0306406152", ReadingFormatID: 2})
	itemID, reason := idx.MatchRow(row, nil)
	if reason != "" {
		t.Fatalf("unexpected reason %q", reason)
	}
	if itemID != "item-ten" {
		t.Fatalf("exact ISBN-10 form matched %q, want item-ten", itemID)
	}
}

func TestMatchRowIgnoresUnmatchedMappingASIN(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-a", "B00LOCAL", ""),
	})

	// The regional Audible mapping names a recording that is not in the
	// library; the edition ASIN that does resolve must still carry the row.
	row := matchTestRow(1, &hardcover.UserBookEdition{
		ASIN:            "B00LOCAL",
		ReadingFormatID: 2,
		BookMappings: []hardcover.UserBookMapping{
			{Platform: hardcover.UserBookPlatform{Name: "Audible"}, ExternalID: "B00REGIONAL"},
		},
	})

	itemID, reason := idx.MatchRow(row, nil)
	if reason != "" {
		t.Fatalf("unexpected reason %q", reason)
	}
	if itemID != "item-a" {
		t.Fatalf("regional mapping matched %q, want item-a", itemID)
	}
}

func TestMatchRowWithholdsWhenNoIdentifierResolves(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-local", "B00LOCAL", ""),
	})

	// An explicit edition names a recording that is not in the library. Even
	// though title and author would resolve, the row stays withheld.
	row := matchTestRow(1, &hardcover.UserBookEdition{
		ASIN:            "B00MISMATCH",
		ReadingFormatID: 2,
	})
	row.Book.Title = "Shared Title"

	itemID, reason := idx.MatchRow(row, nil)
	if itemID != "" {
		t.Fatalf("non-local recording resolved to %q, want withheld", itemID)
	}
	if reason != reasonNoLocalRecording {
		t.Fatalf("withheld reason = %q, want %q", reason, reasonNoLocalRecording)
	}
}

func TestMatchRowWithholdsConflictingIdentifiers(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-a", "B00ASIN", ""),
		matchTestItem("item-b", "", "9780306406157"),
	})

	// The ASIN and the ISBN point at different local recordings.
	row := matchTestRow(1, &hardcover.UserBookEdition{
		ASIN:            "B00ASIN",
		ISBN13:          "9780306406157",
		ReadingFormatID: 2,
	})

	itemID, reason := idx.MatchRow(row, nil)
	if itemID != "" {
		t.Fatalf("conflicting identifiers resolved to %q, want withheld", itemID)
	}
	if reason != reasonIdentifierConflict {
		t.Fatalf("conflict reason = %q, want %q", reason, reasonIdentifierConflict)
	}
}

func TestMatchRowWithholdsPrintEdition(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-local", "B00LOCAL", ""),
	})

	// A print edition with an ISBN is not an audiobook match.
	row := matchTestRow(1, &hardcover.UserBookEdition{
		ISBN13:          "9780306406157",
		ReadingFormatID: 1,
	})

	itemID, reason := idx.MatchRow(row, nil)
	if itemID != "" {
		t.Fatalf("print edition resolved to %q, want withheld", itemID)
	}
	if reason != reasonPrintEdition {
		t.Fatalf("print edition reason = %q, want %q", reason, reasonPrintEdition)
	}
}

func TestMatchRowTitleAuthorFallbackWithoutIdentifiers(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-title", "", ""),
	})

	row := matchTestRow(1, &hardcover.UserBookEdition{ReadingFormatID: 2})

	itemID, reason := idx.MatchRow(row, nil)
	if reason != "" {
		t.Fatalf("identifier-free edition unexpected reason %q", reason)
	}
	if itemID != "item-title" {
		t.Fatalf("identifier-free edition matched %q, want item-title", itemID)
	}
}

func TestMatchRowWithholdsPrintEditionWithoutIdentifiers(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-local", "", ""),
	})

	// The selected edition names a non-audiobook format, so the explicit format
	// choice withholds the row even though title and author would resolve.
	row := matchTestRow(1, &hardcover.UserBookEdition{ReadingFormatID: 1})

	itemID, reason := idx.MatchRow(row, nil)
	if itemID != "" {
		t.Fatalf("print edition without identifiers resolved to %q, want withheld", itemID)
	}
	if reason != reasonPrintEdition {
		t.Fatalf("print edition reason = %q, want %q", reason, reasonPrintEdition)
	}
}

func TestMatchRowFallsBackForUnspecifiedFormat(t *testing.T) {
	idx := NewCatalogIndex([]models.AudiobookshelfBook{
		matchTestItem("item-title", "", ""),
	})

	// No format information is present, so the row falls back to title/author.
	row := matchTestRow(1, &hardcover.UserBookEdition{ReadingFormatID: 0})

	itemID, reason := idx.MatchRow(row, nil)
	if reason != "" {
		t.Fatalf("unspecified format unexpected reason %q", reason)
	}
	if itemID != "item-title" {
		t.Fatalf("unspecified format matched %q, want item-title", itemID)
	}
}
