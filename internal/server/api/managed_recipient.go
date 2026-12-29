package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/server/biz"
)

const maxManagedRecipientBody = 16 << 10

func RegisterManagedRecipients(admin *gin.RouterGroup, db *ent.Client, keys *biz.APIKeyService) {
	if !biz.ManagedRecipientAccessEnabled() {
		return
	}
	group := admin.Group("/axo/access-recipients", routingGroupsOwner, func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "query parameters are not supported"})
			return
		}
		c.Next()
	})
	group.GET("", func(c *gin.Context) {
		if c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeManagedRecipientError(c, biz.ErrManagedRecipientInput)
			return
		}
		view, err := biz.ListManagedRecipients(c.Request.Context(), db)
		if writeManagedRecipientError(c, err) {
			return
		}
		c.JSON(http.StatusOK, view)
	})
	group.POST("", func(c *gin.Context) {
		var name string
		var channelIDs []int
		if !decodeManagedRecipientBody(c, map[string]any{"name": &name, "channel_ids": &channelIDs}) {
			return
		}
		view, err := biz.CreateManagedRecipient(c.Request.Context(), db, name, channelIDs)
		if writeManagedRecipientError(c, err) {
			return
		}
		c.JSON(http.StatusCreated, view)
	})
	group.PUT("/:id", func(c *gin.Context) {
		var channelIDs []int
		var enabled *bool
		var revision string
		if !decodeManagedRecipientBody(c, map[string]any{"channel_ids": &channelIDs, "enabled": &enabled, "revision": &revision}) {
			return
		}
		if enabled == nil {
			writeManagedRecipientError(c, biz.ErrManagedRecipientInput)
			return
		}
		err := biz.UpdateManagedRecipient(c.Request.Context(), db, c.Param("id"), channelIDs, *enabled, revision)
		if writeManagedRecipientError(c, err) {
			return
		}
		c.JSON(http.StatusOK, gin.H{})
	})
	group.POST("/:id/keys", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		var name string
		if !decodeManagedRecipientBody(c, map[string]any{"name": &name}) {
			return
		}
		key, err := biz.IssueManagedRecipientKey(c.Request.Context(), db, keys, c.Param("id"), name)
		if writeManagedRecipientError(c, err) {
			return
		}
		c.JSON(http.StatusCreated, key)
	})
}

// Require exactly these object members, once each, decoding by exact name.
// Decoding straight into a struct would accept case aliases and duplicates.
func decodeManagedRecipientBody(c *gin.Context, fields map[string]any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxManagedRecipientBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large"})
			return false
		}
	}
	// Neither parser errors nor input data are echoed or written to c.Errors.
	if err != nil || !utf8.Valid(body) || !decodeManagedRecipientFields(body, fields) {
		writeManagedRecipientError(c, biz.ErrManagedRecipientInput)
		return false
	}
	return true
}

func decodeManagedRecipientFields(body []byte, fields map[string]any) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		field, expected := fields[name]
		if err != nil || !ok || !expected {
			return false
		}
		delete(fields, name)
		if err := decoder.Decode(field); err != nil {
			return false
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return false
	}
	_, err := decoder.Token()
	return errors.Is(err, io.EOF)
}

func writeManagedRecipientError(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	status, message := http.StatusInternalServerError, "managed recipient operation failed"
	switch {
	case errors.Is(err, biz.ErrManagedRecipientAuthentication):
		status, message = http.StatusUnauthorized, biz.ErrManagedRecipientAuthentication.Error()
	case errors.Is(err, biz.ErrManagedRecipientForbidden):
		status, message = http.StatusForbidden, biz.ErrManagedRecipientForbidden.Error()
	case errors.Is(err, biz.ErrManagedRecipientProject):
		status, message = http.StatusBadRequest, biz.ErrManagedRecipientProject.Error()
	case errors.Is(err, biz.ErrManagedRecipientInput), errors.Is(err, biz.ErrAPIKeyNameRequired):
		status, message = http.StatusBadRequest, biz.ErrManagedRecipientInput.Error()
	case errors.Is(err, biz.ErrManagedRecipientChannels):
		status, message = http.StatusBadRequest, biz.ErrManagedRecipientChannels.Error()
	case errors.Is(err, biz.ErrManagedRecipientUnavailable):
		status, message = http.StatusNotFound, biz.ErrManagedRecipientUnavailable.Error()
	case errors.Is(err, biz.ErrManagedRecipientConflict):
		status, message = http.StatusConflict, biz.ErrManagedRecipientConflict.Error()
	default:
		if code, ok := xerrors.IsCodedError(err); ok && code.Code == xerrors.ErrCodeDuplicateName {
			status, message = http.StatusConflict, "API key name already exists"
		}
	}
	c.JSON(status, gin.H{"error": message})
	return true
}
