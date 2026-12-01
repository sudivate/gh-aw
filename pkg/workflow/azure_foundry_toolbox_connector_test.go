//go:build !integration

package workflow

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/github/gh-aw/pkg/connectors"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const toolboxQuery = "GitHub Agentic Workflows release notes"
const toolboxEndpoint = "https://contoso-foundry.services.ai.azure.com/api/projects/engineering/toolboxes/research/versions/1/mcp?api-version=v1"

func toolboxPlan(t *testing.T) *connectors.Plan {
	t.Helper()
	compiler, path := prepareConnectorScenario(t, azureFoundryToolboxCompilerScenario, false, nil)
	data, err := compiler.ParseWorkflowFile(path)
	require.NoError(t, err)
	return data.Connectors.Resolved["azure-foundry-toolbox"].Agent
}

func TestAzureFoundryToolboxDocumentationConsumer(t *testing.T) {
	source, err := os.ReadFile("../../.github/workflows/connectors/azure-foundry-toolbox.md")
	require.NoError(t, err)
	var documentation struct {
		ID       string `xml:"id,attr"`
		Consumer struct {
			Frontmatter string `xml:"frontmatter"`
			Body        string `xml:"body"`
		} `xml:"consumer"`
	}
	require.NoError(t, xml.Unmarshal([]byte(commentedConnectorDocumentation(t, string(source))), &documentation))
	require.Equal(t, "azure-foundry-toolbox", documentation.ID)
	golden, err := os.ReadFile("../cli/workflows/azure-foundry-toolbox-golden.md")
	require.NoError(t, err)
	embedded := "---\n" + strings.TrimSpace(documentation.Consumer.Frontmatter) + "\n---\n\n" + strings.TrimSpace(documentation.Consumer.Body) + "\n"
	require.Equal(t, string(golden), embedded)
}

func TestAzureFoundryToolboxInvalidCallsBeforeCredentials(t *testing.T) {
	plan := toolboxPlan(t)
	runtime := connectors.Runtime{
		Phase: "agent", AllowedOrigins: plan.Origins(),
		ResolveSecret: func(context.Context, string, string) (string, error) {
			t.Fatal("invalid arguments must not resolve credentials")
			return "", errors.New("forbidden")
		},
		Client: &http.Client{Transport: connectorSmokeTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid arguments must not make HTTP requests")
			return nil, errors.New("forbidden")
		})},
	}
	for _, args := range []map[string]any{
		{}, {"search_query": ""}, {"search_query": "An unapproved query"}, {"search_query": []any{toolboxQuery}},
		{"search_query": toolboxQuery, "count": 10}, {"query": toolboxQuery},
	} {
		_, err := plan.CallMCP(t.Context(), runtime, "toolbox", "web_search", args)
		require.Error(t, err)
	}
	for _, tool := range []string{"*", "file_search", "toolbox___web_search", "azure_ai_search"} {
		_, err := plan.CallMCP(t.Context(), runtime, "toolbox", tool, map[string]any{"search_query": toolboxQuery})
		require.Error(t, err)
	}
}

func TestAzureFoundryToolboxHostedMCP(t *testing.T) {
	plan := toolboxPlan(t)
	for _, test := range []struct {
		name   string
		size   int
		status int
		ok     bool
	}{{"grounding", 100, 200, true}, {"oversize", 262145, 200, false}, {"authorization-denial", 0, 403, false}} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := mcp.NewServer(&mcp.Implementation{Name: "toolbox-offline", Version: "1"}, nil)
			upstream.AddTool(&mcp.Tool{Name: "web_search", InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"search_query": map[string]any{"type": "string"}}, "required": []string{"search_query"},
			}}, func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls.Add(1)
				var args map[string]any
				if err := json.Unmarshal(request.Params.Arguments, &args); err != nil {
					return nil, err
				}
				assert.Equal(t, map[string]any{"search_query": toolboxQuery}, args)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", test.size)}}}, nil
			})
			handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/projects/engineering/toolboxes/research/versions/1/mcp", r.URL.Path)
				assert.Equal(t, "api-version=v1", r.URL.RawQuery)
				assert.Equal(t, "Bearer fixture-toolbox-token", r.Header.Get("Authorization"))
				if test.status != 200 {
					w.WriteHeader(test.status)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			destination, err := url.Parse(server.URL)
			require.NoError(t, err)
			client := server.Client()
			transport := client.Transport
			client.Transport = connectorSmokeTransport(func(request *http.Request) (*http.Response, error) {
				assert.Equal(t, toolboxEndpoint, request.URL.String())
				local := request.Clone(request.Context())
				local.URL.Scheme, local.URL.Host, local.Host = destination.Scheme, destination.Host, destination.Host
				return transport.RoundTrip(local)
			})
			runtime := connectors.Runtime{
				Phase: "agent", AllowedOrigins: plan.Origins(), Client: client,
				ResolveSecret: func(_ context.Context, phase, name string) (string, error) {
					assert.Equal(t, "agent", phase)
					assert.Equal(t, "FOUNDRY_TOOLBOX_ACCESS_TOKEN", name)
					return "fixture-toolbox-token", nil
				},
			}
			result, err := plan.CallMCP(t.Context(), runtime, "toolbox", "web_search", map[string]any{"search_query": toolboxQuery})
			if test.ok {
				require.NoError(t, err)
				require.Len(t, result.Content, 1)
			} else {
				require.Error(t, err)
			}
			if test.status == 403 {
				require.Zero(t, calls.Load())
			} else {
				require.EqualValues(t, 1, calls.Load())
			}
		})
	}
}

func TestAzureFoundryToolboxFederatedSelection(t *testing.T) {
	compiler, path := prepareConnectorScenario(t, azureFoundryToolboxCompilerScenario, false, func(consumer, _ map[string]any) {
		consumer["tools"].(map[string]any)["azure-foundry-toolbox"] = map[string]any{"toolbox-federated": []any{"web_search"}}
	})
	data, err := compiler.ParseWorkflowFile(path)
	require.NoError(t, err)
	config := data.Connectors.Resolved["azure-foundry-toolbox"]
	require.Equal(t, []string{"toolbox-federated__web_search"}, config.Agent.ToolNames())
	require.NotContains(t, config.Agent.Secrets(), "FOUNDRY_TOOLBOX_ACCESS_TOKEN", "federation must not provision the stored-token reader")
	env, err := connectorEnv(config.Agent, config)
	require.NoError(t, err)
	require.Contains(t, env, connectorAzureSocketPrefix+connectorAppSecret(config.Alias, "federated-reader"))
	output, err := compiler.CompileToYAML(data, path)
	require.NoError(t, err)
	require.Contains(t, output, "id-token: write")
	require.Contains(t, output, "https://ai.azure.com/.default")
	require.NotContains(t, output, "FOUNDRY_TOOLBOX_ACCESS_TOKEN")
}
