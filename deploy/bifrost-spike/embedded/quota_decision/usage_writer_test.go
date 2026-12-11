package quota_decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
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

// allowedFunctions is the list of the functions that the plugin may call of
// the packages that are named here. A package of the list of the imports can
// be a way out of the process: os starts a process, and a request of net/http
// is a request. The functions of such a package that are not on this list are
// seen by the analysis and are refused, so a way out of the process has to be
// named here first. A package that is not named here has no restriction of
// this kind: the imports of the plugin are the list of the packages it uses,
// and the functions of a package that is not named here are not checked one
// by one.
var allowedFunctions = map[string]map[string]bool{
	"os": {"Getenv": true},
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

// httpSurfaceName returns the name of the function of the surface of net/http
// that an expression reaches. The name is the name the function really has,
// so a method of another package with the same name is not a request of
// net/http, and the name of the receiver does not matter.
func httpSurfaceName(node ast.Node, info *types.Info) string {
	var obj types.Object
	switch typed := node.(type) {
	case *ast.SelectorExpr:
		obj = info.Uses[typed.Sel]
	case *ast.Ident:
		obj = info.Uses[typed]
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "net/http" {
		return ""
	}
	if !httpSurface[fn.Name()] {
		return ""
	}
	return fn.Name()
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
	// controllerReaders holds the declarations that read the endpoint of the
	// Controller.
	controllerReaders map[string]bool
	// httpFuncs holds the functions of the surface of net/http that a
	// declaration reaches, by the name they really have. The name says what
	// the declaration does: a request that is built is not a request that is
	// sent, and a client of another package is not a request of net/http.
	httpFuncs map[string]map[string]bool
	// escapes holds the declarations that call a function of an allowed
	// package that the plugin may not call, for example a function that
	// starts a process.
	escapes map[string]bool
	// httpPlaces holds the places of the package that reach the surface of
	// net/http, so a check that fails can say where it saw the request.
	httpPlaces map[string][]string
	// typeErrors holds the errors of the type check of the package.
	typeErrors []string
}

// analyzePackage reads a package out of its sources and says which
// declarations reach the surface of net/http. The whole package is read at
// once: a type of one file that carries a client of net/http is a writer in
// the file that uses it, and a file that is read alone cannot say it.
//
// The analysis sees every reference of the package that resolves to a
// function of the surface of net/http, and every dispatch through an
// interface that a client or a transport of net/http satisfies. A request
// that leaves the package through a value of a function type that the package
// does not build itself is not seen; the package does not build one, and the
// imports of the package are the list of the ways out of the process.
//
// A process that is started leaves the process as well, so the functions of
// the packages that are allowed to be imported are on a list of their own:
// a function that is not on it is seen by the analysis and refused. The
// restriction is a restriction of the functions of the packages that are
// named in allowedFunctions, which is the package os today.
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

	analysis := &packageAnalysis{
		httpCallers:       map[string]bool{},
		packageLevel:      map[string]bool{},
		unknownCalls:      map[string]bool{},
		usageReaders:      map[string]bool{},
		controllerReaders: map[string]bool{},
		httpFuncs:         map[string]map[string]bool{},
		escapes:           map[string]bool{},
		httpPlaces:        map[string][]string{},
	}

	info := &types.Info{
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
		Types: map[ast.Expr]types.TypeAndValue{},
	}
	lookup, err := compiledPackages()
	if err != nil {
		return nil, err
	}
	importer := &analysisImporter{lookup: lookup}
	httpTypes, err := loadHTTPTypes(importer)
	if err != nil {
		return nil, err
	}
	conf := types.Config{
		Importer: importer,
		// The errors of the package are collected and looked at by the caller:
		// the analysis does not claim to be complete while a name of the
		// package is not resolved.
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
					switch typed := node.(type) {
					case *ast.SelectorExpr, *ast.Ident:
						if reachesHTTP(node, info, httpTypes) {
							analysis.packageLevel[name] = true
						}
						if escape(info, node) {
							analysis.escapes[name+":<package level>"] = true
						}
					case *ast.CallExpr:
						// A call the analysis could not resolve cannot be cleared,
						// not even outside of a function.
						if unresolvedCall(typed, info, pkg) {
							analysis.unknownCalls[name+":<package level>"] = true
						}
					}
					return true
				})
				continue
			}
			key := declarationKey(name, fn)
			ast.Inspect(fn, func(node ast.Node) bool {
				switch node.(type) {
				case *ast.SelectorExpr, *ast.Ident:
					if reachesHTTP(node, info, httpTypes) {
						analysis.httpCallers[key] = true
						analysis.httpPlaces[key] = append(analysis.httpPlaces[key], fset.Position(node.Pos()).String())
					}
					if name := httpSurfaceName(node, info); name != "" {
						if analysis.httpFuncs[key] == nil {
							analysis.httpFuncs[key] = map[string]bool{}
						}
						analysis.httpFuncs[key][name] = true
					}
					if escape(info, node) {
						analysis.escapes[key] = true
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
				if sel, ok := node.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "UsageURL":
						analysis.usageReaders[key] = true
					case "ControllerURL":
						analysis.controllerReaders[key] = true
					}
				}
				return true
			})
		}
	}
	return analysis, nil
}

