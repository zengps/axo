package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
)

var errRoutingGroupMemberNotConfigured = errors.New("channel is not configured in the requested routing group")

func (api *routingGroupsAPI) participation(c *gin.Context) {
	var input struct {
		Group     string `json:"group"`
		ChannelID int    `json:"channel_id"`
		Enabled   *bool  `json:"enabled"`
	}
	if !decodeRoutingGroupBody(c, 8<<10, &input) {
		return
	}
	if strings.TrimSpace(input.Group) == "" || input.ChannelID <= 0 || input.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "group, a positive channel_id and enabled are required"})
		return
	}
	if api.fallback == nil || api.channelService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "routing services are unavailable"})
		return
	}
	ctx := api.requestContext(c)
	if ent.FromContext(ctx) == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "routing database client is unavailable"})
		return
	}
	err := api.channelService.RunInTransaction(ctx, func(ctx context.Context) error {
		configured, err := api.fallback.IsRoutingGroupMemberConfigured(ctx, input.ChannelID, input.Group)
		if err != nil {
			return err
		}
		if !configured {
			return errRoutingGroupMemberNotConfigured
		}
		return api.channelService.SetRoutingGroupParticipation(ctx, input.ChannelID, input.Group, *input.Enabled)
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, errRoutingGroupMemberNotConfigured):
			status = http.StatusBadRequest
		case errors.Is(err, biz.ErrRoutingParticipationConflict):
			status = http.StatusConflict
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
}
