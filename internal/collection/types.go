package collection

// TargetResult describes the outcome of syncing one collection target.
type TargetResult struct {
	TargetKey    string           `json:"target_key"`
	LibraryID    string           `json:"library_id"`
	CollectionID string           `json:"collection_id"`
	Added        []string         `json:"added"`
	Removed      []string         `json:"removed"`
	OrderedIDs   []string         `json:"ordered_ids,omitempty"`
	Held         int              `json:"held"`
	Unresolved   int              `json:"unresolved"`
	Unmatched    int              `json:"unmatched"`
	Ambiguous    []AmbiguousEntry `json:"ambiguous,omitempty"`
	DryRun       bool             `json:"dry_run"`
	Error        string           `json:"error,omitempty"`
}

// AmbiguousEntry describes one ambiguous or unresolved match.
type AmbiguousEntry struct {
	HardcoverBookID string   `json:"hardcover_book_id"`
	HardcoverTitle  string   `json:"hardcover_title"`
	ABSItemIDs      []string `json:"abs_item_ids"`
	Reason          string   `json:"reason"`
}

// SyncResult is the overall result of a collection sync run.
type SyncResult struct {
	Targets []TargetResult `json:"targets"`
	Error   string         `json:"error,omitempty"`
}
