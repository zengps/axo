package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	responseCreateWebSocketEventType   = "response.create"
	responsesWebSocketMaxMessageSize   = 1 << 20
	responsesWebSocketIdleTimeout      = 5 * time.Minute
	responsesWebSocketPingInterval     = responsesWebSocketIdleTimeout / 2
	responsesWebSocketPingWriteTimeout = 10 * time.Second
	responsesWebSocketWriteTimeout     = 10 * time.Second
	responsesWebSocketMaxActive        = 16
	responsesWebSocketMaxPending       = 64
	responsesWebSocketMaxNamedStreams  = 32
)

type responsesWebSocketProcessFunc func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error)

type responsesWebSocketErrorFunc func(context.Context, error) *httpclient.Error

// serveResponsesWebSocket implements the downstream Responses WebSocket mode.
func serveResponsesWebSocket(
	c *gin.Context,
	requestTimeout time.Duration,
	systemService *biz.SystemService,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		JSONError(c, http.StatusBadRequest, errors.New("websocket upgrade required"))
		return
	}

	ctx, cancelSession := context.WithCancel(shared.WithResponsesWebSocket(c.Request.Context()))
	defer cancelSession()
	if _, ok := shared.GetSessionID(ctx); !ok {
		ctx = shared.WithSessionID(ctx, "responses-ws-"+uuid.NewString())
	}
	c.Request = c.Request.WithContext(ctx)

	responseHeaders := c.Writer.Header().Clone()
	upgrader := new(websocket.Upgrader)
	conn, err := upgrader.Upgrade(c.Writer, c.Request, responseHeaders)
	if err != nil {
		log.Warn(ctx, "Failed to upgrade Responses WebSocket", log.Cause(err))
		return
	}
	defer conn.Close()
	writer := &responsesWebSocketWriter{conn: conn}

	conn.SetReadLimit(responsesWebSocketMaxMessageSize)
	if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
		log.Warn(ctx, "Failed to set Responses WebSocket read deadline", log.Cause(err))
		return
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout))
	})

	pingDone := make(chan struct{})
	defer close(pingDone)
	go runResponsesWebSocketPings(ctx, conn, pingDone)

	dispatcher := newResponsesWebSocketDispatcher(ctx, cancelSession, conn, writer, c.Request, requestTimeout, systemService, process, transformError)
	defer dispatcher.wait()
	for {
		messageType, message, readErr := conn.ReadMessage()
		if readErr != nil {
			if !websocket.IsCloseError(readErr, websocket.CloseNormalClosure, websocket.CloseGoingAway) &&
				!errors.Is(readErr, io.EOF) && ctx.Err() == nil {
				log.Warn(ctx, "Failed to read Responses WebSocket message", log.Cause(readErr))
			}
			return
		}
		if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
			log.Warn(ctx, "Failed to refresh Responses WebSocket read deadline", log.Cause(err))
			return
		}

		if err := dispatcher.accept(messageType, message); err != nil {
			return
		}
	}
}

type responsesWebSocketWriter struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

type responsesWebSocketLane struct {
	session responsesWebSocketSession
	tail    <-chan struct{}
	failed  bool // published before tail closes; successors must not reuse this lane
}

type responsesWebSocketDispatcher struct {
	ctx            context.Context
	cancel         context.CancelFunc
	conn           *websocket.Conn
	writer         *responsesWebSocketWriter
	rawRequest     *http.Request
	requestTimeout time.Duration
	systemService  *biz.SystemService
	process        responsesWebSocketProcessFunc
	transformError responsesWebSocketErrorFunc
	active         chan struct{}
	pending        chan struct{}
	lanes          map[string]*responsesWebSocketLane
	namedStreams   int
	wg             sync.WaitGroup
	closeOnce      sync.Once
	mu             sync.Mutex // admission, pending release and drain transition
	draining       bool
}

