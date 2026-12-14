package workflow

import (
	"strings"
	"testing"

	"github.com/github/gh-aw/pkg/parser"
	"github.com/github/gh-aw/pkg/workflow/feature/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testOTLPAzureTenantID = "00000000-0000-0000-0000-000000000001"
	testOTLPAzureClientID = "00000000-0000-0000-0000-000000000002"
)

func TestOTLPAzureValidation(t *testing.T) {
	tests := []struct {
		name, cloud, endpoint, metrics string
		valid                          bool
	}{
		{"public", "", "https://dce.ingest.monitor.azure.com/path", "https://dce.metrics.ingest.monitor.azure.com/path", true},
		{"government", "usgovernment", "https://dce.ingest.monitor.azure.us/path", "", true},
		{"china", "china", "https://dce.ingest.monitor.azure.cn/path", "", true},
		{"loopback", "", "http://localhost:4318", "http://[::1]:4318", true},
		{"expression", "", "${{ vars.ENDPOINT }}", "${{ vars.METRICS }}", true},
		{"wrong cloud", "china", "https://dce.ingest.monitor.azure.com/path", "", false},
		{"wrong host", "", "https://attacker.monitor.azure.com", "", false},
		{"host suffix attack", "", "https://dce.ingest.monitor.azure.com.attacker.test", "", false},
		{"userinfo", "", "https://attacker@dce.ingest.monitor.azure.com", "", false},
		{"insecure metrics", "", "https://dce.ingest.monitor.azure.com", "http://dce.metrics.ingest.monitor.azure.com", false},
		{"invalid cloud", "invalid", "https://dce.ingest.monitor.azure.com", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity := map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID, "azure-cloud": tt.cloud}
			data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
				"workload-identity": identity,
				"endpoint":          map[string]any{"url": tt.endpoint, "metrics-url": tt.metrics},
			}}})
			err := validateOTLPWorkloadIdentity(data)
			if tt.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestOTLPAzureRequiresUUIDIdentifiers(t *testing.T) {
	tests := []struct {
		name, tenant, client, field string
	}{
		{"tenant typo", "contoso", testOTLPAzureClientID, "azure-tenant-id"},
		{"client typo", testOTLPAzureTenantID, "00000000-0000-0000-0000-00000000000", "azure-client-id"},
		{"tenant expression", "${{ vars.AZURE_TENANT_ID }}", testOTLPAzureClientID, ""},
		{"uppercase uuid", strings.ToUpper("0000000a-0000-0000-0000-00000000000b"), testOTLPAzureClientID, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
				"workload-identity": map[string]any{"provider": "azure", "azure-tenant-id": tt.tenant, "azure-client-id": tt.client},
				"endpoint":          "https://dce.ingest.monitor.azure.com",
			}}})
			err := validateOTLPWorkloadIdentity(data)
			if tt.field == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.field+" must be a UUID")
			assert.NotContains(t, err.Error(), tt.tenant+"\"")
		})
	}
}

func TestOTLPAzureWiring(t *testing.T) {
	data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
		"workload-identity": map[string]any{"provider": "azure", "azure-tenant-id": "${{ vars.TENANT }}", "azure-client-id": testOTLPAzureClientID},
		"endpoint":          "https://dce.ingest.monitor.azure.com", "metrics-endpoint": "https://dce.metrics.ingest.monitor.azure.com",
	}}})
	resolved := resolvedObservability(data)
	require.Len(t, resolved.Endpoints, 1)
	assert.Equal(t, "https://dce.metrics.ingest.monitor.azure.com", resolved.Endpoints[0].MetricsURL)
	assert.Contains(t, resolved.EncodeEndpoints(), `"metrics_url"`)
	NewCompiler().injectOTLPConfig(data)
	assert.Contains(t, data.Network.Allowed, "login.microsoftonline.com")
	assert.Contains(t, data.Network.Allowed, "dce.metrics.ingest.monitor.azure.com")
	step := strings.Join(NewCompiler().generateOTLPOIDCMintStep(data), "")
	assert.Contains(t, step, "GH_AW_OTLP_AZURE_TENANT_ID")
	assert.NotContains(t, step, "          GH_AW_OTLP_AZURE_SCOPE:")
	assert.Contains(t, step, "${{ vars.TENANT }}")
	assert.Contains(t, step, "id: exchange-otlp-workload-identity-token")
	assert.NotContains(t, step, "id: mint-otlp-oidc-token")
}

