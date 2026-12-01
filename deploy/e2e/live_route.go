package e2e

import "fmt"

// routeMismatch reports why the route the controller returned does not answer
// the request, or "" when it does.
//
// The alias is the routing name the proxy resolves by model name; the provider
// is the provider that serves it. A request that named both must get both
// back: a route that answers with the right alias under the wrong provider
// sends the traffic to another provider, and a check on the alias alone would
// not notice.
//
// An empty expectation means the request named nothing to compare: the
// controller answered a policy route, and the run accepts whatever it chose.
func routeMismatch(gotAlias, gotProvider, wantAlias, wantProvider string) string {
	if wantAlias != "" && gotAlias != wantAlias {
		return fmt.Sprintf("the controller returned the alias %q, want the requested alias %q", gotAlias, wantAlias)
	}
	if wantProvider != "" && gotProvider != wantProvider {
		return fmt.Sprintf("the controller returned the provider %q, want the requested provider %q", gotProvider, wantProvider)
	}
	return ""
}