// reachesHTTP reports whether an expression reaches the surface of net/http.
// The name is resolved to the object it really is, so a method of another
// package with the same name is not a writer. A call that goes through an
// interface is seen as well: an interface that an HTTP client satisfies can
// carry a request of net/http, and the analysis cannot tell which one it is.
func reachesHTTP(node ast.Node, info *types.Info, http *httpTypes) bool {
	var obj types.Object
	switch typed := node.(type) {
	case *ast.SelectorExpr:
		if isHTTPFunc(info.Uses[typed.Sel]) {
			return true
		}
		return dispatchThroughInterface(typed, info, http)
	case *ast.Ident:
		// A dot import brings the names of net/http into the file without
		// a selector, so the bare names are resolved as well.
		obj = info.Uses[typed]
	default:
		return false
	}
	return isHTTPFunc(obj)
}

// httpTypes holds the types of net/http that can carry a request. A client
// and a transport are the two ways out of the process that the analysis knows
// of.
type httpTypes struct {
	implementations []types.Type
}

// loadHTTPTypes reads the types of net/http that carry a request.
func loadHTTPTypes(imp types.Importer) (*httpTypes, error) {
	pkg, err := imp.Import("net/http")
	if err != nil {
		return nil, fmt.Errorf("the types of net/http are not available: %w", err)
	}
	known := &httpTypes{}
	for _, name := range []string{"Client", "Transport"} {
		obj := pkg.Scope().Lookup(name)
		if obj == nil {
			return nil, fmt.Errorf("net/http has no %s", name)
		}
		named, ok := obj.Type().(*types.Named)
		if !ok {
			return nil, fmt.Errorf("the type of net/http.%s is not a named type", name)
		}
		known.implementations = append(known.implementations, types.NewPointer(named))
	}
	return known, nil
}

// dispatchThroughInterface reports whether a call goes through an interface
// that an HTTP client satisfies. The interface hides the client of net/http
// from the name of the method, but the type of the interface says whether a
// client of net/http can be behind it.
func dispatchThroughInterface(sel *ast.SelectorExpr, info *types.Info, http *httpTypes) bool {
	if http == nil {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || !httpSurface[fn.Name()] {
		return false
	}
	receiver := info.Types[sel.X].Type
	if receiver == nil {
		return false
	}
	iface := interfaceOf(receiver)
	if iface == nil {
		return false
	}
	for _, implementation := range http.implementations {
		if types.Implements(implementation, iface) {
			return true
		}
	}
	return false
}

// interfaceOf returns the interface of a type, if it has one. The
// constraint of a type parameter is an interface as well.
func interfaceOf(typ types.Type) *types.Interface {
	if param, ok := typ.(*types.TypeParam); ok {
		typ = param.Constraint()
	}
	iface, ok := typ.Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	return iface
}

// escape reports whether an expression calls a function of an allowed package
// that the plugin may not call. A function of the package os that starts a
// process leaves the process as well, and the analysis has to see it.
func escape(info *types.Info, node ast.Node) bool {
	var obj types.Object
	switch typed := node.(type) {
	case *ast.SelectorExpr:
		obj = info.Uses[typed.Sel]
	case *ast.Ident:
		obj = info.Uses[typed]
	default:
		return false
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return false
	}
	allowed, ok := allowedFunctions[fn.Pkg().Path()]
	if !ok {
		return false
	}
	return !allowed[fn.Name()]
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

// exportLookup opens the compiled form of a package. The dependencies of the
// plugin are read as they are compiled, so the analysis sees the real types
// of the plugin and not a copy of them: a name of a dependency that cannot be
// resolved is an error of the analysis and not a detail that is skipped.
type exportLookup struct {
	files map[string]string
	mu    sync.Mutex
}

// Open returns the compiled form of a package.
func (l *exportLookup) Open(path string) (io.ReadCloser, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	file, ok := l.files[path]
	if !ok {
		// A package that the module does not depend on is asked for on its own.
		found, err := listPackages(false, path)
		if err != nil {
			return nil, fmt.Errorf("the compiled form of %s is not available: %w", path, err)
		}
		file = found[path]
		if file == "" {
			return nil, fmt.Errorf("the compiled form of %s is not available", path)
		}
		l.files[path] = file
	}
	return os.Open(file)
}

var (
	exportFilesOnce sync.Once
	exportFilesMap  map[string]string
	exportFilesErr  error
)

// listedPackage is what the toolchain says about a package.
type listedPackage struct {
	ImportPath string
	Export     string
}

// listPackages asks the toolchain for the compiled form of the packages. The
// answer is read as JSON, so a path with a space in it is read as it is.
func listPackages(withDeps bool, patterns ...string) (map[string]string, error) {
	dir, err := moduleDir()
	if err != nil {
		return nil, err
	}
	args := []string{"list", "-export", "-json"}
	if withDeps {
		args = append(args, "-deps")
	}
	args = append(args, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("the toolchain does not know the packages: %w", err)
	}
	files, err := parseListedPackages(out)
	if err != nil {
		return nil, err
	}
	return files, nil
}

// parseListedPackages reads the answer of the toolchain. The answer is JSON,
// so a path with a space in it is read as it is.
func parseListedPackages(out []byte) (map[string]string, error) {
	files := map[string]string{}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var listed listedPackage
		if err := decoder.Decode(&listed); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("the answer of the toolchain is not readable: %w", err)
		}
		if listed.Export != "" {
			files[listed.ImportPath] = listed.Export
		}
	}
	return files, nil
}