func newResponsesWebSocketDispatcher(
	ctx context.Context,
	cancel context.CancelFunc,
	conn *websocket.Conn,
	writer *responsesWebSocketWriter,
	rawRequest *http.Request,
	requestTimeout time.Duration,
	systemService *biz.SystemService,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
) *responsesWebSocketDispatcher {
	return &responsesWebSocketDispatcher{
		ctx:            ctx,
		cancel:         cancel,
		conn:           conn,
		writer:         writer,
		rawRequest:     rawRequest,
		requestTimeout: requestTimeout,
		systemService:  systemService,
		process:        process,
		transformError: transformError,
		active:         make(chan struct{}, responsesWebSocketMaxActive),
		pending:        make(chan struct{}, responsesWebSocketMaxPending),
		lanes:          make(map[string]*responsesWebSocketLane),
	}
}

func (d *responsesWebSocketDispatcher) accept(messageType int, message []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	// WS has no per-turn transport reset. Freeze admission on the first silent
	// failure, but keep reading control frames/disconnects while existing turns
	// drain. Serializing this check with completion prevents late arrivals from
	// extending the drain or racing the final connection close.
	if d.draining {
		return nil
	}
	if messageType != websocket.TextMessage {
		return writeResponsesWebSocketError(d.writer, invalidResponsesWebSocketRequest("response.create must be sent as a text message", ""), "")
	}
	streamID, generate, envelopeErr := responsesWebSocketEnvelopeStreamID(message)
	if envelopeErr != nil {
		return writeResponsesWebSocketError(d.writer, envelopeErr, "")
	}
	lane, laneErr := d.lane(streamID)
	if laneErr != nil {
		return writeResponsesWebSocketError(d.writer, laneErr, streamID)
	}
	if !d.reserve() {
		return writeResponsesWebSocketError(d.writer, responsesWebSocketQueueLimitError(), streamID)
	}
	d.dispatch(lane, streamID, generate, message)
	return nil
}

func (d *responsesWebSocketDispatcher) finish(lane *responsesWebSocketLane, done chan struct{}, transportOnly bool) {
	d.mu.Lock()
	if transportOnly {
		d.draining = true
		lane.failed = true
	}
	<-d.pending
	close(done)
	closeConnection := d.draining && len(d.pending) == 0
	d.mu.Unlock()
	if closeConnection {
		d.close()
	}
}

func (d *responsesWebSocketDispatcher) close() {
	d.closeOnce.Do(func() {
		d.cancel()
		_ = d.conn.Close()
	})
}

func (d *responsesWebSocketDispatcher) reserve() bool {
	select {
	case d.pending <- struct{}{}:
		return true
	default:
		return false
	}
}

func (d *responsesWebSocketDispatcher) lane(streamID string) (*responsesWebSocketLane, *httpclient.Error) {
	if lane := d.lanes[streamID]; lane != nil {
		return lane, nil
	}
	if streamID != "" && d.namedStreams >= responsesWebSocketMaxNamedStreams {
		return nil, responsesWebSocketRequestError(
			"This WebSocket connection has reached its maximum number of distinct stream IDs (32). Reuse an existing stream_id or open a new WebSocket connection.",
			"stream_id",
			"websocket_stream_limit_reached",
		)
	}

	ready := make(chan struct{})
	close(ready)
	lane := &responsesWebSocketLane{tail: ready}
	d.lanes[streamID] = lane
	if streamID != "" {
		d.namedStreams++
	}

	return lane, nil
}

func (d *responsesWebSocketDispatcher) dispatch(lane *responsesWebSocketLane, streamID string, generate bool, message []byte) {
	requestCtx := d.ctx
	var cleanup func()
	if generate {
		// The upgrade is not a logical request. Register this turn and start B
		// before it queues, using the same scope as Process.
		requestCtx, cleanup = orchestrator.BeginRequestLifecycle(d.ctx, d.rawRequest.URL.Path, d.systemService)
	}
	previous := lane.tail
	done := make(chan struct{})
	lane.tail = done
	d.wg.Go(func() {
		transportOnly := false
		defer func() { d.finish(lane, done, transportOnly) }()
		if cleanup != nil {
			defer cleanup()
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error(d.ctx, "Panic while processing Responses WebSocket request", log.Any("panic", recovered))
				d.close()
			}
		}()

		if err := d.processQueuedMessage(requestCtx, lane, previous, streamID, message); err != nil {
			if errors.Is(err, orchestrator.ErrClientTransportOnly) {
				transportOnly = true
				return
			}
			if !errors.Is(err, context.Canceled) && d.ctx.Err() == nil {
				log.Warn(d.ctx, "Failed to write Responses WebSocket result", log.Cause(err))
			}
			d.close()
		}
	})
}

