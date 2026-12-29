package axo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// RequiresEgress reports whether a channel's saved axo settings require an
// account-bound transport. An uninitialized runtime is an error: callers must
// not silently use the shared/default client when axo has not started.
func RequiresEgress(ch *ent.Channel) (bool, error) {
	if _, err := activeStore(); err != nil {
		return false, err
	}
	return needsAccount(ChannelConfigFor(ch)), nil
}

// AcquireExecutor resolves and pins one credential-bound transport generation.
// The returned release is tied to the returned executor's completed exchange:
// non-streaming Do releases after the response body has been consumed, while
// DoStream releases only when its stream is closed.
func AcquireExecutor(target EgressTarget) (pipeline.Executor, func(), error) {
	s, err := activeStore()
	if err != nil {
		return nil, nil, err
	}
	config, _, _, err := ResolveEgressConfig(target)
	if err != nil {
		return nil, nil, err
	}
	s.mu.RLock()
	if s.closed || s.registry == nil {
		s.mu.RUnlock()
		return nil, nil, ErrNotInitialized
	}
	client, release, err := s.registry.Acquire(config)
	s.mu.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	exec := &acquiredExecutor{client: httpclient.NewHttpClientWithClient(client), release: release,
		meter:      s.traffic.meter(config.ChannelID, config.ProxyURL != ""),
		customBody: config.StandardResponsesURL == "" && config.Persona != "none",
		fixed:      serverStrict(target.Channel), standard: config.StandardResponsesURL != ""}
	return s.observeAttempt(exec, config.ChannelID, config.ProxyURL), release, nil
}

// CustomizeExecutor is the executor-facing integration point for the normal
// orchestrator. It never returns the shared executor for a protected channel;
// failures are represented by an executor that returns errors, because the
// pipeline's historical customization interface cannot return an error.
func CustomizeExecutor(ch *ent.Channel, target EgressTarget, fallback pipeline.Executor) pipeline.Executor {
	channelID := 0
	if ch != nil {
		channelID = ch.ID
	}
	required, err := RequiresEgress(ch)
	if err != nil {
		return egressSetupFailure(ch, fmt.Errorf("axo egress is unavailable for channel %d: %w", channelID, err))
	}
	if !required {
		return fallback
	}
	target.Channel = ch
	executor, _, err := AcquireExecutor(target)
	if err != nil {
		return egressSetupFailure(ch, fmt.Errorf("axo egress refused channel %d: %w", channelID, err))
	}
	return executor
}

func serverStrict(ch *ent.Channel) bool {
	return runtime.GOOS == "linux" && ChannelConfigFor(ch).Isolation == IsolationStrict
}

// No request left the gateway. The retry engine must not repair a broken
// binding, missing runtime or unsupported persona by selecting a different key.
func egressSetupFailure(ch *ent.Channel, err error) pipeline.Executor {
	if runtime.GOOS == "linux" && Protected(ch) {
		err = localEgressRefusal{err}
	}
	return &errorExecutor{err: err}
}

type localEgressRefusal struct{ error }

func (e localEgressRefusal) Unwrap() error      { return e.error }
func (localEgressRefusal) NonRetryable() bool   { return true }
func (localEgressRefusal) LocalAdmission() bool { return true }

// Keep the original network error or provider response (including Retry-After)
// for diagnostics. This is not a local admission error and does not opt out
// of the configured upstream error presentation policy.
type fixedExitFailure struct{ error }

func (e fixedExitFailure) Unwrap() error    { return e.error }
func (fixedExitFailure) NonRetryable() bool { return true }

// An explicitly selected standard API route is single-dispatch. The pipeline
// should retain the actual provider status, body and headers, not translate a
// 401 into a fresh attempt with a different key or channel.
type standardResponsesFailure struct{ fixedExitFailure }

func (standardResponsesFailure) PreserveHTTPError() bool { return true }

func (e *acquiredExecutor) attemptError(err error) error {
	if err != nil && e.standard {
		return standardResponsesFailure{fixedExitFailure{err}}
	}
	if err == nil || !e.fixed {
		return err
	}
	if raw, ok := errors.AsType[*httpclient.Error](err); ok {
		switch raw.StatusCode {
		case http.StatusProxyAuthRequired, http.StatusUnavailableForLegalReasons:
			return fixedExitFailure{err}
		default:
			// A provider failure belongs to this channel. Its fixed transport
			// does not own the retry policy for other authorized channels.
			return err
		}
	}
	if isProxyConnectRefusal(err) {
		return fixedExitFailure{err}
	}
	// Transient transport failures (EOF, connection reset, dial/TLS timeout,
	// unreachable proxy) must remain retryable so the group can fail over to
	// another channel with its own strict egress binding.
	return err
}

func isProxyConnectRefusal(err error) bool {
	if err == nil {
		return false
	}
	inner := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		inner = urlErr.Err
	}
	if errors.Is(inner, io.EOF) || errors.Is(inner, io.ErrUnexpectedEOF) ||
		errors.Is(inner, context.Canceled) || errors.Is(inner, context.DeadlineExceeded) {
		return false
	}
	var opErr *net.OpError
	if errors.As(inner, &opErr) {
		return false
	}
	msg := strings.TrimSpace(inner.Error())
	if msg == http.StatusText(http.StatusForbidden) ||
		msg == http.StatusText(http.StatusProxyAuthRequired) ||
		strings.Contains(msg, "proxyconnect") && (strings.Contains(msg, "Forbidden") || strings.Contains(msg, "Proxy Authentication Required")) {
		return true
	}
	if strings.HasPrefix(msg, "wire: proxy CONNECT returned ") {
		status := strings.TrimPrefix(msg, "wire: proxy CONNECT returned ")
		return strings.HasPrefix(status, "403") || strings.HasPrefix(status, "407")
	}
	return false
}

type acquiredExecutor struct {
	client     *httpclient.HttpClient
	release    func()
	fixed      bool
	standard   bool
	meter      httpclient.BodyMeter
	customBody bool
}

func (e *acquiredExecutor) meterContext(ctx context.Context) context.Context {
	if e.meter == nil {
		return ctx
	}
	return httpclient.WithBodyMeter(ctx, e.meter, e.customBody)
}

var _ pipeline.Executor = (*acquiredExecutor)(nil)

func (e *acquiredExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	response, err := e.client.Do(e.meterContext(ctx), request)
	// HttpClient.Do consumes and closes the native response body before return.
	e.release()
	return response, e.attemptError(err)
}

func (e *acquiredExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	stream, err := e.client.DoStream(e.meterContext(ctx), request)
	if err != nil {
		e.release()
		return nil, e.attemptError(err)
	}
	return &releaseOnCloseStream{Stream: stream, release: e.release, standard: e.standard}, nil
}

type releaseOnCloseStream struct {
	streams.Stream[*httpclient.StreamEvent]
	release  func()
	once     sync.Once
	standard bool
}

func (s *releaseOnCloseStream) Err() error {
	err := s.Stream.Err()
	if err != nil && s.standard {
		return standardResponsesFailure{fixedExitFailure{err}}
	}
	return err
}

func (s *releaseOnCloseStream) Close() error {
	err := s.Stream.Close()
	s.once.Do(s.release)
	return err
}

// errorExecutor prevents the pipeline's customization interface from silently
// reverting to a shared client after strict/identity setup failed.
type errorExecutor struct{ err error }

var _ pipeline.Executor = (*errorExecutor)(nil)

func (e *errorExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	return nil, e.err
}

func (e *errorExecutor) DoStream(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return nil, e.err
}
