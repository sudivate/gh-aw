//go:build !integration

package workflow

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/github/gh-aw/pkg/connectors"
	"github.com/github/gh-aw/pkg/nodejs"
	"github.com/github/gh-aw/pkg/nodejs/nodejstest"
	"github.com/github/gh-aw/pkg/parser"
	"github.com/stretchr/testify/require"
)

const (
	fabricOrigin    = "https://api.fabric.microsoft.com"
	fabricWorkspace = "0f1e2d3c-4b5a-4697-8a8b-9c0d1e2f3a4b"
	fabricItem      = "5e6f7a8b-9c0d-4e1f-a2b3-c4d5e6f7a8b9"
	fabricOtherItem = "abcdef01-2345-4678-9abc-def012345678"
)

func fabricScenario() connectorCompilerScenario {
	for _, scenario := range connectorCompilerScenarios {
		if scenario.provider == "azure-fabric" {
			return scenario
		}
	}
	panic("azure-fabric scenario is not registered")
}

func fabricPlans(t *testing.T, mutate func(map[string]any, map[string]any)) (*connectors.Plan, *connectors.Plan) {
	t.Helper()
	compiler, path := prepareConnectorScenario(t, fabricScenario(), false, mutate)
	data, err := compiler.ParseWorkflowFile(path)
	require.NoError(t, err)
	connector := data.Connectors.Resolved["azure-fabric"]
	require.NotNil(t, connector)
	return connector.Agent, connector.SafeOutputs
}

func fabricArgs() map[string]any {
	return map[string]any{"workspace-id": fabricWorkspace, "item-id": fabricItem}
}

func fabricForbiddenRuntime(t *testing.T, phase string) connectors.Runtime {
	t.Helper()
	return connectors.Runtime{
		Phase: phase, AllowWrites: phase == "safe-output", AllowedOrigins: []string{fabricOrigin},
		ResolveSecret: func(context.Context, string, string) (string, error) {
			t.Fatal("invalid arguments must not resolve credentials")
			return "", errors.New("forbidden")
		},
		Client: &http.Client{Transport: connectorSmokeTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid arguments must not make HTTP requests")
			return nil, errors.New("forbidden")
		})},
	}
}

func fabricRuntime(t *testing.T, phase, method, path, response string, status int, calls *int) connectors.Runtime {
	t.Helper()
	return connectors.Runtime{
		Phase: phase, AllowWrites: phase == "safe-output", AllowedOrigins: []string{fabricOrigin},
		ResolveSecret: func(_ context.Context, requestedPhase, _ string) (string, error) {
			require.Equal(t, phase, requestedPhase)
			return "fixture-not-a-real-token", nil
		},
		Client: &http.Client{Transport: connectorSmokeTransport(func(request *http.Request) (*http.Response, error) {
			*calls++
			require.Equal(t, method, request.Method)
			require.Equal(t, path, request.URL.Path)
			require.Empty(t, request.URL.RawQuery)
			require.Equal(t, "Bearer fixture-not-a-real-token", request.Header.Get("Authorization"))
			if request.Body != nil {
				body, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				require.Empty(t, body, "Fabric reads and run-item-job send no request body")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(response)), Request: request}, nil
		})},
	}
}

func TestAzureFabricDocumentationConsumer(t *testing.T) {
	source, err := os.ReadFile("../../.github/workflows/connectors/azure-fabric.md")
	require.NoError(t, err)
	var documentation struct {
		ID       string `xml:"id,attr"`
		Consumer struct {
			Frontmatter string `xml:"frontmatter"`
			Body        string `xml:"body"`
		} `xml:"consumer"`
	}
	require.NoError(t, xml.Unmarshal([]byte(commentedConnectorDocumentation(t, string(source))), &documentation))
	require.Equal(t, "azure-fabric", documentation.ID)
	golden, err := os.ReadFile("../cli/workflows/azure-fabric-golden.md")
	require.NoError(t, err)
	embedded := "---\n" + strings.TrimSpace(documentation.Consumer.Frontmatter) + "\n---\n\n" + strings.TrimSpace(documentation.Consumer.Body) + "\n"
	require.Equal(t, string(golden), embedded)
	body, err := parser.ExtractMarkdownContent(parser.RemoveConnectorDocumentation(string(source)))
	require.NoError(t, err)
	require.Empty(t, strings.TrimSpace(body))
}