func (d *responsesWebSocketDispatcher) processQueuedMessage(ctx context.Context, lane *responsesWebSocketLane, previous <-chan struct{}, streamID string, message []byte) error {
	// Keep canceled turns in the bounded queue until their predecessor finishes:
	// even a terminal error must not overtake another turn on the same lane.
	select {
	case <-previous:
	case <-d.ctx.Done():
		return nil
	}
	// No wire terminal was emitted for the failed predecessor. A later completion
	// on this lane would be mistaken for that turn; leave its successors unsent.
	// Unrelated lanes, including already queued turns, still finish normally.
	d.mu.Lock()
	failed := lane.failed
	d.mu.Unlock()
	if failed {
		return nil
	}
	if ctx.Err() != nil {
		return d.processMessage(ctx, &lane.session, streamID, message)
	}
	select {
	case d.active <- struct{}{}:
		defer func() { <-d.active }()
	case <-ctx.Done():
		return d.processMessage(ctx, &lane.session, streamID, message)
	}
	return d.processMessage(ctx, &lane.session, streamID, message)
}

func (d *responsesWebSocketDispatcher) writeCanceledRequest(ctx context.Context, streamID string) error {
	if d.ctx.Err() != nil {
		return nil
	}
	cause := context.Cause(ctx)
	if orchestrator.HasRequestHold(ctx) && cause != nil {
		return errors.Join(orchestrator.ErrClientTransportOnly, cause)
	}
	return writeResponsesWebSocketError(d.writer, transformResponsesWebSocketError(ctx, cause, d.transformError), streamID)
}

func (d *responsesWebSocketDispatcher) processMessage(requestCtx context.Context, session *responsesWebSocketSession, streamID string, message []byte) error {
	if d.ctx.Err() != nil {
		return nil
	}
	request, warmup, requestErr := session.prepareRequest(d.rawRequest.WithContext(requestCtx), message)
	if requestErr != nil {
		return writeResponsesWebSocketError(d.writer, requestErr, streamID)
	}
	if warmup != nil {
		return writeResponsesWebSocketWarmup(d.writer, warmup, streamID)
	}

	if requestCtx.Err() != nil {
		return d.writeCanceledRequest(requestCtx, streamID)
	}
	cancel := func() {}
	if d.requestTimeout > 0 && !orchestrator.HasRequestHold(requestCtx) {
		requestCtx, cancel = context.WithTimeout(requestCtx, d.requestTimeout)
	}
	defer cancel()
	if request.RawRequest != nil {
		request.RawRequest = request.RawRequest.WithContext(requestCtx)
	}

	result, processErr := d.process(requestCtx, request)
	if processErr != nil {
		if errors.Is(processErr, orchestrator.ErrClientTransportOnly) {
			return processErr
		}
		if result.Intercepted {
			processErr = protectedManagedError(requestCtx, processErr)
		}
		httpErr := transformResponsesWebSocketError(requestCtx, processErr, d.transformError)
		return writeResponsesWebSocketError(d.writer, httpErr, streamID)
	}

	return writeResponsesWebSocketResult(requestCtx, d.writer, result, d.transformError, streamID)
}

func (d *responsesWebSocketDispatcher) wait() {
	d.cancel()
	d.wg.Wait()
}

func runResponsesWebSocketPings(ctx context.Context, conn *websocket.Conn, done <-chan struct{}) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error(ctx, "Panic while sending Responses WebSocket pings", log.Any("panic", recovered))
		}
	}()

	ticker := time.NewTicker(responsesWebSocketPingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			deadline := time.Now().Add(responsesWebSocketPingWriteTimeout)
			if err := conn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				return
			}
		case <-done:
			return
		case <-ctx.Done():
			return
		}
	}
}

