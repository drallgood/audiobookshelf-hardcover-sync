package collection

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/sync/state"
)

// Serialize the short registry transaction across profiles in this process.
// The state-file lock also excludes a CLI process using the same app data.
var ownershipMu sync.Mutex

func serverIdentity(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid Audiobookshelf server URL for collection ownership")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if port := u.Port(); port == "80" && u.Scheme == "http" || port == "443" && u.Scheme == "https" {
		u.Host = strings.TrimSuffix(u.Host, ":"+port)
	}
	u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

func (s *Service) claimTargets(targets []resolvedTarget, ownerID int, dryRun bool) error {
	if len(targets) == 0 {
		return nil
	}
	server, err := serverIdentity(s.config.Audiobookshelf.URL)
	if err != nil {
		return err
	}
	path := filepath.Join(s.config.Paths.DataDir, "collection-ownership.json")
	ownershipMu.Lock()
	defer ownershipMu.Unlock()
	if !dryRun {
		lock, err := state.AcquireFileLock(path)
		if err != nil {
			return fmt.Errorf("lock collection ownership: %w", err)
		}
		defer lock.Close()
		path = lock.StatePath()
	}
	registry, err := state.LoadState(path)
	if err != nil {
		return fmt.Errorf("read collection ownership: %w", err)
	}
	claims := registry.GetCollectionBoundTargets()
	for _, target := range targets {
		for _, claim := range claims {
			if claim.ABSServerURL != server || claim.LibraryID != target.LibraryID || claim.CollectionName != target.CollectionName {
				continue
			}
			if claim.ProfileID != s.profileID || claim.OwnerID != ownerID {
				return fmt.Errorf("collection %q in library %q is managed by another sync profile", target.CollectionName, target.LibraryName)
			}
		}
	}
	if dryRun {
		return nil
	}
	// Replacing this profile's claims lets an existing profile release targets
	// it no longer configures. Save the reservation before the first ABS write.
	kept := make([]state.BoundTarget, 0, len(claims)+len(targets))
	for _, claim := range claims {
		if claim.ProfileID != s.profileID || claim.OwnerID != ownerID {
			kept = append(kept, claim)
		}
	}
	for _, target := range targets {
		kept = append(kept, state.BoundTarget{
			ABSServerURL: server, LibraryID: target.LibraryID, CollectionName: target.CollectionName, CollectionID: target.CollectionID,
			ProfileID: s.profileID, OwnerID: ownerID,
		})
	}
	if slices.Equal(claims, kept) {
		return nil
	}
	registry.SetCollectionBoundTargets(kept)
	return registry.Save(path)
}
