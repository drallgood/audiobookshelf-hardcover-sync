package collection

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/audiobookshelf"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/models"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

// Options configures collection service construction.
type Options struct {
	ProfileID string
	// ProfileActive reports whether another profile still manages collections.
	// A claim from an inactive profile is treated as stale and can be replaced.
	// When nil, every existing claim is treated as active (fail closed).
	ProfileActive func(profileID string) bool
}

// Service orchestrates the collection mirror.
type Service struct {
	absClient      *audiobookshelf.Client
	hcClient       *hardcover.Client
	config         *config.Config
	state          *state.State
	log            *logger.Logger
	profileID      string
	profileActive  func(profileID string) bool
	saveCheckpoint func() error
}

// NewService creates a new collection service.
func NewService(absClient *audiobookshelf.Client, hcClient *hardcover.Client, cfg *config.Config, opts Options, log *logger.Logger) *Service {
	return &Service{
		absClient:     absClient,
		hcClient:      hcClient,
		config:        cfg,
		log:           log,
		profileID:     opts.ProfileID,
		profileActive: opts.ProfileActive,
	}
}

// SetSaveCheckpoint installs the state-save callback.
func (s *Service) SetSaveCheckpoint(fn func() error) {
	s.saveCheckpoint = fn
}

// RebindState replaces the service's state pointer.
func (s *Service) RebindState(st *state.State) {
	s.state = st
}

// sourceSpec is a fully resolved source: its rows, targets, and ordering.
type sourceSpec struct {
	sourceID            string
	rows                []hardcover.UserBookRow     // Want to Read rows or list_books rows
	listBooks           []hardcover.ListBook        // only for list sources (carries positions)
	listEditionEvidence map[int]listEditionEvidence // only for list sources without an explicit edition
	targets             []resolvedTarget
}

// resolvedTarget is an internal target with resolved IDs.
type resolvedTarget struct {
	LibraryID      string
	CollectionID   string
	LibraryName    string
	CollectionName string
	MemberIDs      []string
	SourceID       string
}

