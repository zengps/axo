package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestFinalRetryAfterSurvivesProtocolNormalization(t *testing.T) {
	for _, tc := range []struct {
		status, presented int
		value, want       string
	}{
		{429, 429, "1800", "1800"},
		{503, 503, "Wed, 02 Dec 2026 16:20:00 GMT", "Wed, 02 Dec 2026 16:20:00 GMT"},
		{429, 429, "private-provider-diagnostic", ""},
		{403, 403, "300", ""},
		{429, 400, "300", ""},
	} {
		raw := &httpclient.Error{StatusCode: tc.status, Headers: http.Header{"Retry-After": {tc.value}}}
		normalized := pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: tc.status, Cause: raw})
		require.Equal(t, tc.want, finalRetryAfter(normalized, tc.presented))
	}
}

func setupUpstreamErrorPolicyTest(t *testing.T, policy biz.UpstreamErrorPolicy) (context.Context, *biz.SystemService) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=1")
	t.Cleanup(func() {
		_ = client.Close()
	})

	ctx := ent.NewContext(authz.WithTestBypass(t.Context()), client)
	systemService := biz.NewSystemService(biz.SystemServiceParams{})
	err := systemService.SetRetryPolicy(ctx, &biz.RetryPolicy{
		Enabled:                 true,
		MaxChannelRetries:       3,
		MaxSingleChannelRetries: 2,
		RetryDelayMs:            1000,
		LoadBalancerStrategy:    biz.LoadBalancerStrategyAdaptive,
		UpstreamErrorPolicy:     policy,
	})
	require.NoError(t, err)

	return ctx, systemService
}

// errorAfterStream emits items then returns an error.
type errorAfterStream struct {
	items []*httpclient.StreamEvent
	idx   int
	err   error
}

func (s *errorAfterStream) Next() bool {
	if s.idx < len(s.items) {
		return true
	}

	return false
}

func (s *errorAfterStream) Current() *httpclient.StreamEvent {
	item := s.items[s.idx]
	s.idx++

	return item
}

func (s *errorAfterStream) Err() error {
	if s.idx >= len(s.items) {
		return s.err
	}

	return nil
}

func (s *errorAfterStream) Close() error { return nil }

type trackingStream struct {
	items   []*httpclient.StreamEvent
	idx     int
	current *httpclient.StreamEvent
}

func (s *trackingStream) Next() bool {
	if s.idx >= len(s.items) {
		return false
	}

	s.current = s.items[s.idx]
	s.idx++

	return true
}

func (s *trackingStream) Current() *httpclient.StreamEvent { return s.current }
func (s *trackingStream) Err() error                       { return nil }
func (s *trackingStream) Close() error                     { return nil }

type delayedStream struct {
	delay   time.Duration
	event   *httpclient.StreamEvent
	current *httpclient.StreamEvent
	done    bool
}

func (s *delayedStream) Next() bool {
	if s.done {
		return false
	}

	time.Sleep(s.delay)
	s.current = s.event
	s.done = true

	return true
}

func (s *delayedStream) Current() *httpclient.StreamEvent { return s.current }
func (s *delayedStream) Err() error                       { return nil }
func (s *delayedStream) Close() error                     { return nil }

type blockingStream struct {
	nextStarted  chan struct{}
	nextReleased chan struct{}
	nextReturned chan struct{}
}

func (s *blockingStream) Next() bool {
	close(s.nextStarted)
	<-s.nextReleased
	close(s.nextReturned)

	return false
}

func (s *blockingStream) Current() *httpclient.StreamEvent { return nil }
func (s *blockingStream) Err() error                       { return nil }
func (s *blockingStream) Close() error                     { return nil }

type blockingEventStream struct {
	event        *httpclient.StreamEvent
	nextStarted  chan struct{}
	nextReleased chan struct{}
	current      *httpclient.StreamEvent
	done         bool
}

func (s *blockingEventStream) Next() bool {
	if s.done {
		return false
	}

	close(s.nextStarted)
	<-s.nextReleased
	s.current = s.event
	s.done = true

	return true
}

func (s *blockingEventStream) Current() *httpclient.StreamEvent { return s.current }
func (s *blockingEventStream) Err() error                       { return nil }
func (s *blockingEventStream) Close() error                     { return nil }

type failingResponseWriter struct {
	gin.ResponseWriter

	err    error
	writes int
}

func (w *failingResponseWriter) Write(_ []byte) (int, error) {
	w.writes++

	return 0, w.err
}

