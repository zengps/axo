package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

// managedResponsesChannel validates references before any raw forwarding or
// history replay. Provider IDs and conversations are not gateway identities.
func managedResponsesChannel(ctx context.Context, key *ent.APIKey, body []byte) (int, error) {
	previous, err := managedResponsesReference(body)
	if err != nil || previous == "" {
		return 0, err
	}

	db := ent.FromContext(ctx)
	if db == nil || key.ProjectID <= 0 || key.ID <= 0 {
		return 0, biz.ErrManagedRouteDenied
	}
	prior, err := db.Request.Query().Where(
		request.APIKeyIDEQ(key.ID), request.ProjectIDEQ(key.ProjectID),
		request.ExternalIDEQ(previous), request.ChannelIDNotNil(), request.StatusEQ(request.StatusCompleted),
		request.FormatIn(llm.APIFormatOpenAIResponse.String(), llm.APIFormatOpenAIResponseWebSocket.String()),
	).Select(request.FieldID, request.FieldChannelID, request.FieldExternalID).Only(ctx)
	if err != nil || prior.ChannelID <= 0 || prior.ExternalID != previous {
		return 0, biz.ErrManagedRouteDenied
	}
	// Request.ChannelID alone does not prove which attempt created the reference.
	execution, err := db.RequestExecution.Query().Where(
		requestexecution.RequestIDEQ(prior.ID), requestexecution.ProjectIDEQ(key.ProjectID),
		requestexecution.ChannelIDEQ(prior.ChannelID), requestexecution.ExternalIDEQ(previous),
		requestexecution.StatusEQ(requestexecution.StatusCompleted),
		requestexecution.FormatIn(llm.APIFormatOpenAIResponse.String(), llm.APIFormatOpenAIResponseWebSocket.String()),
	).Select(requestexecution.FieldExternalID).Only(ctx)
	if err != nil || execution.ExternalID != previous {
		return 0, biz.ErrManagedRouteDenied
	}
	return prior.ChannelID, nil
}

func managedResponsesReference(body []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return "", biz.ErrManagedRouteDenied
	}
	var previous string
	var seenPrevious, seenInput bool
	for dec.More() {
		field, err := dec.Token()
		if err != nil {
			return "", biz.ErrManagedRouteDenied
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", biz.ErrManagedRouteDenied
		}
		switch strings.ToLower(field.(string)) {
		case "previous_response_id":
			if seenPrevious || json.Unmarshal(raw, &previous) != nil {
				return "", biz.ErrManagedRouteDenied
			}
			seenPrevious = true
		case "conversation", "prompt":
			if !bytes.Equal(raw, []byte("null")) {
				return "", biz.ErrManagedRouteDenied
			}
		case "input":
			if seenInput || managedInputHasReference(raw) {
				return "", biz.ErrManagedRouteDenied
			}
			seenInput = true
		}
	}
	if _, err := dec.Token(); err != nil {
		return "", biz.ErrManagedRouteDenied
	}
	return previous, nil
}

func managedInputHasReference(raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return true
	}
	for _, item := range items {
		if len(item) == 0 || item[0] != '{' {
			continue
		}
		// Reject any contradictory duplicate type rather than accepting whichever
		// interpretation the gateway or upstream happened to use.
		dec := json.NewDecoder(bytes.NewReader(item))
		_, _ = dec.Token()
		for dec.More() {
			field, err := dec.Token()
			if err != nil {
				return true
			}
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return true
			}
			if strings.EqualFold(field.(string), "type") {
				var kind string
				if json.Unmarshal(value, &kind) != nil || kind == "item_reference" {
					return true
				}
			}
		}
	}
	return false
}
