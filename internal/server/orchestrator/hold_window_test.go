package orchestrator

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

const (
	holdPrelude = `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n"
	holdFirst   = `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"first"}}]}` + "\n\n"
	holdLast    = `data: {"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"last"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
)

// Exercise the real HTTP transport, blocked response-body read and SSE decoder.
// Dial never leaves net.Pipe. Returning from the script closes the peer; when
// the script waits in io.Copy, only canceling/closing the actual socket wakes it.
func holdPipeClient(t *testing.T, script func(net.Conn)) (*httpclient.HttpClient, <-chan struct{}) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = peer.Close()
	})
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext:       func(context.Context, string, string) (net.Conn, error) { return client, nil },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer peer.Close()
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("synthetic peer panicked: %v", r)
			}
		}()
		r, err := http.ReadRequest(bufio.NewReader(peer))
		if err != nil {
			t.Errorf("read synthetic request: %v", err)
			return
		}
		_, err = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if err != nil {
			t.Errorf("read synthetic body: %v", err)
			return
		}
		if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n"); err == nil {
			script(peer)
		}
	}()
	return httpclient.NewHttpClientWithClient(&http.Client{Transport: transport}), done
}

func TestHoldWindowBlockedAfterPrelude(t *testing.T) {
	for _, tc := range []struct {
		name       string
		raw        bool
		metadata   int
		disconnect bool
	}{
		{"before_hold", false, 1, false},
		{"direct_cancel", false, 1, true},
		{"fanout_reader", true, 1, true},
		{"fanout_backpressure", true, 70, false}, // no raw consumer before handoff; queue capacity is 64
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				start := time.Now()
				ctx, h := newHoldRecoveryFixture(t, parent, 1)
				wantElapsed := time.Second
				var wantErr error = context.DeadlineExceeded
				if tc.disconnect {
					wantElapsed = 100 * time.Millisecond
					wantErr = errors.New("client disconnected")
					defer time.AfterFunc(wantElapsed, func() { cancel(wantErr) }).Stop()
				}
				candidate := duduFailoverCandidate(t, 1, "http://fixture.invalid/v1", channel.TypeOpenai)
				candidate.Channel.Settings = channelWithLimit(1, "fixture", 1, 0).Settings
				candidate.Channel.Settings.PassThroughBody = new(tc.raw)
				state, inbound, outbound, executor := newDuduFailoverFixture(t, candidate)
				h.state, h.outbound = state, outbound.PersistentOutboundTransformer
				upstream, peerDone := holdPipeClient(t, func(peer net.Conn) {
					_, _ = io.WriteString(peer, strings.Repeat(holdPrelude, tc.metadata))
					_, _ = io.Copy(io.Discard, peer)
				})
				executor.doStream = func(ctx context.Context, req *httpclient.Request, _ int) (streams.Stream[*httpclient.StreamEvent], error) {
					return upstream.DoStream(ctx, req)
				}
				limiter := NewChannelLimiterManager()
				tracking := &trackingLLM{}
				p := pipeline.NewFactory(executor).Pipeline(inbound, outbound,
					pipeline.WithResponseTimeouts(20*time.Millisecond, 0), pipeline.WithRetry(1, 1, 0),
					pipeline.WithExhaustedRecovery(h.recover), pipeline.WithOutputReady(h.outputReady),
					pipeline.WithMiddlewares(applyPassThroughStream(h.outbound, nil), applyPassThroughRequestBody(h.outbound, nil),
						tracking, withChannelLimiter(h.outbound, limiter, nil), captureRawProviderStream(h.outbound, nil)))
				result, err := p.Process(ctx, buildTestRequest("fixture", "fixture", true))
				require.ErrorIs(t, err, wantErr)
				require.Nil(t, result, "no metadata from the stalled stream can be handed to the caller")
				require.Equal(t, wantElapsed, time.Since(start))
				require.Positive(t, tracking.eventCount(), "a normalized role-only event passed the first-event guard")
				require.Equal(t, []int{1}, executor.calls)
				require.Zero(t, limiter.ActiveAttempts(1))
				inFlight, waiting, ok := limiter.Stats(1)
				require.True(t, ok)
				require.Zero(t, inFlight)
				require.Zero(t, waiting)
				if tc.raw {
					require.NotNil(t, state.RawStreamCh)
					for range state.RawStreamCh { // producer must close both channels before this attempt is released
					}
				}
				<-peerDone
			})
		})
	}
}

func TestHoldWindowOrdinaryRetryAndRecoveryUseAdmissionTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, h := newHoldRecoveryFixture(t, t.Context(), 1)
		time.Sleep(200 * time.Millisecond) // before entering the pipeline
		state, inbound, outbound, executor := newDuduFailoverFixture(t, configuredHoldCandidate(t, 1, false))
		h.state, h.outbound = state, outbound.PersistentOutboundTransformer
		h.initialDelay = time.Second
		executor.do = func(context.Context, *httpclient.Request, int) (*httpclient.Response, error) {
			time.Sleep(200 * time.Millisecond)
			return nil, &httpclient.Error{StatusCode: http.StatusServiceUnavailable}
		}
		p := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithExhaustedRecovery(h.recover), pipeline.WithRetry(0, 1, 250*time.Millisecond))
		result, err := p.Process(ctx, buildTestRequest("fixture", "fixture", false))
		require.Nil(t, result)
		require.Equal(t, http.StatusServiceUnavailable, ExtractStatusCodeFromError(err))
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, []int{1, 1}, executor.calls)
		require.Equal(t, 850*time.Millisecond, time.Since(start), "only 150ms remain; no recovery attempt fits")
	})
}

