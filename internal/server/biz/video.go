package biz

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer"
	zenmuxtransformer "github.com/looplj/axonhub/llm/transformer/zenmux"
)

type VideoService struct {
	ChannelService *ChannelService
	RequestService *RequestService
}

func NewVideoService(channelService *ChannelService, requestService *RequestService) *VideoService {
	return &VideoService{
		ChannelService: channelService,
		RequestService: requestService,
	}
}

func (s *VideoService) GetTask(ctx context.Context, requestID int) (*llm.Response, error) {
	task, ch, outbound, err := s.loadTask(ctx, requestID)
	if err != nil {
		return nil, err
	}

	httpReq, err := outbound.BuildGetVideoTaskRequest(ctx, task.ExternalID)
	if err != nil {
		return nil, err
	}

	if err := s.CheckTaskChannelAccess(ctx, task); err != nil {
		return nil, err
	}

	httpResp, err := ch.HTTPClient.Do(ctx, httpReq)
	if err != nil {
		return nil, err
	}

	video, err := outbound.ParseGetVideoTaskResponse(ctx, httpResp)
	if err != nil {
		return nil, err
	}

	// Persist snapshot to request table for task tracking.
	status := mapVideoStatusToRequestStatus(video.Video.Status)

	// Always store the latest response snapshot.
	if err := s.RequestService.UpdateRequestStatusExternalIDAndResponseBody(ctx, requestID, status, task.ExternalID, video.Video, nil); err != nil {
		// non-fatal: return data anyway
	}

	return video, nil
}

// GetTaskByExternalID looks up a video task by the provider's task ID (external_id).
func (s *VideoService) GetTaskByExternalID(ctx context.Context, externalID string) (*llm.Response, error) {
	client := ent.FromContext(ctx)
	if client == nil {
		return nil, fmt.Errorf("%w: ent client not found in context", ErrInternal)
	}
	projectID, err := videoTaskProjectID(ctx)
	if err != nil {
		return nil, err
	}

	task, err := findVideoTask(ctx, client, projectID, externalID)
	if err != nil {
		return nil, err
	}

	return s.GetTask(ctx, task.ID)
}

// DeleteTaskByExternalID deletes a video task by the provider's task ID (external_id).
func (s *VideoService) DeleteTaskByExternalID(ctx context.Context, externalID string) error {
	client := ent.FromContext(ctx)
	if client == nil {
		return fmt.Errorf("%w: ent client not found in context", ErrInternal)
	}
	projectID, err := videoTaskProjectID(ctx)
	if err != nil {
		return err
	}

	task, err := findVideoTask(ctx, client, projectID, externalID)
	if err != nil {
		return err
	}

	return s.DeleteTask(ctx, task.ID)
}

func findVideoTask(ctx context.Context, db *ent.Client, projectID int, externalID string) (*ent.Request, error) {
	query := db.Request.Query().Where(request.ExternalID(externalID), request.ProjectID(projectID))
	key, _ := contexts.GetAPIKey(ctx)
	if key != nil && key.ManagedRecipientID != nil {
		query = query.Where(request.APIKeyIDEQ(key.ID))
		task, err := query.Only(ctx)
		if err != nil || task.ExternalID != externalID {
			return nil, ErrManagedRouteDenied
		}
		return task, nil
	}
	return query.Only(ctx)
}

func videoTaskProjectID(ctx context.Context) (int, error) {
	if apiKey, ok := contexts.GetAPIKey(ctx); ok && apiKey != nil {
		return apiKey.ProjectID, nil
	}

	projectID, ok := contexts.GetProjectID(ctx)
	if !ok {
		return 0, fmt.Errorf("%w: project id not found in context", ErrInternal)
	}

	return projectID, nil
}

func (s *VideoService) DeleteTask(ctx context.Context, requestID int) error {
	task, ch, outbound, err := s.loadTask(ctx, requestID)
	if err != nil {
		return err
	}

	httpReq, err := outbound.BuildDeleteVideoTaskRequest(ctx, task.ExternalID)
	if accessErr := s.CheckTaskChannelAccess(ctx, task); accessErr != nil {
		return accessErr
	}
	if err != nil {
		if errors.Is(err, zenmuxtransformer.ErrVideoTaskDeleteUnsupported) {
			if err := s.RequestService.UpdateRequestStatus(ctx, requestID, request.StatusCanceled); err != nil {
				return fmt.Errorf("failed to cancel video task locally: %w", err)
			}
			return nil
		}

		return err
	}

	_, err = ch.HTTPClient.Do(ctx, httpReq)
	if err != nil {
		return err
	}

	// Best effort: mark canceled locally.
	_ = s.RequestService.UpdateRequestStatus(ctx, requestID, request.StatusCanceled)

	return nil
}

