package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// WithAPIKeyAuth 中间件用于验证 API key.
func WithAPIKeyAuth(auth *biz.AuthService) gin.HandlerFunc {
	return WithAPIKeyConfig(auth, nil)
}

// WithAPIKeyConfig 中间件用于验证 API key，支持自定义配置.
func WithAPIKeyConfig(auth *biz.AuthService, config *APIKeyConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		key, err := ExtractAPIKeyFromRequest(c.Request, config)
		// DO NOT ALLOW USE NO AUTH API KEY DIRECTLY.
		if key == biz.NoAuthAPIKeyValue {
			AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid API key"))
			return
		}

		var apiKey *ent.APIKey
		if err == nil {
			apiKey, err = auth.AuthenticateAPIKey(c.Request.Context(), key)
		}
		if err != nil && !biz.ManagedRecipientAccessEnabled() && !isManagedAPIKeyRequest(c.Request, config, key) {
			apiKey, err = auth.AuthenticateNoAuth(c.Request.Context())
		}
		if err != nil {
			if ent.IsNotFound(err) || errors.Is(err, biz.ErrInvalidAPIKey) || errors.Is(err, ErrAPIKeyRequired) || errors.Is(err, biz.ErrInvalidToken) {
				AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid API key"))
			} else {
				log.Error(c.Request.Context(), "Failed to validate API key", log.Cause(err))
				AbortWithError(c, http.StatusInternalServerError, errors.New("Failed to validate API key"))
			}

			return
		}

		if len(apiKey.AllowedIps) > 0 {
			clientIPs := clientIPCandidates(c)
			if !isAnyAllowedIP(clientIPs, apiKey.AllowedIps) {
				AbortWithError(c, http.StatusForbidden, errors.New("IP address is not allowed for this API key"))
				return
			}
		}

		ctx := contexts.WithAPIKey(c.Request.Context(), apiKey)

		if apiKey.Edges.Project != nil {
			ctx = contexts.WithProjectID(ctx, apiKey.Edges.Project.ID)
		}

		ctx = withSessionScopeForAPIKey(ctx, apiKey)

		ctx, err = withAPIKeyPrincipal(ctx, apiKey)
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid authentication context"))
			return
		}

		c.Request = withAPIKeyContext(c.Request, ctx, key)

		c.Next()
	}
}

// Consume the gateway's query credential before downstream code copies the URL
// or merges its query into a provider request. Leave provider configuration alone.
func withAPIKeyContext(r *http.Request, ctx context.Context, wire string) *http.Request {
	r = r.WithContext(ctx)
	if r.URL.RawQuery == "" {
		return r
	}

	// Filter fields rather than re-encoding unrelated parameters (order, repeats,
	// bare flags and escaping can matter to the upstream).
	fields := strings.Split(r.URL.RawQuery, "&")
	kept := slices.DeleteFunc(fields, func(field string) bool {
		name, value, _ := strings.Cut(field, "=")
		if name, _ := url.QueryUnescape(name); name == "key" {
			return true
		}
		if wire == "" {
			return false
		}
		value, err := url.QueryUnescape(value)
		return err == nil && value == wire
	})
	if len(kept) != len(fields) {
		u := *r.URL
		u.RawQuery = strings.Join(kept, "&")
		r.URL = &u
		if r.RequestURI != "" {
			r.RequestURI = u.RequestURI()
		}
	}
	return r
}

// Also recognize the reserved namespaces when extraction failed (for example,
// an Authorization value with the wrong scheme). Never retry those as NoAuth.
func isManagedAPIKeyRequest(r *http.Request, config *APIKeyConfig, key string) bool {
	managed := func(value string) bool {
		return strings.HasPrefix(value, biz.ManagedAPIKeyWirePrefix) || strings.HasPrefix(value, biz.ManagedAPIKeyStoragePrefix)
	}
	if managed(key) || managed(strings.TrimSpace(r.URL.Query().Get("key"))) {
		return true
	}
	if config == nil {
		config = DefaultAPIKeyConfig
	}
	for _, name := range config.Headers {
		for _, value := range r.Header.Values(name) {
			value = strings.TrimSpace(value)
			if managed(value) {
				return true
			}
			if i := strings.IndexAny(value, " \t"); i >= 0 && managed(strings.TrimSpace(value[i+1:])) {
				return true
			}
		}
	}
	return false
}

func WithJWTAuth(auth *biz.AuthService) gin.HandlerFunc {
	return func(c *gin.Context) {
		token, err := ExtractAPIKeyFromRequest(c.Request, &APIKeyConfig{
			Headers:       []string{"Authorization"},
			RequireBearer: true,
		})
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, err)
			return
		}

		user, err := auth.AuthenticateJWTToken(c.Request.Context(), token)
		if err != nil {
			if errors.Is(err, biz.ErrInvalidJWT) {
				AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid token"))
			} else {
				AbortWithError(c, http.StatusInternalServerError, errors.New("Failed to validate token"))
			}

			return
		}

		ctx := contexts.WithUser(c.Request.Context(), user)

		ctx = shared.WithSessionScope(ctx, "user:"+strconv.Itoa(user.ID))

		ctx, err = withUserPrincipal(ctx, user)
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid authentication context"))
			return
		}

		c.Request = c.Request.WithContext(ctx)

		c.Next()
	}
}