func (w *failingResponseWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

type heartbeatFailingResponseWriter struct {
	gin.ResponseWriter

	err    error
	failed chan struct{}
}

func (w *heartbeatFailingResponseWriter) Write(_ []byte) (int, error) {
	select {
	case w.failed <- struct{}{}:
	default:
	}

	return 0, w.err
}

func (w *heartbeatFailingResponseWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

type flushFailingResponseWriter struct {
	*httptest.ResponseRecorder

	err error
}

func (w *flushFailingResponseWriter) FlushError() error {
	return w.err
}

type deadlineTrackingResponseWriter struct {
	gin.ResponseWriter

	deadlines      []time.Time
	operations     []string
	deadlineActive bool
}

func (w *deadlineTrackingResponseWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	w.deadlineActive = !deadline.IsZero()
	if w.deadlineActive {
		w.operations = append(w.operations, "deadline:set")
	} else {
		w.operations = append(w.operations, "deadline:clear")
	}

	return nil
}

func (w *deadlineTrackingResponseWriter) Write(data []byte) (int, error) {
	w.operations = append(w.operations, fmt.Sprintf("write:%t", w.deadlineActive))

	return w.ResponseWriter.Write(data)
}

func (w *deadlineTrackingResponseWriter) WriteString(data string) (int, error) {
	w.operations = append(w.operations, fmt.Sprintf("write:%t", w.deadlineActive))

	return w.ResponseWriter.WriteString(data)
}

func (w *deadlineTrackingResponseWriter) Flush() {
	_ = w.FlushError()
}

func (w *deadlineTrackingResponseWriter) FlushError() error {
	w.operations = append(w.operations, fmt.Sprintf("flush:%t", w.deadlineActive))
	w.ResponseWriter.Flush()

	return nil
}

func activeWriteDeadlineCount(deadlines []time.Time) int {
	count := 0
	for _, deadline := range deadlines {
		if !deadline.IsZero() {
			count++
		}
	}

	return count
}

func requireProtectedSSEWrites(t *testing.T, writer *deadlineTrackingResponseWriter) {
	t.Helper()
	require.NotEmpty(t, writer.operations)
	require.NotContains(t, writer.operations, "write:false")
	require.NotContains(t, writer.operations, "flush:false")
	require.False(t, writer.deadlineActive)
}

func TestWriteSSEStream_Success(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Type: "", Data: []byte(`{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)},
		{Type: "", Data: []byte(`[DONE]`)},
	}
	stream := streams.SliceStream(events)

	WriteSSEStream(c, stream)

	body := w.Body.String()
	assert.Contains(t, body, `{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)
	assert.Contains(t, body, `[DONE]`)
}

func TestWriteSSEStream_WriteErrorStopsConsuming(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Writer = &failingResponseWriter{
		ResponseWriter: c.Writer,
		err:            errors.New("write failed"),
	}
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	stream := &trackingStream{items: []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"1"}`)},
		{Data: []byte(`[DONE]`)},
	}}

	WriteSSEStream(c, stream)

	require.Equal(t, 1, stream.idx)
}

func TestWriteSSEStream_FlushErrorStopsBeforeConsuming(t *testing.T) {
	w := &flushFailingResponseWriter{
		ResponseRecorder: httptest.NewRecorder(),
		err:              errors.New("flush failed"),
	}
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	stream := &trackingStream{items: []*httpclient.StreamEvent{{Data: []byte(`[DONE]`)}}}

	WriteSSEStream(c, stream)

	require.Zero(t, stream.idx)
}

func TestWriteSSEStream_OpenAIHeartbeat(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	deadlineWriter := &deadlineTrackingResponseWriter{ResponseWriter: c.Writer}
	c.Writer = deadlineWriter
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	stream := &delayedStream{
		delay: 25 * time.Millisecond,
		event: &httpclient.StreamEvent{Data: []byte(`[DONE]`)},
	}

	writeSSEStream(c, stream, FormatStreamError, SSEKeepAliveConfig{
		Enabled:  true,
		Interval: 5 * time.Millisecond,
	}, sseHeartbeatOpenAI)

	body := w.Body.String()
	require.Contains(t, body, ": keep-alive\n\n")
	require.Contains(t, body, "data: [DONE]\n\n")
	activeDeadlines := activeWriteDeadlineCount(deadlineWriter.deadlines)
	require.GreaterOrEqual(t, activeDeadlines, 3)
	require.GreaterOrEqual(t, len(deadlineWriter.deadlines)-activeDeadlines, activeDeadlines)
	requireProtectedSSEWrites(t, deadlineWriter)
}

func TestWriteSSEStream_AnthropicHeartbeat(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	stream := &delayedStream{
		delay: 25 * time.Millisecond,
		event: &httpclient.StreamEvent{Type: "message_stop", Data: []byte(`{"type":"message_stop"}`)},
	}

	writeSSEStream(c, stream, FormatStreamError, SSEKeepAliveConfig{
		Enabled:  true,
		Interval: 5 * time.Millisecond,
	}, sseHeartbeatAnthropic)

	body := w.Body.String()
	require.Contains(t, body, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
	require.Contains(t, body, "event:message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func TestWriteSSEStream_HeartbeatWriteErrorWaitsForReader(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	failingWriter := &heartbeatFailingResponseWriter{
		ResponseWriter: c.Writer,
		err:            errors.New("broken pipe"),
		failed:         make(chan struct{}, 1),
	}
	c.Writer = failingWriter

	stream := &blockingStream{
		nextStarted:  make(chan struct{}),
		nextReleased: make(chan struct{}),
		nextReturned: make(chan struct{}),
	}

	done := make(chan struct{})
	go func() {
		writeSSEStreamWithHeartbeat(c, stream, FormatStreamError, time.Millisecond, sseHeartbeatOpenAI)
		close(done)
	}()

	select {
	case <-failingWriter.failed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for heartbeat write failure")
	}

	select {
	case <-stream.nextStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for stream reader")
	}

	select {
	case <-done:
		t.Fatal("writer returned before the stream reader stopped")
	case <-time.After(10 * time.Millisecond):
	}

	close(stream.nextReleased)

	select {
	case <-stream.nextReturned:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for stream reader to stop")
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE writer")
	}
}

func TestWriteSSEStream_CanceledContextDrainsHeartbeatReader(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)

	stream := &blockingEventStream{
		event:        &httpclient.StreamEvent{Data: []byte(`[DONE]`)},
		nextStarted:  make(chan struct{}),
		nextReleased: make(chan struct{}),
	}

	done := make(chan struct{})
	go func() {
		writeSSEStreamWithHeartbeat(c, stream, FormatStreamError, time.Hour, sseHeartbeatOpenAI)
		close(done)
	}()

	select {
	case <-stream.nextStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for stream reader")
	}

	cancel()
	close(stream.nextReleased)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for canceled SSE writer")
	}

	assert.Contains(t, w.Body.String(), "data: [DONE]\n\n")
	assert.NotContains(t, w.Body.String(), "keep-alive")
}

func TestWriteSSEStream_DefaultHasNoHeartbeat(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	stream := &delayedStream{
		delay: 10 * time.Millisecond,
		event: &httpclient.StreamEvent{Data: []byte(`[DONE]`)},
	}

	WriteSSEStream(c, stream)

	require.NotContains(t, w.Body.String(), "keep-alive")
}

func TestWriteSSEStream_CanceledContextStillDrainsBufferedEvents(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Type: "", Data: []byte(`{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)},
		{Type: "", Data: []byte(`[DONE]`)},
	}
	stream := streams.SliceStream(events)

	WriteSSEStream(c, stream)

	body := w.Body.String()
	assert.Contains(t, body, `{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)
	assert.Contains(t, body, `[DONE]`)
	assert.NotContains(t, body, `"error"`)
}

func TestWriteSSEStream_DeadlineReportsErrorAtDrainLimit(t *testing.T) {
	tests := []struct {
		name      string
		keepAlive SSEKeepAliveConfig
	}{
		{name: "without heartbeat"},
		{
			name: "with heartbeat",
			keepAlive: SSEKeepAliveConfig{
				Enabled:  true,
				Interval: time.Hour,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			ctx, cancel := context.WithTimeout(context.Background(), 0)
			defer cancel()
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)

			events := make([]*httpclient.StreamEvent, maxStreamEventsAfterCancel+1)
			for i := range events {
				events[i] = &httpclient.StreamEvent{Data: []byte(`{"id":"draining"}`)}
			}
			stream := &trackingStream{items: events}

			writeSSEStream(c, stream, FormatStreamError, tt.keepAlive, sseHeartbeatOpenAI)

			parsed := parseSSEErrorEvent(t, w.Body.String())
			errorField := parsed["error"].(map[string]any)
			assert.Contains(t, errorField["message"], context.DeadlineExceeded.Error())
		})
	}
}

func TestWriteSSEStream_ErrorFormatsAsJSON(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	streamErr := errors.New("upstream connection reset")
	stream := &errorAfterStream{
		items: []*httpclient.StreamEvent{
			{Type: "", Data: []byte(`{"id":"1","choices":[{"delta":{"content":"He"}}]}`)},
		},
		err: streamErr,
	}

	WriteSSEStream(c, stream)

	body := w.Body.String()

	// The error event should be JSON-formatted, not a plain string
	assert.Contains(t, body, "event:error")

	// Extract the data line from the error event
	lines := strings.Split(body, "\n")

	var errorData string

	foundError := false

	for i, line := range lines {
		if strings.HasPrefix(line, "event:error") {
			foundError = true
			// The next line should be the data
			if i+1 < len(lines) {
				errorData = strings.TrimPrefix(lines[i+1], "data:")
			}

			break
		}
	}

	require.True(t, foundError, "should contain an error event")
	require.NotEmpty(t, errorData, "error event should have data")

	// Parse the JSON error
	var errObj map[string]any

	err := json.Unmarshal([]byte(errorData), &errObj)
	require.NoError(t, err, "error data should be valid JSON: %s", errorData)

	// Verify structure
	errorField, ok := errObj["error"].(map[string]any)
	require.True(t, ok, "should have 'error' field")
	assert.Equal(t, "upstream connection reset", errorField["message"])
	assert.Equal(t, "server_error", errorField["type"])
	_, hasCode := errorField["code"]
	assert.True(t, hasCode)
}

func TestWriteSSEStream_HttpClientError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	httpErr := &httpclient.Error{
		StatusCode: 429,
		Body:       []byte(`{"error":{"message":"Rate limit exceeded","type":"rate_limit_error"}}`),
	}
	stream := &errorAfterStream{err: httpErr}

	WriteSSEStream(c, stream)

	body := w.Body.String()

	// Extract error data
	lines := strings.Split(body, "\n")

	var errorData string

	for i, line := range lines {
		if strings.HasPrefix(line, "event:error") {
			if i+1 < len(lines) {
				errorData = strings.TrimPrefix(lines[i+1], "data:")
			}

			break
		}
	}

	require.NotEmpty(t, errorData)

	var errObj map[string]any

	err := json.Unmarshal([]byte(errorData), &errObj)
	require.NoError(t, err)

	errorField, ok := errObj["error"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "Rate limit exceeded", errorField["message"])
	assert.Equal(t, "rate_limit_error", errorField["type"])
	assert.Empty(t, errorField["code"])
}

func TestWriteSSEStream_CustomErrorFormatter(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	streamErr := errors.New("custom error")
	stream := &errorAfterStream{err: streamErr}

	customFormatter := func(_ context.Context, err error) any {
		return gin.H{"custom_error": err.Error()}
	}

	WriteSSEStreamWithErrorFormatter(c, stream, customFormatter)

	body := w.Body.String()
	lines := strings.Split(body, "\n")

	var errorData string

	for i, line := range lines {
		if strings.HasPrefix(line, "event:error") {
			if i+1 < len(lines) {
				errorData = strings.TrimPrefix(lines[i+1], "data:")
			}

			break
		}
	}

	require.NotEmpty(t, errorData)

	var errObj map[string]any

	err := json.Unmarshal([]byte(errorData), &errObj)
	require.NoError(t, err)
	assert.Equal(t, "custom error", errObj["custom_error"])
}

func TestWriteSSEStream_NoError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	stream := streams.SliceStream([]*httpclient.StreamEvent{
		{Type: "", Data: []byte(`[DONE]`)},
	})

	WriteSSEStream(c, stream)

	body := w.Body.String()
	assert.NotContains(t, body, "event:error")
}

func TestWriteBinaryStream(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	stream := streams.SliceStream([]*httpclient.StreamEvent{
		{Type: "audio/mpeg", Data: []byte{0x01, 0x02}},
		{Type: "audio/mpeg", Data: []byte{0x03, 0x04, 0x05}},
	})

	WriteBinaryStream(c, stream)

	require.Equal(t, "audio/mpeg", w.Header().Get("Content-Type"))
	require.Equal(t, []byte{0x01, 0x02, 0x03, 0x04, 0x05}, w.Body.Bytes())
}

func TestWriteBinaryStream_ErrorBeforeFirstChunkReturnsJSON(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	stream := &errorAfterStream{
		err: &httpclient.Error{
			StatusCode: http.StatusTooManyRequests,
			Body:       []byte(`{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":"rate_limit"},"request_id":"req_1"}`),
		},
	}

	WriteBinaryStream(c, stream)

	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))

	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	errorField, ok := body["error"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "rate_limit_error", errorField["type"])
	require.Equal(t, "rate_limit", errorField["code"])
	require.Equal(t, "req_1", body["request_id"])
}

