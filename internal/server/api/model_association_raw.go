package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/ent/privacy"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
)

// RegisterModelAssociationRaw exposes the stored settings document without a
// GraphQL selection-depth limit. Call only on the authenticated admin group.
// These endpoints are read-only and retain the ordinary model/system policies.
func RegisterModelAssociationRaw(group *gin.RouterGroup, client *ent.Client) {
	group.GET("/models/:model_id/association-settings", func(c *gin.Context) {
		if !requireSystemReader(c, scopes.ScopeReadChannels) {
			return
		}
		id, err := strconv.Atoi(c.Param("model_id"))
		if err != nil || id <= 0 {
			JSONError(c, http.StatusBadRequest, errors.New("invalid model ID"))
			return
		}
		raw, err := client.Model.Query().Where(model.IDEQ(id)).Select(model.FieldSettings).String(c.Request.Context())
		writeModelAssociationSettings(c, raw, err, false)
	})
	group.GET("/system/model-association-settings", func(c *gin.Context) {
		if !requireSystemReader(c, scopes.ScopeReadSettings) {
			return
		}
		raw, err := client.System.Query().Where(system.KeyEQ(biz.SystemKeyModelSettings)).Select(system.FieldValue).String(c.Request.Context())
		writeModelAssociationSettings(c, raw, err, true)
	})
}

func requireSystemReader(c *gin.Context, scope scopes.ScopeSlug) bool {
	u, ok := contexts.GetUser(c.Request.Context())
	if !ok || u == nil {
		JSONError(c, http.StatusUnauthorized, errors.New("authentication required"))
		return false
	}
	if u.Status != user.StatusActivated || u.DeletedAt != 0 || !scopes.HasSystemScope(u, scope) {
		JSONError(c, http.StatusForbidden, errors.New("permission denied"))
		return false
	}
	return true
}

func writeModelAssociationSettings(c *gin.Context, raw string, err error, allowMissing bool) {
	c.Header("Cache-Control", "no-store")
	if err != nil {
		switch {
		case errors.Is(err, privacy.Deny):
			JSONError(c, http.StatusForbidden, errors.New("permission denied"))
		case ent.IsNotFound(err) && allowMissing:
			// No saved system model settings means no developer association rules.
			c.JSON(http.StatusOK, gin.H{"settings": nil})
		case ent.IsNotFound(err):
			JSONError(c, http.StatusNotFound, errors.New("model not found"))
		default:
			JSONError(c, http.StatusInternalServerError, errors.New("failed to load model association settings"))
		}
		return
	}
	if !json.Valid([]byte(raw)) {
		JSONError(c, http.StatusInternalServerError, errors.New("stored model association settings are not valid JSON"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"settings": json.RawMessage(raw)})
}
