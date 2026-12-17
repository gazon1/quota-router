package deploymentbackup

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The names of the files of the spool are the contract between the gateway
// and the Controller: the gateway writes them, the backup counts them and
// the operator reads the counts (issue #263).
//
// The gateway classifies the records of the spool in its own tool
// (adminKind in the embedded module) and the backup classifies the same
// files here (spoolKind). The two live in two Go modules, so the test
// cannot call one from the other: it reads the source of the gateway and
// compares the two classifications, so a new prefix of the gateway cannot
// be counted differently by the backup without breaking the build.

// gatewaySource is the directory of the source of the embedded gateway.
var gatewaySource = filepath.Join("..", "..", "deploy", "bifrost-spike", "embedded", "quota_decision")

// The backup and the gateway have to call the same file the same kind of
// record, and a file the gateway does not count as a record must not be
// counted as one by the backup either.
func TestTheBackupAndTheGatewayClassifyTheRecordsOfTheSpoolTheSameWay(t *testing.T) {
	prefixes := gatewayPrefixes(t)
	kinds := gatewayKinds(t)
	require.NotEmpty(t, kinds, "the source of the gateway does not name a single kind of record")

	for constName, kind := range kinds {
		prefix, ok := prefixes[constName]
		require.True(t, ok, "the gateway names the prefix %s and does not define it", constName)
		name := prefix + "record.json"
		assert.Equal(t, kind, spoolKind(name), "the backup and the gateway call %s differently", name)
		assert.True(t, isRecordKind(kind), "the gateway calls %s a %s record, which is not a kind of record of the spool", name, kind)
	}

	for constName, prefix := range prefixes {
		if _, ok := kinds[constName]; ok {
			continue
		}
		name := prefix + "record.json"
		assert.False(t, isRecordKind(spoolKind(name)), "the backup counts %s as a record of the spool and the gateway does not", name)
	}
}

// gatewayPrefixes reads the prefixes of the names of the files of the spool
// from the source of the gateway.
func gatewayPrefixes(t *testing.T) map[string]string {
	t.Helper()
	prefixes := map[string]string{}
	for _, path := range gatewayFiles(t) {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for index, name := range value.Names {
					if !strings.HasSuffix(name.Name, "Prefix") || index >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[index].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						continue
					}
					text, err := strconv.Unquote(literal.Value)
					require.NoError(t, err)
					prefixes[name.Name] = text
				}
			}
		}
	}
	require.NotEmpty(t, prefixes, "the source of the gateway does not define a single prefix of the names of the spool")
	return prefixes
}

// gatewayKinds reads the kinds of the records of the spool from the
// classification of the gateway's own tool.
func gatewayKinds(t *testing.T) map[string]string {
	t.Helper()
	kinds := map[string]string{}
	for _, path := range gatewayFiles(t) {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			function, ok := decl.(*ast.FuncDecl)
			if !ok || function.Name.Name != "adminKind" {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				switcher, ok := node.(*ast.SwitchStmt)
				if !ok {
					return true
				}
				for _, item := range switcher.Body.List {
					clause, ok := item.(*ast.CaseClause)
					if !ok || len(clause.Body) != 1 {
						continue
					}
					returned, ok := clause.Body[0].(*ast.ReturnStmt)
					if !ok || len(returned.Results) != 1 {
						continue
					}
					literal, ok := returned.Results[0].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						continue
					}
					kind, err := strconv.Unquote(literal.Value)
					require.NoError(t, err)
					for _, condition := range clause.List {
						call, ok := condition.(*ast.CallExpr)
						if !ok {
							continue
						}
						// strings.HasPrefix(name, eventPrefix)
						selector, ok := call.Fun.(*ast.SelectorExpr)
						if ok && selector.Sel.Name == "HasPrefix" && len(call.Args) == 2 {
							if ident, ok := call.Args[1].(*ast.Ident); ok {
								kinds[ident.Name] = kind
							}
							continue
						}
						// isCorruptName(name), which is the prefix of the
						// quarantined files.
						if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "isCorruptName" {
							kinds["corruptPrefix"] = kind
						}
					}
				}
				return true
			})
		}
	}
	return kinds
}

// gatewayFiles lists the source files of the gateway, without the tests.
func gatewayFiles(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(gatewaySource, "*.go"))
	require.NoError(t, err)
	files := make([]string, 0, len(paths))
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		files = append(files, path)
	}
	require.NotEmpty(t, files)
	return files
}