// moduleDir returns the directory of the module the test runs in. The
// toolchain is asked in that directory, so the answer does not depend on the
// directory the test happens to start in.
func moduleDir() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("the module of the test is not known: %w", err)
	}
	path := strings.TrimSpace(string(out))
	if path == "" || path == "off" {
		return "", fmt.Errorf("the module of the test is not known")
	}
	return filepath.Dir(path), nil
}

// compiledPackages returns the compiled form of every package the module depends
// on. It is read once for the whole test binary.
func compiledPackages() (*exportLookup, error) {
	exportFilesOnce.Do(func() {
		files, err := listPackages(true, "./...")
		if err != nil {
			exportFilesErr = fmt.Errorf("the compiled form of the dependencies is not available: %w", err)
			return
		}
		exportFilesMap = files
	})
	if exportFilesErr != nil {
		return nil, exportFilesErr
	}
	return &exportLookup{files: exportFilesMap}, nil
}

// analysisImporter resolves the imports of the package that is read from the
// compiled form of the dependencies.
type analysisImporter struct {
	lookup *exportLookup
	imp    types.Importer
}

func (i *analysisImporter) Import(path string) (*types.Package, error) {
	if i.imp == nil {
		i.imp = importer.ForCompiler(token.NewFileSet(), "gc", i.lookup.Open)
	}
	return i.imp.Import(path)
}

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
	sources := productionSources(t)
	usageFiles := map[string]bool{}
	for file, data := range sources {
		if strings.Contains(string(data), "UsageURL") {
			usageFiles[file] = true
		}
	}

	analysis, err := analyzePackage(sources)
	if err != nil {
		t.Fatalf("read the package: %v", err)
	}

	// The package is read with the real types of its dependencies, so it has
	// to type check without a single error, and every call of it has to be
	// resolved: a name that is not resolved means that the analysis cannot
	// claim to be complete, and the error of the package is never passed over
	// in silence.
	if err := completenessError(analysis); err != nil {
		t.Fatalf("the analysis could not settle the package: %v", err)
	}

	// The declarations of the module that send an HTTP request: the decision
	// lookup and the usage delivery. A second writer would have to be one of
	// them, and it is counted by its own declaration, not by its name.
	if err := shapeError(analysis); err != nil {
		t.Fatalf("the package does not have the expected shape: %v", err)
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
	if got := sortedKeys(usageFiles); !equalStrings(got, []string{"config.go", "delivery.go", "usage.go"}) {
		t.Fatalf("the files that name the usage endpoint are %v, want [config.go delivery.go usage.go]", got)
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
		"an interface of a client": `package p
import "net/http"
type sender interface { Do(*http.Request) (*http.Response, error) }
func writer() { var s sender = http.DefaultClient; _, _ = s.Do(nil) }`,
		"an interface of a transport": `package p
import "net/http"
type sender interface { RoundTrip(*http.Request) (*http.Response, error) }
func writer() { var s sender = http.DefaultTransport; _, _ = s.RoundTrip(nil) }`,
		"a method value of an interface": `package p
import "net/http"
type sender interface { Do(*http.Request) (*http.Response, error) }
func writer() { var s sender = http.DefaultClient; send := s.Do; _, _ = send(nil) }`,
		"a generic function with a client": `package p
import "net/http"
func writer[T interface{ Do(*http.Request) (*http.Response, error) }](c T) { _, _ = c.Do(nil) }`,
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
		"an interface that no client satisfies": `package p
type sender interface { Send(string) error }
func writer() { var s sender; _ = s.Send("http://example") }`,
		"a generic function with another constraint": `package p
import "net/http"
func writer[T interface{ Send(string) error }](c T) { _ = c.Send("http://example") }`,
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

// The same holds outside of a function: a request that leaves the package
// outside of a function is a writer that no declaration carries.
func TestTheUsageWriterAnalysisSeesTheWritersOutsideOfAFunction(t *testing.T) {
	cases := map[string]string{
		"a method value of a client": `package p
import "net/http"
var send = http.DefaultClient.Do`,
		"a call of a package function": `package p
import "net/http"
var _ = http.Get("http://example")`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			analysis, err := analyzeFile("fixture.go", []byte(src))
			if err != nil {
				t.Fatalf("parse the fixture: %v", err)
			}
			if !analysis.packageLevel["fixture.go"] {
				t.Fatal("the analysis did not see the HTTP call outside of a function")
			}
		})
	}
}

