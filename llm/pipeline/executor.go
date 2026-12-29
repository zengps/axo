package pipeline

import (
	"context"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

// Executor interface for making HTTP requests.
//
// The Executor interface defines the methods for executing HTTP requests and handling streaming responses.
type Executor interface {
	// Do executes a HTTP request and returns a HTTP response.
	Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error)

	// DoStream a HTTP request with streaming response
	DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error)
}

// PinnedAttempt admits one already-transformed generation on its original
// route, with a separate execution record and without selecting a key again.
type PinnedAttempt func(context.Context) (*httpclient.Request, Executor, error)

// PinnedRecovery can only originate at the provider dispatch boundary, with
// proof of an explicit refusal before any business output. Returning nil, nil
// declines recovery terminally; an error cannot authorize ordinary retries.
type PinnedRecovery interface {
	error
	RecoverPinned(context.Context) (PinnedAttempt, error)
}
