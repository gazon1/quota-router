package quota_decision

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/printer"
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
// The builders are part of it on purpose: a declaration that builds a request
// of net/http is already on the way out of the process, and the check counts
// it as a writer rather than proving that it sends it.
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

// packageAnalysis is what the analysis of a package says about it.
type packageAnalysis struct {
	// httpCallers holds the declarations that reach the surface of net/http.
	httpCallers map[string]bool
	// packageLevel holds the files that reach the surface of net/http outside
	// of a function.
	packageLevel map[string]bool
	// unknownCalls holds the declarations with a call the analysis could not
	// resolve. Such a call cannot be cleared, so it is treated as a writer.
	unknownCalls map[string]bool
	// usageReaders holds the declarations that read the usage endpoint.
	usageReaders map[string]bool
	// typeErrors holds the errors of the type check of the package.
	typeErrors []string
	// stubQualifiers holds the names of the packages that are stubbed out. The
	// errors of the stubbed packages are the only ones the analysis tolerates.
	stubQualifiers []string
}

// analyzePackage reads a package out of its sources and says which
// declarations reach the surface of net/http. The whole package is read at
// once: a type of one file that carries a client of net/http is a writer in
// the file that uses it, and a file that is read alone cannot say it.
func analyzePackage(sources map[string][]byte) (*packageAnalysis, error) {
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)

	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(names))
	pkgName := ""
	for _, name := range names {
		parsed, err := parser.ParseFile(fset, name, sources[name], 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if pkgName == "" {
			pkgName = parsed.Name.Name
		}
		files = append(files, parsed)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("the package has no file")
	}

	stubs, qualifiers := stubbedImports(files)
	analysis := &packageAnalysis{
		httpCallers:    map[string]bool{},
		packageLevel:   map[string]bool{},
		unknownCalls:   map[string]bool{},
		usageReaders:   map[string]bool{},
		stubQualifiers: qualifiers,
	}

	info := &types.Info{
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
		Types: map[ast.Expr]types.TypeAndValue{},
	}
	conf := types.Config{
		Importer: &analysisImporter{stdlib: sharedImporter(), stubs: stubs},
		// The errors of the stubbed packages are expected: the stub knows the
		// name of a type and not its fields. The errors of the package itself
		// are collected and looked at by the caller.
		Error:                    func(err error) { analysis.typeErrors = append(analysis.typeErrors, err.Error()) },
		DisableUnusedImportCheck: true,
	}
	pkg := types.NewPackage("analysis", pkgName)
	check := types.NewChecker(&conf, fset, pkg, info)
	_ = check.Files(files)

	for i, file := range files {
		name := names[i]
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				// A package-level declaration, for example a method value of a
				// client, is an HTTP call site outside of every function.
				ast.Inspect(decl, func(node ast.Node) bool {
					if reachesHTTP(node, info) {
						analysis.packageLevel[name] = true
					}
					return true
				})
				continue
			}
			key := declarationKey(name, fn)
			ast.Inspect(fn, func(node ast.Node) bool {
				switch node.(type) {
				case *ast.SelectorExpr, *ast.Ident:
					if reachesHTTP(node, info) {
						analysis.httpCallers[key] = true
					}
				case *ast.CallExpr:
					// A call the analysis cannot resolve cannot be cleared: it is
					// treated as a writer of the declaration that carries it.
					if unresolvedCall(node.(*ast.CallExpr), info, pkg) {
						analysis.unknownCalls[key] = true
					}
				}
				// Every mention of the usage endpoint is counted, no matter how
				// the field is reached.
				if sel, ok := node.(*ast.SelectorExpr); ok && sel.Sel.Name == "UsageURL" {
					analysis.usageReaders[key] = true
				}
				return true
			})
		}
	}
	return analysis, nil
}

// reachesHTTP reports whether an expression reaches the surface of net/http.
// The name is resolved to the object it really is, so a method of another
// package with the same name is not a writer.
func reachesHTTP(node ast.Node, info *types.Info) bool {
	var obj types.Object
	switch typed := node.(type) {
	case *ast.SelectorExpr:
		obj = info.Uses[typed.Sel]
	case *ast.Ident:
		// A dot import brings the names of net/http into the file without
		// a selector, so the bare names are resolved as well.
		obj = info.Uses[typed]
	default:
		return false
	}
	return isHTTPFunc(obj)
}