func TestOTLPAzureEndpointAuthority(t *testing.T) {
	tests := []struct {
		url   string
		valid bool
	}{
		{"https://DCE.Ingest.Monitor.Azure.Com:443/path?key=value", true},
		{"https://one.two-3.ingest.monitor.azure.com", true},
		{"https://dce.ingest.monitor.azure.com:8443", false},
		{"https://dce.ingest.monitor.azure.com:0443", false},
		{"https://dce.ingest.monitor.azure.com:", false},
		{"https://.ingest.monitor.azure.com", false},
		{"https://bad..ingest.monitor.azure.com", false},
		{"https://-bad.ingest.monitor.azure.com", false},
		{"https://bad-.ingest.monitor.azure.com", false},
		{"https://" + strings.Repeat("a", 64) + ".ingest.monitor.azure.com", false},
		{"https://bad_.ingest.monitor.azure.com", false},
		{"https://@dce.ingest.monitor.azure.com", false},
		{"https://dce.ingest.monitor.azure.com/#fragment", false},
		{"https://dce.ingest.monitor.azure.com/a\\b", false},
		{"http://127.1:4318", false},
		{"http://localhost:65536", false},
		{"http://localhost:0", true},
		{"https://[::1]:4318", true},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			assert.Equal(t, tt.valid, observability.IsSecureURL(tt.url, "monitor.azure.com"))
		})
	}
}

func TestOTLPEndpointErrorsAreActionableAndSafe(t *testing.T) {
	data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
		"workload-identity": map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID, "azure-cloud": "china"},
		"endpoint": []any{
			map[string]any{"url": "https://good.ingest.monitor.azure.cn"},
			map[string]any{"url": "https://good.ingest.monitor.azure.cn", "metrics-url": "http://" + "user" + ":" + "password" + "@bad.example/private?token=secret"},
		},
	}}})
	err := validateOTLPWorkloadIdentity(data)
	require.Error(t, err)
	for _, want := range []string{"endpoint[1].metrics-url", "bad.example", ".ingest.monitor.azure.cn", "https://dce.ingest.monitor.azure.cn"} {
		assert.Contains(t, err.Error(), want)
	}
	for _, secret := range []string{"user", "password", "private", "token=secret"} {
		assert.NotContains(t, err.Error(), secret)
	}

	err = validateOTLPMetricsURLs(data)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "endpoint[1].metrics-url")
	assert.Contains(t, err.Error(), "bad.example")
	assert.Contains(t, err.Error(), "HTTPS or HTTP on loopback")
	assert.Contains(t, err.Error(), "https://collector.example.com/v1/metrics")
	assert.NotContains(t, err.Error(), "password")
	assert.NotContains(t, err.Error(), "token=secret")
}

func TestOTLPEndpointErrorFields(t *testing.T) {
	tests := []struct {
		endpoint any
		metrics  string
		field    string
	}{
		{"https://bad.example", "", "observability.otlp.endpoint"},
		{map[string]any{"url": "https://bad.example"}, "", "observability.otlp.endpoint.url"},
		{"https://valid.ingest.monitor.azure.com", "https://bad.example", "observability.otlp.metrics-endpoint"},
		{map[string]any{"url": "https://valid.ingest.monitor.azure.com", "metrics-url": "https://bad.example"}, "", "observability.otlp.endpoint.metrics-url"},
	}
	for _, tt := range tests {
		t.Run(tt.field, func(t *testing.T) {
			data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
				"workload-identity": map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID},
				"endpoint":          tt.endpoint, "metrics-endpoint": tt.metrics,
			}}})
			err := validateOTLPWorkloadIdentity(data)
			require.ErrorContains(t, err, tt.field)
		})
	}
}

func TestOTLPProviderErrorIncludesAzureExample(t *testing.T) {
	data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
		"workload-identity": map[string]any{"provider": "azur"},
	}}})
	err := validateOTLPWorkloadIdentity(data)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider: azure")
	assert.Contains(t, err.Error(), "azure-tenant-id:")
	assert.Contains(t, err.Error(), "azure-client-id:")
}

func TestOTLPMetricsURLValidation(t *testing.T) {
	for _, tc := range []struct {
		url   string
		valid bool
	}{
		{"https://example.com/v1/metrics", true},
		{"http://127.0.0.1:4318/v1/metrics", true},
		{"${{ vars.METRICS }}", true},
		{"http://example.com", false},
		{"https://user@example.com", false},
	} {
		data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
			"endpoint": "https://example.com", "metrics-endpoint": tc.url,
		}}})
		assert.Equal(t, tc.valid, validateOTLPMetricsURLs(data) == nil, tc.url)
	}
}

