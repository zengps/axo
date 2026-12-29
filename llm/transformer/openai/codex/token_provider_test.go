package codex

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/oauth"
)

type codexTokenRoundTripper func(*http.Request) (*http.Response, error)

func (f codexTokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newCodexTokenTestClient(t *testing.T, check func(*http.Request), body string) *httpclient.HttpClient {
	t.Helper()
	return httpclient.NewHttpClientWithClient(&http.Client{
		Transport: codexTokenRoundTripper(func(req *http.Request) (*http.Response, error) {
			require.Equal(t, TokenURL, req.URL.String())
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "application/x-www-form-urlencoded", req.Header.Get("Content-Type"))
			require.Equal(t, "application/json", req.Header.Get("Accept"))
			require.Equal(t, CodexOAuthUserAgent, req.Header.Get("User-Agent"))
			require.Equal(t, CodexOAuthOriginator, req.Header.Get("Originator"))
			check(req)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}),
	})
}

func TestTokenProvider_ExchangeUsesCodexIdentity(t *testing.T) {
	verifier, err := oauth.GenerateCodexCodeVerifier()
	require.NoError(t, err)
	var calls int
	client := newCodexTokenTestClient(t, func(req *http.Request) {
		calls++
		require.NoError(t, req.ParseForm())
		require.Equal(t, url.Values{
			"grant_type":    {"authorization_code"},
			"client_id":     {ClientID},
			"code":          {"test-code"},
			"redirect_uri":  {RedirectURI},
			"code_verifier": {verifier},
		}, req.PostForm)
	}, `{"access_token":"access","refresh_token":"refresh","id_token":"id","expires_in":3600,"token_type":"bearer","scope":"openid profile email offline_access"}`)

	provider := NewTokenProvider(TokenProviderParams{HTTPClient: client})
	creds, err := provider.Exchange(context.Background(), oauth.ExchangeParams{
		Code:         "test-code",
		CodeVerifier: verifier,
		ClientID:     ClientID,
		RedirectURI:  RedirectURI,
		State:        "callback-state",
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, "access", creds.AccessToken)
	require.Equal(t, "refresh", creds.RefreshToken)
	require.Equal(t, "id", creds.IDToken)
	require.Equal(t, ClientID, creds.ClientID)
	require.Equal(t, strings.Fields(Scopes), creds.Scopes)
}

func TestTokenProvider_RefreshInvokesCallback(t *testing.T) {
	client := newCodexTokenTestClient(t, func(req *http.Request) {
		require.NoError(t, req.ParseForm())
		require.Equal(t, url.Values{
			"grant_type":    {"refresh_token"},
			"client_id":     {ClientID},
			"refresh_token": {"old-refresh"},
			"scope":         {"openid profile email"},
		}, req.PostForm)
	}, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600,"token_type":"bearer","scope":"openid profile email"}`)

	creds := &oauth.OAuthCredentials{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ClientID:     ClientID,
		ExpiresAt:    time.Now().Add(-1 * time.Hour),
	}

	var called int

	p := NewTokenProvider(TokenProviderParams{
		Credentials: creds,
		HTTPClient:  client,
		OnRefreshed: func(ctx context.Context, refreshed *oauth.OAuthCredentials) error {
			called++

			require.Equal(t, "new-access", refreshed.AccessToken)
			require.Equal(t, "new-refresh", refreshed.RefreshToken)
			require.NotZero(t, refreshed.ExpiresAt)
			require.Equal(t, "bearer", refreshed.TokenType)
			require.Contains(t, refreshed.Scopes, "openid")

			return nil
		},
	})

	got, err := p.Get(context.Background())
	require.NoError(t, err)
	require.Equal(t, "new-access", got.AccessToken)
	require.Equal(t, 1, called)
}

func TestTokenProvider_UnexpiredDoesNotInvokeCallback(t *testing.T) {
	creds := &oauth.OAuthCredentials{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ClientID:     ClientID,
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	}

	var called int

	p := NewTokenProvider(TokenProviderParams{
		Credentials: creds,
		HTTPClient:  httpclient.NewHttpClient(),
		OnRefreshed: func(ctx context.Context, refreshed *oauth.OAuthCredentials) error {
			called++
			return nil
		},
	})

	got, err := p.Get(context.Background())
	require.NoError(t, err)
	require.Equal(t, "access", got.AccessToken)
	require.Equal(t, 0, called)
}
