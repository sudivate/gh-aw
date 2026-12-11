package workflow

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type otlpAzureCloudConfig struct {
	domain    string
	authority string
}

var otlpAzureClouds = map[string]otlpAzureCloudConfig{
	"public":       {domain: "monitor.azure.com", authority: "login.microsoftonline.com"},
	"usgovernment": {domain: "monitor.azure.us", authority: "login.microsoftonline.us"},
	"china":        {domain: "monitor.azure.cn", authority: "login.chinacloudapi.cn"},
}

// Azure workload identity target presets. Each preset pins both the ingestion host
// (validated here) and the Entra token scope (applied by
// exchange_otlp_azure_workload_identity.cjs); a scope is never configurable on its own.
const (
	otlpAzureTargetMonitor  = "azure-monitor"
	otlpAzureTargetAgent365 = "agent365"
	// otlpAgent365Host is the Microsoft Agent 365 observability ingestion host, used with
	// the S2S traces route and the 9b975845-388f-4429-889e-eab1ef63949c/.default scope, per
	// https://learn.microsoft.com/microsoft-agent-365/developer/direct-open-telemetry-integration
	// Agent 365 is available only in the public cloud.
	otlpAgent365Host        = "agent365.svc.cloud.microsoft"
	otlpAgent365ExampleURL  = "https://" + otlpAgent365Host + "/observabilityService/tenants/<tenant-id>/otlp/agents/<client-id>/traces?api-version=1"
	otlpAgent365TargetField = "observability.otlp.workload-identity.azure-target"
)

var otlpAgent365TracesPath = regexp.MustCompile(`^/observabilityService/tenants/([^/]+)/otlp/agents/([^/]+)/traces$`)

func otlpAzureTargetIsAgent365(identity *OTLPWorkloadIdentityConfig) bool {
	return strings.EqualFold(strings.TrimSpace(identity.AzureTarget), otlpAzureTargetAgent365)
}

func otlpAzureCloud(identity *OTLPWorkloadIdentityConfig) string {
	cloud := strings.TrimSpace(identity.AzureCloud)
	if cloud == "" {
		return "public"
	}
	return strings.ToLower(cloud)
}

func otlpDeferred(value string) bool {
	return strings.Contains(value, "${{")
}

