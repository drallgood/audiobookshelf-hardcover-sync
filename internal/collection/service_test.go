package collection

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/api/hardcover"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/config"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

func testLogger() *logger.Logger {
	return logger.Get()
}

func testConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Sync.Collections.Enabled = true
	cfg.Sync.Collections.Targets = []config.CollectionTarget{
		{LibraryName: "Audiobooks", CollectionName: "Want to Read"},
	}
	return cfg
}

func TestCollectionClaimFromInactiveProfileCanBeReplaced(t *testing.T) {
	f := newRankedFixture(t)
	cfg := testConfig()
	old, _ := f.newService(cfg)
	target := resolvedTarget{LibraryID: "lib-1", CollectionID: "col-1", LibraryName: "Audiobooks", CollectionName: "Want to Read"}
	if err := old.claimTargets([]resolvedTarget{target}, 42, false); err != nil {
		t.Fatalf("record old claim: %v", err)
	}
	active := NewService(f.absClient, f.hcClient, cfg, Options{
		ProfileID: "new", ProfileActive: func(string) bool { return true },
	}, testLogger())
	if err := active.claimTargets([]resolvedTarget{target}, 42, false); err == nil {
		t.Fatal("active profile claim was not protected")
	}
	inactive := NewService(f.absClient, f.hcClient, cfg, Options{
		ProfileID: "new", ProfileActive: func(id string) bool { return id != "test" },
	}, testLogger())
	if err := inactive.claimTargets([]resolvedTarget{target}, 42, false); err != nil {
		t.Fatalf("inactive claim was not replaceable: %v", err)
	}
	claims, err := state.LoadState(filepath.Join(cfg.Paths.DataDir, "collection-ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := claims.GetCollectionBoundTargets()
	if len(got) != 1 || got[0].ProfileID != "new" {
		t.Fatalf("stale claim survived takeover: %+v", got)
	}
}

func TestCollectionClaimsReleaseWhenTargetsCleared(t *testing.T) {
	f := newRankedFixture(t)
	cfg := testConfig()
	svc, _ := f.newService(cfg)
	target := resolvedTarget{LibraryID: "lib-1", CollectionID: "col-1", LibraryName: "Audiobooks", CollectionName: "Want to Read"}
	if err := svc.claimTargets([]resolvedTarget{target}, 42, false); err != nil {
		t.Fatalf("claim target: %v", err)
	}
	registry := filepath.Join(cfg.Paths.DataDir, "collection-ownership.json")
	claims, err := state.LoadState(registry)
	if err != nil || len(claims.GetCollectionBoundTargets()) != 1 {
		t.Fatalf("claim not recorded: %v", err)
	}
	if err := svc.claimTargets([]resolvedTarget{target}, 42, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := state.LoadState(registry); len(got.GetCollectionBoundTargets()) != 1 {
		t.Fatal("dry run released a claim")
	}
	if err := svc.claimTargets(nil, 42, false); err != nil {
		t.Fatalf("release claims: %v", err)
	}
	if got, _ := state.LoadState(registry); len(got.GetCollectionBoundTargets()) != 0 {
		t.Fatal("cleared targets retained a claim")
	}
	other := NewService(f.absClient, f.hcClient, cfg, Options{ProfileID: "other"}, testLogger())
	if err := other.claimTargets([]resolvedTarget{target}, 42, false); err != nil {
		t.Fatalf("released destination was not claimable: %v", err)
	}
}

func TestCollectionDryRunDoesNotClaimOrWrite(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedItem("item-1", "B000000001"))
	f.setUserBooks(rankedUserBook(1, 100, "2024-01-01", "B000000001"))
	cfg := testConfig()
	cfg.Sync.DryRun = true
	svc, st := f.newService(cfg)
	result, err := svc.Sync(context.Background())
	if err != nil || len(result.Targets) != 1 || !equalStringSlices(result.Targets[0].Added, []string{"item-1"}) {
		t.Fatalf("dry run did not preview the matching item: %+v, %v", result, err)
	}
	if len(f.mutationSnapshot()) != 0 || st.IsDirty() {
		t.Fatal("dry run wrote collection membership or profile state")
	}
	other := NewService(f.absClient, f.hcClient, cfg, Options{ProfileID: "other"}, testLogger())
	other.RebindState(state.NewState())
	cfg.Sync.DryRun = false
	if _, err := other.Sync(context.Background()); err != nil {
		t.Fatalf("dry run reserved the destination: %v", err)
	}
}

func TestCollectionOwnerMismatchReturnsError(t *testing.T) {
	f := newRankedFixture(t)
	svc, st := f.newService(testConfig())
	st.SetCollectionOwnerID(99)
	result, err := svc.Sync(context.Background())
	if err == nil || result == nil || !strings.Contains(result.Error, "owner mismatch") {
		t.Fatalf("expected failure for a changed Hardcover owner: %+v, %v", result, err)
	}
}

func TestCollectionClaimsAndBindingsSurviveProfileReopen(t *testing.T) {
	f := newRankedFixture(t)
	f.addItem(rankedItem("managed", "B000000001"))
	f.addItem(rankedItem("manual", "B000000002"))
	f.seedCollection("legacy", "Want to Read", "lib-1", "manual", "managed")
	f.setUserBooks(rankedUserBook(1, 100, "2024-01-01", "B000000001"), rankedUserBook(2, 200, "2024-01-01", "B000000002"))
	cfg := testConfig()
	svc, st := f.newService(cfg)
	target := resolvedTarget{LibraryID: "lib-1", CollectionID: "legacy"}
	key := collectionBindingKey("want_to_read", target, "managed")
	st.SetCollectionOwnerID(42)
	st.SetCollectionBoundTargets([]state.BoundTarget{{OwnerID: 42, LibraryID: "lib-1", LibraryName: "Audiobooks", CollectionID: "legacy", CollectionName: "Want to Read"}})
	st.SetCollectionBinding(key, 100)
	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatalf("failed to open a v4 collection binding: %v", err)
	}
	other := NewService(f.absClient, f.hcClient, cfg, Options{ProfileID: "another-profile"}, testLogger())
	other.RebindState(state.NewState())
	if _, err := other.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "managed by another sync profile") {
		t.Fatalf("second profile could claim the destination: %v", err)
	}
	if mutations := f.mutationSnapshot(); len(mutations) != 0 {
		t.Fatalf("upgrade or competing claim wrote collections: %+v", mutations)
	}
	f.setUserBooks()
	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatalf("verified removal from the now-empty shelf failed: %v", err)
	}
	rankedAssertOrder(t, "old manual member", f.collectionBooks("Want to Read"), []string{"manual"})
	if _, ok := st.GetCollectionBindings()[key]; ok {
		t.Fatal("verified removal retained a stale binding")
	}
	f.setUserBooks(rankedUserBook(3, 300, "2024-01-03", "B000000001"))
	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatalf("different book could not claim the released recording: %v", err)
	}
	rankedAssertOrder(t, "rebound recording", f.collectionBooks("Want to Read"), []string{"manual", "managed"})
	if got := st.GetCollectionBindings()[key]; got != 300 {
		t.Fatalf("rebound recording maps to %d, want 300", got)
	}
}

