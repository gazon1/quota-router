package quota_decision

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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

// allowedImports is the list of the imports of the plugin. The plugin sends
// its requests with net/http: a package that opens a socket, that brings
// another client or that calls the system directly is not on the list and
// has to be named here first.
var allowedImports = map[string]bool{
	"bytes": true, "context": true, "crypto/rand": true, "encoding/hex": true,
	"encoding/json": true, "fmt": true, "io": true, "math": true,
	"net/http": true, "net/url": true, "os": true, "strconv": true,
	"strings": true, "sync": true, "time": true,
	"github.com/maximhq/bifrost/core/schemas": true,
}

// isHTTPFunc reports whether an object is a function of net/http that belongs
// to the surface that sends a request. The name is resolved to the function
// it really is, so a method of another package with the same name is not a
// writer.
func isHTTPFunc(obj types.Object) bool {
	if obj == nil {
		return false
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return false
	}
	if fn.Pkg().Path() != "net/http" {
		return false
	}
	return httpSurface[fn.Name()]
}

// httpCallSites returns the functions of a file that send an HTTP request. The
// analysis resolves every name to the function it really is: a writer is a
// function of net/http, not a function that happens to carry the same name.
// A method of another type and a method of another package are not writers,
// so a new writer cannot hide behind a name or behind an import alias.
func httpCallSites(name string, src []byte) (map[string]bool, bool, error) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return nil, false, err
	}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{
		Importer:                 sharedImporter(),
		Error:                    func(error) {},
		DisableUnusedImportCheck: true,
	}
	check := types.NewChecker(&conf, fset, types.NewPackage(name, parsed.Name.Name), info)
	// The types of the dependencies of the package are not needed for the
	// analysis, so a broken import does not stop it: only the names of net/http
	// matter here.
	_ = check.Files([]*ast.File{parsed})

	callers := map[string]bool{}
	packageLevel := false
	isHTTPSurface := func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.SelectorExpr:
			return isHTTPFunc(info.Uses[typed.Sel])
		case *ast.Ident:
			// A dot import brings the names of net/http into the file without
			// a selector, so the bare names are resolved as well.
			return isHTTPFunc(info.Uses[typed])
		}
		return false
	}
	for _, decl := range parsed.Decls {
		switch typed := decl.(type) {
		case *ast.FuncDecl:
			ast.Inspect(typed, func(node ast.Node) bool {
				if isHTTPSurface(node) {
					callers[declarationKey(name, typed)] = true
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

// declarationKey is the identity of a declaration: the file it lives in and
// the receiver it belongs to. A method that carries the name of a function is
// another declaration, so an extra writer cannot hide behind a name.
func declarationKey(file string, decl *ast.FuncDecl) string {
	key := file + ":"
	if decl.Recv != nil && len(decl.Recv.List) > 0 {
		receiver := ""
		if expr, ok := decl.Recv.List[0].Type.(*ast.StarExpr); ok {
			if ident, ok := expr.X.(*ast.Ident); ok {
				receiver = "(*" + ident.Name + ")."
			}
		} else if ident, ok := decl.Recv.List[0].Type.(*ast.Ident); ok {
			receiver = ident.Name + "."
		}
		key += receiver
	}
	return key + decl.Name.Name
}

// moduleStubImporter resolves the standard library from its source and every
// other package to an empty one: the analysis only needs to know which names
// belong to net/http.
type moduleStubImporter struct {
	mu     sync.Mutex
	stdlib types.Importer
	cache  map[string]*types.Package
}

func (i *moduleStubImporter) Import(path string) (*types.Package, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if pkg, ok := i.cache[path]; ok {
		return pkg, nil
	}
	if i.cache == nil {
		i.cache = map[string]*types.Package{}
	}
	if strings.Contains(strings.Split(path, "/")[0], ".") {
		pkg := types.NewPackage(path, "stub")
		i.cache[path] = pkg
		return pkg, nil
	}
	pkg, err := i.stdlib.Import(path)
	if err != nil {
		return nil, err
	}
	i.cache[path] = pkg
	return pkg, nil
}

// sharedImporter is the importer of the analysis. The standard library is
// compiled once for the whole test binary, so the analysis does not pay for
// it on every file.
var sharedImporter = sync.OnceValue(func() *moduleStubImporter {
	return &moduleStubImporter{stdlib: importer.ForCompiler(token.NewFileSet(), "source", nil)}
})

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
					usageCallers[declarationKey(file, fn)] = true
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

	// The declarations of the module that send an HTTP request: the decision
	// lookup and the usage delivery. A second writer would have to be one of
	// them, and it is counted by its own declaration, not by its name.
	wantHTTPCallers := []string{"plugin.go:(*Plugin).fetch", "plugin.go:(*Plugin).postUsage"}
	if got := sortedKeys(httpCallers); !equalStrings(got, wantHTTPCallers) {
		t.Fatalf("the functions that talk HTTP are %v, want %v", got, wantHTTPCallers)
	}

	// The package sends its requests with net/http and nothing else. The
	// imports of the package are an allowlist, so a second way out of the
	// process (a raw socket, another client, a system call) has to be named
	// here first.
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
			if !allowedImports[path] {
				t.Fatalf("%s imports %s, which is not on the list of the imports of the plugin", file, path)
			}
		}
	}

	// The usage endpoint is read by the writer and by the configuration of
	// the plugin, and by nothing else.
	wantUsageCallers := []string{"plugin.go:(*Plugin).postUsage", "plugin.go:(*Plugin).reportUsage", "plugin.go:Init"}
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
		"dot import": `package p
import . "net/http"
func writer() { _, _ = Post("http://example", "application/json", nil) }`,
		"dot import of a client method": `package p
import . "net/http"
func writer() { c := &Client{}; _, _ = c.Post("http://example", "application/json", nil) }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			callers, packageLevel, err := httpCallSites("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if !callers["fixture.go:writer"] && !packageLevel {
				t.Fatal("the analysis did not see the HTTP call of the fixture")
			}
		})
	}
}

// The analysis resolves the names, so a name that belongs to another package
// is not a writer. Without that, a writer could hide behind a name that the
// surface of net/http happens to carry.
func TestTheUsageWriterAnalysisIgnoresTheNamesOfOtherPackages(t *testing.T) {
	cases := map[string]string{
		"a method of another package": `package p
import "sync"
func writer() { var once sync.Once; once.Do(func() {}) }`,
		"a method of a local type": `package p
type client struct{}
func (client) Post(url string) error { return nil }
func writer() { var c client; _ = c.Post("http://example") }`,
		"a function of another package": `package p
import "net/url"
func writer() { _, _ = url.Parse("http://example") }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			callers, packageLevel, err := httpCallSites("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if callers["fixture.go:writer"] || packageLevel {
				t.Fatal("the analysis took a name of another package for a writer")
			}
		})
	}
}

// A writer is counted by its own declaration: a method that carries the name
// of a writer is a second writer, and the check has to see it.
func TestTheUsageWriterAnalysisCountsEveryDeclaration(t *testing.T) {
	src := `package p
import "net/http"
func fetch() { _, _ = http.Post("http://example", "application/json", nil) }
type Plugin struct{}
func (p *Plugin) fetch() { _, _ = http.Post("http://example", "application/json", nil) }`
	callers, packageLevel, err := httpCallSites("plugin.go", []byte(src))
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if packageLevel {
		t.Fatal("the fixture declares a writer outside of a function")
	}
	want := []string{"plugin.go:(*Plugin).fetch", "plugin.go:fetch"}
	if got := sortedKeys(callers); !equalStrings(got, want) {
		t.Fatalf("the writers are %v, want %v", got, want)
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
