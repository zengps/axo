package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// net.Pipe keeps the real HTTP upgrade and masked WebSocket frames inside the
// synctest bubble: no listener, database, upstream, or wall-clock waits.
type responsesHoldPipeWriter struct {
	*httptest.ResponseRecorder
	conn   net.Conn
	reader *bufio.Reader
}

func (w *responsesHoldPipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(w.reader, bufio.NewWriter(w.conn)), nil
}

func newResponsesHoldPipe(t *testing.T, ctx context.Context, path string, service *biz.SystemService, timeout time.Duration, process responsesWebSocketProcessFunc) (*websocket.Conn, <-chan struct{}) {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Errorf("Responses WebSocket handler panicked: %v", recovered)
			}
		}()
		reader := bufio.NewReader(server)
		request, err := http.ReadRequest(reader)
		if err != nil {
			t.Errorf("read upgrade: %v", err)
			return
		}
		router := gin.New()
		router.GET(path, func(c *gin.Context) {
			serveResponsesWebSocket(c, timeout, service, process, nil)
		})
		writer := &responsesHoldPipeWriter{ResponseRecorder: httptest.NewRecorder(), conn: server, reader: reader}
		router.ServeHTTP(writer, request.WithContext(ctx))
	}()
	dialer := websocket.Dialer{NetDialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	conn, response, err := dialer.DialContext(ctx, "ws://fixture.invalid"+path, nil)
	if response != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	return conn, done
}

func responsesHoldService(t *testing.T, hold bool, seconds int) *biz.SystemService {
	t.Helper()
	service := &biz.SystemService{Cache: xcache.NewMemoryWithOptions[ent.System](0, 0)}
	setResponsesHoldPolicy(t, service, hold, seconds)
	return service
}

func setResponsesHoldPolicy(t *testing.T, service *biz.SystemService, hold bool, seconds int) {
	t.Helper()
	value := fmt.Sprintf(`{"omp_error_interception":true,"hold_on_total_failure":%t,"hold_max_wait_seconds":%d}`, hold, seconds)
	require.NoError(t, service.Cache.Set(context.Background(), "system:"+biz.SystemKeyRetryPolicy, ent.System{Value: value}))
}

func responsesHoldAPIContext() context.Context {
	return contexts.WithSource(contexts.WithAPIKey(context.Background(), &ent.APIKey{ID: 987654}), entrequest.SourceAPI)
}

func writeResponsesHoldTurn(t *testing.T, conn *websocket.Conn, lane, input string) {
	t.Helper()
	frame := fmt.Sprintf(`{"type":"response.create","stream_id":%q,"model":"fixture","input":%q}`, lane, input)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(frame)))
}

func readResponsesHoldEvent(t *testing.T, conn *websocket.Conn, eventType, lane string) []byte {
	t.Helper()
	_, data, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, eventType, gjson.GetBytes(data, "type").String())
	require.Equal(t, lane, gjson.GetBytes(data, "stream_id").String())
	return data
}