// unresolvedCall reports whether the target of a call could not be resolved.
// A call on a type of the package itself has to be resolved, because the
// package is read as a whole: a call on a type of a stubbed package is not,
// because the stub knows the name of a type and not its methods.
func unresolvedCall(call *ast.CallExpr, info *types.Info, pkg *types.Package) bool {
	switch typed := call.Fun.(type) {
	case *ast.SelectorExpr:
		if info.Uses[typed.Sel] != nil {
			return false
		}
		receiver := info.Types[typed.X].Type
		if receiver == nil || receiver == types.Typ[types.Invalid] {
			// The type of the receiver is not known, so the call cannot be
			// cleared either.
			return true
		}
		return belongsTo(receiver, pkg)
	case *ast.Ident:
		return info.Uses[typed] == nil && info.Defs[typed] == nil
	}
	return false
}

// belongsTo reports whether a type is a type of the package that is read.
func belongsTo(typ types.Type, pkg *types.Package) bool {
	named, ok := typ.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Pkg() != nil && obj.Pkg() == pkg
}

// declarationKey is the identity of a declaration: the file it lives in and
// the receiver it belongs to, written as it is written in the source. A method
// that carries the name of a function is another declaration, and a receiver
// that carries type parameters is another one again, so an extra writer
// cannot hide behind a name.
func declarationKey(file string, decl *ast.FuncDecl) string {
	key := file + ":"
	if decl.Recv != nil && len(decl.Recv.List) > 0 {
		key += receiverKey(decl.Recv.List[0].Type) + "."
	}
	return key + decl.Name.Name
}

// receiverKey is the receiver of a declaration as it is written: a pointer
// receiver of a generic type is not the receiver of a plain one.
func receiverKey(expr ast.Expr) string {
	var buf bytes.Buffer
	if star, ok := expr.(*ast.StarExpr); ok {
		buf.WriteString("(*")
		_ = printer.Fprint(&buf, token.NewFileSet(), star.X)
		buf.WriteString(")")
		return buf.String()
	}
	_ = printer.Fprint(&buf, token.NewFileSet(), expr)
	return buf.String()
}

// stubbedImports returns the packages that are not on the list of the
// imports of the plugin as empty packages, with the names the package uses.
// The names of the standard library are resolved for real: the analysis has to
// tell a method of net/http from a method that carries the same name.
func stubbedImports(files []*ast.File) (map[string]*types.Package, []string) {
	stubs := map[string]*types.Package{}
	qualifiers := []string{}
	local := map[string]string{}
	for _, file := range files {
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			if isStandardLibrary(path) {
				continue
			}
			name := path
			if index := strings.LastIndex(path, "/"); index >= 0 {
				name = path[index+1:]
			}
			if spec.Name != nil {
				name = spec.Name.Name
			}
			if name == "." || name == "_" {
				continue
			}
			local[path] = name
		}
	}
	for path, name := range local {
		pkg := types.NewPackage(path, name)
		pkg.MarkComplete()
		stubs[path] = pkg
		qualifiers = append(qualifiers, name)
	}
	// The names that the package uses of a stubbed package are added to the
	// stub, so the analysis does not report them as undefined.
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			sel, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			for path, name := range local {
				if name != ident.Name {
					continue
				}
				pkg := stubs[path]
				if pkg.Scope().Lookup(sel.Sel.Name) == nil {
					// The name is a named type of the stub, so the errors of the
					// package name the package they come from.
					obj := types.NewTypeName(token.NoPos, pkg, sel.Sel.Name, nil)
					types.NewNamed(obj, types.NewStruct(nil, nil), nil)
					pkg.Scope().Insert(obj)
				}
			}
			return true
		})
	}
	sort.Strings(qualifiers)
	return stubs, qualifiers
}