func TestWriteBinaryStream_WriteErrorStopsConsuming(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	failingWriter := &failingResponseWriter{
		ResponseWriter: c.Writer,
		err:            errors.New("broken pipe"),
	}
	c.Writer = failingWriter

	stream := &trackingStream{
		items: []*httpclient.StreamEvent{
			{Type: "audio/mpeg", Data: []byte{0x01}},
			{Type: "audio/mpeg", Data: []byte{0x02}},
		},
	}

	WriteBinaryStream(c, stream)

	require.Equal(t, 1, failingWriter.writes)
	require.Equal(t, 1, stream.idx)
	require.Empty(t, w.Body.Bytes())
}

func TestFormatStreamError_PlainError(t *testing.T) {
	err := errors.New("something went wrong")
	result := FormatStreamError(context.Background(), err)

	data, marshalErr := json.Marshal(result)
	require.NoError(t, marshalErr)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))

	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, "something went wrong", errorField["message"])
	assert.Equal(t, "server_error", errorField["type"])
	assert.Equal(t, "", errorField["code"])
}

func TestFormatStreamError_HttpClientError(t *testing.T) {
	httpErr := &httpclient.Error{
		StatusCode: 500,
		Body:       []byte(`{"error":{"message":"Internal server error","type":"internal_error"}}`),
	}
	result := FormatStreamError(context.Background(), httpErr)

	data, marshalErr := json.Marshal(result)
	require.NoError(t, marshalErr)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))

	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, "Internal server error", errorField["message"])
	assert.Equal(t, "internal_error", errorField["type"])
	assert.Equal(t, "", errorField["code"])
}

func TestFormatStreamError_QuotaExhaustedError(t *testing.T) {
	quotaErr := orchestrator.NewQuotaExhaustedError("gpt-4")
	result := FormatStreamError(context.Background(), quotaErr)

	data, marshalErr := json.Marshal(result)
	require.NoError(t, marshalErr)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))

	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, "all channels quota exhausted for model gpt-4", errorField["message"])
	assert.Equal(t, "quota_exhausted", errorField["type"])
	assert.Equal(t, "quota_exhausted", errorField["code"])
}

func TestWrapQuotaExhaustedAsResponseError_QuotaError(t *testing.T) {
	quotaErr := orchestrator.NewQuotaExhaustedError("gpt-4")
	result := wrapQuotaExhaustedAsResponseError(quotaErr)

	respErr := &llm.ResponseError{}
	ok := errors.As(result, &respErr)
	require.True(t, ok, "should convert to *llm.ResponseError")
	assert.Equal(t, http.StatusServiceUnavailable, respErr.StatusCode)
	assert.Equal(t, "all channels quota exhausted for model gpt-4", respErr.Detail.Message)
	assert.Equal(t, "quota_exhausted", respErr.Detail.Type)
	assert.Equal(t, "quota_exhausted", respErr.Detail.Code)
}

func TestWrapQuotaExhaustedAsResponseError_OtherError(t *testing.T) {
	otherErr := errors.New("something else")
	result := wrapQuotaExhaustedAsResponseError(otherErr)
	assert.Equal(t, otherErr, result, "non-quota errors should pass through unchanged")
}

func TestPlaygroundHandleError_QuotaExhausted_Returns503(t *testing.T) {
	handlers := &PlaygroundHandlers{}

	quotaErr := orchestrator.NewQuotaExhaustedError("gpt-4")
	errResp := handlers.HandleError(quotaErr)

	assert.Equal(t, http.StatusServiceUnavailable, errResp.Status)
	assert.Equal(t, http.StatusServiceUnavailable, errResp.Error.Code)
	assert.Equal(t, "all channels quota exhausted for model gpt-4", errResp.Error.Message)
}

func TestPlaygroundHandleError_OtherError_Returns500(t *testing.T) {
	handlers := &PlaygroundHandlers{}

	otherErr := errors.New("something else")
	errResp := handlers.HandleError(otherErr)

	assert.Equal(t, http.StatusInternalServerError, errResp.Status)
}

