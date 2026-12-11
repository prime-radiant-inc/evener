package envvars

import (
	"fmt"
	"io"
	"text/tabwriter"
)

// ImplicitProviderVars is the help-table row covering every implicit provider
// the registry knows: each reads its own <ID>_API_KEY and <ID>_BASE_URL.
// Naming them all in a help table would be a second, drifting roster, so the
// binaries' env-var help carries this row instead.
var ImplicitProviderVars = Var{
	Name:    "<ID>_API_KEY / <ID>_BASE_URL",
	Summary: "any implicit provider's key or base URL (evener providers list)",
}

// PrintHelpTable writes vars as the two-column table the binaries' env-var
// help sections print.
func PrintHelpTable(w io.Writer, vars []Var) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, v := range vars {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\n", v.Name, v.Summary)
	}
	_ = tw.Flush()
}
