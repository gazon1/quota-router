package deploymentbackup

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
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
//
// The reading of the source is closed. The reader does not look for a
// switch somewhere in the body of the classification and compare that one
// switch with the backup: the whole path of the execution of the function
// is read, and a shape of the function that the reader does not know is an
// error. A reader that picked one switch out of a function that returns
// early, that branches before it and that classifies a record in a second
// switch would compare half of the classification with the backup and would
// keep passing while the two sides drifted apart.
//
// The cases are read in the order the gateway tests them, and the
// classification of a file is the one of the first case that matches its
// name: two prefixes of the gateway may overlap, and then the order of the
// cases decides which of them classifies the file. A reader that kept one
// case per prefix would report a classification the gateway does not make.

// gatewaySource is the directory of the source of the embedded gateway.
var gatewaySource = filepath.Join("..", "..", "deploy", "bifrost-spike", "embedded", "quota_decision")

// The backup and the gateway have to call the same file the same kind of
// record, and a file the gateway does not count as a record must not be
// counted as one by the backup either.
func TestTheBackupAndTheGatewayClassifyTheRecordsOfTheSpoolTheSameWay(t *testing.T) {
	files := parseGatewaySources(t, gatewayFiles(t))
	prefixes := gatewayPrefixes(t, files)
	cases := gatewayCases(t, files)

	mismatches := compareClassifications(prefixes, cases)
	assert.Empty(t, mismatches, "the backup and the gateway do not classify the records of the spool the same way")
}

// compareClassifications compares the classification of the gateway with the
// classification of the backup for a file of every prefix of the gateway, and
// it returns the names the two sides do not call the same way.
//
// The name of the file is the name of the prefix with a suffix: the gateway
// classifies the names of the files, and the suffix is the part of the name
// that the prefix does not decide.
//
// The classification of the gateway is the one of the first case that
// matches the name, in the order the gateway tests the cases: two prefixes
// of the gateway may overlap, and then the order decides which of them
// classifies the file.
func compareClassifications(prefixes map[string]string, cases []gatewayCase) []string {
	mismatches := []string{}
	for _, prefix := range prefixes {
		name := prefix + "record.json"
		kind := classify(cases, name)
		backup := spoolKind(name)
		switch {
		case kind == "" && isRecordKind(backup):
			mismatches = append(mismatches, fmt.Sprintf("%s: the backup counts it as a %s record and the gateway does not", name, backup))
		case kind != "" && !isRecordKind(kind):
			mismatches = append(mismatches, fmt.Sprintf("%s: the gateway calls it a %s, which is not a kind of record of the spool", name, kind))
		case kind != "" && kind != backup:
			mismatches = append(mismatches, fmt.Sprintf("%s: the gateway calls it a %s and the backup a %s", name, kind, backup))
		}
	}
	sort.Strings(mismatches)
	return mismatches
}

// The reading of the classification of the gateway is closed: a case that
// this reader does not understand is an error and not a case that is
// skipped.
//
// A gateway that classifies a record in a way this reader does not know
// would otherwise be classified differently by the backup, and the test
// would keep passing: the comparison would only cover the cases that are
// left, and the gap would be invisible.
func TestAClassificationOfTheGatewayThisReaderDoesNotUnderstandIsAnError(t *testing.T) {
	cases := []struct {
		name   string
		source string
		reason string
	}{
		{
			name: "a case the reader does not know",
			source: `package quota_decision

import "strings"

const (
	eventPrefix = "event-"
	deadPrefix  = "dead-"
)

func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case isDeadName(name):
		return "dead"
	default:
		return ""
	}
}
`,
			reason: "does not understand",
		},
		{
			name: "a default that names a kind",
			source: `package quota_decision

import "strings"

const (
	eventPrefix = "event-"
)

func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	default:
		return "other"
	}
}
`,
			reason: "does not know it",
		},
		{
			name: "a prefix the gateway does not define",
			source: `package quota_decision

import "strings"

const (
	eventPrefix = "event-"
)

func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case strings.HasPrefix(name, quarantinePrefix):
		return "corrupt"
	default:
		return ""
	}
}
`,
			reason: "does not define it",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, err := parseSources(map[string]string{"admin.go": tc.source})
			require.NoError(t, err)
			_, err = readGatewayCases(files)
			require.Error(t, err, "a classification this reader does not understand is read")
			assert.Contains(t, err.Error(), tc.reason, "the error does not name the reason")
		})
	}
}