func TestFormatStreamError_LlmResponseError_PassesCodeAndRequestID(t *testing.T) {
	respErr := &llm.ResponseError{
		Detail: llm.ErrorDetail{
			Code:      "1311",
			Message:   "当前订阅套餐暂未开放GPT-6权限",
			Type:      "permission_error",
			RequestID: "202603112254417d15bd26697445b0",
		},
	}

	result := FormatStreamError(context.Background(), respErr)
	data, marshalErr := json.Marshal(result)
	require.NoError(t, marshalErr)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))

	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, "当前订阅套餐暂未开放GPT-6权限", errorField["message"])
	assert.Equal(t, "permission_error", errorField["type"])
	assert.Equal(t, "1311", errorField["code"])
	assert.Equal(t, "202603112254417d15bd26697445b0", parsed["request_id"])
}

func TestApplyUpstreamErrorPolicy_CustomMessage(t *testing.T) {
	ctx, systemService := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{
		Mode:          biz.UpstreamErrorModeCustom,
		CustomMessage: "模型服务暂时不可用，请稍后再试",
	})

	rawErr := &httpclient.Error{
		StatusCode: http.StatusTooManyRequests,
		Body:       []byte(`{"error":{"message":"raw provider secret","type":"rate_limit_error","code":"provider_rate_limit"},"request_id":"req_123"}`),
	}

	err := applyUpstreamErrorPolicy(ctx, pipeline.WrapUpstreamError(rawErr), systemService)

	respErr := &llm.ResponseError{}
	require.True(t, errors.As(err, &respErr))
	assert.Equal(t, http.StatusTooManyRequests, respErr.StatusCode)
	assert.Equal(t, "模型服务暂时不可用，请稍后再试", respErr.Detail.Message)
	assert.Equal(t, "rate_limit_error", respErr.Detail.Type)
	assert.Equal(t, "provider_rate_limit", respErr.Detail.Code)
	assert.Equal(t, "req_123", respErr.Detail.RequestID)
	assert.NotContains(t, respErr.Error(), "raw provider secret")
}

func TestApplyUpstreamErrorPolicy_PassthroughByDefault(t *testing.T) {
	ctx, systemService := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{
		Mode: biz.UpstreamErrorModePassthrough,
	})

	rawErr := errors.New("raw upstream error")

	err := applyUpstreamErrorPolicy(ctx, rawErr, systemService)

	assert.Equal(t, rawErr, err)
}

func TestApplyUpstreamErrorPolicy_DoesNotRewriteLocalResponseError(t *testing.T) {
	ctx, systemService := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{
		Mode:          biz.UpstreamErrorModeCustom,
		CustomMessage: "模型服务暂时不可用，请稍后再试",
	})

	localErr := &llm.ResponseError{
		StatusCode: http.StatusForbidden,
		Detail: llm.ErrorDetail{
			Code:    "quota_exceeded",
			Message: "API key quota exceeded",
			Type:    "quota_exceeded_error",
		},
	}

	err := applyUpstreamErrorPolicy(ctx, localErr, systemService)

	assert.Equal(t, localErr, err)
}

// An upstream that ends at EOF without a terminal event produces no stream error,
// so the client must be told explicitly instead of reading a truncated generation
// as a successful completion.
func TestWriteSSEStream_IncompleteStreamReportsErrorToClient(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	// Deltas only: no finish_reason, no usage, no [DONE].
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"1","choices":[{"delta":{"role":"assistant"}}]}`)},
		{Data: []byte(`{"id":"1","choices":[{"delta":{"reasoning_content":"The"}}]}`)},
	}

	WriteSSEStream(c, streams.SliceStream(events))

	body := w.Body.String()
	require.Contains(t, body, "event:error")
	require.Contains(t, body, orchestrator.ErrStreamIncomplete.Error())
}

func TestWriteSSEStream_IncompleteStreamReportsErrorWithHeartbeat(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)},
	}

	writeSSEStream(c, streams.SliceStream(events), FormatStreamError, SSEKeepAliveConfig{
		Enabled:  true,
		Interval: time.Hour,
	}, sseHeartbeatOpenAI)

	body := w.Body.String()
	require.Contains(t, body, "event:error")
	require.Contains(t, body, orchestrator.ErrStreamIncomplete.Error())
}

// Gemini generateContent streams terminate with candidates[].finishReason and
// never send [DONE]. Treating that as incomplete appends a trailing error that
// Gemini SDKs surface as StreamException.
func TestWriteSSEStream_GeminiFinishReasonIsNotIncomplete(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello"}]}}]}`)},
		{Data: []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"world!"}]},"finishReason":"STOP"}]}`)},
	}

	WriteSSEStream(c, streams.SliceStream(events))

	body := w.Body.String()
	require.NotContains(t, body, "event:error")
	require.NotContains(t, body, orchestrator.ErrStreamIncomplete.Error())
}

// A stream that carries finish_reason but no [DONE] is already complete; clients
// commonly close right after that chunk, so it must not be flagged as incomplete.
func TestWriteSSEStream_FinishReasonWithoutDoneIsNotIncomplete(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)},
		{Data: []byte(`{"id":"1","choices":[{"delta":{},"finish_reason":"stop"}]}`)},
	}

	WriteSSEStream(c, streams.SliceStream(events))

	body := w.Body.String()
	require.NotContains(t, body, "event:error")
	require.NotContains(t, body, orchestrator.ErrStreamIncomplete.Error())
}

func TestWriteSSEStream_CompletedStreamReportsNoError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)},
		{Data: []byte(`[DONE]`)},
	}

	WriteSSEStream(c, streams.SliceStream(events))

	body := w.Body.String()
	require.Contains(t, body, "[DONE]")
	require.NotContains(t, body, "event:error")
}

// Anthropic streams terminate with message_stop rather than [DONE].
func TestWriteSSEStream_MessageStopIsNotIncomplete(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Type: "content_block_delta", Data: []byte(`{"type":"content_block_delta"}`)},
		{Type: "message_stop", Data: []byte(`{"type":"message_stop"}`)},
	}

	WriteSSEStream(c, streams.SliceStream(events))

	body := w.Body.String()
	require.NotContains(t, body, "event:error")
}

// parseSSEErrorEvent extracts the JSON payload of the first "error" SSE event.
func parseSSEErrorEvent(t *testing.T, body string) map[string]any {
	t.Helper()

	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "event:error") {
			continue
		}

		require.Less(t, i+1, len(lines), "error event should have a data line")

		var parsed map[string]any

		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[i+1], "data:")), &parsed))

		return parsed
	}

	require.FailNow(t, "no error event found", body)

	return nil
}

func TestFormatStreamError_FallsBackToContextRequestID(t *testing.T) {
	ctx := contexts.WithRequestID(context.Background(), "req_gateway_1")

	data, err := json.Marshal(FormatStreamError(ctx, errors.New("boom")))
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, "req_gateway_1", parsed["request_id"])

	// An upstream request id still wins over the gateway one.
	respErr := &llm.ResponseError{Detail: llm.ErrorDetail{Message: "m", RequestID: "req_upstream"}}

	data, err = json.Marshal(FormatStreamError(ctx, respErr))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, "req_upstream", parsed["request_id"])

	// No id anywhere keeps the field empty instead of failing.
	data, err = json.Marshal(FormatStreamError(context.Background(), errors.New("boom")))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, "", parsed["request_id"])
}

// An upstream that drops the connection after content was delivered must surface as a
// classified upstream error (stable code, 502 semantics), not as a bare "unexpected EOF".
func TestWriteSSEStream_TransportErrorIsClassified(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil).
		WithContext(contexts.WithRequestID(context.Background(), "req_gateway_2"))

	stream := &errorAfterStream{
		items: []*httpclient.StreamEvent{
			{Data: []byte(`{"id":"1","choices":[{"delta":{"content":"He"}}]}`)},
		},
		err: fmt.Errorf("read body: %w", io.ErrUnexpectedEOF),
	}

	WriteSSEStream(c, stream)

	parsed := parseSSEErrorEvent(t, w.Body.String())
	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, orchestrator.ErrTypeUpstreamError, errorField["type"])
	assert.Equal(t, orchestrator.ErrCodeUpstreamStreamInterrupted, errorField["code"])
	assert.Contains(t, errorField["message"], "unexpected EOF")
	assert.Equal(t, "req_gateway_2", parsed["request_id"])
}

func TestWriteSSEStream_ServerDeadlineReportsErrorToClient(t *testing.T) {
	tests := []struct {
		name      string
		streamErr error
	}{
		{name: "transport reports canceled", streamErr: context.Canceled},
		{name: "transport reports no error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			deadlineWriter := &deadlineTrackingResponseWriter{ResponseWriter: c.Writer}
			c.Writer = deadlineWriter
			ctx, cancel := context.WithTimeout(context.Background(), 0)
			defer cancel()
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)

			WriteSSEStream(c, &errorAfterStream{err: tt.streamErr})

			parsed := parseSSEErrorEvent(t, w.Body.String())
			errorField := parsed["error"].(map[string]any)
			assert.Contains(t, errorField["message"], context.DeadlineExceeded.Error())
			activeDeadlines := activeWriteDeadlineCount(deadlineWriter.deadlines)
			require.Equal(t, 2, activeDeadlines)
			require.GreaterOrEqual(t, len(deadlineWriter.deadlines)-activeDeadlines, activeDeadlines)
			requireProtectedSSEWrites(t, deadlineWriter)
		})
	}
}

func TestWriteSSEStream_SubstantiveErrorWinsDeadlineRace(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	streamErr := fmt.Errorf("read body: %w", io.ErrUnexpectedEOF)

	WriteSSEStream(c, &errorAfterStream{err: streamErr})

	parsed := parseSSEErrorEvent(t, w.Body.String())
	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, orchestrator.ErrCodeUpstreamStreamInterrupted, errorField["code"])
	assert.Contains(t, errorField["message"], io.ErrUnexpectedEOF.Error())
}

func TestWriteSSEStream_SubstantiveFailureAfterTerminalIsNotSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	stream := &errorAfterStream{
		items: []*httpclient.StreamEvent{{Data: []byte("[DONE]")}},
		err:   io.ErrUnexpectedEOF,
	}

	WriteSSEStream(c, stream)

	require.Contains(t, w.Body.String(), "[DONE]")
	require.Contains(t, w.Body.String(), "event:error")
	require.Contains(t, w.Body.String(), orchestrator.ErrCodeUpstreamStreamInterrupted)
}

func TestWriteSSEStream_RefreshesWriteDeadline(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	deadlineWriter := &deadlineTrackingResponseWriter{ResponseWriter: c.Writer}
	c.Writer = deadlineWriter
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	stream := streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("[DONE]")}})

	WriteSSEStream(c, stream)

	require.NotEmpty(t, deadlineWriter.deadlines)
	activeDeadlines := activeWriteDeadlineCount(deadlineWriter.deadlines)
	require.Equal(t, 2, activeDeadlines)
	require.GreaterOrEqual(t, len(deadlineWriter.deadlines)-activeDeadlines, activeDeadlines)
	requireProtectedSSEWrites(t, deadlineWriter)
	for _, deadline := range deadlineWriter.deadlines {
		if !deadline.IsZero() {
			assert.WithinDuration(t, time.Now().Add(sseWriteTimeout), deadline, time.Second)
		}
	}
}

func TestWriteSSEStream_IncompleteStreamErrorIsClassified(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"1","choices":[{"delta":{"content":"Hi"}}]}`)},
	}

	WriteSSEStream(c, streams.SliceStream(events))

	parsed := parseSSEErrorEvent(t, w.Body.String())
	errorField := parsed["error"].(map[string]any)
	assert.Equal(t, orchestrator.ErrCodeUpstreamStreamInterrupted, errorField["code"])
	assert.Contains(t, errorField["message"], orchestrator.ErrStreamIncomplete.Error())
}

