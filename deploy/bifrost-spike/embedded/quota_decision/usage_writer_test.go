package quota_decision

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// httpClientMethods are the methods of net/http that send a request. A writer
// that uses one of them is a writer.
var httpClientMethods = map[string]bool{
	"Do": true, "Get": true, "Head": true, "Post": true, "PostForm": true, "RoundTrip": true,
}

// httpCallSites returns the functions of a file that send an HTTP request. The
// whole surface of net/http is covered: every call of the net/http package and
// every call of a method that sends a request.
func httpCallSites(name string, src []byte) (map[string]bool, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		return nil, err
	}
	callers := map[string]bool{}
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				// A call of the package itself, for example http(...) is not
				// possible, but a plain identifier call is not an HTTP call.
				return true
			}
			// http.Get, http.Post, http.NewRequest and everything else of
			// the package.
			if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "http" {
				callers[fn.Name.Name] = true
				return true
			}
			// http.DefaultClient.Do and the like.
			if outer, ok := sel.X.(*ast.SelectorExpr); ok && outer.Sel.Name == "http" {
				callers[fn.Name.Name] = true
				return true
			}
			// A method that sends a request: Do, Post, RoundTrip and friends.
			if httpClientMethods[sel.Sel.Name] {
				callers[fn.Name.Name] = true
			}
			return true
		})
	}
	return callers, nil
}

// The embedded module has exactly one usage writer. The check looks at the
// code itself and not at one spelling of a field: every function of the
// module that sends an HTTP request is listed, and the usage endpoint is only
// read by the functions of the writer.
func TestTheEmbeddedModuleHasExactlyOneUsageWriter(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the embedded module files are not readable: %v", err)
	}

	httpCallers := map[string]bool{}
	usageCallers := map[string]bool{}
	usageFiles := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if strings.Contains(string(data), "UsageURL") {
			usageFiles[file] = true
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, data, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(node ast.Node) bool {
				// Every mention of the usage endpoint is counted, no matter how
				// the field is reached.
				if sel, ok := node.(*ast.SelectorExpr); ok && sel.Sel.Name == "UsageURL" {
					usageCallers[fn.Name.Name] = true
				}
				return true
			})
		}
		callers, err := httpCallSites(file, data)
		if err != nil {
			t.Fatalf("read the call sites of %s: %v", file, err)
		}
		for name := range callers {
			httpCallers[name] = true
		}
	}

	// The functions of the module that send an HTTP request: the decision
	// lookup and the usage delivery. A second writer would have to be one of
	// them.
	wantHTTPCallers := []string{"fetch", "postUsage", "usageHTTPClient"}
	if got := sortedKeys(httpCallers); !equalStrings(got, wantHTTPCallers) {
		t.Fatalf("the functions that talk HTTP are %v, want %v", got, wantHTTPCallers)
	}

	// The usage endpoint is read by the writer and by the configuration of
	// the plugin, and by nothing else.
	wantUsageCallers := []string{"Init", "postUsage", "reportUsage"}
	if got := sortedKeys(usageCallers); !equalStrings(got, wantUsageCallers) {
		t.Fatalf("the functions that read the usage endpoint are %v, want %v", got, wantUsageCallers)
	}
	if got := sortedKeys(usageFiles); !equalStrings(got, []string{"plugin.go"}) {
		t.Fatalf("the files that name the usage endpoint are %v, want [plugin.go]", got)
	}
}

// The check above has to see a writer that uses another HTTP API, otherwise it
// proves nothing. These fixtures are the negative cases of the analysis.
func TestTheUsageWriterAnalysisSeesEveryHTTPAPI(t *testing.T) {
	cases := map[string]string{
		"package function": `package p
func writer() { _, _ = http.Post("http://example", "application/json", nil) }`,
		"client method": `package p
func writer() { _, _ = client.Post("http://example", "application/json", nil) }`,
		"transport": `package p
func writer() { _, _ = transport.RoundTrip(nil) }`,
		"default client": `package p
func writer() { _, _ = http.DefaultClient.Do(nil) }`,
		"request builder": `package p
func writer() { _, _ = http.NewRequest("POST", "http://example", nil) }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			callers, err := httpCallSites("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if !callers["writer"] {
				t.Fatal("the analysis did not see the HTTP call of the fixture")
			}
		})
	}
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
