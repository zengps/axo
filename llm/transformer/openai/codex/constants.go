package codex

// DefaultModels returns a static list of Codex-capable model IDs.
//
// The ChatGPT Codex backend does not provide a stable public /models endpoint.
// CLIProxyAPI keeps a local registry; we mirror that approach to power AxonHub "Fetch Models".
func DefaultModels() []string {
	return []string{
		"gpt-5",
		"gpt-5-codex",
		"gpt-5-codex-mini",
		"gpt-5.1",
		"gpt-5.1-codex",
		"gpt-5.1-codex-mini",
		"gpt-5.1-codex-max",
		"gpt-5.2",
		"gpt-5.2-codex",
		"gpt-5.3-codex",
		"gpt-5.3-codex-spark",
		"gpt-5.4",
		"gpt-5.4-mini",
		"gpt-5.5",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-6-astra",
	}
}

const (
	defaultImageMainModel = "gpt-5.4-mini"

	AxonHubOriginator = "axonhub"
	AuthorizeURL      = "https://auth.openai.com/oauth/authorize"

	// OAuth identity from internal/egress/codex/testdata/codex-cli-0.156.1-profile.json.
	// Keep this separate from the gateway identity used by outbound requests.
	CodexOAuthOriginator = "codex_cli_rs"
	CodexOAuthUserAgent  = "codex_cli_rs/0.156.1 (Windows 10.0.26200; x86_64) dumb (codex_exec; 0.156.1)"
	CodexRefreshScopes   = "openid profile email"

	//nolint:gosec // false alert.
	TokenURL    = "https://auth.openai.com/oauth/token"
	ClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	RedirectURI = "http://localhost:1455/auth/callback"
	Scopes      = "openid profile email offline_access"

	codexDefaultVersion = "0.153.4"

	// fabricatedBetaFeatures mirrors the X-Codex-Beta-Features value the current
	// Codex CLI sends, used when a non-Codex inbound client omits the header.
	fabricatedBetaFeatures = "remote_compaction_v2"
)