// Sync performs the collection mirror sync.
func (s *Service) Sync(ctx context.Context) (*SyncResult, error) {
	result := &SyncResult{Targets: []TargetResult{}}

	if s.state == nil {
		result.Error = "collection service has no state"
		return result, fmt.Errorf("collection service has no state")
	}

	// Step 1: Fetch fresh owner
	ownerID, err := s.hcClient.GetCurrentUser(ctx)
	if err != nil {
		result.Error = fmt.Sprintf("failed to fetch owner: %v", err)
		return result, fmt.Errorf("failed to fetch owner: %w", err)
	}

	persistedOwner := s.state.GetCollectionOwnerID()
	if persistedOwner == 0 {
		if !s.config.Sync.DryRun {
			s.state.SetCollectionOwnerID(ownerID)
		}
	} else if persistedOwner != ownerID {
		result.Error = fmt.Sprintf("owner mismatch: persisted %d, fresh %d", persistedOwner, ownerID)
		return result, fmt.Errorf("owner mismatch: persisted %d, fresh %d", persistedOwner, ownerID)
	}

	// Step 2: Fetch all owner statuses
	rows, err := s.hcClient.GetUserBooks(ctx, ownerID)
	if err != nil {
		result.Error = fmt.Sprintf("failed to fetch user books: %v", err)
		return result, fmt.Errorf("failed to fetch user books: %w", err)
	}

	// Reuse owner-scoped recording evidence only when every same-book owner row
	// agrees on the audiobook edition. An explicit list edition always wins.
	ownerEditions := ownerAudiobookEditions(rows)

	// Step 3: Resolve collection targets
	targets, err := s.resolveTargets(ctx, ownerID)
	if err != nil {
		result.Error = fmt.Sprintf("failed to resolve targets: %v", err)
		return result, fmt.Errorf("failed to resolve targets: %w", err)
	}

	dryRun := s.config.Sync.DryRun
	if err := s.claimTargets(targets, ownerID, dryRun); err != nil {
		result.Error = err.Error()
		return result, err
	}

	// Step 4: Fetch ABS catalog for each target library
	catalogs := make(map[string][]models.AudiobookshelfBook)
	indices := make(map[string]*CatalogIndex)
	for _, target := range targets {
		if _, ok := catalogs[target.LibraryID]; ok {
			continue
		}
		items, err := s.fetchCatalog(ctx, target.LibraryID)
		if err != nil {
			result.Error = fmt.Sprintf("failed to fetch catalog for library %s: %v", target.LibraryName, err)
			return result, fmt.Errorf("failed to fetch catalog for library %s: %w", target.LibraryName, err)
		}
		catalogs[target.LibraryID] = items
		indices[target.LibraryID] = NewCatalogIndex(items)
	}

	// Build item→library map for routing
	itemLibrary := make(map[string]string)
	for libID, items := range catalogs {
		for _, item := range items {
			if isPlayable(item) {
				itemLibrary[item.ID] = libID
			}
		}
	}

	aliases := s.config.Sync.Collections.Aliases
	bindings := s.state.GetCollectionBindings()
	if bindings == nil {
		bindings = make(map[string]int)
	}
	identityBindings := make(map[string]int, len(bindings))
	for key, bookID := range bindings {
		identityBindings[key] = bookID
	}

	// Step 5: Build per-source specs
	sources := make([]sourceSpec, 0)

	// Want to Read source
	wantedRows := make([]hardcover.UserBookRow, 0)
	for _, row := range rows {
		if row.StatusID == 1 {
			wantedRows = append(wantedRows, row)
		}
	}
	sort.Slice(wantedRows, func(i, j int) bool {
		if wantedRows[i].DateAdded != wantedRows[j].DateAdded {
			return wantedRows[i].DateAdded < wantedRows[j].DateAdded
		}
		return wantedRows[i].ID < wantedRows[j].ID
	})

	wtTargets := make([]resolvedTarget, 0)
	for _, t := range targets {
		if t.SourceID == "want_to_read" {
			wtTargets = append(wtTargets, t)
		}
	}
	sources = append(sources, sourceSpec{
		sourceID: "want_to_read",
		rows:     wantedRows,
		targets:  wtTargets,
	})

	// Custom list sources. Repeated ListIDs represent multiple targets for one
	// source; load and plan that source once so each book is routed globally.
	seenListIDs := make(map[int]bool)
	for _, src := range s.config.Sync.Collections.ListSources {
		if seenListIDs[src.ListID] {
			continue
		}
		seenListIDs[src.ListID] = true
		listBooks, err := s.hcClient.GetListBooks(ctx, ownerID, src.ListID)
		if err != nil {
			result.Error = fmt.Sprintf("failed to fetch list %d: %v", src.ListID, err)
			return result, fmt.Errorf("failed to fetch list %d: %w", src.ListID, err)
		}

		// Sort list books by position (ascending, nil last, ID tie-break)
		sortedListBooks := make([]hardcover.ListBook, len(listBooks))
		copy(sortedListBooks, listBooks)
		sort.Slice(sortedListBooks, func(i, j int) bool {
			pi, pj := sortedListBooks[i].Position, sortedListBooks[j].Position
			if pi == nil && pj == nil {
				return sortedListBooks[i].ID < sortedListBooks[j].ID
			}
			if pi == nil {
				return false // nil goes last
			}
			if pj == nil {
				return true
			}
			if *pi != *pj {
				return *pi < *pj
			}
			return sortedListBooks[i].ID < sortedListBooks[j].ID
		})

		// Convert list books to user_book_rows for matching. Only the list row's
		// own edition is explicit; the owner's edition and the work's audio
		// editions are fallback evidence for rows with no selection.
		listRows := make([]hardcover.UserBookRow, 0, len(sortedListBooks))
		listEvidence := make(map[int]listEditionEvidence)
		for _, lb := range sortedListBooks {
			row := hardcover.UserBookRow{
				ID:        lb.ID,
				BookID:    lb.BookID,
				StatusID:  1, // treat list membership as "wanted" for this source
				DateAdded: lb.DateAdded,
				Edition:   lb.Edition,
				Book:      lb.Book,
			}
			if row.Edition == nil {
				evidence := listEvidence[row.BookID]
				if evidence.ownerEdition == nil {
					evidence.ownerEdition = ownerEditions[row.BookID]
				}
				if lb.Book != nil {
					evidence.workEditions = lb.Book.Editions
					evidence.workEditionsCapped = lb.Book.EditionsCapped
				}
				listEvidence[row.BookID] = evidence
			}
			listRows = append(listRows, row)
		}

		srcID := fmt.Sprintf("list:%d", src.ListID)
		srcTargets := make([]resolvedTarget, 0)
		for _, t := range targets {
			if t.SourceID == srcID {
				srcTargets = append(srcTargets, t)
			}
		}
		sources = append(sources, sourceSpec{
			sourceID:            srcID,
			rows:                listRows,
			listBooks:           sortedListBooks,
			listEditionEvidence: listEvidence,
			targets:             srcTargets,
		})
	}

	for _, source := range sources {
		sourceResult, sourceErr := s.planAndApplySource(ctx, source, indices, itemLibrary, aliases, bindings, identityBindings, dryRun, ownerID)
		if sourceErr != nil {
			if result.Error == "" {
				result.Error = sourceErr.Error()
			} else {
				result.Error += "; " + sourceErr.Error()
			}
		}
		result.Targets = append(result.Targets, sourceResult.Targets...)
	}

	// Step 8: Persist bound targets and save state
	if !dryRun {
		boundTargets := make([]state.BoundTarget, 0, len(targets))
		for _, source := range sources {
			for _, target := range source.targets {
				boundTargets = append(boundTargets, state.BoundTarget{
					LibraryID:      target.LibraryID,
					CollectionID:   target.CollectionID,
					LibraryName:    target.LibraryName,
					CollectionName: target.CollectionName,
					OwnerID:        ownerID,
				})
			}
		}
		s.state.SetCollectionBoundTargets(boundTargets)

		if s.saveCheckpoint != nil {
			if err := s.saveCheckpoint(); err != nil {
				result.Error = fmt.Sprintf("failed to save state: %v", err)
				return result, fmt.Errorf("failed to save state: %w", err)
			}
		}
	}

	// Propagate target errors to run error
	for _, tr := range result.Targets {
		if tr.Error != "" {
			if result.Error == "" {
				result.Error = tr.Error
			} else {
				result.Error = result.Error + "; " + tr.Error
			}
		}
	}

	if result.Error != "" {
		return result, fmt.Errorf("collection sync failed: %s", result.Error)
	}
	return result, nil
}