func TestAzureFabricInvalidReadsBeforeCredentials(t *testing.T) {
	read, _ := fabricPlans(t, nil)
	runtime := fabricForbiddenRuntime(t, "agent")
	for _, args := range []map[string]any{
		{},
		{"workspace-id": fabricWorkspace},
		{"workspace-id": strings.ToUpper(fabricWorkspace), "item-id": fabricItem},
		{"workspace-id": fabricWorkspace, "item-id": strings.ToUpper(fabricItem)},
		{"workspace-id": fabricWorkspace, "item-id": fabricOtherItem},
		{"workspace-id": fabricOtherItem, "item-id": fabricItem},
		{"workspace-id": fabricWorkspace, "item-id": "../" + fabricItem[3:]},
		{"workspace-id": fabricWorkspace, "item-id": fabricItem, "continuationToken": "x"},
	} {
		_, err := read.Execute(t.Context(), runtime, "mcp", "list-item-job-instances", args)
		require.Error(t, err, "%v", args)
	}
	_, err := read.Execute(t.Context(), runtime, "mcp", "get-item", fabricArgs())
	require.Error(t, err, "an unselected reader is pruned")
}

func TestAzureFabricReadsCorrelateIdentity(t *testing.T) {
	read, _ := fabricPlans(t, func(consumer, _ map[string]any) {
		consumer["tools"].(map[string]any)["azure-fabric"] = []any{"get-item", "list-item-job-instances"}
	})
	itemPath := "/v1/workspaces/" + fabricWorkspace + "/items/" + fabricItem
	item := func(id, workspace string) string {
		return `{"id":"` + id + `","workspaceId":"` + workspace + `","type":"DataPipeline","displayName":"nightly","description":"d"}`
	}
	calls := 0
	result, err := read.Execute(t.Context(), fabricRuntime(t, "agent", "GET", itemPath, item(fabricItem, fabricWorkspace), 200, &calls), "mcp", "get-item", fabricArgs())
	require.NoError(t, err)
	require.JSONEq(t, `{"item-id":"`+fabricItem+`","workspace-id":"`+fabricWorkspace+`","type":"DataPipeline","display-name":"nightly","description":"d"}`, string(result.Data))
	for _, response := range []string{item(fabricOtherItem, fabricWorkspace), item(fabricItem, fabricOtherItem), `{"id":"` + fabricItem + `"}`} {
		_, err := read.Execute(t.Context(), fabricRuntime(t, "agent", "GET", itemPath, response, 200, &calls), "mcp", "get-item", fabricArgs())
		require.Error(t, err, response)
	}

	instance := func(itemID string) string {
		return `{"id":"11111111-1111-4111-8111-111111111111","itemId":"` + itemID + `","jobType":"Pipeline","invokeType":"Manual","status":"Failed","failureReason":{"message":"x"}}`
	}
	jobsPath := itemPath + "/jobs/instances"
	result, err = read.Execute(t.Context(), fabricRuntime(t, "agent", "GET", jobsPath, `{"value":[`+instance(fabricItem)+`],"continuationToken":"t"}`, 200, &calls), "mcp", "list-item-job-instances", fabricArgs())
	require.NoError(t, err)
	require.NotContains(t, string(result.Data), "continuation")
	// Fabric omits continuationToken on the last page, including an empty first page.
	result, err = read.Execute(t.Context(), fabricRuntime(t, "agent", "GET", jobsPath, `{"value":[]}`, 200, &calls), "mcp", "list-item-job-instances", fabricArgs())
	require.NoError(t, err)
	require.JSONEq(t, `{"job-instances":[]}`, string(result.Data))
	tooMany := strings.TrimSuffix(strings.Repeat(instance(fabricItem)+",", 101), ",")
	for _, response := range []string{`{"value":[` + instance(fabricOtherItem) + `]}`, `{"value":[` + tooMany + `]}`} {
		_, err := read.Execute(t.Context(), fabricRuntime(t, "agent", "GET", jobsPath, response, 200, &calls), "mcp", "list-item-job-instances", fabricArgs())
		require.Error(t, err)
	}
}

