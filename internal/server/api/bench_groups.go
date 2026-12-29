package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/axobench"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
)

type benchGroupInput struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Enabled         bool             `json:"enabled"`
	IntervalMinutes int              `json:"interval_minutes"`
	Targets         []axobench.Input `json:"targets"`
}

func registerBenchGroups(group *gin.RouterGroup, client *ent.Client, channels *biz.ChannelService, anthropic *AnthropicHandlers, openai *OpenAIHandlers, s *axobench.Service, reading bool) {
	// Register only under the local owner/project middleware. As with /launch,
	// require the same-host Origin even for calls that only change a timer.
	groups := group.Group("/groups", func(c *gin.Context) {
		if c.GetHeader("Origin") == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "请从本机面板管理分组"})
			return
		}
		c.Next()
	})
	groups.POST("", func(c *gin.Context) {
		var in benchGroupInput
		if !readBenchJSON(c, &in, 256<<10) || len(in.Targets) > 200 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请检查分组参数"})
			return
		}
		ctx := c.Request.Context()
		pid, _ := contexts.GetProjectID(ctx)
		owner, _ := contexts.GetUser(ctx)
		if reading && in.Enabled && !readingTasksReady(c, s, pid) {
			return
		}
		g := axobench.Group{ID: in.ID, Name: in.Name, Enabled: in.Enabled, IntervalMinutes: in.IntervalMinutes}
		if !in.Enabled && in.ID != "" {
			// Stopping an existing group must not require its old channels or
			// clients to still exist. Only reuse an unchanged, server-owned list.
			for _, old := range s.Groups(pid) {
				if old.ID == in.ID && slices.EqualFunc(old.Targets, in.Targets, func(a axobench.GroupTarget, b axobench.Input) bool {
					return a.Input == b
				}) {
					g.Targets = old.Targets
					break
				}
			}
		}
		if g.Targets == nil {
			g.Targets = make([]axobench.GroupTarget, len(in.Targets))
			for i, target := range in.Targets {
				pin, err := NewBenchPin(ctx, client, anthropic, openai, channels, target.ChannelID, target.Model, target.CLI)
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
					return
				}
				if in.Enabled {
					if err := axobench.CheckClient(target.CLI); err != nil {
						c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
						return
					}
				}
				g.Targets[i] = axobench.GroupTarget{Input: target, Channel: pin.ChannelName}
			}
		}
		saved, err := s.SetGroup(pid, owner.ID, g)
		if errors.Is(err, axobench.ErrMissing) {
			benchReply(c, nil, err)
			return
		}
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, saved)
	})
	groups.DELETE("/:id", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		if err := s.DeleteGroup(pid, c.Param("id")); err != nil {
			benchReply(c, nil, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	groups.POST("/:id/next", func(c *gin.Context) {
		if c.Request.ContentLength != 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请勿指定分组之外的测试参数"})
			return
		}
		ctx := c.Request.Context()
		pid, _ := contexts.GetProjectID(ctx)
		owner, _ := contexts.GetUser(ctx)
		if reading && !readingTasksReady(c, s, pid) {
			return
		}
		status := http.StatusBadRequest
		run, err := s.NextGroup(pid, c.Param("id"), func(input axobench.Input) (axobench.Run, error) {
			// Scheduled tests use their own fresh owner scope and remain independent
			// of the ordinary routing switch on the pinned upstream channel.
			pin, err := NewBenchPin(ctx, client, anthropic, openai, channels, input.ChannelID, input.Model, input.CLI)
			if err != nil {
				return axobench.Run{}, err
			}
			if err := axobench.CheckClient(input.CLI); err != nil {
				status = http.StatusServiceUnavailable
				return axobench.Run{}, err
			}
			return s.Launch(pid, pin.ChannelName, input, false, windowDispatch(client, owner, pid, pin.Serve))
		})
		switch {
		case err == nil:
			c.JSON(http.StatusOK, gin.H{"id": run.ID, "channel": run.Channel, "model": run.Model, "cli": run.CLI})
		case errors.Is(err, axobench.ErrMissing):
			benchReply(c, nil, err)
		case errors.Is(err, axobench.ErrBusy), errors.Is(err, axobench.ErrGroupBusy):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			c.JSON(status, gin.H{"error": err.Error()})
		}
	})
}
