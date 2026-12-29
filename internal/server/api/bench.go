package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axobench"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

// A local interactive tool, never a public generation endpoint. Mount below
// AXO's existing JWT, project and active system owner middleware only.
func RegisterBench(group *gin.RouterGroup, client *ent.Client, channels *biz.ChannelService, anthropic *AnthropicHandlers, openai *OpenAIHandlers, s *axobench.Service) {
	group.Use(routingGroupsOwner, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !localBenchRequest(c.Request) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "专项测试只能从本机面板访问"})
			return
		}
		ctx := c.Request.Context()
		pid, ok := contexts.GetProjectID(ctx)
		if !ok || pid <= 0 {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "请先选择项目"})
			return
		}
		exists, err := client.Project.Query().Where(project.ID(pid), project.StatusEQ(project.StatusActive), project.DeletedAtEQ(0)).Exist(ctx)
		if err != nil || !exists {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "项目不可用"})
			return
		}
		c.Next()
	})
	reader := s.Keepalive()
	registerBenchRuns(group, client, channels, anthropic, openai, s, reader)
	reading := group.Group("/keepalive")
	registerBenchRuns(reading, client, channels, anthropic, openai, reader, nil)
	registerReadingLibrary(reading, reader)
}

func registerBenchRuns(group *gin.RouterGroup, client *ent.Client, channels *biz.ChannelService, anthropic *AnthropicHandlers, openai *OpenAIHandlers, s, reader *axobench.Service) {
	reading := reader == nil
	if channels != nil {
		s.OnCompleted(func(project int, run axobench.Run) {
			id, err := objects.ParseGUID(run.ChannelID)
			if err == nil && id.Type == ent.TypeChannel {
				check := biz.ChannelCheck{Project: project, Channel: id.ID, Model: run.Model, ID: "run:" + run.ID}
				channels.GroupFailover.ConfirmCheck(context.Background(), check, run.CreatedAt, *run.FinishedAt)
			}
		})
	}
	registerBenchGroups(group, client, channels, anthropic, openai, s, reading)
	pinForSchedule := func(ctx context.Context, input axobench.Input) (*BenchPin, error) {
		return NewBenchPin(ctx, client, anthropic, openai, channels, input.ChannelID, input.Model, input.CLI)
	}
	launchScheduled := func(ctx context.Context, pid, uid int, input axobench.Input) error {
		ctx, owner, err := benchOwnerScope(ctx, client, uid, pid)
		if err != nil {
			return err
		}
		pin, err := pinForSchedule(ctx, input)
		if err != nil {
			return err
		}
		_, err = s.Launch(pid, pin.ChannelName, input, true, windowDispatch(client, owner, pid, pin.Serve))
		return err
	}
	if channels != nil && (axobench.CheckClient("claude") == nil || axobench.CheckClient("codex") == nil) {
		s.StartScheduler(launchScheduled)
	}
	group.GET("", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		runs, err := s.List(pid)
		schedules, scheduleErr := s.Schedules(pid)
		clients := map[string]bool{"claude": axobench.CheckClient("claude") == nil, "codex": axobench.CheckClient("codex") == nil}
		value := gin.H{"available": clients["claude"] || clients["codex"], "clients": clients,
			"runs": runs, "active_windows": s.ActiveWindows(), "schedules": schedules, "groups": s.Groups(pid)}
		if reading {
			lib, revision, libraryErr := s.LibrarySince(pid, c.Query("library_revision"))
			if libraryErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": libraryErr.Error()})
				return
			}
			value["library_revision"] = revision
			if lib != nil {
				value["library"] = lib
			}
		} else {
			value["active_keepalive"] = reader.ActiveWindows()
		}
		if scheduleErr != nil {
			value["schedule_error"] = scheduleErr.Error()
		}
		benchReply(c, value, err)
	})
	// Never let an old embedded-runner tab start an interactive process.
	group.POST("/launch", func(c *gin.Context) {
		if c.GetHeader("Origin") == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "请从本机面板打开客户端"})
			return
		}
		ctx := c.Request.Context()
		pid, _ := contexts.GetProjectID(ctx)
		owner, _ := contexts.GetUser(ctx)
		var params struct {
			axobench.Input
			Task int `json:"reading_task"`
		}
		if !readBenchInput(c, &params) || (!reading && params.Task != 0) {
			c.JSON(400, gin.H{"error": "请检查专项测试参数"})
			return
		}
		input := params.Input
		input.ReadingTask = params.Task
		// A channel-row action can arrive without first opening the bench page.
		if input.CLI != "claude" && input.CLI != "codex" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请选择 Claude Code 或 Codex CLI"})
			return
		}
		if err := axobench.CheckClient(input.CLI); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		pin, err := NewBenchPin(ctx, client, anthropic, openai, channels, input.ChannelID, input.Model, input.CLI)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		// Each turn has its own cancellation and authorization container, not
		// the lifetime, headers or transaction of the browser that launched it.
		run, err := s.Launch(pid, pin.ChannelName, input, false, windowDispatch(client, owner, pid, pin.Serve))
		if errors.Is(err, axobench.ErrBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"id": run.ID, "channel": pin.ChannelName, "model": input.Model, "cli": input.CLI})
	})
	group.POST("/schedules", func(c *gin.Context) {
		if c.GetHeader("Origin") == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "请从本机面板设置循环测试"})
			return
		}
		var input axobench.ScheduleInput
		if !readBenchInput(c, &input) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请检查循环测试参数"})
			return
		}
		if err := axobench.CheckClient(input.CLI); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		ctx := c.Request.Context()
		pid, _ := contexts.GetProjectID(ctx)
		owner, _ := contexts.GetUser(ctx)
		pin, err := pinForSchedule(ctx, input.Input)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if reading && !readingTasksReady(c, s, pid) {
			return
		}
		row, err := s.SetSchedule(pid, owner.ID, pin.ChannelName, input)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, row)
	})
	group.DELETE("/schedules/:id", func(c *gin.Context) {
		if c.GetHeader("Origin") == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "请从本机面板设置循环测试"})
			return
		}
		pid, _ := contexts.GetProjectID(c.Request.Context())
		if err := s.DeleteSchedule(pid, c.Param("id")); err != nil {
			benchReply(c, nil, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	group.DELETE("/:id", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		err := s.DeleteRun(pid, c.Param("id"))
		switch {
		case err == nil:
			c.Status(http.StatusNoContent)
		case errors.Is(err, axobench.ErrNotFinished):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		case errors.Is(err, axobench.ErrMissing):
			benchReply(c, nil, err)
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "未能删除专项测试记录，请检查文件权限后重试"})
		}
	})
	group.GET("/:id", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		after, err := strconv.Atoi(c.DefaultQuery("after", "0"))
		if err != nil || after < 0 {
			c.JSON(400, gin.H{"error": "无效事件游标"})
			return
		}
		d, err := s.Get(pid, c.Param("id"), after)
		benchReply(c, d, err)
	})
	if reading {
		return
	}
	group.GET("/:id/artifact", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		html, err := s.Artifact(pid, c.Param("id"))
		benchReply(c, gin.H{"html": html}, err)
	})
	group.GET("/:id/cover", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		data, err := s.Cover(c.Request.Context(), pid, c.Param("id"))
		switch {
		case err == nil:
			c.Header("X-Content-Type-Options", "nosniff")
			c.Header("Content-Security-Policy", "default-src 'none'")
			c.Data(http.StatusOK, "image/png", data)
		case errors.Is(err, axobench.ErrMissing):
			benchReply(c, nil, err)
		case errors.Is(err, context.Canceled):
			return
		default:
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": axobench.ErrNoCover.Error()})
		}
	})
}