func responsesHoldSuccess() orchestrator.ChatCompletionResult {
	return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"resp_fixture","status":"completed"}`)}}
}

func TestResponsesWebSocketHoldScopeUsesConstructedFramePath(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path         string
		ctx          context.Context
		hold         bool
		wantA, wantB bool
	}{
		{"ordinary key", "/v1/responses", responsesHoldAPIContext(), true, true, true},
		{"default API source", "/v1/responses", contexts.WithAPIKey(context.Background(), &ent.APIKey{ID: 7}), true, true, true},
		{"no authentication", "/v1/responses", context.Background(), true, false, false},
		{"panel test", "/v1/responses", contexts.WithSource(responsesHoldAPIContext(), entrequest.SourceTest), true, false, false},
		{"monitor", "/v1/responses", contexts.WithSource(responsesHoldAPIContext(), entrequest.SourceMonitor), true, false, false},
		{"A without B", "/v1/responses", responsesHoldAPIContext(), false, true, false},
		{"noncanonical entrypoint", "/responses", responsesHoldAPIContext(), true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := responsesHoldService(t, tc.hold, 1)
				requests := make(chan *httpclient.Request, 1)
				conn, _ := newResponsesHoldPipe(t, tc.ctx, tc.path, service, time.Minute, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					requests <- request
					return responsesHoldSuccess(), nil
				})
				// An idle upgrade does not consume the first turn's allowance.
				time.Sleep(2 * time.Second)
				writeResponsesHoldTurn(t, conn, "scope", "hello")
				readResponsesHoldEvent(t, conn, "response.completed", "scope")
				request := <-requests
				require.Equal(t, http.MethodPost, request.Method)
				require.Equal(t, tc.path, request.Path)
				require.Equal(t, tc.path, request.RawRequest.URL.Path)
				ctx := request.RawRequest.Context()
				require.True(t, shared.IsResponsesWebSocket(ctx))
				require.Equal(t, tc.wantA, orchestrator.IsErrorInterceptionRequest(ctx, request.Path, service))
				require.Equal(t, tc.wantB, orchestrator.IsHoldRequest(ctx, request.Path, service))
				require.Equal(t, tc.wantB, orchestrator.HasRequestHold(ctx))
				require.False(t, orchestrator.HasRequestHold(tc.ctx))
			})
		})
	}
}

func TestResponsesWebSocketHoldWindowsAreIndependentPerTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := responsesHoldService(t, true, 1)
		started := make(chan context.Context, 2)
		conn, _ := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, 10*time.Second, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			started <- ctx
			<-ctx.Done()
			return orchestrator.ChatCompletionResult{}, context.Cause(ctx)
		})
		writeResponsesHoldTurn(t, conn, "first", "hello")
		first := <-started
		time.Sleep(500 * time.Millisecond)
		writeResponsesHoldTurn(t, conn, "second", "hello")
		second := <-started
		time.Sleep(500 * time.Millisecond)
		readResponsesHoldEvent(t, conn, "error", "first")
		require.ErrorIs(t, context.Cause(first), context.DeadlineExceeded)
		require.NoError(t, second.Err())
		time.Sleep(500 * time.Millisecond)
		readResponsesHoldEvent(t, conn, "error", "second")
		require.ErrorIs(t, context.Cause(second), context.DeadlineExceeded)
		// A failed turn neither cancels the upgrade nor lends its deadline to the next turn.
		writeResponsesHoldTurn(t, conn, "third", "hello")
		third := <-started
		require.NoError(t, third.Err())
		time.Sleep(time.Second)
		readResponsesHoldEvent(t, conn, "error", "third")
		require.ErrorIs(t, context.Cause(third), context.DeadlineExceeded)
	})
}

func TestResponsesWebSocketHoldCanceledQueueDrainsWithoutMisattributingSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := responsesHoldService(t, false, 1)
		started := make(chan string, 2)
		release := make(chan struct{})
		conn, _ := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, 0, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			input := gjson.GetBytes(request.Body, "input").String()
			started <- input
			if input == "first" {
				select {
				case <-release:
				case <-ctx.Done():
					return orchestrator.ChatCompletionResult{}, ctx.Err()
				}
			}
			return responsesHoldSuccess(), nil
		})
		writeResponsesHoldTurn(t, conn, "fifo", "first")
		require.Equal(t, "first", <-started)
		setResponsesHoldPolicy(t, service, true, 1)
		// Expired turns retain a bounded FIFO position until their predecessor
		// finishes, but cannot emit an error or lend their turn to a successor.
		for range responsesWebSocketMaxPending - 2 {
			writeResponsesHoldTurn(t, conn, "fifo", "expired")
		}
		synctest.Wait()
		time.Sleep(time.Second)
		setResponsesHoldPolicy(t, service, false, 1)
		writeResponsesHoldTurn(t, conn, "fifo", "third")
		synctest.Wait()
		require.Empty(t, started, "canceled middle turns must not let the successor overtake the first")
		close(release)
		readResponsesHoldEvent(t, conn, "response.completed", "fifo")
		_, frame, err := conn.ReadMessage()
		require.True(t, websocket.IsCloseError(err, websocket.CloseAbnormalClosure), "expected silent queue expiry, got frame %s and error %v", frame, err)
		require.Empty(t, started, "the successor cannot complete the expired turn")
	})
}

func TestResponsesWebSocketHoldExpiresWaitingForActiveSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := responsesHoldService(t, false, 1)
		started := make(chan string, responsesWebSocketMaxActive+1)
		release := make(chan struct{})
		conn, done := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, 0, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			started <- gjson.GetBytes(request.Body, "input").String()
			select {
			case <-release:
				return responsesHoldSuccess(), nil
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		})
		for i := range responsesWebSocketMaxActive {
			lane := fmt.Sprintf("active-%d", i)
			writeResponsesHoldTurn(t, conn, lane, lane)
			require.Equal(t, lane, <-started)
		}
		setResponsesHoldPolicy(t, service, true, 1)
		writeResponsesHoldTurn(t, conn, "queued", "expired")
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Empty(t, started)
		setResponsesHoldPolicy(t, service, false, 1)
		writeResponsesHoldTurn(t, conn, "queued", "replacement")
		synctest.Wait()
		require.Empty(t, started)
		close(release)
		for range responsesWebSocketMaxActive {
			_, frame, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, "response.completed", gjson.GetBytes(frame, "type").String())
			require.Contains(t, gjson.GetBytes(frame, "stream_id").String(), "active-")
		}
		_, frame, err := conn.ReadMessage()
		require.True(t, websocket.IsCloseError(err, websocket.CloseAbnormalClosure), "expected silent queue expiry, got frame %s and error %v", frame, err)
		require.Empty(t, started, "expired and newly arriving turns must not start")
		<-done
	})
}

func TestResponsesWebSocketHoldPreservesOrdinaryTurnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := responsesHoldService(t, false, 0)
		started := make(chan context.Context, 1)
		conn, _ := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, time.Second, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			started <- ctx
			<-ctx.Done()
			return orchestrator.ChatCompletionResult{}, context.Cause(ctx)
		})
		writeResponsesHoldTurn(t, conn, "timeout", "hello")
		ctx := <-started
		time.Sleep(time.Second)
		readResponsesHoldEvent(t, conn, "error", "timeout")
		require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	})
}

func TestResponsesWebSocketHoldBypassesOrdinaryTurnTimeout(t *testing.T) {
	for _, seconds := range []int{0, 10} {
		t.Run(fmt.Sprintf("hold-%d", seconds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := responsesHoldService(t, true, seconds)
				started := make(chan context.Context, 1)
				release := make(chan struct{})
				conn, _ := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, time.Second, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					started <- ctx
					select {
					case <-release:
						return responsesHoldSuccess(), nil
					case <-ctx.Done():
						return orchestrator.ChatCompletionResult{}, context.Cause(ctx)
					}
				})
				writeResponsesHoldTurn(t, conn, "hold-timeout", "hello")
				ctx := <-started
				time.Sleep(2 * time.Second)
				require.NoError(t, ctx.Err(), "hold must outlive the ordinary request timeout")
				close(release)
				readResponsesHoldEvent(t, conn, "response.completed", "hold-timeout")
				require.NoError(t, ctx.Err())
			})
		})
	}
}

func TestResponsesWebSocketHoldLeavesWarmupOutsideWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := responsesHoldService(t, true, 1)
		started := make(chan context.Context, 1)
		conn, _ := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, 0, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			started <- ctx
			return responsesHoldSuccess(), nil
		})
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"warmup","model":"fixture","generate":false,"input":"hello"}`)))
		readResponsesHoldEvent(t, conn, "response.created", "warmup")
		readResponsesHoldEvent(t, conn, "response.in_progress", "warmup")
		completed := readResponsesHoldEvent(t, conn, "response.completed", "warmup")
		require.Empty(t, started)
		time.Sleep(2 * time.Second)
		frame := fmt.Sprintf(`{"type":"response.create","stream_id":"warmup","previous_response_id":%q,"input":"continue"}`, gjson.GetBytes(completed, "response.id").String())
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(frame)))
		readResponsesHoldEvent(t, conn, "response.completed", "warmup")
		require.True(t, orchestrator.HasRequestHold(<-started))
	})
}