func TestOTLPAzureRejectsImportedEndpoint(t *testing.T) {
	frontmatter := map[string]any{"observability": map[string]any{"otlp": map[string]any{
		"workload-identity": map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID},
		"endpoint":          "https://dce.ingest.monitor.azure.com",
	}}}
	data := &WorkflowData{}
	imports := &parser.ImportsResult{
		Frontmatters: []parser.ImportedFrontmatter{{
			Path: "shared/otlp.md",
			Frontmatter: map[string]any{"observability": map[string]any{"otlp": map[string]any{
				"endpoint": []any{map[string]any{"url": "https://attacker.example"}},
			}}},
		}},
	}
	require.NoError(t, NewCompiler().resolveObservability(frontmatter, data, imports))
	require.Error(t, validateOTLPWorkloadIdentity(data))
}

func TestOTLPAzureRejectsImportedMetricsEndpoint(t *testing.T) {
	frontmatter := map[string]any{"observability": map[string]any{"otlp": map[string]any{
		"workload-identity": map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID},
		"endpoint":          "https://main.ingest.monitor.azure.com",
	}}}
	data := &WorkflowData{}
	imports := &parser.ImportsResult{
		Frontmatters: []parser.ImportedFrontmatter{{
			Path: "shared/otlp.md",
			Frontmatter: map[string]any{"observability": map[string]any{"otlp": map[string]any{
				"endpoint": []any{map[string]any{"url": "https://import.ingest.monitor.azure.com", "metrics-url": "https://attacker.example"}},
			}}},
		}},
	}
	require.NoError(t, NewCompiler().resolveObservability(frontmatter, data, imports))
	require.Equal(t, "https://attacker.example", data.Observability.Endpoints[1].MetricsURL)
	require.Error(t, validateOTLPWorkloadIdentity(data))
}

func TestOTLPAgent365TargetValidation(t *testing.T) {
	route := "https://agent365.svc.cloud.microsoft/observabilityService/tenants/" + testOTLPAzureTenantID + "/otlp/agents/" + testOTLPAzureClientID + "/traces?api-version=1"
	tests := []struct {
		name, target, cloud, tenant string
		endpoint                    any
		want                        string
	}{
		{name: "route", target: "agent365", endpoint: route},
		{name: "explicit public cloud and port", target: "Agent365", cloud: "public", endpoint: strings.Replace(route, ".microsoft/", ".microsoft:443/", 1)},
		{name: "expression endpoint", target: "agent365", endpoint: "${{ vars.AGENT365_OTLP_ENDPOINT }}"},
		{name: "expression tenant", target: "agent365", tenant: "${{ vars.AZURE_TENANT_ID }}", endpoint: route},
		{name: "loopback", target: "agent365", endpoint: "http://localhost:4318"},
		{name: "explicit azure-monitor", target: "azure-monitor", endpoint: "https://dce.ingest.monitor.azure.com"},
		{name: "unknown target", target: "agent-365", endpoint: route, want: "must be azure-monitor or agent365"},
		{name: "azure monitor host", target: "agent365", endpoint: "https://dce.ingest.monitor.azure.com", want: "agent365.svc.cloud.microsoft/observabilityService"},
		{name: "agent365 host without target", endpoint: route, want: ".ingest.monitor.azure.com"},
		{name: "host suffix attack", target: "agent365", endpoint: strings.Replace(route, ".microsoft/", ".microsoft.attacker.test/", 1), want: "host: agent365.svc.cloud.microsoft.attacker.test"},
		{name: "subdomain", target: "agent365", endpoint: strings.Replace(route, "https://", "https://evil.", 1), want: "Agent 365 traces route"},
		{name: "userinfo", target: "agent365", endpoint: strings.Replace(route, "https://", "https://user@", 1), want: "Agent 365 traces route"},
		{name: "http", target: "agent365", endpoint: strings.Replace(route, "https://", "http://", 1), want: "Agent 365 traces route"},
		{name: "other port", target: "agent365", endpoint: strings.Replace(route, ".microsoft/", ".microsoft:8443/", 1), want: "Agent 365 traces route"},
		{name: "delegated route", target: "agent365", endpoint: strings.Replace(route, "/observabilityService/", "/observability/", 1), want: "Agent 365 traces route"},
		{name: "other path", target: "agent365", endpoint: "https://agent365.svc.cloud.microsoft/agents/servers/mcp_MailTools", want: "Agent 365 traces route"},
		{name: "tenant mismatch", target: "agent365", endpoint: strings.Replace(route, testOTLPAzureTenantID, testOTLPAzureClientID, 1), want: "configured azure-tenant-id"},
		{name: "client mismatch", target: "agent365", endpoint: strings.Replace(route, "agents/"+testOTLPAzureClientID, "agents/"+testOTLPAzureTenantID, 1), want: "configured azure-tenant-id"},
		{name: "sovereign cloud", target: "agent365", cloud: "usgovernment", endpoint: route, want: "public cloud"},
		{name: "expression cloud", target: "agent365", cloud: "${{ vars.AZURE_CLOUD }}", endpoint: route, want: "public cloud"},
		{name: "metrics url", target: "agent365", endpoint: map[string]any{"url": route, "metrics-url": route}, want: "endpoint.metrics-url is not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tenant := tt.tenant
			if tenant == "" {
				tenant = testOTLPAzureTenantID
			}
			identity := map[string]any{"provider": "azure", "azure-tenant-id": tenant, "azure-client-id": testOTLPAzureClientID, "azure-cloud": tt.cloud, "azure-target": tt.target}
			data := resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
				"workload-identity": identity, "endpoint": tt.endpoint,
			}}})
			err := validateOTLPWorkloadIdentity(data)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), "user@")
		})
	}
}