var apiKeyAuthConfig = &APIKeyConfig{
	Headers:       []string{"Authorization"},
	RequireBearer: true,
}

// WithOpenAPIAuth gates the OpenAPI GraphQL surface (/openapi/v1/graphql).
// It accepts only service_account API keys and injects the API key principal,
// project, and session scope so the ent privacy layer can enforce per-project,
// scope-gated access for every query and mutation.
func WithOpenAPIAuth(auth *biz.AuthService) gin.HandlerFunc {
	return func(c *gin.Context) {
		key, err := ExtractAPIKeyFromRequest(c.Request, apiKeyAuthConfig)
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, err)
			return
		}

		apiKey, err := auth.AuthenticateAPIKey(c.Request.Context(), key)
		if err != nil {
			if ent.IsNotFound(err) || errors.Is(err, biz.ErrInvalidAPIKey) {
				AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid API key"))
			} else {
				AbortWithError(c, http.StatusInternalServerError, errors.New("Failed to validate API key"))
			}

			return
		}

		if apiKey.Type != apikey.TypeServiceAccount || apiKey.ManagedRecipientID != nil {
			AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid API key"))
			return
		}

		if len(apiKey.AllowedIps) > 0 {
			clientIPs := clientIPCandidates(c)
			if !isAnyAllowedIP(clientIPs, apiKey.AllowedIps) {
				AbortWithError(c, http.StatusForbidden, errors.New("IP address is not allowed for this API key"))
				return
			}
		}

		ctx := contexts.WithAPIKey(c.Request.Context(), apiKey)
		if apiKey.Edges.Project != nil {
			ctx = contexts.WithProjectID(ctx, apiKey.Edges.Project.ID)
		}

		ctx = withSessionScopeForAPIKey(ctx, apiKey)

		ctx, err = withAPIKeyPrincipal(ctx, apiKey)
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid authentication context"))
			return
		}

		c.Request = withAPIKeyContext(c.Request, ctx, key)
		c.Next()
	}
}

// WithGeminiKeyAuth be compatible with Gemini query key authentication.
// https://ai.google.dev/api/generate-content?hl=zh-cn#text_gen_text_only_prompt-SHELL
func WithGeminiKeyAuth(auth *biz.AuthService) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Do not populate Gin's query cache with the pre-cleanup URL.
		key := c.Request.URL.Query().Get("key")
		if key == "" {
			var err error

			key, err = ExtractAPIKeyFromRequest(c.Request, nil)
			if err != nil {
				AbortWithError(c, http.StatusUnauthorized, err)
				return
			}
		}

		apiKey, err := auth.AuthenticateAPIKey(c.Request.Context(), key)
		if err != nil {
			if ent.IsNotFound(err) || errors.Is(err, biz.ErrInvalidAPIKey) {
				AbortWithError(c, http.StatusUnauthorized, biz.ErrInvalidAPIKey)
			} else {
				AbortWithError(c, http.StatusInternalServerError, errors.New("Failed to validate API key"))
			}

			return
		}

		if len(apiKey.AllowedIps) > 0 {
			clientIPs := clientIPCandidates(c)
			if !isAnyAllowedIP(clientIPs, apiKey.AllowedIps) {
				AbortWithError(c, http.StatusForbidden, errors.New("IP address is not allowed for this API key"))
				return
			}
		}

		// 将 API key entity 保存到 context 中
		ctx := contexts.WithAPIKey(c.Request.Context(), apiKey)

		if apiKey.Edges.Project != nil {
			ctx = contexts.WithProjectID(ctx, apiKey.Edges.Project.ID)
		}

		ctx = withSessionScopeForAPIKey(ctx, apiKey)

		ctx, err = withAPIKeyPrincipal(ctx, apiKey)
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, errors.New("Invalid authentication context"))
			return
		}

		c.Request = withAPIKeyContext(c.Request, ctx, key)

		c.Next()
	}
}

// WithSource 中间件用于设置请求来源到 context 中.
func WithSource(source request.Source) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := contexts.WithSource(c.Request.Context(), source)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func withSessionScopeForAPIKey(ctx context.Context, key *ent.APIKey) context.Context {
	scope := "api_key:" + strconv.Itoa(key.ID)
	if key.Edges.Project != nil {
		scope += ":project:" + strconv.Itoa(key.Edges.Project.ID)
	}
	return shared.WithSessionScope(ctx, scope)
}

func withUserPrincipal(ctx context.Context, user *ent.User) (context.Context, error) {
	principal := authz.Principal{Type: authz.PrincipalTypeUser, UserID: &user.ID}
	return authz.WithPrincipal(ctx, principal)
}

func withAPIKeyPrincipal(ctx context.Context, key *ent.APIKey) (context.Context, error) {
	principal := authz.Principal{Type: authz.PrincipalTypeAPIKey, APIKeyID: &key.ID}
	if key.Edges.Project != nil {
		projectID := key.Edges.Project.ID
		principal.ProjectID = &projectID
	}

	return authz.WithPrincipal(ctx, principal)
}
