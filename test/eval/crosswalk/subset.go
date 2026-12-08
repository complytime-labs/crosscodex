package crosswalk

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	oscalTypes "github.com/defenseunicorns/go-oscal/src/types/oscal-1-1-3"
	"github.com/google/uuid"
)

const subsetTitleSuffix = " (eval subset)"

const (
	// ScopeProp marks a control of a subset that the profile lists. Controls
	// without it are kept only as context for the ones that have it.
	ScopeProp = "eval-scope"
	// ScopeIn is the value ScopeProp takes on a listed control.
	ScopeIn = "in"
)

// Subset returns a new catalog holding the listed controls and their ancestor
// controls, so a run over it costs a bounded number of analysis calls. Each
// listed control keeps the chain of controls above it, with their params,
// parts and props, because its statement and context can depend on them. Only
// the listed controls carry ScopeProp; the ancestors are context. Controls
// under a top-level group are kept in that group (sub-groups are flattened,
// and a control outside any group stays at the top); every unlisted control
// that leads to no listed one, including groups left empty, is dropped. Back-matter and metadata are kept as is, except the title, which is
// marked as a subset. The UUID is derived from the source UUID and the listed
// controls (OSCAL: a UUID changes when content changes), so the same source and
// controls always give byte-identical output. src is not modified.
func Subset(src *Catalog, controls []string) (*oscalTypes.Catalog, error) {
	known := map[string]bool{}
	for _, c := range src.Controls() {
		known[c.ID] = true
	}
	var unknown []string
	for _, id := range controls {
		if !known[id] {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, fmt.Errorf("controls not in source catalog %q: %s. Edit the profile's controls list to use control IDs that appear in that catalog file (the OSCAL control \"id\" values, not their labels)",
			src.Path, strings.Join(slices.Compact(unknown), ", "))
	}

	raw, err := json.Marshal(src.Doc)
	if err != nil {
		return nil, fmt.Errorf("copying catalog %q: %w", src.Path, err)
	}
	var out oscalTypes.Catalog
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("copying catalog %q: %w", src.Path, err)
	}

	wanted := map[string]bool{}
	for _, id := range controls {
		wanted[id] = true
	}
	// prune appends to dst, in document order, every control under controls (at
	// any depth) that is wanted or has a wanted descendant. A kept control keeps
	// its params, parts and props, because a listed control's text can refer to
	// them; only the children that lead to no wanted control are dropped. A
	// wanted control is marked in scope; its ancestors are context only.
	var prune func(controls *[]oscalTypes.Control, dst *[]oscalTypes.Control)
	prune = func(controls *[]oscalTypes.Control, dst *[]oscalTypes.Control) {
		if controls == nil {
			return
		}
		for _, c := range *controls {
			var kept []oscalTypes.Control
			prune(c.Controls, &kept)
			c.Controls = nil
			if len(kept) > 0 {
				c.Controls = &kept
			}
			if wanted[c.ID] {
				var props []oscalTypes.Property
				if c.Props != nil {
					props = slices.Clone(*c.Props)
				}
				props = append(props, oscalTypes.Property{Name: ScopeProp, Value: ScopeIn})
				c.Props = &props
			}
			if wanted[c.ID] || len(kept) > 0 {
				*dst = append(*dst, c)
			}
		}
	}
	// pruneGroup flattens a top-level group's sub-groups: it gathers the kept
	// controls of the group and of every group below it.
	var pruneGroup func(g oscalTypes.Group, dst *[]oscalTypes.Control)
	pruneGroup = func(g oscalTypes.Group, dst *[]oscalTypes.Control) {
		prune(g.Controls, dst)
		if g.Groups != nil {
			for _, sub := range *g.Groups {
				pruneGroup(sub, dst)
			}
		}
	}

	var groups []oscalTypes.Group
	if out.Groups != nil {
		for _, g := range *out.Groups {
			var kept []oscalTypes.Control
			pruneGroup(g, &kept)
			if len(kept) > 0 {
				g.Groups = nil
				g.Controls = &kept
				groups = append(groups, g)
			}
		}
	}
	var top []oscalTypes.Control
	prune(out.Controls, &top)

	out.Groups, out.Controls = nil, nil
	if len(groups) > 0 {
		out.Groups = &groups
	}
	if len(top) > 0 {
		out.Controls = &top
	}
	sorted := slices.Sorted(slices.Values(controls))
	out.UUID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(src.Doc.UUID+"\n"+strings.Join(slices.Compact(sorted), "\n"))).String() // DevSkim: ignore DS126858 -- UUIDv5 name hash, not a security digest
	out.Metadata.Title += subsetTitleSuffix
	return &out, nil
}
