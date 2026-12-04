package workflow

import (
	_ "embed"
	"strings"
)

// exchangeOTLPWorkloadIdentityScript is the runtime implementation of the Google
// Workload Identity Federation token exchange. The source of truth lives in
// actions/setup/js/exchange_otlp_workload_identity.cjs (with vitest coverage);
// this copy is embedded because the exchange step runs before the setup step
// that copies the .cjs files onto the runner.
//
//go:embed js/exchange_otlp_workload_identity.cjs
var exchangeOTLPWorkloadIdentityScript string

// azureEntraTokenHelperScript and exchangeOTLPAzureWorkloadIdentityScript are the
// runtime implementation of the Azure (Microsoft Entra ID) workload identity
// exchange. Sources of truth live in actions/setup/js; azure_entra_token.cjs is
// shared with the connector credential broker.
//
//go:embed js/azure_entra_token.cjs
var azureEntraTokenHelperScript string

//go:embed js/exchange_otlp_azure_workload_identity.cjs
var exchangeOTLPAzureWorkloadIdentityScript string

// getExchangeOTLPWorkloadIdentityScript returns the inline script body for the
// workload identity exchange github-script step.
func getExchangeOTLPWorkloadIdentityScript() string {
	return strings.TrimSpace(exchangeOTLPWorkloadIdentityScript) + "\nawait main();"
}

// getExchangeOTLPAzureWorkloadIdentityScript returns the inline script body for the
// Azure workload identity exchange step. The shared Entra helper is inlined first
// and published on globalThis because inline github-script cannot require files
// that setup has not yet copied onto the runner.
func getExchangeOTLPAzureWorkloadIdentityScript() string {
	return strings.TrimSpace(azureEntraTokenHelperScript) +
		"\nglobalThis.__ghAwAzureEntraToken = { AZURE_ENTRA_DEFAULT_AUDIENCE, buildAzureEntraTokenRequest, parseAzureEntraTokenResponse };\n" +
		strings.TrimSpace(exchangeOTLPAzureWorkloadIdentityScript) + "\nawait main();"
}