// isStandardLibrary reports whether an import path belongs to the standard
// library, which is resolved for real by the analysis.
func isStandardLibrary(path string) bool {
	first := path
	if index := strings.Index(path, "/"); index >= 0 {
		first = path[:index]
	}
	return !strings.Contains(first, ".")
}

// analysisImporter resolves the imports of the package that is read: the
// standard library for real, the other packages as the stubs that were built
// for them.
type analysisImporter struct {
	stdlib types.Importer
	stubs  map[string]*types.Package
}

func (i *analysisImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := i.stubs[path]; ok {
		return pkg, nil
	}
	return i.stdlib.Import(path)
}

// sharedImporter resolves the standard library from its source. It is
// compiled once for the whole test binary, so the analysis does not pay for
// it on every package.
var sharedImporter = sync.OnceValue(func() types.Importer {
	return importer.ForCompiler(token.NewFileSet(), "source", nil)
})

// analyzeFile reads a package out of a single file. It is the shape of the
// fixtures of the analysis.
func analyzeFile(name string, src []byte) (*packageAnalysis, error) {
	return analyzePackage(map[string][]byte{name: src})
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

	sources := map[string][]byte{}
	usageFiles := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		sources[file] = data
		if strings.Contains(string(data), "UsageURL") {
			usageFiles[file] = true
		}
	}

	analysis, err := analyzePackage(sources)
	if err != nil {
		t.Fatalf("read the package: %v", err)
	}

	// The package is read as a whole, so the only errors it may carry are the
	// ones of the stubbed packages: the stub knows the name of a type of the
	// plugin and not its fields. An error of the package itself means that a
	// name was not resolved, and the analysis cannot claim to be complete.
	for _, message := range analysis.typeErrors {
		if !mentionsAny(message, analysis.stubQualifiers) {
			t.Fatalf("the package does not type check: %s", message)
		}
	}

	// A call the analysis could not resolve cannot be cleared, so it is a
	// writer as well. The package has none.
	if got := sortedKeys(analysis.unknownCalls); len(got) != 0 {
		t.Fatalf("the calls the analysis could not resolve are %v", got)
	}

	// The declarations of the module that send an HTTP request: the decision
	// lookup and the usage delivery. A second writer would have to be one of
	// them, and it is counted by its own declaration, not by its name.
	wantHTTPCallers := []string{"plugin.go:(*Plugin).fetch", "plugin.go:(*Plugin).postUsage"}
	if got := sortedKeys(analysis.httpCallers); !equalStrings(got, wantHTTPCallers) {
		t.Fatalf("the functions that talk HTTP are %v, want %v", got, wantHTTPCallers)
	}

	// The package sends its requests with net/http and nothing else. The
	// imports of the package are an allowlist, so a second way out of the
	// process (a raw socket, another client, a system call) has to be named
	// here first.
	for file, data := range sources {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, data, parser.ImportsOnly)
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
	if got := sortedKeys(analysis.usageReaders); !equalStrings(got, wantUsageCallers) {
		t.Fatalf("the functions that read the usage endpoint are %v, want %v", got, wantUsageCallers)
	}
	if got := sortedKeys(usageFiles); !equalStrings(got, []string{"plugin.go"}) {
		t.Fatalf("the files that name the usage endpoint are %v, want [plugin.go]", got)
	}
}

// mentionsAny reports whether a message names one of the given names.
func mentionsAny(message string, names []string) bool {
	for _, name := range names {
		if strings.Contains(message, name+".") || strings.Contains(message, name+" ") {
			return true
		}
	}
	return false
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
			analysis, err := analyzeFile("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if len(analysis.typeErrors) != 0 {
				t.Fatalf("the fixture does not type check: %v", analysis.typeErrors)
			}
			if !analysis.httpCallers["fixture.go:writer"] && !analysis.packageLevel["fixture.go"] {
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
			analysis, err := analyzeFile("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if len(analysis.typeErrors) != 0 {
				t.Fatalf("the fixture does not type check: %v", analysis.typeErrors)
			}
			if analysis.httpCallers["fixture.go:writer"] || analysis.packageLevel["fixture.go"] {
				t.Fatal("the analysis took a name of another package for a writer")
			}
		})
	}
}