var (
	otlpAzureAuthority    = regexp.MustCompile(`(?i)^[a-z0-9.-]+(?::443)?$`)
	otlpLoopbackAuthority = regexp.MustCompile(`(?i)^(localhost|127\.0\.0\.1|\[::1\])(?::[0-9]+)?$`)
	otlpDNSLabel          = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	otlpAzureUUID         = regexp.MustCompile(`(?i)^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)
	otlpSafeHostname      = regexp.MustCompile(`^[a-zA-Z0-9.:-]{1,253}$`)
)

func otlpSecureURL(raw string, azureDomain string) bool {
	if azureDomain == "" {
		raw = strings.TrimSpace(raw)
	}
	if azureDomain != "" && (len(raw) > 8192 || strings.ContainsAny(raw, "\\#") || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || r < 0x20 || r == 0x7f })) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return false
	}
	host := u.Hostname()
	loopback := strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
	if azureDomain != "" {
		if !strings.HasPrefix(strings.ToLower(raw), "http://") && !strings.HasPrefix(strings.ToLower(raw), "https://") {
			return false
		}
		authority := strings.SplitN(strings.SplitN(raw, "://", 2)[1], "/", 2)[0]
		authority = strings.SplitN(authority, "?", 2)[0]
		if strings.Contains(authority, "@") {
			return false
		}
		if loopback && otlpLoopbackAuthority.MatchString(authority) {
			if port := u.Port(); port != "" {
				n, err := strconv.ParseUint(port, 10, 16)
				if err != nil || n > 65535 {
					return false
				}
			}
			return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
		}
		if !strings.EqualFold(u.Scheme, "https") || !otlpAzureAuthority.MatchString(authority) {
			return false
		}
		lowerHost := strings.ToLower(host)
		prefix, found := strings.CutSuffix(lowerHost, ".ingest."+azureDomain)
		if !found || prefix == "" {
			return false
		}
		for label := range strings.SplitSeq(prefix, ".") {
			if !otlpDNSLabel.MatchString(label) {
				return false
			}
		}
		return true
	}
	if strings.EqualFold(u.Scheme, "http") {
		return loopback
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	return true
}

// otlpAgent365URL reports whether raw is a loopback collector or the Agent 365 S2S
// traces route on the pinned host. Static tenant and client IDs must match the route
// because the service requires them to match the token; expressions are checked at runtime.
func otlpAgent365URL(raw, tenantID, clientID string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if host := u.Hostname(); strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1" {
		return otlpSecureURL(raw, otlpAgent365Host)
	}
	if len(raw) > 8192 || strings.ContainsAny(raw, "\\#@") || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || r < 0x20 || r == 0x7f }) {
		return false
	}
	rest, ok := strings.CutPrefix(strings.ToLower(raw), "https://")
	if !ok || u.Opaque != "" {
		return false
	}
	authority, _, _ := strings.Cut(rest, "/")
	authority, _, _ = strings.Cut(authority, "?")
	if authority != otlpAgent365Host && authority != otlpAgent365Host+":443" {
		return false
	}
	match := otlpAgent365TracesPath.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return false
	}
	for i, want := range []string{tenantID, clientID} {
		want = strings.TrimSpace(want)
		if !otlpAzureUUID.MatchString(match[i+1]) || (!otlpDeferred(want) && !strings.EqualFold(match[i+1], want)) {
			return false
		}
	}
	return true
}

func otlpEndpointField(data *WorkflowData, index int, metrics bool) string {
	obs, _ := data.RawFrontmatter["observability"].(map[string]any)
	otlp, _ := obs["otlp"].(map[string]any)
	switch otlp["endpoint"].(type) {
	case string:
		if metrics {
			return "observability.otlp.metrics-endpoint"
		}
		return "observability.otlp.endpoint"
	case map[string]any:
		if metrics {
			return "observability.otlp.endpoint.metrics-url"
		}
		return "observability.otlp.endpoint.url"
	default:
		if metrics {
			return fmt.Sprintf("observability.otlp.endpoint[%d].metrics-url", index)
		}
		return fmt.Sprintf("observability.otlp.endpoint[%d].url", index)
	}
}

func otlpSafeEndpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !otlpSafeHostname.MatchString(u.Hostname()) {
		return "unavailable"
	}
	return u.Hostname()
}

func validateOTLPMetricsURLs(data *WorkflowData) error {
	entries := collectAllOTLPEndpoints(data.RawFrontmatter)
	for i, entry := range entries {
		if entry.MetricsURL != "" && !otlpDeferred(entry.MetricsURL) && !otlpSecureURL(entry.MetricsURL, "") {
			return fmt.Errorf("%s (host: %s) must use HTTPS or HTTP on loopback; example: https://collector.example.com/v1/metrics", otlpEndpointField(data, i, true), otlpSafeEndpointHost(entry.MetricsURL))
		}
	}
	return nil
}

func validateOTLPAzureWorkloadIdentity(data *WorkflowData, identity *OTLPWorkloadIdentityConfig) error {
	if strings.TrimSpace(identity.AzureTenantID) == "" || strings.TrimSpace(identity.AzureClientID) == "" {
		return errors.New("observability.otlp.workload-identity with provider azure requires azure-tenant-id and azure-client-id")
	}
	for _, field := range []struct{ name, value string }{{"azure-tenant-id", identity.AzureTenantID}, {"azure-client-id", identity.AzureClientID}} {
		value := strings.TrimSpace(field.value)
		if !otlpDeferred(value) && !otlpAzureUUID.MatchString(value) {
			return fmt.Errorf("observability.otlp.workload-identity.%s must be a UUID or a GitHub Actions expression; example: %s: ${{ vars.AZURE_%s }}", field.name, field.name, strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(field.name, "azure-"), "-", "_")))
		}
	}
	cloudName := otlpAzureCloud(identity)
	if target := strings.ToLower(strings.TrimSpace(identity.AzureTarget)); target != "" && target != otlpAzureTargetMonitor && target != otlpAzureTargetAgent365 {
		return errors.New(otlpAgent365TargetField + " must be azure-monitor or agent365")
	}
	if agentID := strings.TrimSpace(identity.AzureAgentID); agentID != "" {
		if !otlpAzureTargetIsAgent365(identity) {
			return errors.New("observability.otlp.workload-identity.azure-agent-id requires azure-target: agent365")
		}
		if !otlpDeferred(agentID) && !otlpAzureUUID.MatchString(agentID) {
			return errors.New("observability.otlp.workload-identity.azure-agent-id must be a UUID or a GitHub Actions expression; example: azure-agent-id: ${{ vars.AZURE_AGENT_ID }}")
		}
		if strings.EqualFold(agentID, strings.TrimSpace(identity.AzureClientID)) {
			return errors.New("observability.otlp.workload-identity.azure-agent-id must differ from azure-client-id, which is the agent identity blueprint")
		}
	}
	if userID := strings.TrimSpace(identity.AzureUserID); userID != "" {
		if !otlpAzureTargetIsAgent365(identity) {
			return errors.New("observability.otlp.workload-identity.azure-user-id requires azure-target: agent365")
		}
		if !otlpDeferred(userID) && !otlpAzureUUID.MatchString(userID) {
			return errors.New("observability.otlp.workload-identity.azure-user-id must be a Microsoft Entra user object ID (UUID) or a GitHub Actions expression; example: azure-user-id: ${{ vars.AGENT365_USER_ID }}")
		}
	}
	if identity.AzureOutputMessages && !otlpAzureTargetIsAgent365(identity) {
		return errors.New("observability.otlp.workload-identity.azure-output-messages requires azure-target: agent365")
	}
	if otlpAzureTargetIsAgent365(identity) {
		return validateOTLPAgent365Endpoints(data, identity, cloudName)
	}
	cloud, known := otlpAzureClouds[cloudName]
	if !known && !otlpDeferred(cloudName) {
		return errors.New("observability.otlp.workload-identity.azure-cloud must be public, usgovernment, or china")
	}
	for i, entry := range collectAllOTLPEndpoints(data.RawFrontmatter) {
		for _, item := range []struct {
			raw     string
			metrics bool
		}{{entry.URL, false}, {entry.MetricsURL, true}} {
			if item.raw != "" && !otlpDeferred(item.raw) && known && !otlpSecureURL(item.raw, cloud.domain) {
				return fmt.Errorf("%s (host: %s) must use HTTPS with a valid hostname ending in .ingest.%s and no port other than 443, or HTTP/HTTPS on loopback; example: https://dce.ingest.%s", otlpEndpointField(data, i, item.metrics), otlpSafeEndpointHost(item.raw), cloud.domain, cloud.domain)
			}
		}
	}
	return nil
}

func validateOTLPAgent365Endpoints(data *WorkflowData, identity *OTLPWorkloadIdentityConfig, cloudName string) error {
	if cloudName != "public" {
		return errors.New(otlpAgent365TargetField + " agent365 requires azure-cloud to be omitted or public; Agent 365 is available only in the public cloud")
	}
	agentID := identity.AzureClientID
	if strings.TrimSpace(identity.AzureAgentID) != "" {
		agentID = identity.AzureAgentID
	}
	for i, entry := range collectAllOTLPEndpoints(data.RawFrontmatter) {
		if entry.MetricsURL != "" {
			return fmt.Errorf("%s is not supported with %s agent365; Agent 365 ingests traces only", otlpEndpointField(data, i, true), otlpAgent365TargetField)
		}
		if entry.URL != "" && !otlpDeferred(entry.URL) && !otlpAgent365URL(entry.URL, identity.AzureTenantID, agentID) {
			return fmt.Errorf("%s (host: %s) must be the Agent 365 traces route for the configured azure-tenant-id and agent (azure-agent-id, or azure-client-id when it is unset), or HTTP/HTTPS on loopback; example: %s", otlpEndpointField(data, i, false), otlpSafeEndpointHost(entry.URL), otlpAgent365ExampleURL)
		}
	}
	return nil
}

// buildOTLPAgent365EnvLines returns workflow env: lines for Agent 365 span shaping.
// With Entra Agent ID, azure-client-id is the agent identity blueprint.
func buildOTLPAgent365EnvLines(workflowData *WorkflowData, existingEnv string) string {
	identity := getOTLPWorkloadIdentity(workflowData.ParsedFrontmatter, workflowData.RawFrontmatter)
	if identity == nil || !otlpAzureTargetIsAgent365(identity) {
		return ""
	}
	var lines string
	if strings.TrimSpace(identity.AzureAgentID) != "" && !workflowEnvHasKey(existingEnv, "GH_AW_OTLP_AGENT365_BLUEPRINT_ID") {
		lines += "\n" + strings.TrimSuffix(formatYAMLEnv("  ", "GH_AW_OTLP_AGENT365_BLUEPRINT_ID", strings.TrimSpace(identity.AzureClientID)), "\n")
	}
	if userID := strings.TrimSpace(identity.AzureUserID); userID != "" && !workflowEnvHasKey(existingEnv, "GH_AW_OTLP_AGENT365_USER_ID") {
		lines += "\n" + strings.TrimSuffix(formatYAMLEnv("  ", "GH_AW_OTLP_AGENT365_USER_ID", userID), "\n")
	}
	if identity.AzureOutputMessages && !workflowEnvHasKey(existingEnv, "GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES") {
		lines += "\n" + strings.TrimSuffix(formatYAMLEnv("  ", "GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES", "true"), "\n")
	}
	return lines
}
