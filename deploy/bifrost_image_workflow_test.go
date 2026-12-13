package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// The workflow of the image is a program too: a mistake in it publishes an
// image that was never reviewed. The tests below read the workflow and prove
// that the publication and the deployment pin belong to main alone, and that
// the digest is recorded only after the proof ran for it.

// workflowJob is one job of the workflow of the image.
type workflowJob struct {
	If          string            `yaml:"if"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []workflowStep    `yaml:"steps"`
}

// workflowStep is one step of a job of the workflow.
type workflowStep struct {
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
	Uses string `yaml:"uses"`
}

// workflowDocument is the workflow of the image.
type workflowDocument struct {
	Jobs map[string]workflowJob `yaml:"jobs"`
}

// readImageWorkflow reads the workflow of the image.
func readImageWorkflow(t *testing.T) workflowDocument {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "bifrost-image.yml"))
	require.NoError(t, err, "read the workflow of the image")
	var document workflowDocument
	require.NoError(t, yaml.Unmarshal(raw, &document), "parse the workflow of the image")
	return document
}

// TestImageWorkflowPublishesOnlyFromMain proves that the gate of the
// publication cannot be opened by a manual run on a branch that was never
// merged: only main publishes and only main writes the deployment pin.
func TestImageWorkflowPublishesOnlyFromMain(t *testing.T) {
	document := readImageWorkflow(t)
	publish, ok := document.Jobs["publish"]
	require.True(t, ok, "the workflow has no publish job")
	build, ok := document.Jobs["build"]
	require.True(t, ok, "the workflow has no build job")

	cases := []struct {
		name string
		// The context of the run: the event, the ref and the answer of the
		// operator to the input of the manual run.
		event   string
		ref     string
		publish interface{}
		// The expectations: a run that publishes and a run that builds
		// without publishing are the only two shapes of a run.
		wantPublish bool
		wantBuild   bool
	}{
		{
			name:        "a pull request publishes nothing",
			event:       "pull_request",
			ref:         "refs/pull/187/merge",
			publish:     nil,
			wantPublish: false,
			wantBuild:   true,
		},
		{
			name:        "a push to a feature branch publishes nothing",
			event:       "push",
			ref:         "refs/heads/feature",
			publish:     nil,
			wantPublish: false,
			wantBuild:   true,
		},
		{
			name:        "a manual run without a publication publishes nothing",
			event:       "workflow_dispatch",
			ref:         "refs/heads/main",
			publish:     false,
			wantPublish: false,
			wantBuild:   true,
		},
		{
			name:        "a manual run that asks for a publication on a feature branch publishes nothing",
			event:       "workflow_dispatch",
			ref:         "refs/heads/feature",
			publish:     true,
			wantPublish: false,
			wantBuild:   true,
		},
		{
			name:        "a manual run that asks for a publication on main publishes",
			event:       "workflow_dispatch",
			ref:         "refs/heads/main",
			publish:     true,
			wantPublish: true,
			wantBuild:   false,
		},
		{
			name:        "a merge into main publishes",
			event:       "push",
			ref:         "refs/heads/main",
			publish:     nil,
			wantPublish: true,
			wantBuild:   false,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			context := map[string]interface{}{
				"github.event_name": testCase.event,
				"github.ref":         testCase.ref,
				"inputs.publish":     testCase.publish,
			}
			gotPublish, err := evaluateWorkflowExpression(publish.If, context)
			require.NoError(t, err, "evaluate the condition of the publish job")
			assert.Equal(t, testCase.wantPublish, gotPublish, "the publish job runs")

			gotBuild, err := evaluateWorkflowExpression(build.If, context)
			require.NoError(t, err, "evaluate the condition of the build job")
			assert.Equal(t, testCase.wantBuild, gotBuild, "the build job runs")
		})
	}
}

// TestImageWorkflowKeepsTheRightsOfThePublication proves that only the job
// that publishes holds the rights to write the deployment pin: the build of
// a pull request needs none of them.
func TestImageWorkflowKeepsTheRightsOfThePublication(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	assert.Equal(t, "write", publish.Permissions["contents"], "the publish job writes a branch")
	assert.Equal(t, "write", publish.Permissions["pull-requests"], "the publish job opens a pull request")

	build := document.Jobs["build"]
	for name, right := range build.Permissions {
		assert.NotEqual(t, "write", right, "the build job holds the right %q", name)
	}
}

// TestImageWorkflowWritesThePinOnlyWhenItPublishes proves that the
// deployment pin belongs to the job that publishes: no other job of the
// workflow writes the file of the digest or opens a pull request with it.
func TestImageWorkflowWritesThePinOnlyWhenItPublishes(t *testing.T) {
	document := readImageWorkflow(t)
	for name, job := range document.Jobs {
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "deploy/bifrost-image.env") {
				assert.Equal(t, "publish", name, "the job %q writes the digest of the deployment", name)
			}
			if strings.Contains(step.Uses, "create-pull-request") {
				assert.Equal(t, "publish", name, "the job %q opens the pull request of the pin", name)
			}
			if strings.Contains(step.Run, "compose.bifrost.override.yaml") {
				assert.Equal(t, "publish", name, "the job %q changes the overlay of the deployment", name)
			}
		}
	}
}

// TestImageWorkflowProvesTheDigestBeforeThePin proves that the digest
// reaches the deployment pin only after the proof ran for the published
// digest itself: the steps that write the pin come after the checks of the
// pulled image.
func TestImageWorkflowProvesTheDigestBeforeThePin(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]

	index := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "check-image.sh") {
			index = position
			break
		}
	}
	require.NotEqual(t, -1, index, "the publish job does not run the checks of the image")

	// The checks of the image the registry serves by its digest are the last
	// proof before the pin.
	digestChecks := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "check-image.sh") && strings.Contains(step.Run, "steps.image.outputs.image") {
			digestChecks = position
		}
	}
	require.NotEqual(t, -1, digestChecks, "the publish job does not check the published digest")
	assert.Greater(t, digestChecks, index, "the digest is checked after the image of the build")

	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "deploy/bifrost-image.env") {
			assert.Greater(t, position, digestChecks, "the pin is written after the proof of the digest")
		}
		if strings.Contains(step.Uses, "create-pull-request") {
			assert.Greater(t, position, digestChecks, "the pull request of the pin comes after the proof of the digest")
		}
	}

	// The build that publishes nothing proves the image in the same way.
	build := document.Jobs["build"]
	found := false
	for _, step := range build.Steps {
		if strings.Contains(step.Run, "check-image.sh") {
			found = true
		}
	}
	assert.True(t, found, "the build job does not run the checks of the image")
}

// evaluateWorkflowExpression evaluates the condition of a job of a GitHub
// workflow against a context of the run.
//
// The expressions of the workflow of the image use the operators of the
// language of GitHub: the negation, the conjunction, the disjunction, the
// equality and the parentheses. The evaluator knows exactly these, so a
// condition that uses anything else fails the test instead of passing it by
// accident.
func evaluateWorkflowExpression(expression string, context map[string]interface{}) (bool, error) {
	text := strings.TrimSpace(expression)
	text = strings.TrimPrefix(text, "${{")
	text = strings.TrimSuffix(text, "}}")
	parser := &workflowExpressionParser{tokens: tokenizeWorkflowExpression(text)}
	parser.context = context
	value, err := parser.parseOr()
	if err != nil {
		return false, err
	}
	if parser.position != len(parser.tokens) {
		return false, fmt.Errorf("the expression has an unread tail")
	}
	return workflowTruth(value), nil
}

// workflowTruth reports the truth of a value of an expression: an empty
// string and a missing value are false, everything else is true.
func workflowTruth(value interface{}) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	default:
		return true
	}
}

// workflowText is the text of a value of an expression. A boolean and a
// missing value have a text as well, so the comparison of two values of
// different kinds is the comparison of their texts.
func workflowText(value interface{}) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case string:
		return typed
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// workflowEqual reports the equality of two values of an expression. The
// comparison is loose, as it is in GitHub: a boolean and its text are the
// same value.
func workflowEqual(left, right interface{}) bool {
	if left == nil && right == nil {
		return true
	}
	return workflowText(left) == workflowText(right)
}

// workflowToken is one token of an expression of a workflow.
type workflowToken struct {
	text string
	// The kind of the token: an operator or a value.
	kind string
}

// tokenizeWorkflowExpression splits an expression into its tokens.
func tokenizeWorkflowExpression(expression string) []workflowToken {
	var tokens []workflowToken
	for index := 0; index < len(expression); {
		character := expression[index]
		switch {
		case character == ' ' || character == '\t' || character == '\n':
			index++
		case strings.HasPrefix(expression[index:], "&&"), strings.HasPrefix(expression[index:], "||"),
			strings.HasPrefix(expression[index:], "=="), strings.HasPrefix(expression[index:], "!="):
			tokens = append(tokens, workflowToken{text: expression[index : index+2], kind: "operator"})
			index += 2
		case character == '!', character == '(' || character == ')':
			tokens = append(tokens, workflowToken{text: string(character), kind: "operator"})
			index++
		case character == '\'' || character == '"':
			end := index + 1
			for end < len(expression) && expression[end] != character {
				end++
			}
			if end >= len(expression) {
				tokens = append(tokens, workflowToken{text: expression[index:], kind: "value"})
				index = len(expression)
				break
			}
			tokens = append(tokens, workflowToken{text: expression[index+1 : end], kind: "string"})
			index = end + 1
		default:
			end := index
			for end < len(expression) && (expression[end] == '.' || expression[end] == '_' ||
				(expression[end] >= 'a' && expression[end] <= 'z') ||
				(expression[end] >= 'A' && expression[end] <= 'Z') ||
				(expression[end] >= '0' && expression[end] <= '9')) {
				end++
			}
			if end == index {
				tokens = append(tokens, workflowToken{text: string(character), kind: "value"})
				index++
				continue
			}
			tokens = append(tokens, workflowToken{text: expression[index:end], kind: "value"})
			index = end
		}
	}
	return tokens
}

// workflowExpressionParser reads the tokens of an expression of a workflow.
type workflowExpressionParser struct {
	tokens   []workflowToken
	position int
	context  map[string]interface{}
}

// parseOr reads a disjunction.
func (p *workflowExpressionParser) parseOr() (interface{}, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.accept("||") {
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = workflowTruth(left) || workflowTruth(right)
	}
	return left, nil
}

// parseAnd reads a conjunction.
func (p *workflowExpressionParser) parseAnd() (interface{}, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.accept("&&") {
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = workflowTruth(left) && workflowTruth(right)
	}
	return left, nil
}

// parseUnary reads a negation or a value.
func (p *workflowExpressionParser) parseUnary() (interface{}, error) {
	if p.accept("!") {
		value, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return !workflowTruth(value), nil
	}
	left, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	if p.accept("==") {
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return workflowEqual(left, right), nil
	}
	if p.accept("!=") {
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return !workflowEqual(left, right), nil
	}
	return left, nil
}

// parsePrimary reads a value or a parenthesised expression.
func (p *workflowExpressionParser) parsePrimary() (interface{}, error) {
	if p.accept("(") {
		value, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.accept(")") {
			return nil, fmt.Errorf("the expression has an unclosed parenthesis")
		}
		return value, nil
	}
	if p.position >= len(p.tokens) {
		return nil, fmt.Errorf("the expression ends too early")
	}
	token := p.tokens[p.position]
	p.position++
	if token.kind == "string" {
		return token.text, nil
	}
	if token.kind != "value" {
		return nil, fmt.Errorf("the expression has the unexpected token %q", token.text)
	}
	switch token.text {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	value, ok := p.context[token.text]
	if !ok {
		return nil, nil
	}
	return value, nil
}

// accept consumes the next token when it is the given operator.
func (p *workflowExpressionParser) accept(operator string) bool {
	if p.position < len(p.tokens) && p.tokens[p.position].text == operator {
		p.position++
		return true
	}
	return false
}
