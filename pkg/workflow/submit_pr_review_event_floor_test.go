//go:build !integration

package workflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/github/gh-aw/pkg/stringutil"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubmitPRReviewEventFloorParsing(t *testing.T) {
	tests := []struct {
		value    any
		expected string
		valid    bool
	}{
		{value: "request_changes", expected: "REQUEST_CHANGES", valid: true},
		{value: " Comment ", expected: "COMMENT", valid: true},
		{value: "none", expected: "NONE", valid: true},
		{value: "${{ needs.what_if.outputs.verdict }}", expected: "${{ needs.what_if.outputs.verdict }}", valid: true},
		{value: "APPROVE", valid: false},
		{value: true, valid: false},
	}
	for _, tt := range tests {
		config := NewCompiler().parseSubmitPullRequestReviewConfig(map[string]any{
			"submit-pull-request-review": map[string]any{"event-floor": tt.value},
		})
		if !tt.valid {
			assert.Nil(t, config, "invalid event-floor %v should be rejected", tt.value)
			continue
		}
		require.NotNil(t, config, "event-floor %v should parse", tt.value)
		assert.Equal(t, tt.expected, config.EventFloor, "event-floor %v should normalize", tt.value)
	}
}

func TestCompileSubmitPRReviewEventFloorExpression(t *testing.T) {
	workflowPath := filepath.Join(t.TempDir(), "what-if-review.md")
	workflowContent := `---
on:
  pull_request:
    paths: ["infra/**"]
permissions:
  contents: read
  pull-requests: read
safe-outputs:
  submit-pull-request-review:
    allowed-events: [COMMENT, REQUEST_CHANGES]
    event-floor: ${{ needs.what_if.outputs.verdict }}
jobs:
  what_if:
    runs-on: ubuntu-latest
    outputs:
      verdict: ${{ steps.classify.outputs.verdict }}
    steps:
      - id: classify
        run: echo "verdict=COMMENT" >> "$GITHUB_OUTPUT"
---

# Review the what-if result
`
	require.NoError(t, os.WriteFile(workflowPath, []byte(workflowContent), 0644), "workflow should be written")
	require.NoError(t, NewCompiler().CompileWorkflow(workflowPath), "workflow should compile")

	lockContent, err := os.ReadFile(stringutil.MarkdownToLockFile(workflowPath))
	require.NoError(t, err, "compiled lock file should exist")
	assert.Contains(t, string(lockContent), `\"event_floor\":`, "handler config should carry event_floor")
	assert.Contains(t, string(lockContent), "needs.what_if.outputs.verdict", "handler config should keep the floor expression")

	var workflow map[string]any
	require.NoError(t, yaml.Unmarshal(lockContent, &workflow), "lock YAML should parse")
	jobs, ok := workflow["jobs"].(map[string]any)
	require.True(t, ok, "jobs should be present")
	safeOutputsJob, ok := jobs["safe_outputs"].(map[string]any)
	require.True(t, ok, "safe_outputs job should be present")
	assert.Contains(t, safeOutputsJob["needs"], "what_if", "safe_outputs should depend on the job referenced by event-floor")
}
