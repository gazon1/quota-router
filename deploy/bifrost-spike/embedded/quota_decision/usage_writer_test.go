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

// The embedded module has exactly one usage writer. The check looks at the
// code itself and not at one spelling of a field: every function of the
// module that talks HTTP is listed, and the usage endpoint is only read by
// the functions of the writer.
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
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "Do", "NewRequest", "NewRequestWithContext":
					httpCallers[fn.Name.Name] = true
				}
				return true
			})
		}
	}

	// The functions of the module that talk HTTP: the decision lookup, the
	// usage delivery and the client it uses. A second writer would have to be
	// one of them.
	wantHTTPCallers := []string{"fetch", "postUsage", "usageHTTPClient"}
	if got := sortedKeys(httpCallers); !equalStrings(got, wantHTTPCallers) {
		t.Fatalf("the functions that talk HTTP are %v, want %v", got, wantHTTPCallers)
	}

	// The usage endpoint is read by the writer and by the configuration of
	//the plugin, and by nothing else.
	wantUsageCallers := []string{"Init", "postUsage", "reportUsage"}
	if got := sortedKeys(usageCallers); !equalStrings(got, wantUsageCallers) {
		t.Fatalf("the functions that read the usage endpoint are %v, want %v", got, wantUsageCallers)
	}
	if got := sortedKeys(usageFiles); !equalStrings(got, []string{"plugin.go"}) {
		t.Fatalf("the files that name the usage endpoint are %v, want [plugin.go]", got)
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
