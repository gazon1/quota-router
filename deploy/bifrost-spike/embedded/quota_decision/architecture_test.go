package quota_decision

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The shape of the package is a contract for the people who change it, not
// a proof against a change that was never made.
//
// The gateway sends the usage of an attempt from one place and reads the
// decision of the Controller from one place. The checks below read the
// sources of the package and name the functions that talk to the network, so
// a second writer appears in the failure of a test instead of in the quota of
// a deployment. They are deliberately plain: the behaviour is held by the
// tests of the delivery and of the idempotency, and these checks only say
// where the writers are.

// httpCall is a call that sends a request out of the process: a function of
// net/http or the method of a client of net/http. The client of the plugin is
// named by its type, so the call of another type (the once of the delivery
// client, for example) is not a request.
var httpCall = regexp.MustCompile(`\bhttp\.(Post|Get|Head|PostForm|NewRequest|NewRequestWithContext)\b|\b[a-zA-Z]*[cC]lient(\(\))?\.Do\(|\.RoundTrip\(`)

// eventField is a field of the usage event. The event is formed in one place,
// so the fields of the event are written in one place as well.
var eventField = regexp.MustCompile(`"(request_id|attempt|decision_id|outcome|error_class|stream_state)"`)

// productionFiles reads the production files of the package. The files of a
// test are not part of the package that runs inside the gateway.
func productionFiles(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the files of the embedded module are not readable: %v", err)
	}
	sources := map[string]string{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		sources[file] = string(data)
	}
	return sources
}

// productionFunctions reads the production files of the package and returns
// the text of every function of them, named by the file it lives in.
func productionFunctions(t *testing.T) map[string]string {
	t.Helper()
	functions := map[string]string{}
	for file, source := range productionFiles(t) {
		set := token.NewFileSet()
		parsed, err := parser.ParseFile(set, file, source, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			start := set.Position(fn.Pos()).Offset
			end := set.Position(fn.End()).Offset
			functions[declarationName(file, fn)] = source[start:end]
		}
	}
	return functions
}

// declarationName is the name of a function of the package: the file it
// lives in and the name it has, with the type of its receiver.
func declarationName(file string, decl *ast.FuncDecl) string {
	name := decl.Name.Name
	if decl.Recv != nil && len(decl.Recv.List) > 0 {
		name = "(" + receiverName(decl.Recv.List[0].Type) + ")." + name
	}
	return file + ":" + name
}

// receiverName is the type of the receiver of a method.
func receiverName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + receiverName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return receiverName(t.X)
	case *ast.IndexListExpr:
		return receiverName(t.X)
	}
	return "?"
}

// The gateway sends its requests from two places: the lookup of the decision
// and the delivery of the usage. A third one would be a second writer of the
// quota of an attempt.
func TestTheGatewaySendsItsRequestsFromTwoPlaces(t *testing.T) {
	writers := []string{}
	for name, text := range productionFunctions(t) {
		if httpCall.MatchString(text) {
			writers = append(writers, name)
		}
	}
	sort.Strings(writers)
	want := []string{"decision.go:(*Plugin).fetch", "delivery.go:(*Plugin).postUsage"}
	if strings.Join(writers, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the functions that send a request are %v, want %v", writers, want)
	}
}

// The event of an attempt is formed in one place, so the Controller reads one
// shape of it.
func TestTheUsageEventIsFormedInOnePlace(t *testing.T) {
	formers := []string{}
	for name, text := range productionFunctions(t) {
		if eventField.MatchString(text) {
			formers = append(formers, name)
		}
	}
	sort.Strings(formers)
	want := []string{"usage.go:(*Plugin).reportUsage"}
	if strings.Join(formers, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the functions that write the fields of the event are %v, want %v", formers, want)
	}
}

// The lookup of the decision does not write the usage of an attempt. The
// delivery of the usage and the configuration of the plugin are the only
// places that know the usage endpoint.
func TestTheDecisionLookupCannotWriteTheUsage(t *testing.T) {
	functions := productionFunctions(t)
	fetch, ok := functions["decision.go:(*Plugin).fetch"]
	if !ok {
		t.Fatal("the package has no lookup of the decision")
	}
	if strings.Contains(fetch, "UsageURL") {
		t.Fatal("the lookup of the decision writes the usage endpoint")
	}

	names := []string{}
	for file, source := range productionFiles(t) {
		if strings.Contains(source, "UsageURL") {
			names = append(names, file)
		}
	}
	sort.Strings(names)
	want := []string{"config.go", "delivery.go", "usage.go"}
	if strings.Join(names, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the files that name the usage endpoint are %v, want %v", names, want)
	}
}

// The Controller is read by the configuration of the plugin and by the
// lookup of the decision, and by nothing else.
func TestTheControllerEndpointIsReadInTwoPlaces(t *testing.T) {
	names := []string{}
	for file, source := range productionFiles(t) {
		if strings.Contains(source, "ControllerURL") {
			names = append(names, file)
		}
	}
	sort.Strings(names)
	want := []string{"config.go", "decision.go"}
	if strings.Join(names, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the files that name the controller endpoint are %v, want %v", names, want)
	}
}