// Hidden/custom policies rewrite the message but must keep the classification so
// clients can still tell an interrupted stream from other upstream failures.
func TestUpstreamErrorStream_HiddenModeKeepsTransportErrorCode(t *testing.T) {
	ctx, systemService := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{
		Mode: biz.UpstreamErrorModeHidden,
	})

	inner := &errorAfterStream{err: io.ErrUnexpectedEOF}
	stream := newUpstreamErrorStream(ctx, inner, systemService)
	require.False(t, stream.Next())

	err := stream.Err()

	respErr := &llm.ResponseError{}
	require.True(t, errors.As(err, &respErr))
	assert.Equal(t, http.StatusBadGateway, respErr.StatusCode)
	assert.Equal(t, orchestrator.ErrTypeUpstreamError, respErr.Detail.Type)
	assert.Equal(t, orchestrator.ErrCodeUpstreamStreamInterrupted, respErr.Detail.Code)
	assert.Equal(t, biz.DefaultUpstreamErrorMessage, respErr.Detail.Message)
	assert.NotContains(t, respErr.Detail.Message, "unexpected EOF")
}

func TestUpstreamErrorStream_PassthroughClassifiesTransportError(t *testing.T) {
	ctx, systemService := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{
		Mode: biz.UpstreamErrorModePassthrough,
	})

	inner := &errorAfterStream{err: llm.ErrStreamIncomplete}
	stream := newUpstreamErrorStream(ctx, inner, systemService)
	require.False(t, stream.Next())

	err := stream.Err()
	require.True(t, errors.Is(err, llm.ErrStreamIncomplete))

	respErr := &llm.ResponseError{}
	require.True(t, errors.As(err, &respErr))
	assert.Equal(t, orchestrator.ErrCodeUpstreamStreamInterrupted, respErr.Detail.Code)
	assert.Contains(t, respErr.Detail.Message, llm.ErrStreamIncomplete.Error())

	// Non-transport errors are passed through untouched.
	plain := errors.New("boom")
	stream = newUpstreamErrorStream(ctx, &errorAfterStream{err: plain}, systemService)
	require.False(t, stream.Next())
	assert.Equal(t, plain, stream.Err())
}

func TestUpstreamErrorPolicy_ColdCacheCrossFormatFailure(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom} {
		t.Run(mode, func(t *testing.T) {
			adminCtx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "fixture unavailable"})
			ctx := authz.NewAPIKeyContext(ent.NewContext(t.Context(), ent.FromContext(adminCtx)), 1, 1)
			wantMessage := biz.DefaultUpstreamErrorMessage
			if mode == biz.UpstreamErrorModeCustom {
				wantMessage = "fixture unavailable"
			}
			for _, inbound := range []transformer.Inbound{anthropic.NewInboundTransformer(), openai.NewInboundTransformer(), responses.NewInboundTransformer()} {
				for _, status := range []int{0, http.StatusBadRequest} {
					service.InvalidateSystemValueCaches(adminCtx, biz.SystemKeyRetryPolicy)
					raw := &llm.ResponseError{
						StatusCode: status,
						Detail:     llm.ErrorDetail{Type: "invalid_request_error", Message: "fixture upstream failure", Code: "fixture_code"},
					}
					if status != 0 {
						raw.Cause = &httpclient.Error{StatusCode: status, Body: []byte(`{"error":{"message":"fixture upstream failure"}}`)}
					}
					// This is the same upstream marker returned after all candidates fail.
					err := fmt.Errorf("last candidate: %w", pipeline.WrapUpstreamError(raw))
					presented := transformOrchestratorError(ctx, err, &orchestrator.ChatCompletionOrchestrator{Inbound: inbound, SystemService: service})
					require.Equal(t, http.StatusBadRequest, presented.StatusCode)
					require.Contains(t, string(presented.Body), wantMessage)
					require.NotContains(t, string(presented.Body), "fixture upstream failure")
					require.Equal(t, status, raw.StatusCode)
					require.Equal(t, "fixture upstream failure", orchestrator.ExtractErrorMessage(raw))
				}
			}
			_, err := ent.FromContext(ctx).System.Query().All(ctx)
			require.Error(t, err, "presentation policy lookup must not grant caller settings access")
		})
	}
}