func ownerAudiobookEditions(rows []hardcover.UserBookRow) map[int]*hardcover.UserBookEdition {
	editions := make(map[int]*hardcover.UserBookEdition)
	keys := make(map[int]string)
	ambiguous := make(map[int]bool)
	for _, row := range rows {
		edition := row.Edition
		if edition == nil || !isAudiobookFormat(edition.ReadingFormatID) || editionIdentityKey(edition) == "" || ambiguous[row.BookID] {
			continue
		}
		key := editionIdentityKey(edition)
		if previous, ok := keys[row.BookID]; ok && previous != key {
			delete(editions, row.BookID)
			delete(keys, row.BookID)
			ambiguous[row.BookID] = true
			continue
		}
		keys[row.BookID] = key
		editions[row.BookID] = edition
	}
	return editions
}

func editionIdentityKey(edition *hardcover.UserBookEdition) string {
	if edition == nil {
		return ""
	}
	parts := []string{
		strconv.Itoa(edition.ReadingFormatID),
		normalizeASIN(edition.ASIN),
		normalizeIdentifier(edition.ISBN10),
		normalizeIdentifier(edition.ISBN13),
	}
	for _, mapping := range edition.BookMappings {
		platform := strings.ToLower(strings.TrimSpace(mapping.Platform.Name))
		if platform == "audible" || platform == "amazon" {
			parts = append(parts, platform+":"+normalizeASIN(mapping.ExternalID))
		}
	}
	sort.Strings(parts[4:])
	if parts[1] == "" && parts[2] == "" && parts[3] == "" && len(parts) == 4 {
		return ""
	}
	return strings.Join(parts, "\x00")
}

func (s *Service) recheckSource(ctx context.Context, source sourceSpec, ownerID int) error {
	freshOwner, err := s.hcClient.GetCurrentUser(ctx)
	if err != nil {
		return fmt.Errorf("failed to recheck owner: %w", err)
	}
	if freshOwner != ownerID {
		return fmt.Errorf("owner drift: expected %d, got %d", ownerID, freshOwner)
	}

	if source.sourceID == "want_to_read" {
		rows, err := s.hcClient.GetUserBooks(ctx, freshOwner)
		if err != nil {
			return fmt.Errorf("failed to recheck owner books: %w", err)
		}
		fresh := make([]hardcover.UserBookRow, 0)
		for _, row := range rows {
			if row.StatusID == 1 {
				fresh = append(fresh, row)
			}
		}
		if !sameWantToReadRows(source.rows, fresh) {
			return fmt.Errorf("Want to Read membership or ordering drifted")
		}
		return nil
	}

	var listID int
	if _, err := fmt.Sscanf(source.sourceID, "list:%d", &listID); err != nil || listID <= 0 {
		return fmt.Errorf("invalid custom list source %q", source.sourceID)
	}
	// GetListBooks carries the owner-scoped list guard itself, so the recheck
	// only needs the fresh membership comparison.
	fresh, err := s.hcClient.GetListBooks(ctx, freshOwner, listID)
	if err != nil {
		return fmt.Errorf("failed to recheck custom list %d: %w", listID, err)
	}
	if !sameListBooks(source.listBooks, fresh) {
		return fmt.Errorf("custom list %d membership or ordering drifted", listID)
	}
	return nil
}

func sameWantToReadRows(a, b []hardcover.UserBookRow) bool {
	if len(a) != len(b) {
		return false
	}
	left := make(map[int]hardcover.UserBookRow, len(a))
	for _, row := range a {
		left[row.ID] = row
	}
	for _, row := range b {
		previous, ok := left[row.ID]
		if !ok || previous.BookID != row.BookID || previous.DateAdded != row.DateAdded {
			return false
		}
	}
	return true
}

func sameListBooks(a, b []hardcover.ListBook) bool {
	if len(a) != len(b) {
		return false
	}
	left := make(map[int]hardcover.ListBook, len(a))
	for _, row := range a {
		left[row.ID] = row
	}
	for _, row := range b {
		previous, ok := left[row.ID]
		if !ok || previous.BookID != row.BookID || previous.ListID != row.ListID || !samePosition(previous.Position, row.Position) {
			return false
		}
	}
	return true
}