func (s *VideoService) loadTask(ctx context.Context, requestID int) (*ent.Request, *Channel, transformer.VideoTaskOutbound, error) {
	client := ent.FromContext(ctx)
	if client == nil {
		return nil, nil, nil, fmt.Errorf("%w: ent client not found in context", ErrInternal)
	}

	task, err := client.Request.Get(ctx, requestID)
	if err != nil {
		return nil, nil, nil, err
	}

	key, err := videoTaskKey(ctx, client, task)
	if err != nil {
		return nil, nil, nil, err
	}
	managed := key != nil && key.ManagedRecipientID != nil
	if managed {
		if !isVideoTaskFormat(task.Format) || strings.TrimSpace(task.ExternalID) == "" {
			return nil, nil, nil, ErrManagedRouteDenied
		}
		if err := CheckManagedChannel(ctx, client, key, task.ChannelID); err != nil {
			return nil, nil, nil, err
		}
	}

	if strings.TrimSpace(task.ExternalID) == "" {
		return nil, nil, nil, fmt.Errorf("%w: missing external_id for task", ErrInternal)
	}

	if task.ChannelID == 0 {
		return nil, nil, nil, fmt.Errorf("%w: missing channel_id for task", ErrInternal)
	}

	ch, err := s.ChannelService.GetChannel(ctx, task.ChannelID)
	if err != nil {
		return nil, nil, nil, err
	}

	videoKey := ""
	executions, err := client.RequestExecution.Query().
		Where(requestexecution.RequestID(requestID)).
		Order(ent.Desc(requestexecution.FieldID)).
		All(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to query request executions: %w", err)
	}

	for _, execution := range executions {
		if managed && (execution.ProjectID != task.ProjectID || execution.ChannelID != task.ChannelID ||
			execution.ExternalID != task.ExternalID || execution.Status != requestexecution.StatusCompleted) {
			continue
		}
		if strings.TrimSpace(execution.Format) == "" || strings.TrimSpace(execution.ExternalID) == "" {
			continue
		}

		videoKey = execution.Format
		break
	}

	if videoKey == "" {
		if managed {
			return nil, nil, nil, ErrManagedRouteDenied
		}
		switch ch.Type {
		case channel.TypeDoubao:
			videoKey = llm.APIFormatSeedanceVideo.String()
		default:
			videoKey = llm.APIFormatOpenAIVideo.String()
		}
	} else if _, ok := llm.CapableAPIFormats(llm.RequestTypeVideo)[videoKey]; !ok {
		return nil, nil, nil, fmt.Errorf("%w: persisted execution format %q does not support video task operations", ErrInternal, videoKey)
	}

	var outbound transformer.VideoTaskOutbound

	if ch.Outbounds != nil {
		if out, ok := ch.Outbounds[videoKey]; ok {
			outbound, _ = out.(transformer.VideoTaskOutbound)
		}
	}

	if outbound == nil {
		return nil, nil, nil, fmt.Errorf("%w: channel does not support video task operations", ErrInternal)
	}

	return task, ch, outbound, nil
}

// CheckTaskChannelAccess gates a provider task dispatch (including the storage
// worker's download) using the authenticated key or the worker's saved owner.
func (s *VideoService) CheckTaskChannelAccess(ctx context.Context, task *ent.Request) error {
	client := s.RequestService.entFromContext(ctx)
	key, err := videoTaskKey(ctx, client, task)
	if err != nil || key == nil || key.ManagedRecipientID == nil {
		return err
	}
	if !isVideoTaskFormat(task.Format) || strings.TrimSpace(task.ExternalID) == "" {
		return ErrManagedRouteDenied
	}
	if err := CheckManagedChannel(ctx, client, key, task.ChannelID); err != nil {
		return err
	}
	execution, err := client.RequestExecution.Query().Where(
		requestexecution.RequestIDEQ(task.ID), requestexecution.ProjectIDEQ(task.ProjectID),
		requestexecution.ChannelIDEQ(task.ChannelID), requestexecution.ExternalIDEQ(task.ExternalID),
		requestexecution.StatusEQ(requestexecution.StatusCompleted),
		requestexecution.FormatIn(llm.APIFormatOpenAIVideo.String(), llm.APIFormatSeedanceVideo.String(), llm.APIFormatZenmuxVideo.String()),
	).Select(requestexecution.FieldExternalID).Only(ctx)
	if err != nil || execution.ExternalID != task.ExternalID {
		return ErrManagedRouteDenied
	}
	return nil
}

func isVideoTaskFormat(format string) bool {
	switch llm.APIFormat(format) {
	case llm.APIFormatOpenAIVideo, llm.APIFormatSeedanceVideo, llm.APIFormatZenmuxVideo:
		return true
	default:
		return false
	}
}

func videoTaskKey(ctx context.Context, db *ent.Client, task *ent.Request) (*ent.APIKey, error) {
	if key, _ := contexts.GetAPIKey(ctx); key != nil {
		if key.ManagedRecipientID != nil && (key.ID <= 0 || task.APIKeyID != key.ID || task.ProjectID != key.ProjectID) {
			return nil, ErrManagedRouteDenied
		}
		return key, nil
	}
	if task.APIKeyID == 0 {
		return nil, nil // admin-created task
	}
	// Include soft-deleted keys for classification: a deleted managed key
	// must not turn into an unauthenticated worker operation.
	key, err := db.APIKey.Query().Where(apikey.IDEQ(task.APIKeyID), apikey.ProjectIDEQ(task.ProjectID)).
		Select(apikey.FieldID, apikey.FieldKey, apikey.FieldProjectID, apikey.FieldManagedRecipientID).
		Only(schematype.SkipSoftDelete(ctx))
	if err != nil {
		return nil, ErrManagedRouteDenied
	}
	return key, nil
}

func mapVideoStatusToRequestStatus(status string) request.Status {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "succeeded":
		return request.StatusCompleted
	case "failed":
		return request.StatusFailed
	case "queued", "running":
		return request.StatusProcessing
	default:
		return request.StatusProcessing
	}
}