// The whole path of the execution of the classification of the gateway is
// read: a shape that this reader does not know is refused, and every shape
// below is a way for the gateway to classify a record that the comparison
// would not see.
//
// The shapes are the ones a change of the gateway can take: a return before
// the switch, a second switch, a helper that decides in two steps, a test of
// the prefix in the wrong order, a call this reader does not know, a branch
// that names a kind that is not a kind of record, a prefix that the gateway
// does not define, a helper of another shape and no classification at all.
func TestEveryShapeOfTheClassificationOfTheGatewayThatThisReaderDoesNotKnowIsAnError(t *testing.T) {
	const head = `package quota_decision

import "strings"

const (
	eventPrefix   = "event-"
	deadPrefix    = "dead-"
	resvPrefix    = "resv-"
	corruptPrefix = "corrupt-"
)

`
	const helper = `func isCorruptName(name string) bool {
	return strings.HasPrefix(name, corruptPrefix)
}
`
	cases := []struct {
		name   string
		source string
		reason string
	}{
		{
			name: "a return before the switch",
			source: head + `func adminKind(name string) string {
	if name == "" {
		return "pending"
	}
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	default:
		return ""
	}
}

` + helper,
			reason: "not a switch of the cases",
		},
		{
			name: "a second switch in the body of the classification",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	default:
		return ""
	}
	switch {
	case strings.HasPrefix(name, deadPrefix):
		return "dead"
	default:
		return ""
	}
}

` + helper,
			reason: "not a switch of the cases",
		},
		{
			name: "a second switch in a case of the classification",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		switch {
		case strings.HasPrefix(name, deadPrefix):
			return "dead"
		}
		return "pending"
	default:
		return ""
	}
}

` + helper,
			reason: "a case this reader does not understand",
		},
		{
			name: "a helper that decides in two steps",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case isCorruptName(name):
		return "corrupt"
	default:
		return ""
	}
}

func isCorruptName(name string) bool {
	if strings.HasPrefix(name, corruptPrefix) {
		return true
	}
	return false
}
`,
			reason: "this reader does not understand it",
		},
		{
			name: "a prefix that is tested in the wrong order",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(eventPrefix, name):
		return "pending"
	default:
		return ""
	}
}

` + helper,
			reason: "not the name of the file",
		},
		{
			name: "a call in a condition this reader does not know",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case isDeadName(name):
		return "dead"
	default:
		return ""
	}
}

func isDeadName(name string) bool {
	return strings.HasPrefix(name, deadPrefix)
}

` + helper,
			reason: "does not understand",
		},
		{
			name: "a branch that names a kind that is not a kind of record",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case strings.HasPrefix(name, releasedPrefix):
		return "released"
	default:
		return ""
	}
}

` + helper,
			reason: "is not a kind of record of the spool",
		},
		{
			name: "a prefix the gateway does not define",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case strings.HasPrefix(name, markerPrefix):
		return "pending"
	default:
		return ""
	}
}

` + helper,
			reason: "does not define it",
		},
		{
			name: "a helper of another shape",
			source: head + `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case isCorruptName(name):
		return "corrupt"
	default:
		return ""
	}
}

func isCorruptName(name string) bool {
	return hasCorruptPrefix(name)
}