func responsesWebSocketEnvelopeStreamID(message []byte) (string, bool, *httpclient.Error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(message, &payload); err != nil || payload == nil {
		return "", false, invalidResponsesWebSocketRequest("invalid response.create JSON payload", "")
	}

	var eventType string
	if rawType, ok := payload["type"]; !ok || json.Unmarshal(rawType, &eventType) != nil || eventType != responseCreateWebSocketEventType {
		return "", false, invalidResponsesWebSocketRequest("expected a response.create event", "type")
	}
	generate := true
	if rawGenerate, ok := payload["generate"]; ok {
		if err := json.Unmarshal(rawGenerate, &generate); err != nil {
			// Leave invalid generate handling to prepareRequest, in lane order.
			generate = false
		}
	}

	rawStreamID, ok := payload["stream_id"]
	if !ok {
		return "", generate, nil
	}
	var streamID string
	if json.Unmarshal(rawStreamID, &streamID) != nil || !validResponsesWebSocketStreamID(streamID) {
		return "", false, responsesWebSocketRequestError(
			"The 'stream_id' field must be a non-empty string with at most 256 characters and may only contain letters, numbers, underscores, hyphens, and periods.",
			"stream_id",
			"invalid_stream_id",
		)
	}

	return streamID, generate, nil
}

func validResponsesWebSocketStreamID(streamID string) bool {
	if streamID == "" || len(streamID) > 256 {
		return false
	}
	for _, char := range streamID {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.' {
			continue
		}
		return false
	}

	return true
}

type responsesWebSocketSession struct {
	warmupID      string
	warmupPayload map[string]json.RawMessage
}

type responsesWebSocketWarmup struct {
	ID                 string
	Model              string
	PreviousResponseID string
}

func (s *responsesWebSocketSession) prepareRequest(
	rawRequest *http.Request,
	message []byte,
) (*httpclient.Request, *responsesWebSocketWarmup, *httpclient.Error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(message, &payload); err != nil || payload == nil {
		return nil, nil, invalidResponsesWebSocketRequest("invalid response.create JSON payload", "")
	}

	var eventType string
	if rawType, ok := payload["type"]; !ok || json.Unmarshal(rawType, &eventType) != nil || eventType != responseCreateWebSocketEventType {
		return nil, nil, invalidResponsesWebSocketRequest("expected a response.create event", "type")
	}

	generate := true
	if rawGenerate, ok := payload["generate"]; ok {
		if err := json.Unmarshal(rawGenerate, &generate); err != nil {
			return nil, nil, invalidResponsesWebSocketRequest("generate must be a boolean", "generate")
		}
	}
	displayControls := make(map[string]json.RawMessage, 3)
	for _, key := range []string{"generate", "background", "stream_id"} {
		if value, ok := payload[key]; ok {
			displayControls[key] = append(json.RawMessage(nil), value...)
		}
	}

	delete(payload, "type")
	delete(payload, "generate")
	delete(payload, "background")
	delete(payload, "stream_id")

	previousResponseID := responseWebSocketStringField(payload, "previous_response_id")
	if s.warmupID != "" && previousResponseID == s.warmupID {
		var err error
		payload, err = mergeResponsesWebSocketWarmup(s.warmupPayload, payload)
		if err != nil {
			return nil, nil, invalidResponsesWebSocketRequest(err.Error(), "input")
		}
		s.warmupID = ""
		s.warmupPayload = nil
	}

	if !generate {
		model := responseWebSocketStringField(payload, "model")
		if model == "" {
			return nil, nil, invalidResponsesWebSocketRequest("model is required", "model")
		}

		id := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		s.warmupID = id
		s.warmupPayload = cloneResponsesWebSocketPayload(payload)

		return nil, &responsesWebSocketWarmup{
			ID:                 id,
			Model:              model,
			PreviousResponseID: responseWebSocketStringField(payload, "previous_response_id"),
		}, nil
	}

	payload["stream"] = json.RawMessage("true")

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("failed to encode response.create payload", "")
	}

	request := rawRequest.Clone(rawRequest.Context())
	request.Method = http.MethodPost
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	request.Header = responseWebSocketRequestHeaders(rawRequest.Header)

	genericRequest, err := httpclient.ReadHTTPRequest(request)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest(fmt.Sprintf("failed to read response.create payload: %v", err), "")
	}

	// Body is the normalized HTTP payload consumed by the orchestrator. Keep a
	// separate JSON representation of the WebSocket frame for request history and
	// curl previews so the protocol event type is not lost and the implicit stream
	// flag is not presented as client input.
	displayPayload := cloneResponsesWebSocketPayload(payload)
	delete(displayPayload, "stream")
	maps.Copy(displayPayload, displayControls)
	displayPayload["type"] = json.RawMessage(`"response.create"`)
	displayBody, err := json.Marshal(displayPayload)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("failed to encode response.create display payload", "")
	}
	genericRequest.JSONBody = displayBody

	return genericRequest, nil, nil
}