func TestHoldWindowHandoffDistinguishesLiveFromInternalStream(t *testing.T) {
	for _, live := range []bool{true, false} {
		name := "internal_aggregation"
		if live {
			name = "live_after_recovery"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, h := newHoldRecoveryFixture(t, t.Context(), 1)
				candidate := duduFailoverCandidate(t, 1, "http://fixture.invalid/v1", channel.TypeOpenai)
				candidate.Channel.Policies.Stream = objects.CapabilityPolicyRequire
				state, inbound, outbound, executor := newDuduFailoverFixture(t, candidate)
				h.state, h.outbound = state, outbound.PersistentOutboundTransformer
				h.selectCandidates = pipeline.OnLlmRequest("refresh", func(_ context.Context, req *llm.Request) (*llm.Request, error) {
					state.ChannelModelsCandidates = []*ChannelModelsCandidate{candidate}
					return req, nil
				})
				tail := make(chan struct{})
				releaseTail := sync.OnceFunc(func() { close(tail) })
				defer releaseTail()
				upstream, peerDone := holdPipeClient(t, func(peer net.Conn) {
					_, _ = io.WriteString(peer, holdPrelude+holdFirst)
					if live {
						<-tail // an implementation buffering the whole turn cannot get past this barrier
						_, _ = io.WriteString(peer, holdLast)
					} else {
						_, _ = io.Copy(io.Discard, peer)
					}
				})
				executor.doStream = func(ctx context.Context, req *httpclient.Request, _ int) (streams.Stream[*httpclient.StreamEvent], error) {
					if len(executor.calls) == 1 {
						return nil, &httpclient.Error{StatusCode: http.StatusServiceUnavailable}
					}
					return upstream.DoStream(ctx, req)
				}
				slowHandoff := pipeline.OnInboundRawStream("slow-handoff", func(_ context.Context, s streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
					if live {
						time.Sleep(2 * time.Second) // past deadline, after pre-read has accepted content
					}
					return s, nil
				})
				p := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithExhaustedRecovery(h.recover), pipeline.WithOutputReady(h.outputReady), pipeline.WithMiddlewares(slowHandoff))
				result, err := p.Process(ctx, buildTestRequest("fixture", "fixture", live))
				if !live {
					require.ErrorIs(t, err, context.DeadlineExceeded, "private chunks of a non-stream response do not commit it")
					require.Nil(t, result)
					require.Equal(t, time.Second, time.Since(start))
				} else {
					require.NoError(t, err)
					s := result.EventStream
					defer s.Close()
					require.True(t, s.Next())
					require.Equal(t, "assistant", gjson.GetBytes(s.Current().Data, "choices.0.delta.role").String())
					require.True(t, s.Next())
					require.Equal(t, "first", gjson.GetBytes(s.Current().Data, "choices.0.delta.content").String())
					time.Sleep(3 * time.Second)
					require.NoError(t, context.Cause(ctx))
					require.False(t, CancelActiveWait(h.id), "an owner cancel cannot overtake output handoff")
					releaseTail()
					var rest []string
					for s.Next() {
						data := s.Current().Data
						if string(data) == "[DONE]" {
							rest = append(rest, "[DONE]")
						} else {
							rest = append(rest, gjson.GetBytes(data, "choices.0.delta.content").String())
						}
					}
					require.NoError(t, s.Err())
					require.Equal(t, []string{"last", "[DONE]"}, rest)
				}
				require.Equal(t, []int{1, 1}, executor.calls, "one failed attempt, one delivered attempt, no replay")
				<-peerDone
			})
		})
	}
}

func TestHoldRegistrySeparatesConcurrentTurnsOfOneExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := contexts.WithRequestID(t.Context(), "one-upgrade-id")
		ctxA, a := newHoldRecoveryFixture(t, exchange, 1)
		ctxB, b := newHoldRecoveryFixture(t, exchange, 1)
		a.start(ctxA)
		a.register(time.Now(), ErrNoAvailableCandidates)
		b.start(ctxB)
		b.register(time.Now(), ErrNoAvailableCandidates)
		require.NotEqual(t, a.id, b.id)
		require.False(t, CancelActiveWait("one-upgrade-id"))
		require.True(t, CancelActiveWait(a.id))
		require.ErrorIs(t, context.Cause(ctxA), ErrHoldCanceled)
		a.finish()
		require.False(t, CancelActiveWait(a.id))
		require.NoError(t, ctxB.Err())
		_, ok := holdRecoveryActiveWait(b.id)
		require.True(t, ok)
		require.True(t, CancelActiveWait(b.id))
		require.ErrorIs(t, context.Cause(ctxB), ErrHoldCanceled)
		require.NoError(t, exchange.Err())
	})
}

func TestHoldWindowHandoffRetainsCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		ctx, h := newHoldRecoveryFixture(t, parent, 1)
		require.NoError(t, h.outputReady(ctx))
		time.Sleep(1500 * time.Millisecond)
		require.NoError(t, ctx.Err(), "the pre-output timer was disarmed")
		time.Sleep(500 * time.Millisecond)
		<-ctx.Done()
		require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded, "the caller's independent deadline still applies")
	})
}