// A writer is counted by its own declaration: a method that carries the name
// of a writer is a second writer, and the check has to see it. A receiver
// that carries type parameters is another declaration again.
func TestTheUsageWriterAnalysisCountsEveryDeclaration(t *testing.T) {
	src := `package p
import "net/http"
func fetch() { _, _ = http.Post("http://example", "application/json", nil) }
type Plugin struct{}
func (p *Plugin) fetch() { _, _ = http.Post("http://example", "application/json", nil) }
type Generic[T any] struct{}
func (p *Generic[T]) fetch() { _, _ = http.Post("http://example", "application/json", nil) }`
	analysis, err := analyzeFile("plugin.go", []byte(src))
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if analysis.packageLevel["plugin.go"] {
		t.Fatal("the fixture declares a writer outside of a function")
	}
	want := []string{"plugin.go:(*Generic[T]).fetch", "plugin.go:(*Plugin).fetch", "plugin.go:fetch"}
	if got := sortedKeys(analysis.httpCallers); !equalStrings(got, want) {
		t.Fatalf("the writers are %v, want %v", got, want)
	}
}

// The package is read as a whole, so a type of one file that carries a
// client of net/http is seen in the file that uses it. A file that is read
// alone cannot say it.
func TestTheUsageWriterAnalysisSeesTheWholePackage(t *testing.T) {
	sources := map[string][]byte{
		"client.go": []byte(`package p
import "net/http"
type sender struct { *http.Client }`),
		"writer.go": []byte(`package p
func (s sender) send() { _, _ = s.Post("http://example", "application/json", nil) }`),
	}
	analysis, err := analyzePackage(sources)
	if err != nil {
		t.Fatalf("read the package: %v", err)
	}
	if len(analysis.typeErrors) != 0 {
		t.Fatalf("the fixture does not type check: %v", analysis.typeErrors)
	}
	want := []string{"writer.go:sender.send"}
	if got := sortedKeys(analysis.httpCallers); !equalStrings(got, want) {
		t.Fatalf("the writers are %v, want %v", got, want)
	}

	// A second writer in another file of the package is seen as well, and the
	// set of the writers changes with it.
	sources["other.go"] = []byte(`package p
import "net/http"
func extra() { _, _ = http.Get("http://example") }`)
	analysis, err = analyzePackage(sources)
	if err != nil {
		t.Fatalf("read the package: %v", err)
	}
	want = []string{"other.go:extra", "writer.go:sender.send"}
	if got := sortedKeys(analysis.httpCallers); !equalStrings(got, want) {
		t.Fatalf("the writers are %v, want %v", got, want)
	}

	// A name of a type of another file is resolved as well: an alias of a
	// client that lives in another file is the same client.
	sources = map[string][]byte{
		"client.go": []byte(`package p
import "net/http"
type sender struct { *http.Client }
type alias = sender`),
		"writer.go": []byte(`package p
func (a alias) send() { _, _ = a.Post("http://example", "application/json", nil) }`),
	}
	analysis, err = analyzePackage(sources)
	if err != nil {
		t.Fatalf("read the package: %v", err)
	}
	if len(analysis.typeErrors) != 0 {
		t.Fatalf("the fixture does not type check: %v", analysis.typeErrors)
	}
	want = []string{"writer.go:alias.send"}
	if got := sortedKeys(analysis.httpCallers); !equalStrings(got, want) {
		t.Fatalf("the writers are %v, want %v", got, want)
	}
}

// A call the analysis cannot resolve cannot be cleared: it is treated as a
// writer of the declaration that carries it.
func TestTheUsageWriterAnalysisDoesNotTrustAnUnresolvedCall(t *testing.T) {
	src := `package p
func writer() { var client unknownClient; _, _ = client.Post("http://example") }`
	analysis, err := analyzeFile("fixture.go", []byte(src))
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if !analysis.unknownCalls["fixture.go:writer"] {
		t.Fatal("the analysis cleared a call it could not resolve")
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