func samePosition(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// planAndApplySource plans and applies one source's membership changes.
func (s *Service) planAndApplySource(
	ctx context.Context,
	source sourceSpec,
	indices map[string]*CatalogIndex,
	itemLibrary map[string]string,
	aliases map[string][]string,
	bindings map[string]int,
	identityBindings map[string]int,
	dryRun bool,
	ownerID int,
) (*SyncResult, error) {
	result := &SyncResult{Targets: []TargetResult{}}

	// Build source wanted set
	sourceWanted := make(map[int]bool)
	for _, row := range source.rows {
		sourceWanted[row.BookID] = true
	}

	// Build per-source candidate graph restricted to this source's targets.
	// Exact-edition competition is recorded per work so additions can withhold
	// it instead of falling back to an older binding.
	candidates := make(map[int][]candidateMatch)
	itemToBooks := make(map[string]map[int]bool)
	exactAmbiguities := make(map[int][]string)
	// unmatchedReasons records why a row could not be resolved for a target's
	// library so the report can name the row and the reason.
	unmatchedReasons := make(map[int]map[string]string)

	for _, row := range source.rows {
		if row.Book == nil {
			continue
		}
		for _, target := range source.targets {
			idx, ok := indices[target.LibraryID]
			if !ok {
				continue
			}
			var itemID string
			var unmatchedReason string
			var matched bool
			if source.sourceID != "want_to_read" && row.Edition == nil {
				var ambiguous []string
				itemID, ambiguous, unmatchedReason = idx.MatchUnselectedListRow(row, source.listEditionEvidence[row.BookID], aliases)
				if len(ambiguous) > 0 {
					// Ambiguity is work-scoped across every configured target.
					// A unique match in another target cannot resolve it.
					exactAmbiguities[row.BookID] = mergeAmbiguousIDs(exactAmbiguities[row.BookID], ambiguous)
					continue
				}
				matched = itemID != ""
			} else {
				itemID, unmatchedReason = idx.MatchRow(row, aliases)
				matched = itemID != ""
			}
			if !matched {
				hints := existingBindingCandidates(identityBindings, row.BookID, target.LibraryID, itemLibrary, row.Edition)
				if len(hints) != 1 {
					if unmatchedReason == "" {
						unmatchedReason = reasonNoMatch
					}
					if unmatchedReasons[row.BookID] == nil {
						unmatchedReasons[row.BookID] = make(map[string]string)
					}
					unmatchedReasons[row.BookID][target.LibraryID] = unmatchedReason
					continue
				}
				itemID = hints[0]
			}
			candidates[row.BookID] = append(candidates[row.BookID], candidateMatch{
				BookID:    row.BookID,
				ItemID:    itemID,
				LibraryID: target.LibraryID,
			})
			if itemToBooks[itemID] == nil {
				itemToBooks[itemID] = make(map[int]bool)
			}
			itemToBooks[itemID][row.BookID] = true
		}
	}

	// A member without a binding is manual, even if it currently matches the source.
	// Only a successful mirror addition establishes authority to remove a member.

	sourceChoices := make(map[int]candidateMatch)
	for _, row := range source.rows {
		matches := candidates[row.BookID]
		unique := make(map[string]candidateMatch)
		bound := make(map[string]candidateMatch)
		for _, candidate := range matches {
			if len(itemToBooks[candidate.ItemID]) > 1 {
				continue
			}
			target := s.findTargetByLibrary(source.targets, candidate.LibraryID)
			if target == nil {
				continue
			}
			key := candidate.LibraryID + "\x00" + candidate.ItemID
			bindingKey := collectionBindingKey(source.sourceID, *target, candidate.ItemID)
			if boundBookID, exists := bindings[bindingKey]; exists && boundBookID != row.BookID {
				continue
			}
			unique[key] = candidate
			if bookID, ok := bindings[bindingKey]; ok && bookID == row.BookID {
				bound[key] = candidate
			}
		}
		if len(bound) == 1 {
			for _, candidate := range bound {
				sourceChoices[row.BookID] = candidate
			}
		} else if len(bound) == 0 && len(unique) == 1 {
			for _, candidate := range unique {
				sourceChoices[row.BookID] = candidate
			}
		}
	}

	// Compute membership plan per target
	for _, target := range source.targets {
		tr := TargetResult{
			TargetKey:    target.LibraryName + "/" + target.CollectionName,
			LibraryID:    target.LibraryID,
			CollectionID: target.CollectionID,
			Added:        []string{},
			Removed:      []string{},
			DryRun:       dryRun,
		}

		// Removals
		for _, memberID := range target.MemberIDs {
			bookID, bound := bindings[collectionBindingKey(source.sourceID, target, memberID)]
			if !bound {
				tr.Held++
				continue
			}
			if !sourceWanted[bookID] {
				conflictsWithWanted := false
				for wantedBookID := range itemToBooks[memberID] {
					if sourceWanted[wantedBookID] && wantedBookID != bookID {
						conflictsWithWanted = true
						break
					}
				}
				if conflictsWithWanted {
					tr.Held++
					tr.Ambiguous = append(tr.Ambiguous, AmbiguousEntry{
						HardcoverBookID: strconv.Itoa(bookID),
						ABSItemIDs:      []string{memberID},
						Reason:          "existing binding conflicts with a currently wanted book match",
					})
					continue
				}
				tr.Removed = append(tr.Removed, memberID)
			}
		}

		// Additions: for each wanted book not yet in this target
		claimedBooks := make(map[int]bool)
		for _, memberID := range target.MemberIDs {
			bookID, bound := bindings[collectionBindingKey(source.sourceID, target, memberID)]
			if bound && sourceWanted[bookID] {
				claimedBooks[bookID] = true
			}
		}

		for _, row := range source.rows {
			bookID := row.BookID
			if claimedBooks[bookID] {
				continue
			}

			// Exact ambiguity is work-scoped across targets. Check it before
			// candidates so a unique match in another target cannot select the
			// work here, and snapshot the IDs for reporting.
			if ids := exactAmbiguities[bookID]; len(ids) > 0 {
				title := ""
				if row.Book != nil {
					title = row.Book.Title
				}
				tr.Ambiguous = append(tr.Ambiguous, AmbiguousEntry{
					HardcoverBookID: strconv.Itoa(bookID),
					HardcoverTitle:  title,
					ABSItemIDs:      append([]string(nil), ids...),
					Reason:          "exact audio edition identifiers resolve to competing local recordings",
				})
				continue
			}

			matches := candidates[bookID]
			if len(matches) == 0 {
				tr.Unmatched++
				title := ""
				if row.Book != nil {
					title = row.Book.Title
				}
				reason := unmatchedReasons[bookID][target.LibraryID]
				if reason == "" {
					reason = reasonNoMatch
				}
				tr.UnmatchedEntries = append(tr.UnmatchedEntries, UnmatchedEntry{
					HardcoverBookID: strconv.Itoa(bookID),
					HardcoverTitle:  title,
					Reason:          reason,
				})
				continue
			}

			selected, hasSelection := sourceChoices[bookID]
			if !hasSelection {
				itemIDs := make(map[string]bool)
				for _, candidate := range matches {
					if candidate.LibraryID == target.LibraryID {
						itemIDs[candidate.ItemID] = true
					}
				}
				if len(itemIDs) > 0 {
					ids := make([]string, 0, len(itemIDs))
					for id := range itemIDs {
						ids = append(ids, id)
					}
					sort.Strings(ids)
					title := ""
					if row.Book != nil {
						title = row.Book.Title
					}
					tr.Ambiguous = append(tr.Ambiguous, AmbiguousEntry{
						HardcoverBookID: strconv.Itoa(bookID),
						HardcoverTitle:  title,
						ABSItemIDs:      ids,
						Reason:          "ambiguous or conflicting playable recording match",
					})
				}
				continue
			}
			if selected.LibraryID != target.LibraryID {
				continue
			}

			routeTarget := &target

			// Check if already a member of the routed target
			alreadyMember := false
			for _, memberID := range routeTarget.MemberIDs {
				if memberID == selected.ItemID {
					alreadyMember = true
					claimedBooks[bookID] = true
					break
				}
			}
			if alreadyMember {
				continue
			}

			tr.Added = append(tr.Added, selected.ItemID)
			claimedBooks[bookID] = true
			bindings[collectionBindingKey(source.sourceID, *routeTarget, selected.ItemID)] = bookID
		}

		if source.sourceID != "want_to_read" || s.config.Sync.Collections.NewestFirst {
			desiredIDs := filterIDs(target.MemberIDs, tr.Removed)
			desiredIDs = append(desiredIDs, tr.Added...)
			ordered := s.computeSourceOrder(source, target, desiredIDs, bindings)
			if !equalStringSlices(target.MemberIDs, ordered) {
				tr.OrderedIDs = ordered
			}
		}

		result.Targets = append(result.Targets, tr)
	}

	// Apply changes (unless dry run)
	if !dryRun {
		for i := range result.Targets {
			tr := &result.Targets[i]
			target := s.findTargetByName(source.targets, tr.TargetKey)
			if target == nil {
				tr.Error = "target not found during apply"
				continue
			}

			// Deferred creation: create collection if it doesn't exist yet
			if target.CollectionID == "" {
				if len(tr.Added) == 0 && len(tr.Removed) == 0 {
					continue // no changes and no collection to create
				}
				if len(tr.OrderedIDs) > 0 {
					if err := s.recheckSource(ctx, source, ownerID); err != nil {
						tr.Error = fmt.Sprintf("source changed before collection creation: %v", err)
						continue
					}
				}
				createIDs := tr.Added
				if len(tr.OrderedIDs) > 0 {
					createIDs = tr.OrderedIDs
				}
				created, err := s.absClient.CreateCollection(ctx, target.LibraryID, target.CollectionName, createIDs)
				if err != nil {
					tr.Error = fmt.Sprintf("failed to create collection: %v", err)
					continue
				}
				previousTarget := *target
				target.CollectionID = created.ID
				tr.CollectionID = created.ID
				for _, itemID := range tr.Added {
					oldKey := collectionBindingKey(source.sourceID, previousTarget, itemID)
					if bookID, ok := bindings[oldKey]; ok {
						delete(bindings, oldKey)
						bindings[collectionBindingKey(source.sourceID, *target, itemID)] = bookID
					}
				}
				// Verify creation readback
				verifyDetail, err := s.absClient.GetCollection(ctx, created.ID)
				if err != nil {
					tr.Error = fmt.Sprintf("creation readback failed: %v", err)
					continue
				}
				if verifyDetail.ID != created.ID || verifyDetail.Name != target.CollectionName || verifyDetail.LibraryID != target.LibraryID {
					tr.Error = "creation readback mismatch"
					continue
				}
				verifyIDs := extractBookIDs(verifyDetail.Books)
				if !equalStringSlices(createIDs, verifyIDs) {
					tr.Error = "creation membership mismatch"
					continue
				}
				target.MemberIDs = verifyIDs
				continue // additions were handled by creation
			}

			if len(tr.Removed) > 0 || len(tr.OrderedIDs) > 0 {
				if err := s.recheckSource(ctx, source, ownerID); err != nil {
					tr.Error = fmt.Sprintf("source changed before collection write: %v", err)
					continue
				}
			}

			if len(tr.Removed) == 0 && len(tr.Added) == 0 && len(tr.OrderedIDs) == 0 {
				continue
			}

			// Pre-write: exact membership and order check.
			fresh, err := s.absClient.GetCollection(ctx, target.CollectionID)
			if err != nil {
				tr.Error = fmt.Sprintf("pre-write re-read failed: %v", err)
				continue
			}
			if fresh.ID != target.CollectionID {
				tr.Error = fmt.Sprintf("collection ID mismatch: expected %s, got %s", target.CollectionID, fresh.ID)
				continue
			}
			if fresh.Name != target.CollectionName {
				tr.Error = fmt.Sprintf("collection name mismatch: expected %q, got %q", target.CollectionName, fresh.Name)
				continue
			}
			if fresh.LibraryID != target.LibraryID {
				tr.Error = fmt.Sprintf("collection library mismatch: expected %s, got %s", target.LibraryID, fresh.LibraryID)
				continue
			}
			freshIDs := extractBookIDs(fresh.Books)
			drifted := len(freshIDs) != len(target.MemberIDs)
			if !drifted {
				for j, id := range freshIDs {
					if id != target.MemberIDs[j] {
						drifted = true
						break
					}
				}
			}
			if drifted {
				tr.Error = "membership or order drifted before write"
				continue
			}

			// Batch remove
			if len(tr.Removed) > 0 {
				if err := s.absClient.BatchRemoveFromCollection(ctx, target.CollectionID, tr.Removed); err != nil {
					tr.Error = fmt.Sprintf("batch remove failed: %v", err)
					continue
				}
				afterRemove, err := s.absClient.GetCollection(ctx, target.CollectionID)
				if err != nil {
					tr.Error = fmt.Sprintf("remove readback failed: %v", err)
					continue
				}
				if !collectionMatchesTarget(afterRemove, target) {
					tr.Error = "remove readback identity mismatch"
					continue
				}
				expectedIDs := filterIDs(target.MemberIDs, tr.Removed)
				actualIDs := extractBookIDs(afterRemove.Books)
				if !equalStringSlices(expectedIDs, actualIDs) {
					tr.Error = "remove readback mismatch"
					continue
				}
				// Update target membership for subsequent operations
				target.MemberIDs = actualIDs
				for _, itemID := range tr.Removed {
					key := collectionBindingKey(source.sourceID, *target, itemID)
					delete(bindings, key)
					s.state.RemoveCollectionBinding(key)
				}
			}

			// Batch add
			if len(tr.Added) > 0 {
				if err := s.absClient.BatchAddToCollection(ctx, target.CollectionID, tr.Added); err != nil {
					tr.Error = fmt.Sprintf("batch add failed: %v", err)
					continue
				}
				afterAdd, err := s.absClient.GetCollection(ctx, target.CollectionID)
				if err != nil {
					tr.Error = fmt.Sprintf("add readback failed: %v", err)
					continue
				}
				if !collectionMatchesTarget(afterAdd, target) {
					tr.Error = "add readback identity mismatch"
					continue
				}
				actualIDs := extractBookIDs(afterAdd.Books)
				expectedLen := len(target.MemberIDs) + len(tr.Added)
				if len(actualIDs) != expectedLen {
					tr.Error = fmt.Sprintf("add readback length mismatch: expected %d, got %d", expectedLen, len(actualIDs))
					continue
				}
				for j, existingID := range target.MemberIDs {
					if actualIDs[j] != existingID {
						tr.Error = "add readback changed retained member order"
						break
					}
				}
				if tr.Error != "" {
					continue
				}
				seen := make(map[string]bool, len(actualIDs))
				for _, id := range actualIDs {
					if seen[id] {
						tr.Error = "add readback has duplicates"
						break
					}
					seen[id] = true
				}
				if tr.Error != "" {
					continue
				}
				for _, addedID := range tr.Added {
					if !seen[addedID] {
						tr.Error = fmt.Sprintf("add readback missing %s", addedID)
						break
					}
				}
				if tr.Error != "" {
					continue
				}
				if len(seen) != len(target.MemberIDs)+len(tr.Added) {
					tr.Error = "add readback contained unexpected members"
					continue
				}
				// Update target membership
				target.MemberIDs = actualIDs
			}

			if tr.Error != "" {
				continue
			}
			if len(tr.OrderedIDs) > 0 && !equalStringSlices(target.MemberIDs, tr.OrderedIDs) {
				if err := s.absClient.ReorderCollection(ctx, target.CollectionID, tr.OrderedIDs); err != nil {
					tr.Error = fmt.Sprintf("reorder failed: %v", err)
					continue
				}
				afterReorder, err := s.absClient.GetCollection(ctx, target.CollectionID)
				if err != nil {
					tr.Error = fmt.Sprintf("reorder readback failed: %v", err)
					continue
				}
				if afterReorder.ID != target.CollectionID || afterReorder.Name != target.CollectionName || afterReorder.LibraryID != target.LibraryID {
					tr.Error = "reorder readback identity mismatch"
					continue
				}
				postReorderIDs := extractBookIDs(afterReorder.Books)
				if !equalStringSlices(tr.OrderedIDs, postReorderIDs) {
					tr.Error = "reorder readback mismatch"
					continue
				}
				target.MemberIDs = postReorderIDs
			}
		}
	}

	if !dryRun {
		for i := range result.Targets {
			tr := &result.Targets[i]
			if tr.Error != "" {
				continue
			}
			target := s.findTargetByName(source.targets, tr.TargetKey)
			if target == nil || target.CollectionID == "" {
				continue
			}
			for _, itemID := range target.MemberIDs {
				if bookID, ok := bindings[collectionBindingKey(source.sourceID, *target, itemID)]; ok {
					s.state.SetCollectionBinding(collectionBindingKey(source.sourceID, *target, itemID), bookID)
				}
			}
		}
	}

	return result, nil
}

type candidateMatch struct {
	BookID    int
	ItemID    string
	LibraryID string
}

func existingBindingCandidates(bindings map[string]int, bookID int, libraryID string, itemLibrary map[string]string, edition *hardcover.UserBookEdition) []string {
	if edition != nil {
		if normalizeIdentifier(edition.ASIN) != "" || normalizeIdentifier(edition.ISBN10) != "" || normalizeIdentifier(edition.ISBN13) != "" || len(edition.BookMappings) > 0 {
			return nil
		}
	}
	candidates := make(map[string]bool)
	for key, boundBookID := range bindings {
		if boundBookID != bookID {
			continue
		}
		itemID := key
		if separator := strings.LastIndexByte(key, 0); separator >= 0 {
			itemID = key[separator+1:]
		}
		if itemID != "" && itemLibrary[itemID] == libraryID {
			candidates[itemID] = true
		}
	}
	if len(candidates) != 1 {
		return nil
	}
	result := make([]string, 0, 1)
	for itemID := range candidates {
		result = append(result, itemID)
	}
	return result
}

func mergeAmbiguousIDs(existing, additional []string) []string {
	seen := make(map[string]bool, len(existing)+len(additional))
	merged := make([]string, 0, len(existing)+len(additional))
	for _, group := range [2][]string{existing, additional} {
		for _, id := range group {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			merged = append(merged, id)
		}
	}
	sort.Strings(merged)
	return merged
}

func collectionBindingKey(sourceID string, target resolvedTarget, itemID string) string {
	return sourceID + "\x00" + target.LibraryID + "\x00" + target.CollectionID + "\x00" + itemID
}

func (s *Service) computeSourceOrder(source sourceSpec, target resolvedTarget, members []string, bindings map[string]int) []string {
	positions := make(map[int]int, len(source.rows))
	if source.sourceID == "want_to_read" {
		rows := append([]hardcover.UserBookRow(nil), source.rows...)
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].DateAdded != rows[j].DateAdded {
				return rows[i].DateAdded > rows[j].DateAdded
			}
			return rows[i].ID > rows[j].ID
		})
		for i, row := range rows {
			positions[row.BookID] = i
		}
	} else {
		for i, row := range source.rows {
			positions[row.BookID] = i
		}
	}

	type orderedMember struct {
		id    string
		order int
	}
	known := make([]orderedMember, 0, len(members))
	unknown := make([]string, 0)
	for _, id := range members {
		bookID, ok := bindings[collectionBindingKey(source.sourceID, target, id)]
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		order, ok := positions[bookID]
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		known = append(known, orderedMember{id: id, order: order})
	}
	sort.SliceStable(known, func(i, j int) bool { return known[i].order < known[j].order })
	result := make([]string, 0, len(members))
	for _, member := range known {
		result = append(result, member.id)
	}
	return append(result, unknown...)
}