func TestWantToReadOrderRetainsManualMembers(t *testing.T) {
	members := []string{"item-a", "manual-1", "item-b", "manual-2", "item-c"}
	target := resolvedTarget{LibraryID: "library", CollectionID: "collection"}
	source := sourceSpec{sourceID: "want_to_read", rows: []hardcover.UserBookRow{
		{ID: 1, BookID: 100, DateAdded: "2024-01-01"},
		{ID: 2, BookID: 200, DateAdded: "2024-06-01"},
		{ID: 3, BookID: 300, DateAdded: "2024-03-01"},
	}}
	bindings := map[string]int{
		collectionBindingKey(source.sourceID, target, "item-a"): 100,
		collectionBindingKey(source.sourceID, target, "item-b"): 200,
		collectionBindingKey(source.sourceID, target, "item-c"): 300,
	}
	got := (&Service{}).computeSourceOrder(source, target, members, bindings)
	want := []string{"item-b", "item-c", "item-a", "manual-1", "manual-2"}
	if !equalStringSlices(got, want) {
		t.Fatalf("newest-first order = %v; want %v", got, want)
	}
}

func TestFilterIDs(t *testing.T) {
	ids := []string{"a", "b", "c", "d"}
	remove := []string{"b", "d"}
	result := filterIDs(ids, remove)
	expected := []string{"a", "c"}
	if len(result) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, result)
	}
	for i, id := range expected {
		if result[i] != id {
			t.Errorf("position %d: expected %s, got %s", i, id, result[i])
		}
	}
}

func TestEqualStringSlices(t *testing.T) {
	if !equalStringSlices([]string{"a", "b"}, []string{"a", "b"}) {
		t.Error("expected equal")
	}
	if equalStringSlices([]string{"a", "b"}, []string{"b", "a"}) {
		t.Error("expected not equal (order)")
	}
	if equalStringSlices([]string{"a"}, []string{"a", "b"}) {
		t.Error("expected not equal (length)")
	}
}