// A call outside of a function that the analysis cannot resolve is not
// cleared either.
func TestTheUsageWriterAnalysisDoesNotTrustAnUnresolvedCallOutsideOfAFunction(t *testing.T) {
	src := `package p
var _ = client.Post("http://example")`
	analysis, err := analyzeFile("fixture.go", []byte(src))
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if !analysis.unknownCalls["fixture.go:<package level>"] {
		t.Fatal("the analysis cleared a call it could not resolve outside of a function")
	}
}

// A function of an allowed package that the plugin may not call is a way out
// of the process, and the analysis has to see it: a process that is started
// leaves the process as well.
func TestTheUsageWriterAnalysisSeesTheWaysOutOfTheProcess(t *testing.T) {
	src := `package p
import "os"
func writer() { _ = os.StartProcess("/bin/sh", []string{"-c", "true"}, &os.ProcAttr{}) }`
	analysis, err := analyzeFile("fixture.go", []byte(src))
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if !analysis.escapes["fixture.go:writer"] {
		t.Fatal("the analysis did not see the process that the fixture starts")
	}
	if completenessError(analysis) == nil {
		t.Fatal("the completeness of the analysis did not fail on the process")
	}
}

// The function of the package os that the plugin is allowed to call is not a
// way out of the process.
func TestTheUsageWriterAnalysisAllowsTheFunctionsOfThePlugin(t *testing.T) {
	src := `package p
import "os"
func writer() { _ = os.Getenv("HOME") }`
	analysis, err := analyzeFile("fixture.go", []byte(src))
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if analysis.escapes["fixture.go:writer"] {
		t.Fatal("the analysis took a function of the plugin for a way out of the process")
	}
}

// The shape of the production package: the declarations that reach the
// surface of net/http and the declarations that read the usage endpoint. The
// sets are written out here, so a change of the package has to be a change of
// this list.
var productionWriters = []string{"decision.go:(*Plugin).fetch", "delivery.go:(*Plugin).postUsage"}

var productionReaders = []string{"config.go:Init", "delivery.go:(*Plugin).postUsage", "usage.go:(*Plugin).reportUsage"}

// shapeError says how the analysis of a package differs from the shape of the
// production package.
func shapeError(analysis *packageAnalysis) error {
	if got := sortedKeys(analysis.httpCallers); !equalStrings(got, productionWriters) {
		return fmt.Errorf("the functions that talk HTTP are %v, want %v, at %v", got, productionWriters, analysis.httpPlaces)
	}
	if got := sortedKeys(analysis.usageReaders); !equalStrings(got, productionReaders) {
		return fmt.Errorf("the functions that read the usage endpoint are %v, want %v", got, productionReaders)
	}
	return nil
}