func hasCorruptPrefix(name string) bool {
	return strings.HasPrefix(name, corruptPrefix)
}
`,
			reason: "does not name its files by a prefix this reader knows",
		},
		{
			name:   "no classification at all",
			source: head + helper,
			reason: "no classification of the records of the spool",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, err := parseSources(map[string]string{"admin.go": tc.source})
			require.NoError(t, err)
			_, err = readGatewayCases(files)
			require.Error(t, err, "a classification of a shape this reader does not know is read")
			assert.Contains(t, err.Error(), tc.reason, "the error does not name the reason")
		})
	}
}

// The classification of the gateway is read: the reader knows the cases of
// the gateway of today.
func TestTheClassificationOfTheGatewayIsRead(t *testing.T) {
	files := parseGatewaySources(t, gatewayFiles(t))
	cases := gatewayCases(t, files)
	assert.NotEmpty(t, cases, "the classification of the gateway names no kind of record")
}

// The order of the cases of the gateway decides the classification of a file
// when two prefixes of the gateway overlap, and the reader keeps that order:
// a reader that kept one case per prefix would report a classification the
// gateway does not make, and the comparison would pass while the two sides
// had drifted apart.
//
// The prefixes of the gateway of today do not overlap, so the comparison of
// the gateway and the backup does not depend on the order of the cases. The
// reader is proved on prefixes that do overlap, because a gateway that adds
// one has to be read with the order in mind (issue #263).
func TestTheOrderOfTheCasesOfTheGatewayDecidesTheClassification(t *testing.T) {
	const head = `package quota_decision

import "strings"

const (
	armPrefix       = "arm-"
	armFailedPrefix = "arm-failed-"
)