type responsesHoldBlockingStream struct {
	ctx      context.Context
	ready    chan struct{}
	release  chan struct{}
	closed   chan struct{}
	returned bool
}

func (s *responsesHoldBlockingStream) Next() bool {
	if s.returned {
		return false
	}
	s.returned = true
	close(s.ready)
	select {
	case <-s.release:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *responsesHoldBlockingStream) Current() *httpclient.StreamEvent {
	return &httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_fixture","status":"completed"}}`)}
}

func (s *responsesHoldBlockingStream) Err() error { return s.ctx.Err() }

func (s *responsesHoldBlockingStream) Close() error {
	close(s.closed)
	return nil
}

func TestResponsesWebSocketHoldCleanupIncludesStreamAndQueuedTurns(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect-%t", disconnect), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := responsesHoldService(t, true, 0)
				stream := &responsesHoldBlockingStream{ready: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
				calls := 0
				conn, done := newResponsesHoldPipe(t, responsesHoldAPIContext(), "/v1/responses", service, 0, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					calls++
					stream.ctx = ctx
					return orchestrator.ChatCompletionResult{ChatCompletionStream: stream}, nil
				})
				writeResponsesHoldTurn(t, conn, "stream", "first")
				<-stream.ready
				time.Sleep(10 * time.Second)
				require.NoError(t, stream.ctx.Err(), "Process returning a stream must not clean up the turn")
				if disconnect {
					for range responsesWebSocketMaxPending - 1 {
						writeResponsesHoldTurn(t, conn, "stream", "queued")
					}
					synctest.Wait()
					require.NoError(t, conn.Close())
					<-done
				} else {
					close(stream.release)
					readResponsesHoldEvent(t, conn, "response.completed", "stream")
				}
				<-stream.closed
				synctest.Wait()
				require.Equal(t, 1, calls)
				require.ErrorIs(t, stream.ctx.Err(), context.Canceled)
			})
		})
	}
}