func TestUpstreamErrorPolicy_InBandFailureEvents(t *testing.T) {
	fixtures := []*httpclient.StreamEvent{
		{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"fixture upstream failure"},"request_id":"fixture-id"}`)},
		{Data: []byte(`{"error":{"type":"invalid_request_error","message":"fixture upstream failure"}}`)},
		{Type: "error", Data: []byte(`{"type":"error","message":"fixture upstream failure","code":"fixture_code"}`)},
		{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"message":"fixture upstream failure","code":"fixture_code"},"output":[]}}`)},
		{Type: "error", Data: []byte("fixture upstream failure")},
	}
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom, biz.UpstreamErrorModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "fixture unavailable"})
			for _, event := range fixtures {
				raw := string(event.Data)
				stream := newUpstreamErrorStream(ctx, streams.SliceStream([]*httpclient.StreamEvent{event}), service)
				require.True(t, stream.Next())
				presented := stream.Current()
				require.Equal(t, raw, string(event.Data), "raw admin event must remain intact")
				require.Equal(t, event.Type, presented.Type)
				if mode == biz.UpstreamErrorModePassthrough {
					require.Same(t, event, presented)
				} else {
					require.NotSame(t, event, presented)
					require.NotContains(t, string(presented.Data), "fixture upstream failure")
					require.NotNil(t, upstreamFailureStreamEvent(presented))
					require.Contains(t, string(presented.Data), upstreamErrorMessage(biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "fixture unavailable"}))
				}
			}
		})
	}
}

func TestUpstreamErrorPolicy_FailedEventEndsPresentationNotSuccess(t *testing.T) {
	for _, heartbeat := range []bool{false, true} {
		t.Run(fmt.Sprint(heartbeat), func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
			event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"message":"fixture upstream failure"}}}`)}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
			stream := newUpstreamErrorStream(ctx, streams.SliceStream([]*httpclient.StreamEvent{event}), service)
			writeSSEStream(c, stream, FormatStreamError, SSEKeepAliveConfig{Enabled: heartbeat, Interval: time.Hour}, sseHeartbeatOpenAI)
			require.Equal(t, 1, strings.Count(w.Body.String(), "event:"))
			require.Contains(t, w.Body.String(), biz.DefaultUpstreamErrorMessage)
			require.NotContains(t, w.Body.String(), "fixture upstream failure")
			require.False(t, orchestrator.IsTerminalStreamEvent(event), "must not mark persistence successful")
		})
	}
}

func TestUpstreamErrorPolicy_DoesNotRedactNormalOrLocalOutcomes(t *testing.T) {
	ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
	for _, data := range []string{
		`{"choices":[{"delta":{"content":"error"}}]}`,
		`{"type":"response.completed","response":{"status":"incomplete","error":null,"incomplete_details":{"reason":"max_output_tokens"},"output":[]}}`,
		`{"type":"response.refusal.delta","delta":"fixture refusal"}`,
		`{"candidates":[{"finishReason":"SAFETY"}]}`,
	} {
		event := &httpclient.StreamEvent{Data: []byte(data)}
		stream := newUpstreamErrorStream(ctx, streams.SliceStream([]*httpclient.StreamEvent{event}), service)
		require.True(t, stream.Next())
		require.Same(t, event, stream.Current())
		require.Nil(t, upstreamFailureStreamEvent(event))
	}
	local := &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: llm.ErrorDetail{Code: "prompt_protection_rejected", Message: "fixture local rejection"}}
	require.Same(t, local, applyUpstreamErrorPolicy(ctx, local, service))
	quota := orchestrator.NewQuotaExhaustedError("fixture-model")
	require.Same(t, quota, applyUpstreamErrorPolicy(ctx, quota, service))
}

func TestUpstreamErrorPolicy_WebSocketFailureEvent(t *testing.T) {
	ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeCustom, CustomMessage: "fixture unavailable"})
	event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"message":"fixture upstream failure","code":"fixture_code"}}}`)}
	orch := &orchestrator.ChatCompletionOrchestrator{Inbound: responses.NewInboundTransformer(), SystemService: service}
	server := newResponsesWebSocketTestServer(t,
		func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			return orchestrator.ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{event})}, nil
		},
		func(_ context.Context, err error) *httpclient.Error {
			return transformOrchestratorError(ctx, err, orch)
		},
	)
	conn := dialResponsesWebSocket(t, server.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	require.NoError(t, conn.WriteJSON(map[string]any{"type": "response.create", "model": "fixture-model", "input": "fixture", "stream_id": "fixture-lane"}))
	_, data, err := conn.ReadMessage()
	require.NoError(t, err)
	var envelope struct {
		Type     string `json:"type"`
		StreamID string `json:"stream_id"`
		Response struct {
			Status string          `json:"status"`
			Error  llm.ErrorDetail `json:"error"`
		} `json:"response"`
	}
	require.NoError(t, json.Unmarshal(data, &envelope))
	require.Equal(t, "response.failed", envelope.Type)
	require.Equal(t, "failed", envelope.Response.Status)
	require.Equal(t, "fixture-lane", envelope.StreamID)
	require.Equal(t, "fixture unavailable", envelope.Response.Error.Message)
	require.Equal(t, "fixture_code", envelope.Response.Error.Code)
	require.NotContains(t, string(data), "fixture upstream failure")
	require.Contains(t, string(event.Data), "fixture upstream failure")
}