func (s *Service) findTargetByLibrary(targets []resolvedTarget, libraryID string) *resolvedTarget {
	for i := range targets {
		if targets[i].LibraryID == libraryID {
			return &targets[i]
		}
	}
	return nil
}

func (s *Service) findTargetByName(targets []resolvedTarget, key string) *resolvedTarget {
	for i := range targets {
		if targets[i].LibraryName+"/"+targets[i].CollectionName == key {
			return &targets[i]
		}
	}
	return nil
}

func (s *Service) resolveTargets(ctx context.Context, ownerID int) ([]resolvedTarget, error) {
	libraries, err := s.absClient.GetLibraries(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch libraries: %w", err)
	}

	collections, err := s.absClient.GetCollections(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch collections: %w", err)
	}

	boundTargets := s.state.GetCollectionBoundTargets()
	boundMap := make(map[string]state.BoundTarget)
	for _, bt := range boundTargets {
		key := bt.LibraryName + "/" + bt.CollectionName
		boundMap[key] = bt
	}

	var targets []resolvedTarget

	// Resolve Want to Read targets
	for _, cfgTarget := range s.config.Sync.Collections.Targets {
		library, err := resolveLibrary(libraries, cfgTarget.LibraryName)
		if err != nil {
			return nil, err
		}

		target, err := s.resolveOneTarget(ctx, library, cfgTarget.LibraryName, cfgTarget.CollectionName, boundMap, collections, "want_to_read", ownerID)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}

	// Resolve custom list sources
	for _, src := range s.config.Sync.Collections.ListSources {
		library, err := resolveLibrary(libraries, src.LibraryName)
		if err != nil {
			return nil, err
		}

		target, err := s.resolveOneTarget(ctx, library, src.LibraryName, src.CollectionName, boundMap, collections, fmt.Sprintf("list:%d", src.ListID), ownerID)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}

	seenTargets := make(map[string]string, len(targets))
	seenSourceLibraries := make(map[string]string, len(targets))
	for _, target := range targets {
		sourceLibraryKey := target.SourceID + "\x00" + target.LibraryID
		if previousName, exists := seenSourceLibraries[sourceLibraryKey]; exists {
			return nil, fmt.Errorf("source %q has multiple collections in library %q: %q and %q", target.SourceID, target.LibraryName, previousName, target.CollectionName)
		}
		seenSourceLibraries[sourceLibraryKey] = target.CollectionName
		key := target.LibraryID + "\x00" + target.CollectionName
		if priorSource, exists := seenTargets[key]; exists && priorSource != target.SourceID {
			return nil, fmt.Errorf("collection target %q in library %q is configured for both %q and %q", target.CollectionName, target.LibraryName, priorSource, target.SourceID)
		}
		seenTargets[key] = target.SourceID
	}
	return targets, nil
}

