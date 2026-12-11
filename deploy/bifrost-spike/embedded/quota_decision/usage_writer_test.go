package quota_decision

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// httpSurface is the surface of net/http that sends a request: the client
// methods, the package functions and the request builders. A writer that uses
// one of them is a writer, no matter how the name is reached: a call, a method
// value, a package function under any import alias or a package-level client.
var httpSurface = map[string]bool{
	"Do": true, "Get": true, "Head": true, "Post": true, "PostForm": true,
	"RoundTrip": true, "NewRequest": true, "NewRequestWithContext": true,
}

// httpCallSites returns the functions of a file that send an HTTP request. The
// whole surface of net/http is covered: every call of the package under any
// alias, every call through a package-level client and every reference to a
// method that sends a request.
func httpCallSites(name string, src []byte) (map[string]bool, bool, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		return nil, false, err
	}
	callers := map[string]bool{}
	packageLevel := false
	isHTTPSurface := func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		// A name of the HTTP surface: the method of a client, the function
		// of the package under any alias, a method value or a package-level
		// client.
		return httpSurface[sel.Sel.Name]
	}
	for _, decl := range parsed.Decls {
		switch typed := decl.(type) {
		case *ast.FuncDecl:
			ast.Inspect(typed, func(node ast.Node) bool {
				if isHTTPSurface(node) {
					callers[typed.Name.Name] = true
				}
				return true
			})
		default:
			// A package-level declaration, for example a method value of a
			// client, is an HTTP call site outside of every function.
			ast.Inspect(decl, func(node ast.Node) bool {
				if isHTTPSurface(node) {
					packageLevel = true
				}
				return true
			})
		}
	}
	return callers, packageLevel, nil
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
		callers, packageLevel, err := httpCallSites(file, data)
		if err != nil {
			t.Fatalf("read the call sites of %s: %v", file, err)
		}
		if packageLevel {
			t.Fatalf("%s declares an HTTP call site outside of a function", file)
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

	// The package sends its requests with net/http and nothing else: it only
	// imports the standard library and the types of the gateway. A dependency
	// that brings another HTTP client would have to be named here first.
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse the imports of %s: %v", file, err)
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("read the import %s: %v", imp.Path.Value, err)
			}
			if strings.Contains(strings.Split(path, "/")[0], ".") && path != "github.com/maximhq/bifrost/core/schemas" {
				t.Fatalf("%s imports %s, which may bring another HTTP client", file, path)
			}
		}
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
import "net/http"
func writer() { _, _ = http.Post("http://example", "application/json", nil) }`,
		"aliased package": `package p
import nethttp "net/http"
func writer() { _, _ = nethttp.Post("http://example", "application/json", nil) }`,
		"client method": `package p
import "net/http"
func writer() { c := &http.Client{}; _, _ = c.Post("http://example", "application/json", nil) }`,
		"transport": `package p
import "net/http"
func writer() { _, _ = http.DefaultTransport.RoundTrip(nil) }`,
		"default client": `package p
import "net/http"
func writer() { _, _ = http.DefaultClient.Do(nil) }`,
		"request builder": `package p
import "net/http"
func writer() { _, _ = http.NewRequest("POST", "http://example", nil) }`,
		"method value": `package p
import "net/http"
func writer() { c := &http.Client{}; send := c.Do; _, _ = send(nil) }`,
		"package level method value": `package p
import "net/http"
var send = http.DefaultClient.Do
func writer() { _, _ = send(nil) }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			callers, packageLevel, err := httpCallSites("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if !callers["writer"] && !packageLevel {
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