func TestUpstreamErrorPolicy_AnthropicFailureConvertedToResponsesEvent(t *testing.T) {
	ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeCustom, CustomMessage: "fixture unavailable"})
	rawEvent := &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"fixture upstream failure"}}`)}
	outbound, err := anthropic.NewOutboundTransformer("https://fixture.invalid", "fixture-key")
	require.NoError(t, err)
	llmStream, err := outbound.TransformStream(ctx, nil, streams.SliceStream([]*httpclient.StreamEvent{rawEvent}))
	require.NoError(t, err)
	converted, err := responses.NewInboundTransformer().TransformStream(ctx, llmStream)
	require.NoError(t, err)
	stream := newUpstreamErrorStream(ctx, converted, service)
	require.True(t, stream.Next())
	event := stream.Current()
	require.Equal(t, "error", event.Type)
	require.Contains(t, string(event.Data), "fixture unavailable")
	require.NotContains(t, string(event.Data), "fixture upstream failure")
	require.False(t, stream.Next())
	require.NoError(t, converted.Err(), "Responses encodes source failures as events, not Err")
	var rawFailure *llm.ResponseError
	require.ErrorAs(t, llmStream.Err(), &rawFailure)
	require.Equal(t, "invalid_request_error", rawFailure.Detail.Type)
	require.Equal(t, "fixture upstream failure", rawFailure.Detail.Message)
	require.Contains(t, string(rawEvent.Data), "fixture upstream failure")
}

func quietHTTPExchange(t *testing.T, ctx context.Context, handlers *ChatCompletionHandlers, result orchestrator.ChatCompletionResult, failure error) (*http.Response, []byte, error) {
	t.Helper()
	router := gin.New()
	router.Use(middleware.Recovery())
	router.POST("/generate", func(c *gin.Context) {
		c.Request = c.Request.WithContext(ctx)
		handlers.writeChatCompletionResult(c, result, failure)
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = time.Second
	response, err := client.Post(server.URL+"/generate", "application/json", strings.NewReader(`{"model":"fixture"}`))
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	body, readErr := io.ReadAll(response.Body)
	return response, body, readErr
}

func TestInterceptedHTTPFailureIsBodylessNonSuccess(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failure    error
		status     int
		retryAfter string
	}{
		{"provider quota", &httpclient.Error{StatusCode: 403, Body: []byte(`{"error":{"message":"private quota"}}`)}, 403, ""},
		{"provider retry-after", &httpclient.Error{StatusCode: 429, Headers: http.Header{"Retry-After": {"17"}}, Body: []byte("private quota")}, 429, "17"},
		{"invalid retry-after", &httpclient.Error{StatusCode: 503, Headers: http.Header{"Retry-After": {"private"}}}, 503, ""},
		{"transport", io.ErrUnexpectedEOF, 502, ""},
		{"deadline overrides quota", errors.Join(&httpclient.Error{StatusCode: 403, Body: []byte("private quota")}, context.DeadlineExceeded), 504, ""},
		{"deadline overrides retry-after", errors.Join(&httpclient.Error{StatusCode: 503, Headers: http.Header{"Retry-After": {"17"}}}, context.DeadlineExceeded), 504, ""},
		{"semantic status behind HTTP 200", &llm.ResponseError{StatusCode: 403, Cause: &httpclient.Error{StatusCode: 200}}, 403, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A nil orchestrator proves the sentinel is handled before either
			// preservation or a protocol transformer can produce an error body.
			response, body, err := quietHTTPExchange(t, t.Context(), &ChatCompletionHandlers{},
				orchestrator.ChatCompletionResult{Intercepted: true}, errors.Join(orchestrator.ErrClientTransportOnly, tc.failure))
			require.NoError(t, err)
			require.Equal(t, tc.status, response.StatusCode)
			require.Empty(t, body)
			require.Equal(t, int64(0), response.ContentLength)
			require.Equal(t, "0", response.Header.Get("Content-Length"))
			require.Empty(t, response.Header.Get("Content-Type"))
			require.Equal(t, "false", response.Header.Get("x-should-retry"))
			require.Equal(t, tc.retryAfter, response.Header.Get("Retry-After"))
		})
	}
}

func responsesWithTrailingDone() []*httpclient.StreamEvent {
	return []*httpclient.StreamEvent{
		{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"accepted"}`)},
		{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_final","status":"completed","usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}}`)},
		{Data: []byte(`[DONE]`)},
	}
}

func TestInterceptedSSEProtocolTerminalWithDone(t *testing.T) {
	done := &httpclient.StreamEvent{Data: []byte(`[DONE]`)}
	for _, tc := range []struct {
		name       string
		events     []*httpclient.StreamEvent
		wantPrefix int
	}{
		{"responses completion with usage", responsesWithTrailingDone(), 2},
		{"responses JSON-only token limit", []*httpclient.StreamEvent{
			{Data: []byte(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`)}, done, done,
		}, 1},
		{"messages", []*httpclient.StreamEvent{
			{Type: "message_stop", Data: []byte(`{"type":"message_stop"}`)}, done,
		}, 1},
		{"chat finish and usage", []*httpclient.StreamEvent{
			{Data: []byte(`{"choices":[{"delta":{"content":"accepted"},"finish_reason":"stop"}]}`)},
			{Data: []byte(`{"choices":[],"usage":{"total_tokens":9}}`)}, done,
		}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/generate", nil)
			handlers := NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{})
			handlers.writeChatCompletionResult(c, orchestrator.ChatCompletionResult{
				Intercepted: true, ChatCompletionStream: streams.SliceStream(tc.events),
			}, nil)

			require.Equal(t, http.StatusOK, w.Code)
			wire := httpclient.NewDefaultSSEDecoder(t.Context(), w.Result().Body)
			defer wire.Close()
			for _, want := range tc.events[:tc.wantPrefix] {
				require.True(t, wire.Next())
				got := wire.Current()
				if want.Type != "" {
					require.Equal(t, want.Type, got.Type)
				}
				require.Equal(t, want.Data, got.Data)
			}
			require.False(t, wire.Next(), "no duplicate terminal or trailing sentinel")
			require.NoError(t, wire.Err())
		})
	}
}

func TestInterceptedStreamsRejectOperationalFailuresOnWire(t *testing.T) {
	quota := &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"new_api_error","error":{"type":"new_api_error","message":"private quota","code":"insufficient_quota"}}`)}
	for _, writer := range []struct {
		name      string
		write     StreamWriter
		heartbeat bool
	}{
		{"sse", WriteSSEStream, false},
		{"sse heartbeat", nil, true},
		{"gemini sse", writeGeminiSSEStream, false},
		{"gemini array", WriteGeminiStream, false},
	} {
		for _, tc := range []struct {
			name      string
			events    []*httpclient.StreamEvent
			err       error
			committed bool
			status    int
		}{
			{"quota before output", []*httpclient.StreamEvent{quota}, nil, false, 403},
			{"bodyless error event", []*httpclient.StreamEvent{{Type: "error"}}, nil, false, 502},
			{"clean empty EOF", nil, nil, false, 502},
			{"bodyless network error", nil, io.ErrUnexpectedEOF, false, 502},
			{"failed native terminal", []*httpclient.StreamEvent{{Data: []byte(`{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`)}}, nil, false, 502},
			{"cancelled Responses", []*httpclient.StreamEvent{{Type: "response.cancelled", Data: []byte(`{"type":"response.cancelled","response":{"status":"cancelled"}}`)}}, nil, false, 502},
			{"operational incomplete", []*httpclient.StreamEvent{{Type: "response.incomplete", Data: []byte(`{"response":{"incomplete_details":{"reason":"server_error"}}}`)}}, nil, false, 500},
			{"delta then quota", []*httpclient.StreamEvent{{Data: []byte(`{"choices":[{"delta":{"content":"accepted"}}]}`)}, quota}, nil, true, 200},
			{"delta then EOF", []*httpclient.StreamEvent{{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"accepted"}]}}]}`)}}, nil, true, 200},
			{"completion then network error", []*httpclient.StreamEvent{{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed"}}`)}}, io.ErrUnexpectedEOF, false, 502},
			{"delta done then error", []*httpclient.StreamEvent{{Data: []byte(`{"choices":[{"delta":{"content":"accepted"}}]}`)}, {Data: []byte(`[DONE]`)}}, io.ErrUnexpectedEOF, true, 200},
			{"responses completion and done then network error", responsesWithTrailingDone(), io.ErrUnexpectedEOF, true, 200},
			{"responses completion and done then quota", append(responsesWithTrailingDone(), quota), nil, true, 200},
		} {
			t.Run(writer.name+"/"+tc.name, func(t *testing.T) {
				inner := &errorAfterStream{items: tc.events, err: tc.err}
				handlers := &ChatCompletionHandlers{ChatCompletionOrchestrator: &orchestrator.ChatCompletionOrchestrator{},
					StreamWriter: writer.write, sseKeepAlive: SSEKeepAliveConfig{Enabled: writer.heartbeat, Interval: time.Millisecond}, sseHeartbeatFormat: sseHeartbeatOpenAI}
				response, body, readErr := quietHTTPExchange(t, t.Context(), handlers,
					orchestrator.ChatCompletionResult{Intercepted: true, ChatCompletionStream: inner}, nil)
				require.Equal(t, tc.status, response.StatusCode)
				if tc.committed {
					require.Error(t, readErr, "a committed failure must not end at ordinary EOF")
					require.Contains(t, string(body), "accepted")
					if writer.name == "gemini array" {
						require.False(t, json.Valid(body), "do not fabricate a closed successful array")
					}
				} else {
					require.NoError(t, readErr)
					require.Empty(t, body)
					require.Empty(t, response.Header.Get("Content-Type"))
					require.Equal(t, int64(0), response.ContentLength)
				}
				require.NotContains(t, string(body), "private")
				require.NotContains(t, string(body), biz.DefaultUpstreamErrorMessage)
				require.NotContains(t, string(body), "[DONE]")
				require.NotContains(t, string(body), "response.completed")
				require.NotContains(t, string(body), "event:error")
			})
		}
	}
}

