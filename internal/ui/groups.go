package ui

// Group is a display-only rollup. Agents names immediate members. Counts
// include nested groups. IDs are independent of ordering and display labels.
type Group struct {
	ID        string   `json:"id"`
	Parent    string   `json:"parent,omitempty"`
	Label     string   `json:"label"`
	Agents    []string `json:"agents"`
	Total     int      `json:"total"`
	Executing int      `json:"executing"`
	Settled   int      `json:"settled"`
	Attention int      `json:"attention"`
	Failed    int      `json:"failed"`
}

// Group large runs without changing the order, ownership or dependency
// relations of the underlying rows. Parent rows precede their children.
func groupRows(rows []Row) []Group {
	if len(rows) <= 64 {
		return nil
	}
	parents := make(map[string]bool)
	for _, r := range rows {
		if r.Parent != "" {
			parents[r.Parent] = true
		}
	}
	var groups []Group
	index := make(map[string]int)
	owner := make(map[string]string)
	add := func(id, parent, label string) string {
		if _, ok := index[id]; !ok {
			index[id] = len(groups)
			groups = append(groups, Group{ID: id, Parent: parent, Label: label, Agents: []string{}})
		}
		return id
	}
	for _, r := range rows {
		id := owner[r.Parent]
		if id == "" && r.DisplayTrack != "" {
			id = add("track:"+r.DisplayTrack, "", r.DisplayTrack)
		}
		if parents[r.ID] {
			id = add("parent:"+r.ID, id, r.ID)
		}
		if id == "" {
			state := r.DisplayState
			id = add("state:"+state, "", state)
		}
		owner[r.ID] = id
		g := &groups[index[id]]
		g.Agents = append(g.Agents, r.ID)
		g.Total++
		if r.Executing {
			g.Executing++
		}
		if r.Settled {
			g.Settled++
		}
		if r.Attention != "" {
			g.Attention++
		}
		if r.Failed {
			g.Failed++
		}
	}
	// Groups appear after their parents. Roll each team's totals up once.
	for i := len(groups) - 1; i >= 0; i-- {
		g := &groups[i]
		if g.Parent == "" {
			continue
		}
		parent := &groups[index[g.Parent]]
		parent.Total += g.Total
		parent.Executing += g.Executing
		parent.Settled += g.Settled
		parent.Attention += g.Attention
		parent.Failed += g.Failed
	}
	return groups
}