func readingTasksReady(c *gin.Context, s *axobench.Service, pid int) bool {
	lib, err := s.Library(pid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return false
	}
	if !lib.Runnable() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请添加一篇论文或一个无需论文的任务"})
		return false
	}
	return true
}

func registerReadingLibrary(group *gin.RouterGroup, s *axobench.Service) {
	group.GET("/health", func(c *gin.Context) {
		pid, _ := contexts.GetProjectID(c.Request.Context())
		value, err := s.ReadingHealth(pid)
		benchReply(c, value, err)
	})
	write := func(c *gin.Context) {
		if c.GetHeader("Origin") == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "请从本机面板管理保活资料"})
			return
		}
		pid, _ := contexts.GetProjectID(c.Request.Context())
		var err error
		switch c.Request.Method {
		case http.MethodPost:
			if c.ContentType() != "application/octet-stream" {
				c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "请选择本机文件"})
				return
			}
			var paper axobench.Paper
			paper, err = s.AddPaper(pid, c.Query("name"), c.Request.Body)
			if err == nil {
				c.JSON(http.StatusOK, paper)
				return
			}
		case http.MethodPut:
			var input axobench.ReadingTasksInput
			if !readBenchJSON(c, &input, 8<<20) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "请检查保活任务内容"})
				return
			}
			var saved axobench.ReadingTasksResult
			saved, err = s.SaveReadingTasks(pid, input)
			if err == nil {
				c.JSON(http.StatusOK, saved)
				return
			}
		case http.MethodDelete:
			err = s.DeletePaper(pid, c.Param("id"))
			if err == nil || errors.Is(err, axobench.ErrMissing) {
				c.Status(http.StatusNoContent)
				return
			}
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	}
	group.POST("/papers", write)
	group.DELETE("/papers/:id", write)
	group.PUT("/tasks", write)
}