func TestAzureFabricRunItemJob(t *testing.T) {
	_, write := fabricPlans(t, func(consumer, _ map[string]any) {
		with := consumer["imports"].([]any)[0].(map[string]any)["with"].(map[string]any)
		with["items"] = []any{fabricItem, fabricOtherItem}
	})
	valid := map[string]any{"workspace-id": fabricWorkspace, "item-id": fabricItem, "job-type": "Pipeline"}
	for _, args := range []map[string]any{
		{}, fabricArgs(),
		{"workspace-id": fabricWorkspace, "item-id": fabricItem, "job-type": "Refresh"},
		{"workspace-id": fabricWorkspace, "item-id": fabricItem, "job-type": "pipeline"},
		{"workspace-id": strings.ToUpper(fabricWorkspace), "item-id": fabricItem, "job-type": "Pipeline"},
		{"workspace-id": fabricWorkspace, "item-id": fabricOtherItem, "job-type": "Pipeline"},
		{"workspace-id": fabricWorkspace, "item-id": fabricItem, "job-type": "Pipeline", "executionData": map[string]any{}},
	} {
		_, err := write.PrepareSafeOutput("run-item-job", args)
		require.Error(t, err, "%v", args)
	}
	staged, err := write.PrepareSafeOutput("run-item-job", valid)
	require.NoError(t, err)

	path := "/v1/workspaces/" + fabricWorkspace + "/items/" + fabricItem + "/jobs/Pipeline/instances"
	calls := 0
	result, err := write.ExecuteSafeOutput(t.Context(), fabricRuntime(t, "safe-output", "POST", path, "", 202, &calls), *staged)
	require.NoError(t, err)
	require.Equal(t, 202, result.StatusCode)
	require.Equal(t, 1, calls)

	for _, status := range []int{400, 403, 429, 503} {
		calls = 0
		_, err := write.ExecuteSafeOutput(t.Context(), fabricRuntime(t, "safe-output", "POST", path, `{"errorCode":"X"}`, status, &calls), *staged)
		require.Error(t, err)
		require.Equal(t, 1, calls, "run-on-demand is a non-idempotent POST and is never retried")
	}

	_, err = write.ExecuteSafeOutput(t.Context(), fabricForbiddenRuntime(t, "agent"), *staged)
	require.Error(t, err, "the writer never runs in the agent phase")

	readOnly := *staged
	readOnly.Arguments = map[string]any{"workspace-id": fabricWorkspace, "item-id": fabricOtherItem, "job-type": "Pipeline"}
	_, err = write.ExecuteSafeOutput(t.Context(), fabricForbiddenRuntime(t, "safe-output"), readOnly)
	require.Error(t, err, "an item granted for reads is not runnable; execution re-checks job-items")
}

func TestAzureFabricConnectorBundledNodeParity(t *testing.T) {
	_, write := fabricPlans(t, nil)
	encoded, err := write.Encode()
	require.NoError(t, err)
	payload, err := json.Marshal(map[string]any{"plan": encoded, "origin": fabricOrigin, "workspace": fabricWorkspace, "item": fabricItem, "other": fabricOtherItem})
	require.NoError(t, err)
	runtime, err := filepath.Abs("../../actions/setup/js/connector_runtime.cjs")
	require.NoError(t, err)
	command := nodejstest.Program(t, nodejs.Program{
		File:             nodejstest.Fixture(t, "azure_fabric_node_script.cjs"),
		Args:             []string{runtime},
		StrictRejections: true,
	})
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	command.Stdin = strings.NewReader(string(payload))
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Empty(t, string(output))
}
