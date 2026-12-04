package workflow

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExchangeOTLPWorkloadIdentityScriptInSync verifies that the compiler-embedded
// copy of exchange_otlp_workload_identity.cjs matches the source of truth under
// actions/setup/js, which is the file covered by the vitest suite.
func TestExchangeOTLPWorkloadIdentityScriptInSync(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "could not determine source file path")
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	sourcePath := filepath.Join(repoRoot, "actions", "setup", "js", "exchange_otlp_workload_identity.cjs")

	sourceBytes, err := os.ReadFile(sourcePath)
	require.NoError(t, err, "failed to read %s", sourcePath)

	assert.Equal(t, string(sourceBytes), exchangeOTLPWorkloadIdentityScript,
		"pkg/workflow/js/exchange_otlp_workload_identity.cjs and actions/setup/js/exchange_otlp_workload_identity.cjs must be identical; update both files together")
}

func TestGetExchangeOTLPWorkloadIdentityScript(t *testing.T) {
	script := getExchangeOTLPWorkloadIdentityScript()
	assert.Contains(t, script, "https://sts.googleapis.com/v1/token")
	assert.Contains(t, script, "GH_AW_OTLP_WIF_SERVICE_ACCOUNT")
	assert.Contains(t, script, "await main();")
}

// TestExchangeOTLPAzureWorkloadIdentityScriptsInSync verifies the compiler-embedded
// Azure exchange and shared Entra helper match their sources under actions/setup/js.
func TestExchangeOTLPAzureWorkloadIdentityScriptsInSync(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "could not determine source file path")
	jsDir := filepath.Join(filepath.Dir(thisFile), "..", "..", "actions", "setup", "js")
	for name, embedded := range map[string]string{
		"azure_entra_token.cjs":                     azureEntraTokenHelperScript,
		"exchange_otlp_azure_workload_identity.cjs": exchangeOTLPAzureWorkloadIdentityScript,
	} {
		sourceBytes, err := os.ReadFile(filepath.Join(jsDir, name))
		require.NoError(t, err, "failed to read %s", name)
		assert.Equal(t, string(sourceBytes), embedded, "pkg/workflow/js/%s and actions/setup/js/%s must be identical; update both files together", name, name)
	}
}

func TestGetExchangeOTLPAzureWorkloadIdentityScript(t *testing.T) {
	script := getExchangeOTLPAzureWorkloadIdentityScript()
	helperIndex := strings.Index(script, "function buildAzureEntraTokenRequest")
	publishIndex := strings.Index(script, "globalThis.__ghAwAzureEntraToken = {")
	mainIndex := strings.Index(script, "async function main()")
	require.GreaterOrEqual(t, helperIndex, 0)
	assert.Less(t, helperIndex, publishIndex, "helper must be defined before it is published")
	assert.Less(t, publishIndex, mainIndex, "helper must be published before the exchange script")
	assert.Contains(t, script, "GH_AW_OTLP_AZURE_TENANT_ID")
	assert.True(t, strings.HasSuffix(script, "\nawait main();"))
}