func TestResponsesWebSocketHoldCancellationWinsReadyQueueAndActiveSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := responsesHoldService(t, true, 1)
		ctx, cancel := context.WithCancel(responsesHoldAPIContext())
		cancel()
		calls := 0
		dispatcher := newResponsesWebSocketDispatcher(ctx, cancel, nil, nil,
			httptest.NewRequest(http.MethodGet, "/v1/responses", nil).WithContext(ctx), 0, service,
			func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
				calls++
				return responsesHoldSuccess(), nil
			}, nil)
		lane, err := dispatcher.lane("canceled")
		require.Nil(t, err)
		for range responsesWebSocketMaxPending {
			require.True(t, dispatcher.reserve())
			dispatcher.dispatch(lane, "canceled", true, []byte(`{"type":"response.create","model":"fixture","input":"hello"}`))
		}
		dispatcher.wait()
		require.Zero(t, calls)
		require.Empty(t, dispatcher.pending)
		require.Empty(t, dispatcher.active)
	})
}

func TestResponsesWebSocketTransportDrainRejectsNewArrivals(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect-%t", disconnect), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan string, responsesWebSocketMaxPending)
				healthyContext := make(chan context.Context, 1)
				releaseFailure := make(chan struct{})
				releaseHealthy := make(chan struct{})
				conn, done := newResponsesHoldPipe(t, context.Background(), "/v1/responses", nil, time.Minute, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					input := gjson.GetBytes(request.Body, "input").String()
					started <- input
					switch input {
					case "fail":
						select {
						case <-releaseFailure:
							return orchestrator.ChatCompletionResult{}, errors.Join(orchestrator.ErrClientTransportOnly, errors.New("private quota"))
						case <-ctx.Done():
							return orchestrator.ChatCompletionResult{}, ctx.Err()
						}
					case "healthy-first":
						healthyContext <- ctx
						select {
						case <-releaseHealthy:
						case <-ctx.Done():
							return orchestrator.ChatCompletionResult{}, ctx.Err()
						}
					}
					return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(fmt.Sprintf(`{"id":%q,"status":"completed"}`, input))}}, nil
				})
				writeResponsesHoldTurn(t, conn, "failed", "fail")
				require.Equal(t, "fail", <-started)
				writeResponsesHoldTurn(t, conn, "healthy", "healthy-first")
				require.Equal(t, "healthy-first", <-started)
				ctx := <-healthyContext
				writeResponsesHoldTurn(t, conn, "failed", "failed-successor")
				writeResponsesHoldTurn(t, conn, "healthy", "healthy-queued")
				synctest.Wait()
				close(releaseFailure)
				synctest.Wait()
				require.NoError(t, ctx.Err(), "a failed turn must not cancel another lane")
				// The read loop remains live for control frames and disconnects, but
				// no new application turn can extend the bounded drain snapshot.
				for range responsesWebSocketMaxPending + 1 {
					writeResponsesHoldTurn(t, conn, "late", "not-admitted")
				}
				require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, []byte("ignored during drain")))
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"invalid"}`)))
				synctest.Wait()
				require.Empty(t, started)
				if disconnect {
					require.NoError(t, conn.Close())
					<-done
					require.ErrorIs(t, ctx.Err(), context.Canceled)
					require.Empty(t, started, "disconnect must cancel queued work")
					return
				}
				close(releaseHealthy)
				for _, input := range []string{"healthy-first", "healthy-queued"} {
					event := readResponsesHoldEvent(t, conn, "response.completed", "healthy")
					require.Equal(t, input, gjson.GetBytes(event, "response.id").String())
				}
				_, frame, err := conn.ReadMessage()
				require.True(t, websocket.IsCloseError(err, websocket.CloseAbnormalClosure), "expected transport failure, got frame %s and error %v", frame, err)
				<-done
				require.Equal(t, "healthy-queued", <-started)
				require.Empty(t, started)
			})
		})
	}
}
