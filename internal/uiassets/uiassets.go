// Package uiassets embeds the single-file MCP App views built from ui/.
// The HTML is committed so `go build` works without Node; `make ui` rebuilds
// it and CI fails when the committed copy is stale.
package uiassets

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

//go:embed dist/*.html
var dist embed.FS

// Views lists the embedded view names (file stem), sorted.
func Views() []string {
	entries, _ := fs.ReadDir(dist, "dist")
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".html"); ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// HTML returns the document for view (e.g. "inline").
func HTML(view string) ([]byte, error) {
	if strings.ContainsAny(view, `/\.`) || view == "" {
		return nil, fmt.Errorf("uiassets: invalid view %q", view)
	}
	b, err := dist.ReadFile("dist/" + view + ".html")
	if err != nil {
		return nil, fmt.Errorf("uiassets: view %q not embedded: %w", view, err)
	}
	return b, nil
}