func mergeResponsesWebSocketWarmup(
	base map[string]json.RawMessage,
	continuation map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	merged := cloneResponsesWebSocketPayload(base)
	for key, value := range continuation {
		if key == "input" || key == "previous_response_id" {
			continue
		}
		merged[key] = append(json.RawMessage(nil), value...)
	}

	baseInput, baseHasInput := base["input"]
	continuationInput, continuationHasInput := continuation["input"]
	switch {
	case baseHasInput && continuationHasInput:
		items, err := appendResponsesWebSocketInput(baseInput, continuationInput)
		if err != nil {
			return nil, err
		}
		merged["input"] = items
	case continuationHasInput:
		merged["input"] = append(json.RawMessage(nil), continuationInput...)
	}

	if previous, ok := base["previous_response_id"]; ok {
		merged["previous_response_id"] = append(json.RawMessage(nil), previous...)
	} else {
		delete(merged, "previous_response_id")
	}

	return merged, nil
}

func appendResponsesWebSocketInput(first, second json.RawMessage) (json.RawMessage, error) {
	firstItems, err := responsesWebSocketInputItems(first)
	if err != nil {
		return nil, err
	}
	secondItems, err := responsesWebSocketInputItems(second)
	if err != nil {
		return nil, err
	}

	items := append(firstItems, secondItems...)
	return json.Marshal(items)
}

func responsesWebSocketInputItems(input json.RawMessage) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(input, &items); err == nil {
		return items, nil
	}

	var text string
	if err := json.Unmarshal(input, &text); err != nil {
		return nil, fmt.Errorf("input must be a string or an array")
	}

	item, err := json.Marshal(gin.H{
		"type":    "message",
		"role":    "user",
		"content": text,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode warmup input: %w", err)
	}

	return []json.RawMessage{item}, nil
}

func cloneResponsesWebSocketPayload(payload map[string]json.RawMessage) map[string]json.RawMessage {
	cloned := make(map[string]json.RawMessage, len(payload))
	for key, value := range payload {
		cloned[key] = append(json.RawMessage(nil), value...)
	}
	return cloned
}

func responseWebSocketStringField(payload map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(payload[key], &value)
	return value
}

func writeResponsesWebSocketWarmup(writer *responsesWebSocketWriter, warmup *responsesWebSocketWarmup, streamID string) error {
	if warmup == nil {
		return nil
	}

	createdAt := time.Now().Unix()
	response := gin.H{
		"id":         warmup.ID,
		"object":     "response",
		"created_at": createdAt,
		"model":      warmup.Model,
		"status":     "in_progress",
		"output":     []any{},
	}
	if warmup.PreviousResponseID != "" {
		response["previous_response_id"] = warmup.PreviousResponseID
	}

	if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.created",
		"sequence_number": 0,
		"response":        response,
	})); err != nil {
		return err
	}
	if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.in_progress",
		"sequence_number": 1,
		"response":        response,
	})); err != nil {
		return err
	}

	response["status"] = "completed"
	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.completed",
		"sequence_number": 2,
		"response":        response,
	}))
}

func responseWebSocketRequestHeaders(headers http.Header) http.Header {
	result := headers.Clone()
	for key := range result {
		canonical := http.CanonicalHeaderKey(key)
		if canonical == "Connection" || canonical == "Upgrade" || strings.HasPrefix(canonical, "Sec-Websocket-") {
			result.Del(key)
		}
	}
	result.Del("Content-Encoding")
	result.Del("Content-Length")
	result.Set("Content-Type", "application/json")

	return result
}

