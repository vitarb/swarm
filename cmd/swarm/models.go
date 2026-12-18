package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/ui"
)

func writeModelsTable(w io.Writer, nodes []api.NodeView) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tSTATE\tHARNESS\tMODEL\tINFERENCE")
	for _, n := range nodes {
		state := ui.NodeState(n)
		// Inventory is recorded at registration. Polls add current readings
		// for exact Pi selectors, including ones covered by a wildcard.
		models := map[string]map[string]string{}
		for name, h := range n.Info.Harnesses {
			if !h.Installed && !h.Ready && len(h.Models) == 0 {
				continue
			}
			models[name] = map[string]string{}
			for _, selector := range h.Models {
				models[name][selector] = "inventory only"
			}
		}
		if state != api.NodeOffline && len(n.Inference) > 0 {
			if models["pi"] == nil {
				models["pi"] = map[string]string{}
			}
			for _, m := range n.Inference {
				if strings.HasSuffix(m.Model, "/*") {
					models["pi"][m.Model] = "inventory only"
				} else if m.Model != "" {
					models["pi"][m.Model] = ui.InferenceStatus(m)
					if m.Summary && m.SupportsHistory {
						models["pi"][m.Model] += ", summary model"
					} else if m.Summary {
						models["pi"][m.Model] += ", title model"
					}
				}
			}
		}
		if len(models) == 0 {
			fmt.Fprintf(tw, "%s\t%s\t-\tunreported\t-\n", n.ID, state)
		}
		for _, name := range slices.Sorted(maps.Keys(models)) {
			harness := name
			if !n.Info.Harnesses[name].Ready {
				harness += " (not ready)"
			}
			if len(models[name]) == 0 {
				fmt.Fprintf(tw, "%s\t%s\t%s\tunreported\t-\n", n.ID, state, harness)
			}
			for _, selector := range slices.Sorted(maps.Keys(models[name])) {
				label := selector
				if strings.IndexFunc(selector, unicode.IsControl) >= 0 {
					label = fmt.Sprintf("%q", selector)
				}
				var aliasNames []string
				for _, a := range slices.Sorted(maps.Keys(n.Info.Harnesses[name].Aliases)) {
					if n.Info.Harnesses[name].Aliases[a] == selector {
						aliasNames = append(aliasNames, a)
					}
				}
				if len(aliasNames) > 0 {
					label += " (aliases: " + strings.Join(aliasNames, ", ") + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", n.ID, state, harness, label, models[name][selector])
			}
		}
	}
	tw.Flush()
}