func resolveLibrary(libraries []audiobookshelf.AudiobookshelfLibrary, name string) (*audiobookshelf.AudiobookshelfLibrary, error) {
	var library *audiobookshelf.AudiobookshelfLibrary
	matches := 0
	for i := range libraries {
		if strings.EqualFold(libraries[i].Name, name) {
			library = &libraries[i]
			matches++
		}
	}
	if matches == 0 {
		return nil, fmt.Errorf("library %q not found", name)
	}
	if matches > 1 {
		return nil, fmt.Errorf("duplicate libraries named %q", name)
	}
	return library, nil
}

func (s *Service) resolveOneTarget(ctx context.Context, library *audiobookshelf.AudiobookshelfLibrary, libraryName, collectionName string, boundMap map[string]state.BoundTarget, collections []audiobookshelf.Collection, sourceID string, ownerID int) (resolvedTarget, error) {
	key := libraryName + "/" + collectionName

	// Check bound target
	if bt, ok := boundMap[key]; ok && bt.CollectionID != "" {
		if bt.OwnerID != ownerID {
			return resolvedTarget{}, fmt.Errorf("bound collection %q owner mismatch: expected %d, got %d", collectionName, ownerID, bt.OwnerID)
		}
		if bt.LibraryID != library.ID {
			return resolvedTarget{}, fmt.Errorf("bound collection %q library identity changed: expected %s, got %s", collectionName, bt.LibraryID, library.ID)
		}
		var found *audiobookshelf.Collection
		for i := range collections {
			if collections[i].ID == bt.CollectionID {
				found = &collections[i]
				break
			}
		}
		if found == nil {
			return resolvedTarget{}, fmt.Errorf("bound collection %q (ID %s) not found", collectionName, bt.CollectionID)
		}
		if found.LibraryID != bt.LibraryID {
			return resolvedTarget{}, fmt.Errorf("bound collection %q library mismatch: expected %s, got %s", collectionName, bt.LibraryID, found.LibraryID)
		}
		if found.Name != bt.CollectionName {
			return resolvedTarget{}, fmt.Errorf("bound collection %q name mismatch: expected %q, got %q", collectionName, bt.CollectionName, found.Name)
		}

		detail, err := s.absClient.GetCollection(ctx, bt.CollectionID)
		if err != nil {
			return resolvedTarget{}, fmt.Errorf("failed to fetch collection %q: %w", collectionName, err)
		}
		if detail.ID != bt.CollectionID || detail.Name != bt.CollectionName || detail.LibraryID != bt.LibraryID {
			return resolvedTarget{}, fmt.Errorf("bound collection %q detail identity mismatch", collectionName)
		}

		return resolvedTarget{
			LibraryID:      bt.LibraryID,
			CollectionID:   bt.CollectionID,
			LibraryName:    libraryName,
			CollectionName: collectionName,
			MemberIDs:      extractBookIDs(detail.Books),
			SourceID:       sourceID,
		}, nil
	}

	// Unbound: find by name within library
	var matching []audiobookshelf.Collection
	for _, c := range collections {
		if c.LibraryID == library.ID && c.Name == collectionName {
			matching = append(matching, c)
		}
	}

	if len(matching) == 1 {
		detail, err := s.absClient.GetCollection(ctx, matching[0].ID)
		if err != nil {
			return resolvedTarget{}, fmt.Errorf("failed to fetch collection %q: %w", collectionName, err)
		}
		if detail.ID != matching[0].ID || detail.Name != collectionName || detail.LibraryID != library.ID {
			return resolvedTarget{}, fmt.Errorf("collection %q detail identity mismatch", collectionName)
		}

		return resolvedTarget{
			LibraryID:      library.ID,
			CollectionID:   matching[0].ID,
			LibraryName:    libraryName,
			CollectionName: collectionName,
			MemberIDs:      extractBookIDs(detail.Books),
			SourceID:       sourceID,
		}, nil
	}

	if len(matching) > 1 {
		return resolvedTarget{}, fmt.Errorf("duplicate collections named %q in library %q", collectionName, libraryName)
	}

	// Zero matches: defer creation until non-empty verified additions
	// Return a placeholder; creation happens in planAndApplySource
	return resolvedTarget{
		LibraryID:      library.ID,
		CollectionID:   "",
		LibraryName:    libraryName,
		CollectionName: collectionName,
		SourceID:       sourceID,
	}, nil
}