func writeResponsesWebSocketResult(
	ctx context.Context,
	writer *responsesWebSocketWriter,
	result orchestrator.ChatCompletionResult,
	transformError responsesWebSocketErrorFunc,
	streamID string,
) error {
	if result.ChatCompletionStream != nil {
		stream := result.ChatCompletionStream
		if result.Intercepted {
			stream = newClientTransportStream(stream)
		}
		defer stream.Close()

		terminalSeen := false
		policyRejectionSeen := false
		var policyRejectionPresented *llm.ResponseError
		for stream.Next() {
			event := stream.Current()
			if event == nil || len(event.Data) == 0 {
				continue
			}
			if result.Intercepted {
				if !json.Valid(event.Data) || !gjson.ParseBytes(event.Data).IsObject() {
					return orchestrator.ErrClientTransportOnly
				}
				// WS carries JSON only, not SSE metadata. A Chat/Message terminator
				// cannot complete a Responses WebSocket turn.
				switch gjson.GetBytes(event.Data, "type").String() {
				case "response.completed", "response.incomplete":
					terminalSeen = true
				}
			} else if orchestrator.IsTerminalStreamEvent(event) {
				terminalSeen = true
			}
			failure := upstreamFailureStreamEvent(event)
			if failure != nil && result.Intercepted && pipeline.IsUpstreamPolicyRejection(failure) {
				policyRejectionSeen = true
			}
			if failure != nil && managedCaller(ctx) {
				if result.Intercepted && pipeline.IsUpstreamPolicyRejection(failure) {
					policyRejectionPresented = failure
					event = managedPolicyRejectionEvent(event)
				} else {
					event = managedUpstreamFailureEvent(event)
				}
			} else if failure != nil && transformError != nil {
				// The Responses inbound transformer can serialize its source error as
				// response.failed and then return a nil Err. Apply client policy to that
				// presentation too, without touching the persisted provider event.
				httpErr := transformResponsesWebSocketError(ctx, pipeline.WrapUpstreamError(failure), transformError)
				if message := gjson.GetBytes(httpErr.Body, "error.message").String(); message != "" && message != failure.Detail.Message {
					copy := *event
					requestID := ""
					if pipeline.IsUpstreamPolicyRejection(failure) && httpErr.Headers.Get(hiddenPolicyRejectionHeader) == "true" {
						policyRejectionPresented = failure
						requestID = gjson.GetBytes(httpErr.Body, "error.request_id").String()
					}
					copy.Data = rewriteUpstreamFailureEvent(event, message, requestID)
					event = &copy
				}
			}
			data, err := withResponsesWebSocketStreamID(event.Data, streamID)
			if err != nil {
				return err
			}
			if err := writeResponsesWebSocketMessage(writer, websocket.TextMessage, data); err != nil {
				return err
			}
		}

		streamErr := stream.Err()
		if errors.Is(streamErr, orchestrator.ErrClientTransportOnly) {
			return streamErr
		}
		if err := streamErr; err != nil && !terminalSeen && !sameUpstreamPolicyRejection(policyRejectionPresented, err) {
			if result.Intercepted && managedCaller(ctx) {
				return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, protectedManagedError(ctx, err), transformError), streamID)
			}
			if managedCaller(ctx) {
				err = pipeline.WrapUpstreamError(err)
			}
			// Converted stream errors need the same upstream provenance as in-band
			// failures, but only hidden policy rejection presentation opts into it.
			if pipeline.IsUpstreamPolicyRejection(err) && !pipeline.IsUpstreamError(err) {
				hidden := transformResponsesWebSocketError(ctx, pipeline.WrapUpstreamError(err), transformError)
				if hidden.Headers.Get(hiddenPolicyRejectionHeader) == "true" {
					return writeResponsesWebSocketError(writer, hidden, streamID)
				}
			}
			return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
		}

		if result.Intercepted && !terminalSeen && !policyRejectionSeen {
			return orchestrator.ErrClientTransportOnly
		}
		return nil
	}

	if result.ChatCompletion != nil {
		var response json.RawMessage
		if !json.Valid(result.ChatCompletion.Body) {
			if result.Intercepted {
				return orchestrator.ErrClientTransportOnly
			}
			return writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("invalid Responses result", ""), streamID)
		}
		response = result.ChatCompletion.Body
		eventType := "response.completed"
		if result.Intercepted {
			if failure := responses.DetectResponseError(response); failure != nil {
				if !pipeline.IsUpstreamPolicyRejection(failure) {
					return errors.Join(orchestrator.ErrClientTransportOnly, failure)
				}
				var err error = pipeline.WrapUpstreamError(failure)
				err = protectedManagedError(ctx, err)
				return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
			}
			body := gjson.ParseBytes(response)
			status := body.Get("status").String()
			if !body.IsObject() || status != "completed" && status != "incomplete" {
				return orchestrator.ErrClientTransportOnly
			}
			if status == "incomplete" {
				eventType = "response.incomplete"
			}
		}

		return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
			"type":            eventType,
			"sequence_number": 0,
			"response":        response,
		}))
	}

	if result.Intercepted {
		return orchestrator.ErrClientTransportOnly
	}
	return writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("Responses request returned no result", ""), streamID)
}

