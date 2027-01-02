package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
)

type difference struct {
	ID     string    `json:"principalId"`
	Before *proposed `json:"before"`
	After  *proposed `json:"after"`
}

func compareFiles(before, after string, out io.Writer) error {
	invalid := errors.New("expected two complete chronological reports from the same installation")
	var reports [2]report
	pairs := map[string]difference{}
	var ids []string
	for i, path := range []string{before, after} {
		b, err := os.ReadFile(path)
		r := &reports[i]
		if err != nil || json.Unmarshal(b, r) != nil || r.InstallationID == "" || r.Proposals == nil || r.AsOf.IsZero() {
			return invalid
		}
		for j := range r.Proposals {
			p := &r.Proposals[j]
			d, ok := pairs[p.ID]
			if p.ID == "" || p.GroupIDs == nil || p.Sources == nil || (i == 0 && d.Before != nil) || d.After != nil {
				return invalid
			}
			if !ok {
				ids = append(ids, p.ID)
				d.ID = p.ID
			}
			if i == 0 {
				d.Before = p
			} else {
				d.After = p
			}
			pairs[p.ID] = d
		}
	}
	a, b := reports[0], reports[1]
	if a.InstallationID != b.InstallationID || a.AsOf.After(b.AsOf) || a.Revision > b.Revision {
		return invalid
	}
	slices.Sort(ids)
	changes := []difference{}
	for _, id := range ids {
		d := pairs[id]
		x, y := d.Before, d.After
		if x == nil || y == nil || x.State != y.State || !slices.Equal(x.GroupIDs, y.GroupIDs) || !slices.Equal(x.Sources, y.Sources) {
			changes = append(changes, d)
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(changes)
}