func TestInterceptedStreamsKeepRealRefusalsAndCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"chat content filter", `{"choices":[{"delta":{},"finish_reason":"content_filter"}]}`},
		{"responses refusal", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"refusal","refusal":"I cannot help."}]}}`},
		{"responses token limit", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`},
		{"responses content filter", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`},
		{"responses legacy incomplete", `{"type":"response.incomplete","response":{"status":"incomplete"}}`},
		{"native prompt safety", `{"promptFeedback":{"blockReason":"SAFETY"}}`},
		{"native output safety", `{"candidates":[{"finishReason":"SAFETY"}]}`},
		{"native success", `{"candidates":[{"content":{"parts":[{"text":"ordinary error and failed words"}]} ,"finishReason":"STOP"}]}`},
	} {
		for _, array := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/array-%t", tc.name, array), func(t *testing.T) {
				writer := StreamWriter(writeGeminiSSEStream)
				if array {
					writer = WriteGeminiStream
				}
				handlers := &ChatCompletionHandlers{ChatCompletionOrchestrator: &orchestrator.ChatCompletionOrchestrator{}, StreamWriter: writer}
				response, body, err := quietHTTPExchange(t, t.Context(), handlers, orchestrator.ChatCompletionResult{
					Intercepted: true, ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(tc.body)}}),
				}, nil)
				require.NoError(t, err)
				require.Equal(t, 200, response.StatusCode)
				require.Contains(t, string(body), tc.body)
				require.NotContains(t, string(body), "event:error")
				if array {
					require.True(t, json.Valid(body))
				}
			})
		}
	}
}

type quietLocalAdmissionError struct{ error }

func (e quietLocalAdmissionError) Unwrap() error      { return e.error }
func (quietLocalAdmissionError) LocalAdmission() bool { return true }

func TestInterceptedManagedRefusalsKeepSafeMeaning(t *testing.T) {
	ctx := contexts.WithAPIKey(t.Context(), &ent.APIKey{ManagedRecipientID: new("fixture")})
	ctx = contexts.WithRequestID(ctx, "gateway-request")
	for _, inbound := range []transformer.Inbound{anthropic.NewInboundTransformer(), openai.NewInboundTransformer(), responses.NewInboundTransformer(), gemini.NewInboundTransformer()} {
		for _, tc := range []struct {
			name    string
			err     error
			status  int
			message string
		}{
			{"safety", pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "content_filter", Message: "private policy diagnostic"}}), 400, upstreamPolicyRejectionMessage},
			{"local admission", quietLocalAdmissionError{&httpclient.Error{StatusCode: 503, Body: []byte("private routing diagnostic")}}, 503, "The gateway did not send this request"},
			{"managed route denied", biz.ErrManagedRouteDenied, 403, biz.ErrManagedRouteDenied.Error()},
		} {
			t.Run(fmt.Sprintf("%T/%s", inbound, tc.name), func(t *testing.T) {
				handlers := NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{Inbound: inbound})
				response, body, err := quietHTTPExchange(t, ctx, handlers, orchestrator.ChatCompletionResult{Intercepted: true}, tc.err)
				require.NoError(t, err)
				require.Equal(t, tc.status, response.StatusCode)
				require.Contains(t, string(body), tc.message)
				require.NotContains(t, string(body), "private")
				require.NotContains(t, string(body), biz.DefaultUpstreamErrorMessage)
				require.Empty(t, response.Header.Get("x-should-retry"))
			})
		}
	}
}

func TestInterceptedManagedSafetyStreamSanitizesEnvelope(t *testing.T) {
	ctx := contexts.WithAPIKey(t.Context(), &ent.APIKey{ManagedRecipientID: new("fixture")})
	event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","private":"credential","response":{"status":"failed","error":{"code":"content_filter","message":"private diagnostic"},"debug":"private"}}`)}
	failure := upstreamFailureStreamEvent(event)
	for _, streamErr := range []error{nil, pipeline.WrapUpstreamError(failure)} {
		inner := &errorAfterStream{items: []*httpclient.StreamEvent{event}, err: streamErr}
		handlers := NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{})
		response, body, err := quietHTTPExchange(t, ctx, handlers,
			orchestrator.ChatCompletionResult{Intercepted: true, ChatCompletionStream: inner}, nil)
		require.NoError(t, err)
		require.Equal(t, 200, response.StatusCode)
		require.Equal(t, 1, strings.Count(string(body), "event:"))
		require.Contains(t, string(body), upstreamPolicyRejectionMessage)
		require.NotContains(t, string(body), "private")
		require.NotContains(t, string(body), biz.DefaultUpstreamErrorMessage)
		require.Equal(t, streamErr, inner.Err())
		require.Contains(t, string(event.Data), "private diagnostic", "audit event must remain intact")
	}
}

func TestUnprotectedAndLocalHTTPOutcomesKeepExistingPresentation(t *testing.T) {
	ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
	handlers := NewChatCompletionHandlers(&orchestrator.ChatCompletionOrchestrator{Inbound: openai.NewInboundTransformer(), SystemService: service})
	for _, intercepted := range []bool{false, true} {
		local := &llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Code: "prompt_protection_rejected", Message: "local request denied"}}
		response, body, err := quietHTTPExchange(t, ctx, handlers, orchestrator.ChatCompletionResult{Intercepted: intercepted}, local)
		require.NoError(t, err)
		require.Equal(t, 400, response.StatusCode)
		require.Contains(t, string(body), "local request denied")
	}
	provider := pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"message":"private outage"}}`)})
	response, body, err := quietHTTPExchange(t, ctx, handlers, orchestrator.ChatCompletionResult{}, provider)
	require.NoError(t, err)
	require.Equal(t, 503, response.StatusCode)
	require.Contains(t, string(body), biz.DefaultUpstreamErrorMessage)
	response, body, err = quietHTTPExchange(t, ctx, handlers,
		orchestrator.ChatCompletionResult{ChatCompletionStream: &errorAfterStream{err: provider}}, nil)
	require.NoError(t, err)
	require.Equal(t, 200, response.StatusCode)
	require.Contains(t, string(body), "event:error")
	require.Contains(t, string(body), biz.DefaultUpstreamErrorMessage)
}
