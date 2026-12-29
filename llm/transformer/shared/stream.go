package shared

import (
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/streams"
)

// CompleteStream emits one completion marker only after a semantic terminal and
// a clean source drain. EOF alone, including after delivered content, is failure.
func CompleteStream(source streams.Stream[*llm.Response]) streams.Stream[*llm.Response] {
	return &completionStream{source: source}
}

type completionStream struct {
	source   streams.Stream[*llm.Response]
	current  *llm.Response
	terminal bool
	finished bool
	err      error
}

func (s *completionStream) Next() bool {
	if s.finished || s.err != nil {
		return false
	}
	for s.source.Next() {
		response := s.source.Current()
		if response == nil {
			continue
		}
		if response.Error != nil {
			s.err = response.Error
			return false
		}
		if response == llm.DoneResponse || response.Object == "[DONE]" {
			s.terminal = true
			continue
		}
		for _, choice := range response.Choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				s.terminal = true
			}
		}
		s.current = response
		return true
	}
	s.finished = true
	if s.err = s.source.Err(); s.err != nil {
		return false
	}
	if !s.terminal {
		s.err = llm.ErrStreamIncomplete
		return false
	}
	s.current = llm.DoneResponse
	return true
}

func (s *completionStream) Current() *llm.Response { return s.current }
func (s *completionStream) Err() error             { return s.err }
func (s *completionStream) Close() error           { return s.source.Close() }