// completenessError says what the analysis could not settle: a name that is
// not resolved, a call that cannot be cleared or a request that leaves the
// package outside of a function.
func completenessError(analysis *packageAnalysis) error {
	if len(analysis.typeErrors) != 0 {
		return fmt.Errorf("the package does not type check: %v", analysis.typeErrors)
	}
	if got := sortedKeys(analysis.unknownCalls); len(got) != 0 {
		return fmt.Errorf("the calls the analysis could not resolve are %v", got)
	}
	if got := sortedKeys(analysis.packageLevel); len(got) != 0 {
		return fmt.Errorf("the files that talk HTTP outside of a function are %v", got)
	}
	if got := sortedKeys(analysis.escapes); len(got) != 0 {
		return fmt.Errorf("the declarations that call a function that is not allowed are %v", got)
	}
	return nil
}

// The production package has the expected shape.
func TestTheProductionPackageHasTheExpectedShape(t *testing.T) {
	sources := productionSources(t)
	analysis, err := analyzePackage(sources)
	if err != nil {
		t.Fatalf("read the package: %v", err)
	}
	if err := shapeError(analysis); err != nil {
		t.Fatalf("the package does not have the expected shape: %v", err)
	}
	if err := completenessError(analysis); err != nil {
		t.Fatalf("the analysis could not settle the package: %v", err)
	}
}

// Every change of the package that touches the writers has to break the
// checks above. The mutations below are the changes that the checks have to
// see: a writer that is added, a writer that is taken away, a writer that
// leaves the package outside of a function and a call that cannot be
// resolved.
func TestTheUsageWriterAnalysisSeesEveryChangeOfThePackage(t *testing.T) {
	sources := productionSources(t)

	shape := []mutation{
		{
			name:          "a writer that is added",
			expectWriters: []string{"decision.go:(*Plugin).fetch", "delivery.go:(*Plugin).postUsage", "delivery.go:extraWriter"},
			apply: func(s map[string][]byte) error {
				s["delivery.go"] = append(s["delivery.go"], []byte("\nfunc extraWriter() { _, _ = http.Get(\"http://example\") }\n")...)
				return nil
			},
		},
		{
			name:          "a writer that is taken away",
			expectWriters: []string{"decision.go:(*Plugin).fetch"},
			apply: func(s map[string][]byte) error {
				if err := replaceIn(s, "delivery.go", "http.NewRequestWithContext(usageCtx", "buildRequest(usageCtx"); err != nil {
					return err
				}
				return replaceIn(s, "delivery.go", "p.usageHTTPClient().Do(req)", "sendRequest(req)")
			},
		},
		{
			name:          "a writer in another file",
			expectWriters: []string{"decision.go:(*Plugin).fetch", "delivery.go:(*Plugin).postUsage", "other.go:extra"},
			apply: func(s map[string][]byte) error {
				s["other.go"] = []byte("package quota_decision\n\nimport \"net/http\"\n\nfunc extra() { _, _ = http.Get(\"http://example\") }\n")
				return nil
			},
		},
		{
			name:       "a reader that is added",
			onlyReader: true,
			apply: func(s map[string][]byte) error {
				s["usage.go"] = append(s["usage.go"], []byte("\nfunc (p *Plugin) extraReader() { _ = p.cfg.UsageURL }\n")...)
				return nil
			},
		},
		{
			name:       "a reader that is taken away",
			onlyReader: true,
			apply: func(s map[string][]byte) error {
				return replaceIn(s, "usage.go", "p.cfg.UsageURL", "p.cfg.Endpoint")
			},
		},
	}
	for _, changed := range shape {
		t.Run(changed.name, func(t *testing.T) {
			mutated := copySources(sources)
			if err := changed.apply(mutated); err != nil {
				t.Fatalf("the change of the package was not made: %v", err)
			}
			analysis, err := analyzePackage(mutated)
			if err != nil {
				t.Fatalf("read the package: %v", err)
			}
			if shapeError(analysis) == nil {
				t.Fatal("the analysis did not see the change of the package")
			}
			if changed.onlyReader {
				// The change is in the readers alone: the writers of the package
				// are the same, so the check that failed is the one of the
				// readers.
				if got := sortedKeys(analysis.httpCallers); !equalStrings(got, productionWriters) {
					t.Fatalf("the change touched the writers %v, want %v", got, productionWriters)
				}
			}
			if changed.expectWriters != nil {
				// The change is seen in the writers of the package, and the
				// writers are the ones the change asks for.
				if got := sortedKeys(analysis.httpCallers); !equalStrings(got, changed.expectWriters) {
					t.Fatalf("the writers are %v, want %v", got, changed.expectWriters)
				}
			}
		})
	}

	completeness := []mutation{
		{
			name: "a request outside of a function",
			apply: func(s map[string][]byte) error {
				s["delivery.go"] = append(s["delivery.go"], []byte("\nvar send = http.DefaultClient.Do\n")...)
				return nil
			},
		},
		{
			name: "a call that cannot be resolved",
			apply: func(s map[string][]byte) error {
				s["delivery.go"] = append(s["delivery.go"], []byte("\nfunc extra() { var c unknownClient; _, _ = c.Post(\"http://example\") }\n")...)
				return nil
			},
		},
		{
			name:         "a process that is started",
			expectEscape: []string{"usage.go:extra"},
			apply: func(s map[string][]byte) error {
				s["usage.go"] = append(s["usage.go"], []byte("\nfunc extra() { _ = os.StartProcess(\"/bin/sh\", nil, &os.ProcAttr{}) }\n")...)
				return nil
			},
		},
	}
	for _, changed := range completeness {
		t.Run(changed.name, func(t *testing.T) {
			mutated := copySources(sources)
			if err := changed.apply(mutated); err != nil {
				t.Fatalf("the change of the package was not made: %v", err)
			}
			analysis, err := analyzePackage(mutated)
			if err != nil {
				t.Fatalf("read the package: %v", err)
			}
			if completenessError(analysis) == nil {
				t.Fatal("the analysis did not see the change of the package")
			}
			if changed.expectEscape != nil {
				// The change is seen in the ways out of the process, and they
				// are the ones the change asks for.
				if got := sortedKeys(analysis.escapes); !equalStrings(got, changed.expectEscape) {
					t.Fatalf("the ways out of the process are %v, want %v", got, changed.expectEscape)
				}
			}
		})
	}
}

