package orchestrator

import (
	"bytes"
	"net/http"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func nativeUsageTerminal(ev *httpclient.StreamEvent) bool {
	if ev == nil {
		return false
	}
	kind := ev.Type
	if kind == "" {
		kind = gjson.GetBytes(ev.Data, "type").Str
	}
	return kind == "response.completed" || kind == "response.incomplete"
}

// Ordinary compatibility adapters may infer a finish reason from a truncated
// snapshot. A paid native continuation must actually terminate as Responses;
// a [DONE] transport marker, usage, or an empty completion DTO is not proof.
func nativeTerminalEnvelope(root gjson.Result, kind string) bool {
	output := root.Get("output")
	if root.Get("object").Str != "response" || root.Get("id").Str == "" || root.Get("error").Type != gjson.Null || !output.IsArray() || !output.Get("0").Exists() {
		return false
	}
	switch root.Get("status").Str {
	case "completed":
		return (kind == "" || kind == "response.completed") && root.Get("incomplete_details").Type == gjson.Null
	case "incomplete":
		r := root.Get("incomplete_details.reason").Str
		return (kind == "" || kind == "response.incomplete") && (r == "content_filter" || r == "max_output_tokens")
	}
	return false
}

func nativeBadFinal(body []byte) error {
	return &llm.ResponseError{StatusCode: http.StatusBadGateway,
		Detail: llm.ErrorDetail{Type: "invalid_response", Message: "No valid terminal Responses snapshot from the native continuation"},
		Cause:  &httpclient.Error{StatusCode: http.StatusOK, Body: body},
	}
}

type nativeContinuationStream struct {
	streams.Stream[*httpclient.StreamEvent]
	current  *httpclient.StreamEvent
	terminal bool
	err      error
}

func (s *nativeContinuationStream) Next() bool {
	if s.err != nil || !s.Stream.Next() {
		if s.err == nil && !s.terminal {
			s.err = s.Stream.Err()
			if s.err == nil {
				s.err = llm.ErrStreamIncomplete
			}
		}
		return false
	}
	s.current = s.Stream.Current()
	if ev := s.current; ev != nil {
		name := gjson.GetBytes(ev.Data, "type").Str
		terminal := func(s string) bool { return s == "response.completed" || s == "response.incomplete" }
		if terminal(name) || terminal(ev.Type) {
			if name == "" {
				name = ev.Type
			}
			if s.terminal || (ev.Type != "" && ev.Type != name) || !nativeTerminalEnvelope(gjson.GetBytes(ev.Data, "response"), name) {
				s.err = nativeBadFinal(ev.Data)
				return false
			}
			s.terminal = true
		} else if !s.terminal && bytes.Equal(ev.Data, llm.DoneStreamEvent.Data) {
			s.err = llm.ErrStreamIncomplete
			return false
		}
	}
	return true
}

func (s *nativeContinuationStream) Current() *httpclient.StreamEvent { return s.current }
func (s *nativeContinuationStream) Err() error {
	if s.err != nil {
		return s.err
	}
	return s.Stream.Err()
}