func readBenchInput(c *gin.Context, input any) bool {
	return readBenchJSON(c, input, 4096)
}

func readBenchJSON(c *gin.Context, input any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	dec.DisallowUnknownFields()
	return c.ContentType() == "application/json" && dec.Decode(input) == nil && dec.Decode(new(any)) == io.EOF
}

// Rebuild the scope from durable IDs, without the launching browser's JWT or transaction.
func benchOwnerScope(ctx context.Context, client *ent.Client, uid, pid int) (context.Context, *ent.User, error) {
	identity := &ent.User{ID: uid, IsOwner: true, Status: user.StatusActivated}
	ctx = ent.NewContext(authz.NewUserContext(ctx, uid), client)
	owner, err := client.User.Query().Where(user.ID(uid)).Select(user.FieldID, user.FieldStatus, user.FieldIsOwner, user.FieldDeletedAt).Only(contexts.WithUser(ctx, identity))
	if err != nil || !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		return nil, nil, errors.New("专项测试管理员已不可用")
	}
	ctx = contexts.WithProjectID(contexts.WithUser(ctx, owner), pid)
	ok, err := client.Project.Query().Where(project.ID(pid), project.StatusEQ(project.StatusActive), project.DeletedAtEQ(0)).Exist(ctx)
	if err != nil || !ok {
		return nil, nil, errors.New("专项测试项目已不可用")
	}
	return ctx, owner, nil
}

// A terminal may stay open past a role change or project retirement.
func windowDispatch(client *ent.Client, launcher *ent.User, pid int, serve axobench.Serve) axobench.Serve {
	uid := launcher.ID
	return func(ctx context.Context, w http.ResponseWriter, headers http.Header, body []byte) {
		ctx, _, err := benchOwnerScope(ctx, client, uid, pid)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		serve(ctx, w, headers, body)
	}
}

func localBenchRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return false
	}
	h, _, err := net.SplitHostPort(r.Host)
	if err != nil || (!strings.EqualFold(h, "localhost") && !net.ParseIP(h).IsLoopback()) {
		return false
	}
	for _, k := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "X-Forwarded-Host"} {
		if r.Header.Get(k) != "" {
			return false
		}
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "http" || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}
func benchReply(c *gin.Context, value any, err error) {
	switch {
	case err == nil:
		c.JSON(http.StatusOK, value)
	case errors.Is(err, axobench.ErrMissing):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "无法处理专项测试，请检查参数与本机存储"})
	}
}
