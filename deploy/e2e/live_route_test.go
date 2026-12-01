package e2e

import (
	"strings"
	"testing"
)

// TestRouteMismatch covers the check the live verification makes on the route
// the controller returned. It needs no deployment, no credentials and no
// provider: the check is a pure comparison, so a wrong provider under the
// right alias has to be caught here and not only on a live run.
func TestRouteMismatch(t *testing.T) {
	cases := []struct {
		name                    string
		gotAlias, gotProvider   string
		wantAlias, wantProvider string
		wantMessageAbout        string
	}{
		{
			name:         "the requested route",
			gotAlias:     "fast",
			gotProvider:  "minimax",
			wantAlias:    "fast",
			wantProvider: "minimax",
		},
		{
			name:             "another alias",
			gotAlias:         "minimax/MiniMax-M2.7",
			gotProvider:      "minimax",
			wantAlias:        "fast",
			wantProvider:     "minimax",
			wantMessageAbout: "alias",
		},
		{
			name:             "another provider under the same alias",
			gotAlias:         "fast",
			gotProvider:      "commandcode",
			wantAlias:        "fast",
			wantProvider:     "minimax",
			wantMessageAbout: "provider",
		},
		{
			name:        "a policy route names nothing to compare",
			gotAlias:    "fast",
			gotProvider: "minimax",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := routeMismatch(tc.gotAlias, tc.gotProvider, tc.wantAlias, tc.wantProvider)
			switch {
			case tc.wantMessageAbout == "" && msg != "":
				t.Fatalf("routeMismatch reported %q, want no mismatch", msg)
			case tc.wantMessageAbout != "" && msg == "":
				t.Fatalf("routeMismatch reported no mismatch, want one about the %s", tc.wantMessageAbout)
			case tc.wantMessageAbout != "" && !strings.Contains(msg, tc.wantMessageAbout):
				t.Fatalf("routeMismatch reported %q, want a message about the %s", msg, tc.wantMessageAbout)
			}
		})
	}
}
