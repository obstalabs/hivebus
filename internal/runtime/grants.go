package runtime

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// HandleGrant is one address an ID may be reached by.
// WO-418@v2: a handle, optionally within a repository.
type HandleGrant struct {
	Handle     string `json:"handle"`
	Repository string `json:"repository,omitempty"`
}

// WO-418@v2: what the file has granted so far, to hold entries to each other.
type grantSet struct {
	byID    map[string]string      // ID -> its grants, in one order
	holders map[HandleGrant]string // handle and repository -> ID
}

// WO-418@v2: an empty set.
func newGrantSet() grantSet {
	return grantSet{byID: map[string]string{}, holders: map[HandleGrant]string{}}
}

// WO-418@v2: two keys of one ID grant the same, and a handle in a repository belongs to one ID.
func (g grantSet) add(entry TokenEntry) error {
	checks := append(model.Labels("channel_roles", entry.ChannelRoles),
		model.Labels("capabilities", entry.Capabilities)...)
	for _, pair := range entry.Handles {
		if pair.Handle == "" {
			return fmt.Errorf("token entry %q: a handles item needs a handle", entry.ID)
		}
		checks = append(checks,
			model.IDCheck{Field: "handle", Value: pair.Handle, Kind: model.IDKindLabel},
			model.IDCheck{Field: "repository", Value: pair.Repository, Kind: model.IDKindLabel})
	}
	// ValidateIDs leaves an empty value alone, and here it would be a grant of nothing.
	if slices.Contains(entry.ChannelRoles, "") || slices.Contains(entry.Capabilities, "") {
		return fmt.Errorf("token entry %q: channel_roles and capabilities hold no empty values", entry.ID)
	}
	if err := model.ValidateIDs(checks...); err != nil {
		return fmt.Errorf("token entry %q: %w", entry.ID, err)
	}

	canonical, err := canonicalGrants(entry)
	if err != nil {
		return err
	}
	if previous, seen := g.byID[entry.ID]; seen && previous != canonical {
		return fmt.Errorf("token entries for %q differ in grants", entry.ID)
	}
	g.byID[entry.ID] = canonical

	for _, pair := range entry.Handles {
		if holder, taken := g.holders[pair]; taken && holder != entry.ID {
			return fmt.Errorf("token entries %q and %q both hold handle %q in repository %q",
				holder, entry.ID, pair.Handle, pair.Repository)
		}
		g.holders[pair] = entry.ID
	}
	return nil
}

// WO-418@v2: the grants as sets, so that order and repeats within a list do not count as a difference.
func canonicalGrants(entry TokenEntry) (string, error) {
	sortedSet := func(values []string) []string {
		// an omitted list and an empty one grant the same, so neither becomes null
		sorted := append([]string{}, values...)
		slices.Sort(sorted)
		return slices.Compact(sorted)
	}
	handles := make([]string, 0, len(entry.Handles))
	for _, pair := range entry.Handles {
		handles = append(handles, pair.Handle+"\x00"+pair.Repository)
	}
	data, err := json.Marshal([][]string{
		sortedSet(handles), sortedSet(entry.ChannelRoles), sortedSet(entry.Capabilities),
	})
	return string(data), err
}

// WO-420@v2: what the token file grants an ID; every key of one ID grants the same.
func (ks *KeyStore) capabilitiesOf(id string) []string {
	if ks == nil {
		return nil
	}
	for _, entry := range ks.keys {
		if entry.ID == id {
			return entry.Capabilities
		}
	}
	return nil
}

// WO-421@v2: the participant the token file names for a handle. With a repository the pair must match; without
// one, exactly one participant may hold the handle. Session rows are never read, and without a token file
// there are no handles.
func (ks *KeyStore) resolveHandle(handle, repository string) (string, error) {
	if ks == nil {
		return "", store.ErrTargetHandleNotFound
	}
	holder := ""
	for _, entry := range ks.keys {
		for _, pair := range entry.Handles {
			if pair.Handle != handle || (repository != "" && pair.Repository != repository) {
				continue
			}
			if holder != "" && holder != entry.ID {
				return "", store.ErrTargetHandleAmbiguous
			}
			holder = entry.ID
		}
	}
	if holder == "" {
		return "", store.ErrTargetHandleNotFound
	}
	return holder, nil
}