func transformResponsesWebSocketError(ctx context.Context, err error, transformError responsesWebSocketErrorFunc) *httpclient.Error {
	if transformError != nil {
		if transformed := transformError(ctx, err); transformed != nil {
			return transformed
		}
	}

	return &httpclient.Error{
		Method:     "",
		URL:        "",
		StatusCode: http.StatusInternalServerError,
		Status:     http.StatusText(http.StatusInternalServerError),
		Body:       []byte(`{"error":{"message":"internal server error","type":"server_error"}}`),
		Headers:    nil,
	}
}

func invalidResponsesWebSocketRequest(message, param string) *httpclient.Error {
	return responsesWebSocketRequestError(message, param, "invalid_request_error")
}

func responsesWebSocketRequestError(message, param, code string) *httpclient.Error {
	detail := gin.H{
		"message": message,
		"type":    "invalid_request_error",
		"code":    code,
	}
	if param != "" {
		detail["param"] = param
	}

	body, _ := json.Marshal(gin.H{"error": detail})
	return &httpclient.Error{
		Method:     "",
		URL:        "",
		StatusCode: http.StatusBadRequest,
		Status:     http.StatusText(http.StatusBadRequest),
		Body:       body,
		Headers:    nil,
	}
}

func responsesWebSocketQueueLimitError() *httpclient.Error {
	httpErr := responsesWebSocketRequestError(
		"This WebSocket connection has reached its pending response limit (64). Wait for an active response to finish before sending more response.create events.",
		"",
		"websocket_queue_limit_reached",
	)
	httpErr.StatusCode = http.StatusTooManyRequests
	httpErr.Status = http.StatusText(http.StatusTooManyRequests)

	return httpErr
}

func writeResponsesWebSocketError(writer *responsesWebSocketWriter, httpErr *httpclient.Error, streamID string) error {
	status := http.StatusInternalServerError
	if httpErr != nil && httpErr.StatusCode != 0 {
		status = httpErr.StatusCode
	}

	detail := map[string]any{
		"message": http.StatusText(status),
		"type":    "server_error",
	}
	if httpErr != nil && len(httpErr.Body) > 0 {
		var envelope struct {
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(httpErr.Body, &envelope); err == nil && len(envelope.Error) > 0 {
			detail = envelope.Error
		}
	}

	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":   "error",
		"status": status,
		"error":  detail,
	}))
}

func responsesWebSocketEvent(streamID string, event gin.H) gin.H {
	if streamID != "" {
		event["stream_id"] = streamID
	}

	return event
}

func withResponsesWebSocketStreamID(data []byte, streamID string) ([]byte, error) {
	if streamID == "" {
		return data, nil
	}

	var event map[string]json.RawMessage
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, fmt.Errorf("failed to decode Responses WebSocket event: %w", err)
	}
	encodedStreamID, err := json.Marshal(streamID)
	if err != nil {
		return nil, err
	}
	event["stream_id"] = encodedStreamID

	return json.Marshal(event)
}

func writeResponsesWebSocketMessage(writer *responsesWebSocketWriter, messageType int, data []byte) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()

	if err := writer.conn.SetWriteDeadline(time.Now().Add(responsesWebSocketWriteTimeout)); err != nil {
		return err
	}

	return writer.conn.WriteMessage(messageType, data)
}

func writeResponsesWebSocketJSON(writer *responsesWebSocketWriter, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}

	return writeResponsesWebSocketMessage(writer, websocket.TextMessage, data)
}