`
	const broad = `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, armPrefix):
		return "pending"
	case strings.HasPrefix(name, armFailedPrefix):
		return "dead"
	default:
		return ""
	}
}
`
	const narrow = `func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, armFailedPrefix):
		return "dead"
	case strings.HasPrefix(name, armPrefix):
		return "pending"
	default:
		return ""
	}
}
`
	broadCases := casesOfSource(t, head+broad)
	narrowCases := casesOfSource(t, head+narrow)

	// The file of the longer prefix is classified by the first case that
	// matches it, and the two orders classify it differently.
	name := "arm-failed-record.json"
	assert.Equal(t, "pending", classify(broadCases, name),
		"the first case that matches the name decides, as it does in the gateway")
	assert.Equal(t, "dead", classify(narrowCases, name),
		"the order of the cases decides the classification of the file")

	// The backup calls the file a marker, so the two sides do not agree
	// about it: the comparison sees the difference, whichever order the
	// gateway tests its cases in.
	prefixes, err := readPrefixConstants(parseSourcesOf(t, head+broad))
	require.NoError(t, err)
	mismatches := compareClassifications(prefixes, broadCases)
	assert.NotEmpty(t, mismatches,
		"the comparison of the gateway and the backup does not see that the two sides call the file differently")
}

// casesOfSource reads the cases of the classification of a source of the
// gateway.
func casesOfSource(t *testing.T, source string) []gatewayCase {
	t.Helper()
	cases, err := readGatewayCases(parseSourcesOf(t, source))
	require.NoError(t, err, "the classification of the gateway cannot be read")
	return cases
}

// parseSourcesOf parses a source of the gateway.
func parseSourcesOf(t *testing.T, source string) map[string]*ast.File {
	t.Helper()
	files, err := parseSources(map[string]string{"admin.go": source})
	require.NoError(t, err)
	return files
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

// parseGatewaySources parses the source of the gateway.
func parseGatewaySources(t *testing.T, paths []string) map[string]*ast.File {
	t.Helper()
	sources := map[string]string{}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		require.NoError(t, err, "read %s", path)
		sources[path] = string(raw)
	}
	files, err := parseSources(sources)
	require.NoError(t, err)
	return files
}

// parseSources parses the given sources.
func parseSources(sources map[string]string) (map[string]*ast.File, error) {
	files := map[string]*ast.File{}
	for name, source := range sources {
		file, err := parser.ParseFile(token.NewFileSet(), name, source, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		files[name] = file
	}
	return files, nil
}

// gatewayPrefixes reads the prefixes of the names of the files of the spool
// from the source of the gateway.
func gatewayPrefixes(t *testing.T, files map[string]*ast.File) map[string]string {
	t.Helper()
	prefixes, err := readPrefixConstants(files)
	require.NoError(t, err)
	require.NotEmpty(t, prefixes, "the source of the gateway does not define a single prefix of the names of the spool")
	return prefixes
}

// readPrefixConstants reads the constants of the gateway that name the
// prefixes of the names of the files of the spool.
func readPrefixConstants(files map[string]*ast.File) (map[string]string, error) {
	prefixes := map[string]string{}
	for _, file := range files {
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
					if err != nil {
						return nil, err
					}
					prefixes[name.Name] = text
				}
			}
		}
	}
	return prefixes, nil
}

// gatewayCases reads the cases of the classification of the gateway's own
// tool, in the order the gateway tests them.
func gatewayCases(t *testing.T, files map[string]*ast.File) []gatewayCase {
	t.Helper()
	cases, err := readGatewayCases(files)
	require.NoError(t, err, "the classification of the gateway cannot be read")
	return cases
}

// gatewayCase is one case of the classification of the gateway: the prefix
// of the names of the files it classifies and the kind of record it calls
// them.
type gatewayCase struct {
	// prefix is the prefix of the names of the files of the case.
	prefix string
	// kind is the kind of record the gateway calls those files.
	kind string
}

// classify returns the kind the gateway calls a file of the spool.
//
// The cases are read in the order the gateway tests them, and the first one
// that matches the name of the file decides: it is what the switch of the
// gateway does. The order is kept for that reason: two prefixes of the
// gateway may overlap, and then the order decides which of them classifies
// the file. A reader that kept only one case per prefix would report a
// classification the gateway does not make, and the comparison would pass
// while the two sides had drifted apart.
func classify(cases []gatewayCase, name string) string {
	for _, c := range cases {
		if strings.HasPrefix(name, c.prefix) {
			return c.kind
		}
	}
	return ""
}

// readGatewayCases reads the classification of the gateway: the prefix of
// the name of a file of the spool and the kind of the record it holds.
//
// The reading is closed over the whole path of the execution of the
// function. The body of the classification has to be a switch of the cases
// and nothing else, every case has to be a test of the prefix of the name of
// the file and to return a kind of record, and the helper that names the
// quarantined files has to be a single test of a prefix. A shape that this
// reader does not know is an error: a classification the reader does not
// know is a classification the backup does not check, and the test would
// keep passing while the two sides drifted apart.
func readGatewayCases(files map[string]*ast.File) ([]gatewayCase, error) {
	prefixes, err := readPrefixConstants(files)
	if err != nil {
		return nil, err
	}

	admin := functionNamed(files, "adminKind")
	if admin == nil {
		return nil, errors.New("the gateway has no classification of the records of the spool: the function adminKind is not there")
	}
	param, err := stringParameterOf(admin, "the classification of the gateway")
	if err != nil {
		return nil, err
	}

	// The gateway names the quarantined files with a helper of its own. The
	// helper is read as well, so that a change of it is seen here and not
	// silently skipped.
	corrupt := ""
	if helper := functionNamed(files, "isCorruptName"); helper != nil {
		name, err := prefixOfHelper(helper, prefixes)
		if err != nil {
			return nil, err
		}
		corrupt = name
	}

	// The whole body is read: a function that returns before its switch, or
	// that decides in a second switch, classifies records the comparison
	// below would never see.
	switcher, err := theOnlySwitch(admin)
	if err != nil {
		return nil, err
	}

	var cases []gatewayCase
	for _, item := range switcher.Body.List {
		clause, ok := item.(*ast.CaseClause)
		if !ok {
			return nil, errors.New("the classification of the gateway has a case this reader does not understand")
		}
		kind, err := kindOfClause(clause)
		if err != nil {
			return nil, err
		}
		if len(clause.List) == 0 {
			// The default of the gateway counts no record it does not
			// know: the tool of the gateway lists the records and nothing
			// else.
			if kind != "" {
				return nil, fmt.Errorf("the default of the classification of the gateway is the kind %q, and this reader does not know it", kind)
			}
			continue
		}
		// A case that names a kind that is not a kind of record is a
		// classification the backup cannot count the same way: the kinds
		// are the contract between the two sides.
		if !isRecordKind(kind) {
			return nil, fmt.Errorf("the classification of the gateway names the kind %q, which is not a kind of record of the spool", kind)
		}
		for _, condition := range clause.List {
			name, err := prefixOfCondition(condition, param, corrupt)
			if err != nil {
				return nil, err
			}
			prefix, ok := prefixes[name]
			if !ok {
				return nil, fmt.Errorf("the classification of the gateway uses the prefix %s, and the gateway does not define it", name)
			}
			cases = append(cases, gatewayCase{prefix: prefix, kind: kind})
		}
	}
	if len(cases) == 0 {
		return nil, errors.New("the classification of the gateway names no kind of record")
	}
	return cases, nil
}

// functionNamed returns the function of the given name, if the sources hold
// one.
func functionNamed(files map[string]*ast.File, name string) *ast.FuncDecl {
	for _, file := range files {
		for _, decl := range file.Decls {
			function, ok := decl.(*ast.FuncDecl)
			if ok && function.Name.Name == name {
				return function
			}
		}
	}
	return nil
}

// theOnlySwitch reads the switch of the cases of the classification.
//
// The body of the function has to be that switch and nothing else: a return
// before it, a statement that prepares it or a second switch after it are
// all ways for the gateway to classify a record that the comparison would
// not see.
func theOnlySwitch(function *ast.FuncDecl) (*ast.SwitchStmt, error) {
	if len(function.Body.List) != 1 {
		return nil, fmt.Errorf("the classification of the gateway is not a switch of the cases: the body of %s has %d statements",
			function.Name.Name, len(function.Body.List))
	}
	switcher, ok := function.Body.List[0].(*ast.SwitchStmt)
	if !ok {
		return nil, fmt.Errorf("the classification of the gateway is not a switch of the cases: the body of %s is a %s",
			function.Name.Name, statementName(function.Body.List[0]))
	}
	if switcher.Init != nil {
		return nil, errors.New("the classification of the gateway starts with a statement, and this reader does not understand it")
	}
	if switcher.Tag != nil {
		return nil, errors.New("the classification of the gateway is a switch on a value, and this reader does not understand it")
	}
	return switcher, nil
}

// statementName names a statement of the body of a function, so that the
// refusal says what is there instead of only saying that something is.
func statementName(statement ast.Stmt) string {
	switch statement.(type) {
	case *ast.ReturnStmt:
		return "return"
	case *ast.IfStmt:
		return "condition"
	case *ast.SwitchStmt:
		return "switch"
	case *ast.TypeSwitchStmt:
		return "switch on the type"
	case *ast.ForStmt:
		return "loop"
	case *ast.RangeStmt:
		return "loop"
	case *ast.AssignStmt:
		return "assignment"
	case *ast.DeclStmt:
		return "declaration"
	case *ast.ExprStmt:
		return "call"
	case *ast.BlockStmt:
		return "block"
	case *ast.BranchStmt:
		return "branch"
	default:
		return fmt.Sprintf("%T", statement)
	}
}

// stringParameterOf reads the name of the parameter of a function that
// takes the name of a file of the spool.
//
// The reader has to know the name of the parameter to know which argument of
// a call is the name of the file: a function of another shape is a shape
// this reader does not know.
func stringParameterOf(function *ast.FuncDecl, what string) (string, error) {
	if function.Type.Params == nil || len(function.Type.Params.List) != 1 {
		count := 0
		if function.Type.Params != nil {
			count = len(function.Type.Params.List)
		}
		return "", fmt.Errorf("%s takes %d parameters, and this reader does not understand it", what, count)
	}
	field := function.Type.Params.List[0]
	if len(field.Names) != 1 {
		return "", fmt.Errorf("%s takes a parameter without a name, and this reader does not understand it", what)
	}
	ident, ok := field.Type.(*ast.Ident)
	if !ok || ident.Name != "string" {
		return "", fmt.Errorf("%s takes a parameter that is not a name, and this reader does not understand it", what)
	}
	return field.Names[0].Name, nil
}

// prefixOfHelper reads the prefix a helper of the gateway names its files
// by.
//
// The helper has to be a single test of the prefix of the name of the file:
// a helper that decides in two steps, or that hands the name to another
// function, is a shape this reader does not know, because the reader cannot
// tell then which files the gateway calls quarantined.
func prefixOfHelper(helper *ast.FuncDecl, prefixes map[string]string) (string, error) {
	param, err := stringParameterOf(helper, "the helper "+helper.Name.Name+" of the gateway")
	if err != nil {
		return "", err
	}
	if len(helper.Body.List) != 1 {
		return "", fmt.Errorf("the helper %s of the gateway has %d statements, and this reader does not understand it",
			helper.Name.Name, len(helper.Body.List))
	}
	returned, ok := helper.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(returned.Results) != 1 {
		return "", fmt.Errorf("the helper %s of the gateway does not name its files by a prefix this reader knows", helper.Name.Name)
	}
	call, ok := returned.Results[0].(*ast.CallExpr)
	if !ok {
		return "", fmt.Errorf("the helper %s of the gateway does not name its files by a prefix this reader knows", helper.Name.Name)
	}
	name, err := prefixOfCall(call, param)
	if err != nil {
		return "", fmt.Errorf("the helper %s of the gateway does not name its files by a prefix this reader knows: %w", helper.Name.Name, err)
	}
	if _, ok := prefixes[name]; !ok {
		return "", fmt.Errorf("the helper %s of the gateway uses the prefix %s, and the gateway does not define it", helper.Name.Name, name)
	}
	return name, nil
}

// prefixOfCondition reads the prefix a case of the classification of the
// gateway names its files by.
//
// The condition has to be a test of the prefix of the name of the file, or
// the helper that names the quarantined files of the gateway. Every other
// condition is a shape this reader does not understand.
func prefixOfCondition(condition ast.Expr, param string, corrupt string) (string, error) {
	call, ok := condition.(*ast.CallExpr)
	if !ok {
		return "", errors.New("the classification of the gateway uses a case this reader does not understand")
	}
	if ident, ok := call.Fun.(*ast.Ident); ok {
		if ident.Name != "isCorruptName" {
			return "", fmt.Errorf("the classification of the gateway uses the case %s, which this reader does not understand", ident.Name)
		}
		if len(call.Args) != 1 {
			return "", fmt.Errorf("the classification of the gateway uses the case isCorruptName with %d arguments, and this reader does not understand it", len(call.Args))
		}
		argument, ok := call.Args[0].(*ast.Ident)
		if !ok || argument.Name != param {
			return "", errors.New("the classification of the gateway uses the case isCorruptName with something that is not the name of the file, and this reader does not understand it")
		}
		if corrupt == "" {
			return "", errors.New("the helper that names the quarantined files of the gateway is not understood by this reader")
		}
		return corrupt, nil
	}
	return prefixOfCall(call, param)
}

// prefixOfCall reads the prefix a call of the classification of the gateway
// tests the name of the file by.
//
// The call has to be a test of the prefix of the name of the file: the name
// of the file is the first argument and the prefix is the second one. A call
// that tests the prefix of the name in the other order classifies something
// else, and the reader cannot tell what.
func prefixOfCall(call *ast.CallExpr, param string) (string, error) {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != "HasPrefix" {
		return "", errors.New("the classification of the gateway uses a call this reader does not understand")
	}
	receiver, ok := selector.X.(*ast.Ident)
	if !ok || receiver.Name != "strings" {
		return "", errors.New("the classification of the gateway uses a call this reader does not understand")
	}
	if len(call.Args) != 2 {
		return "", fmt.Errorf("the classification of the gateway uses a test of the prefix with %d arguments, and this reader does not understand it", len(call.Args))
	}
	first, ok := call.Args[0].(*ast.Ident)
	if !ok || first.Name != param {
		return "", errors.New("the classification of the gateway tests something that is not the name of the file, and this reader does not understand it")
	}
	second, ok := call.Args[1].(*ast.Ident)
	if !ok {
		return "", errors.New("the classification of the gateway uses a prefix this reader does not understand")
	}
	return second.Name, nil
}

// kindOfClause reads the kind a case of the classification of the gateway
// names its records by.
func kindOfClause(clause *ast.CaseClause) (string, error) {
	if len(clause.Body) != 1 {
		return "", errors.New("the classification of the gateway has a case this reader does not understand")
	}
	returned, ok := clause.Body[0].(*ast.ReturnStmt)
	if !ok || len(returned.Results) != 1 {
		return "", errors.New("the classification of the gateway has a case this reader does not understand")
	}
	literal, ok := returned.Results[0].(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", errors.New("the classification of the gateway has a case this reader does not understand")
	}
	kind, err := strconv.Unquote(literal.Value)
	if err != nil {
		return "", err
	}
	return kind, nil
}