func (s *Service) fetchCatalog(ctx context.Context, libraryID string) ([]models.AudiobookshelfBook, error) {
	var all []models.AudiobookshelfBook
	const pageSize = 250
	const maxPages = 200

	total := 0
	seen := make(map[string]bool)
	for page := range maxPages {
		resp, err := s.absClient.GetLibraryItemsPaged(ctx, libraryID, pageSize, page)
		if err != nil {
			return nil, err
		}
		if page == 0 {
			total = resp.Total
		}
		count := len(all) + len(resp.Results)
		if total != resp.Total || count > total || len(resp.Results) < pageSize && count != total {
			return nil, fmt.Errorf("inconsistent catalog page %d: received %d of %d items", page, count, total)
		}
		for _, item := range resp.Results {
			if item.ID == "" || seen[item.ID] {
				return nil, fmt.Errorf("invalid or duplicate item ID on catalog page %d", page)
			}
			seen[item.ID] = true
		}
		all = append(all, resp.Results...)
		if count == total {
			return all, nil
		}
	}
	return nil, fmt.Errorf("catalog pagination exceeded %d pages", maxPages)
}

func collectionMatchesTarget(collection *audiobookshelf.Collection, target *resolvedTarget) bool {
	return collection != nil && collection.ID == target.CollectionID && collection.Name == target.CollectionName && collection.LibraryID == target.LibraryID
}

func extractBookIDs(books []audiobookshelf.CollectionBook) []string {
	ids := make([]string, 0, len(books))
	for _, b := range books {
		ids = append(ids, b.ID)
	}
	return ids
}

func filterIDs(ids []string, remove []string) []string {
	removeSet := make(map[string]bool)
	for _, id := range remove {
		removeSet[id] = true
	}
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if !removeSet[id] {
			result = append(result, id)
		}
	}
	return result
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