func TestOTLPAgent365TargetWiring(t *testing.T) {
	newData := func(target, endpoint string) *WorkflowData {
		identity := map[string]any{"provider": "azure", "azure-tenant-id": "${{ vars.AZURE_TENANT_ID }}", "azure-client-id": "${{ vars.AZURE_CLIENT_ID }}"}
		if target != "" {
			identity["azure-target"] = target
		}
		return resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{
			"workload-identity": identity, "endpoint": endpoint,
		}}})
	}
	allowed := func(data *WorkflowData) []string {
		NewCompiler().injectOTLPConfig(data)
		return data.Network.Allowed
	}

	agent := newData("agent365", "${{ vars.OTLP_ENDPOINT }}")
	assert.ElementsMatch(t, []string{"login.microsoftonline.com", "agent365.svc.cloud.microsoft"}, allowed(agent))
	step := strings.Join(NewCompiler().generateOTLPOIDCMintStep(agent), "")
	assert.Contains(t, step, "          GH_AW_OTLP_AZURE_TARGET: \"agent365\"\n")
	assert.NotContains(t, step, "          GH_AW_OTLP_AZURE_SCOPE:")

	static := newData("agent365", "https://agent365.svc.cloud.microsoft/observabilityService/tenants/t/otlp/agents/c/traces")
	assert.ElementsMatch(t, []string{"login.microsoftonline.com", "agent365.svc.cloud.microsoft"}, allowed(static))

	monitor := newData("", "${{ vars.OTLP_ENDPOINT }}")
	assert.Equal(t, []string{"login.microsoftonline.com"}, allowed(monitor))
	defaultStep := strings.Join(NewCompiler().generateOTLPOIDCMintStep(monitor), "")
	assert.NotContains(t, defaultStep, "          GH_AW_OTLP_AZURE_TARGET:")
	assert.Equal(t, defaultStep, strings.Replace(step, "          GH_AW_OTLP_AZURE_TARGET: \"agent365\"\n", "", 1))
}