// mutation is a change of the production package that the checks have to see.
// The change says whether it was made, so a mutation that does not reach the
// source it names cannot pass as a proof.
type mutation struct {
	name string
	// onlyReader says that the change is in the readers of the usage endpoint
	// alone.
	onlyReader bool
	// expectWriters are the writers of the package after the change.
	expectWriters []string
	// expectEscape are the ways out of the process after the change.
	expectEscape []string
	apply        func(map[string][]byte) error
}

// replaceIn changes the source of a file and says whether the change was
// made.
func replaceIn(sources map[string][]byte, file, old, replacement string) error {
	data, ok := sources[file]
	if !ok {
		return fmt.Errorf("the package has no file %s", file)
	}
	if !bytes.Contains(data, []byte(old)) {
		return fmt.Errorf("%s does not carry %q", file, old)
	}
	sources[file] = bytes.Replace(data, []byte(old), []byte(replacement), 1)
	return nil
}

// productionSources reads the sources of the embedded module.
func productionSources(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the embedded module files are not readable: %v", err)
	}
	sources := map[string][]byte{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		sources[file] = data
	}
	return sources
}

// The answer of the toolchain is read as JSON, so a path with a space in it
// is read as it is.
func TestTheCompiledPackagesAreReadAsTheyAre(t *testing.T) {
	answer := []byte(`{"ImportPath": "net/http", "Export": "/tmp/go build cache/http.a"}
{"ImportPath": "github.com/some org/pkg", "Export": "/tmp/go build cache/pkg.a"}
{"ImportPath": "github.com/other/pkg", "Export": ""}
`)
	files, err := parseListedPackages(answer)
	if err != nil {
		t.Fatalf("read the answer of the toolchain: %v", err)
	}
	want := map[string]string{
		"net/http":                "/tmp/go build cache/http.a",
		"github.com/some org/pkg": "/tmp/go build cache/pkg.a",
	}
	if len(files) != len(want) {
		t.Fatalf("the packages are %v, want %v", files, want)
	}
	for path, file := range want {
		if files[path] != file {
			t.Fatalf("the compiled form of %s is %q, want %q", path, files[path], file)
		}
	}
}

// copySources copies the sources of a package, so a mutation of them does not
// touch the sources of the module.
func copySources(sources map[string][]byte) map[string][]byte {
	copy := map[string][]byte{}
	for file, data := range sources {
		copy[file] = append([]byte{}, data...)
	}
	return copy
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
