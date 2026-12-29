package oauth

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormEncodedStrategy_DefaultRequestsUnchanged(t *testing.T) {
	for _, userAgent := range []string{"", "custom-agent"} {
		t.Run("user-agent="+userAgent, func(t *testing.T) {
			strategy := &FormEncodedStrategy{UserAgent: userAgent}
			params := ExchangeParams{
				Code: "code", CodeVerifier: "verifier", ClientID: "client",
				RedirectURI: "https://example.com/callback", State: "state",
			}
			exchange, err := strategy.BuildExchangeRequest(params, "https://example.com/token")
			require.NoError(t, err)
			require.Equal(t, http.MethodPost, exchange.Method)
			require.Equal(t, "https://example.com/token", exchange.URL)
			require.Equal(t, "application/x-www-form-urlencoded", exchange.Headers.Get("Content-Type"))
			require.Equal(t, "application/json", exchange.Headers.Get("Accept"))
			require.Equal(t, userAgent, exchange.Headers.Get("User-Agent"))
			require.Empty(t, exchange.Headers.Get("Originator"))
			form, err := url.ParseQuery(string(exchange.Body))
			require.NoError(t, err)
			require.Equal(t, url.Values{
				"grant_type": {"authorization_code"}, "code": {"code"},
				"code_verifier": {"verifier"}, "client_id": {"client"},
				"redirect_uri": {"https://example.com/callback"},
			}, form)

			refresh, err := strategy.BuildRefreshRequest(&OAuthCredentials{
				ClientID: "client", RefreshToken: "refresh", Scopes: []string{"offline_access"},
			}, "https://example.com/token")
			require.NoError(t, err)
			require.Equal(t, exchange.Headers, refresh.Headers)
			form, err = url.ParseQuery(string(refresh.Body))
			require.NoError(t, err)
			require.Equal(t, url.Values{
				"grant_type": {"refresh_token"}, "client_id": {"client"}, "refresh_token": {"refresh"},
			}, form)
		})
	}
}

func TestJSONStrategy_ClaudeRequestsUnchanged(t *testing.T) {
	strategy := &JSONStrategy{UserAgent: "claude-agent"}
	exchange, err := strategy.BuildExchangeRequest(ExchangeParams{
		Code: "code", CodeVerifier: "verifier", ClientID: "client",
		RedirectURI: "https://example.com/callback", State: "state",
	}, "https://example.com/token")
	require.NoError(t, err)
	require.Equal(t, "application/json", exchange.Headers.Get("Content-Type"))
	require.Equal(t, "application/json", exchange.Headers.Get("Accept"))
	require.Equal(t, "claude-agent", exchange.Headers.Get("User-Agent"))
	require.Empty(t, exchange.Headers.Get("Originator"))
	var exchangeBody map[string]string
	require.NoError(t, json.Unmarshal(exchange.Body, &exchangeBody))
	require.Equal(t, map[string]string{
		"grant_type": "authorization_code", "code": "code", "code_verifier": "verifier",
		"client_id": "client", "redirect_uri": "https://example.com/callback", "state": "state",
	}, exchangeBody)

	refresh, err := strategy.BuildRefreshRequest(&OAuthCredentials{
		ClientID: "client", RefreshToken: "refresh", Scopes: []string{"offline_access"},
	}, "https://example.com/token")
	require.NoError(t, err)
	require.Equal(t, exchange.Headers, refresh.Headers)
	var refreshBody map[string]string
	require.NoError(t, json.Unmarshal(refresh.Body, &refreshBody))
	require.Equal(t, map[string]string{
		"grant_type": "refresh_token", "client_id": "client", "refresh_token": "refresh",
	}, refreshBody)
}