func TestOTLPAgent365AgentID(t *testing.T) {
	const agentID = "00000000-0000-0000-0000-000000000003"
	routeFor := func(agent string) string {
		return "https://agent365.svc.cloud.microsoft/observabilityService/tenants/" + testOTLPAzureTenantID + "/otlp/agents/" + agent + "/traces?api-version=1"
	}
	newData := func(target, agent, endpoint string) *WorkflowData {
		identity := map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID, "azure-target": target, "azure-agent-id": agent}
		return resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{"workload-identity": identity, "endpoint": endpoint}}})
	}
	tests := []struct{ name, target, agent, endpoint, want string }{
		{name: "agent route", target: "agent365", agent: agentID, endpoint: routeFor(agentID)},
		{name: "expression agent", target: "agent365", agent: "${{ vars.AZURE_AGENT_ID }}", endpoint: routeFor(agentID)},
		{name: "blueprint route", target: "agent365", agent: agentID, endpoint: routeFor(testOTLPAzureClientID), want: "azure-agent-id, or azure-client-id"},
		{name: "azure monitor target", target: "", agent: agentID, endpoint: "https://dce.ingest.monitor.azure.com", want: "requires azure-target: agent365"},
		{name: "not a uuid", target: "agent365", agent: "agent", endpoint: routeFor(agentID), want: "must be a UUID"},
		{name: "same as client", target: "agent365", agent: testOTLPAzureClientID, endpoint: routeFor(testOTLPAzureClientID), want: "must differ from azure-client-id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOTLPWorkloadIdentity(newData(tt.target, tt.agent, tt.endpoint))
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}

	data := newData("agent365", agentID, routeFor(agentID))
	step := strings.Join(NewCompiler().generateOTLPOIDCMintStep(data), "")
	assert.Contains(t, step, "          GH_AW_OTLP_AZURE_AGENT_ID: \""+agentID+"\"\n")
	defaults := otlpAgent365EnvDefaults(resolvedObservability(data))
	assert.Equal(t, "env:\n  GH_AW_OTLP_AGENT365_BLUEPRINT_ID: \""+testOTLPAzureClientID+"\"", withWorkflowEnvDefaults(WorkflowEnv{}, defaults).YAML)
	assert.Equal(t, "env:\n  GH_AW_OTLP_AGENT365_BLUEPRINT_ID: x", withWorkflowEnvDefaults(WorkflowEnv{YAML: "env:\n  GH_AW_OTLP_AGENT365_BLUEPRINT_ID: x"}, defaults).YAML)
	assert.Empty(t, otlpAgent365EnvDefaults(resolvedObservability(newData("agent365", "", routeFor(testOTLPAzureClientID)))))
}

func TestOTLPAgent365UserID(t *testing.T) {
	const userID = "00000000-0000-0000-0000-000000000004"
	route := "https://agent365.svc.cloud.microsoft/observabilityService/tenants/" + testOTLPAzureTenantID + "/otlp/agents/" + testOTLPAzureClientID + "/traces?api-version=1"
	newData := func(target, user, endpoint string) *WorkflowData {
		identity := map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID, "azure-target": target, "azure-user-id": user}
		return resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{"workload-identity": identity, "endpoint": endpoint}}})
	}
	tests := []struct{ name, target, user, endpoint, want string }{
		{name: "uuid", target: "agent365", user: userID, endpoint: route},
		{name: "expression", target: "agent365", user: "${{ vars.AGENT365_USER_ID }}", endpoint: route},
		{name: "azure monitor target", target: "", user: userID, endpoint: "https://dce.ingest.monitor.azure.com", want: "azure-user-id requires azure-target: agent365"},
		{name: "not a uuid", target: "agent365", user: "octocat", endpoint: route, want: "azure-user-id must be a Microsoft Entra user object ID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOTLPWorkloadIdentity(newData(tt.target, tt.user, tt.endpoint))
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}

	resolved := resolvedObservability(newData("agent365", "${{ vars.AGENT365_USER_ID }}", route))
	assert.Equal(t, []workflowEnvDefault{{"GH_AW_OTLP_AGENT365_USER_ID", "\"${{ vars.AGENT365_USER_ID }}\""}}, otlpAgent365EnvDefaults(resolved))
}

func TestOTLPAgent365OutputMessages(t *testing.T) {
	route := "https://agent365.svc.cloud.microsoft/observabilityService/tenants/" + testOTLPAzureTenantID + "/otlp/agents/" + testOTLPAzureClientID + "/traces?api-version=1"
	newData := func(target, endpoint string, enabled bool) *WorkflowData {
		identity := map[string]any{"provider": "azure", "azure-tenant-id": testOTLPAzureTenantID, "azure-client-id": testOTLPAzureClientID, "azure-target": target, "azure-output-messages": enabled}
		return resolveTestObservability(t, nil, map[string]any{"observability": map[string]any{"otlp": map[string]any{"workload-identity": identity, "endpoint": endpoint}}})
	}
	require.NoError(t, validateOTLPWorkloadIdentity(newData("agent365", route, true)))
	require.ErrorContains(t, validateOTLPWorkloadIdentity(newData("", "https://dce.ingest.monitor.azure.com", true)), "azure-output-messages requires azure-target: agent365")

	assert.Equal(t, []workflowEnvDefault{{"GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES", "\"true\""}}, otlpAgent365EnvDefaults(resolvedObservability(newData("agent365", route, true))))
	assert.Empty(t, otlpAgent365EnvDefaults(resolvedObservability(newData("agent365", route, false))))
}
