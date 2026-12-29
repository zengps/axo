package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestWithAPIKeyConfig_RejectsNoAuthKeyWhenDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(WithAPIKeyConfig(&biz.AuthService{}, nil))
	router.GET("/test", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+biz.NoAuthAPIKeyValue)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, recorder.Code)
	}
}

func TestGenerationAuthRejectsBeforeHoldAdmission(t *testing.T) {
	for _, tc := range []struct {
		path string
		auth gin.HandlerFunc
	}{
		{"/v1/messages", WithAPIKeyConfig(&biz.AuthService{}, nil)},
		{"/v1beta/models/model:generateContent", WithGeminiKeyAuth(&biz.AuthService{})},
	} {
		t.Run(tc.path, func(t *testing.T) {
			router := gin.New()
			router.Use(tc.auth, WithRequestHold(func(ctx context.Context, _ string) (context.Context, func()) {
				t.Fatal("an unauthenticated request reached hold admission")
				return ctx, nil
			}, func(context.Context) bool { return false }))
			router.POST("/*path", func(*gin.Context) { t.Fatal("unexpected dispatch") })
			request := httptest.NewRequest(http.MethodPost, tc.path, nil)
			if tc.path == "/v1/messages" {
				request.Header.Set("Authorization", "Bearer "+biz.NoAuthAPIKeyValue)
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusUnauthorized || recorder.Body.Len() == 0 || strings.Contains(recorder.Body.String(), biz.DefaultUpstreamErrorMessage) {
				t.Fatalf("local auth response: %d %q", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestWithAPIKeyConfig_AllowsMissingAuthorizationWhenNoAuthAllowed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		key, err := ExtractAPIKeyFromRequest(c.Request, &APIKeyConfig{
			Headers:       []string{"Authorization"},
			RequireBearer: true,
		})
		if errors.Is(err, ErrAPIKeyRequired) {
			c.Status(http.StatusNoContent)
			c.Abort()

			return
		}

		if err != nil || key != "" {
			c.Status(http.StatusTeapot)
			c.Abort()

			return
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/test", nil)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected status %d, got %d", http.StatusNoContent, recorder.Code)
	}
}

func TestManagedCredentialsNeverFallBackToNoAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ name, capability, header string }{
		{"missing on managed host", "1", ""},
		{"malformed on managed host", "1", "wrong scheme"},
		{"disabled managed key", "0", "Bearer " + biz.ManagedAPIKeyWirePrefix + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"malformed managed key", "0", "Bearer " + biz.ManagedAPIKeyWirePrefix + "bad"},
		{"stored digest", "0", "Bearer " + biz.ManagedAPIKeyStoragePrefix + "fixture"},
		{"stored digest with wrong scheme", "0", "Token " + biz.ManagedAPIKeyStoragePrefix + "fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AXO_MANAGED_RECIPIENTS", tc.capability)
			router := gin.New()
			// Deliberately omit the DB service: running NoAuth fallback would
			// touch it. All cases must reject at the middleware boundary.
			router.Use(WithAPIKeyConfig(&biz.AuthService{AllowNoAuth: true}, apiKeyAuthConfig))
			router.GET("/test", func(c *gin.Context) { c.Status(http.StatusOK) })
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set("Authorization", tc.header)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("expected unauthorized, got %d", recorder.Code)
			}
		})
	}
}

func TestLocalAPIKeyQueryCleanup(t *testing.T) {
	// Plain placeholders and an in-memory request only; no transport or provider.
	for _, tc := range []struct{ name, query, wire, want string }{
		{"query credential", "key=fixture", "fixture", ""},
		{"repeated slots", "alt=sse&key=&tag=two%20words&key=fixture&tag=other&flag", "fixture", "alt=sse&tag=two%20words&tag=other&flag"},
		{"header credential copy", "mode=fast&option=fixture", "fixture", "mode=fast"},
		{"encoded fields", "k%65y=&mode=fixt%75re&flags=a%2Fb", "fixture", "flags=a%2Fb"},
		{"ordinary parameters", "tag=z&tag=a&keep=&flag", "fixture", "tag=z&tag=a&keep=&flag"},
		{"no presented credential", "empty=&key=", "", "empty="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/local?"+tc.query, nil)
			clean := withAPIKeyContext(req, t.Context(), tc.wire)
			if clean.URL.RawQuery != tc.want || clean.RequestURI != clean.URL.RequestURI() {
				t.Fatal("unexpected downstream query or request target")
			}
			if req.URL.RawQuery != tc.query || req.RequestURI != "/local?"+tc.query {
				t.Fatal("changed the original request")
			}
		})
	}
}

func TestLocalAPIKeyCleanupPreservesConfiguredProviderQuery(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/local?key=fixture&alt=sse", nil)
	inbound := withAPIKeyContext(req, t.Context(), "fixture").URL.Query()
	// Model the existing query merge without constructing or sending an outbound URL.
	merged := httpclient.MergeHTTPQuery(url.Values{"key": {"provider-setting"}}, inbound)
	if inbound.Has("key") || merged.Get("key") != "provider-setting" || merged.Get("alt") != "sse" {
		t.Fatal("inbound cleanup must not remove separately configured provider authentication")
	}
}
