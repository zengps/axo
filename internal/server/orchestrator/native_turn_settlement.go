package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

const nativeTurnUsageMarker = "[native_turn_usage] "

// Unlike llm.Usage this receipt distinguishes omitted counters from explicit
// zeroes. The price and cost items, if any, are the configured price for
// THIS dispatch, not the provider's reported price or the cumulative bill.
type nativeTurnUsageReceipt struct {
	State            string             `json:"state"`
	Counters         map[string]int64   `json:"counters,omitempty"`
	UsageLogID       int                `json:"usage_log_id,omitempty"`
	Cost             *float64           `json:"cost,omitempty"`
	CostItems        []objects.CostItem `json:"cost_items,omitempty"`
	PriceReferenceID string             `json:"price_reference_id,omitempty"`
}

// Settlement errors can cross the pipeline boundary. Do not include the
// response, transport URL, driver error or any caller/provider credential.
type nativeTurnSettlementError string

func (e nativeTurnSettlementError) Error() string      { return string(e) }
func (e nativeTurnSettlementError) NonRetryable() bool { return true }

const (
	errNativeSettlementInput   = nativeTurnSettlementError("native turn settlement requires its dispatched execution")
	errNativeSettlementClaim   = nativeTurnSettlementError("native turn execution is no longer open for settlement")
	errNativeSettlementPersist = nativeTurnSettlementError("native turn settlement could not be committed")
)

// settleNativeCompact settles an internal compact response, NOT the client
// request. usable is the result of validating the opaque output for this exact
// turn. A real bill can coexist with a failed execution; usage is never proof
// of a usable result, and cancel after receiving a result cannot erase it.
func (p *PersistentOutboundTransformer) settleNativeCompact(ctx context.Context, exec *ent.RequestExecution, resp *httpclient.Response, usable bool) error {
	if exec == nil || exec.Format != llm.APIFormatOpenAIResponseCompact.String() {
		return errNativeSettlementInput
	}
	if resp == nil {
		return p.settleNativeRejected(ctx, exec, errors.New("missing native compact response"))
	}
	root := nativeMeterRoot(resp.Body)
	receipt, usage := nativeReportedUsage(root, len(resp.Body) != 0, false)
	outcome := requestexecution.StatusFailed
	reason, id := "Unusable native compact response", ""
	object, ok := nativeMeterField(root, "object")
	if usable && resp.StatusCode >= 200 && resp.StatusCode < 300 && ok && object.Type == gjson.String && object.Str == "response.compaction" {
		outcome, reason = requestexecution.StatusCompleted, ""
		id = p.nativeCompactReceiptID(ctx, root, resp.Request)
	}
	return p.persistNativeSettlement(ctx, exec, outcome, resp.StatusCode, id, reason, receipt, usage)
}

// settleNativeRejected owns the failure settlement for this dispatch instead
// of the regular error middleware/stream Close. Generation SUCCESS is never
// settled here. A classified SSE error keeps the actual failed frame in its
// HTTP-200 cause; do not aggregate, estimate, or continue reading the stream.
func (p *PersistentOutboundTransformer) settleNativeRejected(ctx context.Context, exec *ent.RequestExecution, cause error) error {
	if exec == nil || !isResponsesFormat(llm.APIFormat(exec.Format)) || cause == nil {
		return errNativeSettlementInput
	}
	var body []byte
	nested := false
	raw, hasWire := errors.AsType[*httpclient.Error](cause)
	if hasWire {
		body = raw.Body
		_, classified := errors.AsType[*llm.ResponseError](cause)
		nested = classified && raw.StatusCode >= 200 && raw.StatusCode < 300
	}
	root := nativeMeterRoot(body)
	receipt, usage := nativeReportedUsage(root, len(body) != 0, nested)
	status := requestexecution.StatusFailed
	reason := "Native Responses dispatch failed"
	if !hasWire && errors.Is(cause, context.Canceled) {
		status, reason = requestexecution.StatusCanceled, "Native Responses dispatch canceled"
	} else if hasWire {
		// The transport has already validated marked refusals (including
		// SSEs classified by the event name, which the cause does not retain).
		_, marked := errors.AsType[*nativeRefusal](cause)
		if marked || !nested && nativeTurnHTTPStop(raw) || nested && nativeTurnSSEStop(&httpclient.StreamEvent{Data: body}) {
			reason = "Upstream conversation turn limit"
			if count, known := nativeTurnLimitCount(nativeMeterFailureField(root, nested, "message")); known {
				reason += " (conversation reached " + strconv.Itoa(count) + " model turns)"
			}
		}
		if code := nativeMeterFailureCode(root, nested); code != "" {
			reason += ": " + code
		}
	}
	return p.persistNativeSettlement(ctx, exec, status, ExtractStatusCodeFromError(cause), "", reason, receipt, usage)
}

// Record only a genuine, conventional provider ID, not an echoed bearer key,
// prompt, URL or arbitrary opaque string. The ID is optional for accounting.
func (p *PersistentOutboundTransformer) nativeCompactReceiptID(ctx context.Context, root gjson.Result, wire *httpclient.Request) string {
	v, unique := nativeMeterField(root, "id")
	id := v.Str
	if !unique || v.Type != gjson.String || len(id) > 512 || !(strings.HasPrefix(id, "resp_") || strings.HasPrefix(id, "cmp_") || strings.HasPrefix(id, "compaction_")) {
		return ""
	}
	for _, c := range id {
		if !(c == '_' || c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return ""
		}
	}
	contains := func(secret string) bool { return secret != "" && strings.Contains(id, secret) }
	upstream, _ := contexts.GetChannelAPIKey(ctx)
	caller, _ := contexts.GetAPIKeyString(ctx)
	if contains(biz.ManagedAPIKeyWirePrefix) || contains(biz.ManagedAPIKeyStoragePrefix) || contains(upstream) || contains(caller) ||
		wire != nil && wire.Auth != nil && contains(wire.Auth.APIKey) ||
		p != nil && p.state != nil && (contains(p.state.AXOCredentialRef) || p.state.APIKey != nil && contains(p.state.APIKey.Key)) {
		return ""
	}
	return id
}

// Failure text, including error.message and error.Error(), can echo keys or a
// complete request. Retain the classified status and known wire codes only.
func nativeMeterFailureCode(root gjson.Result, nested bool) string {
	code := nativeMeterFailureField(root, nested, "code")
	switch code {
	case "session_turn_limit_exceeded", "conversation_turn_limit_exceeded", "turn_limit_exceeded", "max_turns_exceeded", "maximum_turns_exceeded",
		"invalid_request_error", "unsupported", "unsupported_parameter", "invalid_api_key", "rate_limit_exceeded", "context_length_exceeded",
		"insufficient_quota", "permission_denied", "content_policy_violation", "server_error":
		return code
	}
	return ""
}

func nativeMeterFailureField(root gjson.Result, nested bool, field string) string {
	if nested {
		r, ok := nativeMeterField(root, "response")
		if !ok {
			return ""
		}
		if r.IsObject() {
			root = r
		}
	}
	r, ok := nativeMeterField(root, "error")
	if !ok {
		return ""
	}
	if r.IsObject() {
		root = r
	}
	v, ok := nativeMeterField(root, field)
	if ok && v.Type == gjson.String {
		return v.Str
	}
	return ""
}

func nativeMeterRoot(body []byte) gjson.Result {
	if !utf8.Valid(body) || !json.Valid(body) {
		return gjson.Result{}
	}
	// Borrow the already-buffered body only during settlement; a compaction
	// can contain the entire history. Nothing retains a view after the call.
	return gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
}

// Missing is (zero, true). A duplicate, including a case-insensitive alias,
// is (zero, false), NOT a missing optional counter to be charged as zero.
func nativeMeterField(obj gjson.Result, name string) (gjson.Result, bool) {
	var result gjson.Result
	ok := true
	if obj.IsObject() {
		obj.ForEach(func(k, v gjson.Result) bool {
			if strings.EqualFold(k.Str, name) {
				if result.Exists() || k.Str != name {
					ok = false
					return false
				}
				result = v
			}
			return true
		})
	}
	return result, ok
}

// Read only a Responses usage object, never an upstream error's prose, echoed
// request or model output. Two different metering envelopes aren't additive.
func nativeReportedUsage(root gjson.Result, hasBody, allowNested bool) (nativeTurnUsageReceipt, *llm.Usage) {
	a := nativeTurnUsageReceipt{State: "absent"}
	if !root.IsObject() {
		if hasBody {
			a.State = "invalid"
		}
		return a, nil
	}
	meter, unique := nativeMeterField(root, "usage")
	prefix := "usage."
	if allowNested {
		response, oneResponse := nativeMeterField(root, "response")
		nested, oneMeter := nativeMeterField(response, "usage")
		if !unique || !oneResponse || !oneMeter || nested.Exists() && meter.Exists() {
			// Preserve unambiguous evidence with its wire path. Neither location
			// wins, even if both report identical numbers. Never sum snapshots.
			a.State = "invalid"
			if unique && meter.IsObject() {
				r, _ := nativeUsageObject(meter, prefix)
				a.Counters = r.Counters
			}
			if oneResponse && oneMeter && nested.IsObject() {
				r, _ := nativeUsageObject(nested, "response.usage.")
				if a.Counters == nil {
					a.Counters = r.Counters
				} else {
					maps.Copy(a.Counters, r.Counters)
				}
			}
			return a, nil
		}
		if nested.Exists() {
			meter, prefix = nested, "response.usage."
		}
	}
	switch {
	case !unique:
		a.State = "invalid"
	case !meter.Exists(): // absent
	case meter.Type == gjson.Null:
		a.State = "null"
	case !meter.IsObject():
		a.State = "invalid"
	default:
		return nativeUsageObject(meter, prefix)
	}
	return a, nil
}

func nativeUsageObject(meter gjson.Result, prefix string) (nativeTurnUsageReceipt, *llm.Usage) {
	a := nativeTurnUsageReceipt{State: "reported"}
	read := func(obj gjson.Result, path, key string, required bool) (int64, bool) {
		v, unique := nativeMeterField(obj, key)
		if !unique {
			a.State = "invalid"
			return 0, false
		}
		if !v.Exists() {
			if required && a.State != "invalid" {
				a.State = "partial"
			}
			return 0, false
		}
		if v.Type != gjson.Number || len(v.Raw) > 20 { // max signed int64 literal
			a.State = "invalid"
			return 0, false
		}
		n, err := strconv.ParseInt(v.Raw, 10, 64)
		if err != nil {
			a.State = "invalid"
			return 0, false
		}
		if a.Counters == nil {
			a.Counters = make(map[string]int64, 6)
		}
		a.Counters[prefix+path+key] = n
		if n < 0 {
			a.State = "invalid"
		}
		return n, true
	}
	details := func(name string) gjson.Result {
		v, unique := nativeMeterField(meter, name)
		if !unique || v.Exists() && !v.IsObject() {
			a.State = "invalid"
			return gjson.Result{}
		}
		return v
	}
	input, hasInput := read(meter, "", "input_tokens", true)
	output, hasOutput := read(meter, "", "output_tokens", true)
	total, hasTotal := read(meter, "", "total_tokens", true)
	in := details("input_tokens_details")
	cached, hasCached := read(in, "input_tokens_details.", "cached_tokens", false)
	written, hasWritten := read(in, "input_tokens_details.", "cache_write_tokens", false)
	reasoning, hasReasoning := read(details("output_tokens_details"), "output_tokens_details.", "reasoning_tokens", false)
	if a.State != "invalid" {
		// Validate known relationships by subtraction rather than potentially
		// overflowing addition. Never fix up a provider's report for billing.
		if hasInput && input-cached < written || hasOutput && reasoning > output ||
			hasTotal && (input > total || output > total || hasInput && hasOutput && total-input != output) {
			a.State = "invalid"
		}
	}
	if a.State != "reported" {
		return a, nil
	}
	u := &llm.Usage{PromptTokens: input, CompletionTokens: output, TotalTokens: total}
	if hasCached || hasWritten {
		u.PromptTokensDetails = &llm.PromptTokensDetails{CachedTokens: cached, WriteCachedTokens: written}
	}
	if hasReasoning {
		u.CompletionTokensDetails = &llm.CompletionTokensDetails{ReasoningTokens: reasoning}
	}
	return a, u
}

// The regular success path owns final generation completion, body and bill.
// It can attach a numeric diagnostic for a non-billable wire report without
// setting any terminal status, even when response-body storage is disabled.
func (p *PersistentOutboundTransformer) auditNativeFinalUsage(ctx context.Context, exec *ent.RequestExecution, receipt nativeTurnUsageReceipt) error {
	switch receipt.State {
	case "absent", "null", "partial", "invalid":
	default:
		return errNativeSettlementInput
	}
	if p == nil || p.state == nil || p.state.Request == nil || p.state.RequestService == nil || exec == nil || exec.ID <= 0 ||
		exec.RequestID != p.state.Request.ID || exec.ProjectID != p.state.Request.ProjectID || exec.Format != llm.APIFormatOpenAIResponse.String() ||
		receipt.UsageLogID != 0 || receipt.Cost != nil || len(receipt.CostItems) != 0 || receipt.PriceReferenceID != "" {
		return errNativeSettlementInput
	}
	// This method can also be called from a stream consumer. Do not accept
	// arbitrary metadata keys nor raw event text in the persistent receipt.
	for k := range receipt.Counters {
		switch strings.TrimPrefix(k, "response.") {
		case "usage.input_tokens", "usage.output_tokens", "usage.total_tokens", "usage.input_tokens_details.cached_tokens", "usage.input_tokens_details.cache_write_tokens", "usage.output_tokens_details.reasoning_tokens":
		default:
			return errNativeSettlementInput
		}
	}
	audit, err := json.Marshal(receipt)
	if err != nil {
		return errNativeSettlementInput
	}
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = p.state.RequestService.RunInTransaction(persistCtx, func(txCtx context.Context) error {
		return ent.FromContext(txCtx).RequestExecution.UpdateOneID(exec.ID).Where(
			requestexecution.RequestIDEQ(exec.RequestID), requestexecution.ProjectIDEQ(exec.ProjectID), requestexecution.FormatEQ(exec.Format),
			requestexecution.StatusIn(requestexecution.StatusProcessing, requestexecution.StatusCompleted),
			requestexecution.Or(requestexecution.ErrorMessageIsNil(), requestexecution.ErrorMessageEQ("")),
		).SetErrorMessage(nativeTurnUsageMarker + string(audit)).Modify(biz.PreserveExecutionTime).Select(requestexecution.FieldID).Exec(txCtx)
	})
	if ent.IsNotFound(err) {
		return errNativeSettlementClaim
	}
	if err != nil {
		return errNativeSettlementPersist
	}
	return nil
}

// Commit this execution's receipt and its contribution to the one logical
// bill together. The processing-state claim prevents duplicate callbacks
// from adding the same dispatch twice, including after an uncertain commit.
func (p *PersistentOutboundTransformer) persistNativeSettlement(ctx context.Context, exec *ent.RequestExecution, status requestexecution.Status, code int, id, reason string, receipt nativeTurnUsageReceipt, usage *llm.Usage) error {
	if p == nil || p.state == nil || p.state.Request == nil || p.state.RequestService == nil || p.state.UsageLogService == nil || exec.ID <= 0 {
		return errNativeSettlementInput
	}
	s := p.state
	req := s.Request
	if exec.RequestID != req.ID || exec.ProjectID != req.ProjectID || exec.ChannelID <= 0 || exec.ModelID == "" {
		return errNativeSettlementInput
	}
	// A successful return authorizes the next stage to see a committed bill;
	// a transaction owned by somebody else could still roll back afterward.
	if ent.TxFromContext(ctx) != nil {
		return errNativeSettlementPersist
	}
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()
	claimed := false
	err := s.RequestService.RunInTransaction(persistCtx, func(txCtx context.Context) error {
		db := ent.FromContext(txCtx)
		if ent.TxFromContext(txCtx) == nil {
			return errNativeSettlementPersist // transactional client with no owned commit
		}
		claim := db.RequestExecution.UpdateOneID(exec.ID).Where(
			requestexecution.StatusEQ(requestexecution.StatusProcessing), requestexecution.RequestIDEQ(req.ID),
			requestexecution.ProjectIDEQ(req.ProjectID), requestexecution.FormatEQ(exec.Format),
			requestexecution.ChannelIDEQ(exec.ChannelID), requestexecution.ModelIDEQ(exec.ModelID),
		).SetUpdatedAt(time.Now()).ClearErrorMessage()
		if code >= 100 && code <= 599 {
			claim.SetResponseStatusCode(code)
		}
		if err := claim.Select(requestexecution.FieldID).Exec(txCtx); err != nil {
			if ent.IsNotFound(err) {
				return errNativeSettlementClaim
			}
			return err
		}
		claimed = true
		if usage != nil {
			if err := p.postNativePhaseUsage(txCtx, exec, usage, &receipt); err != nil {
				return err
			}
		}
		audit, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if status != requestexecution.StatusCompleted {
			return s.RequestService.UpdateRequestExecutionStatus(txCtx, exec.ID, status, reason+"\n"+nativeTurnUsageMarker+string(audit), nil)
		}
		// This internal call did not produce a public generation. Keep only a
		// labeled accounting receipt under the existing response-storage policy,
		// not prompts, encrypted compaction contents, cookies or transport data.
		if err := s.RequestService.UpdateRequestExecutionCompleted(txCtx, exec.ID, id, struct {
			NativeCompact json.RawMessage `json:"native_compact_settlement"`
		}{NativeCompact: audit}, nil); err != nil {
			return err
		}
		// Keep the execution-to-bill link even with body storage disabled.
		// Non-billable usage always gets an accounting diagnostic independent
		// of body retention. Neither update changes the terminal status.
		diagnostic := db.RequestExecution.Update().Where(requestexecution.IDEQ(exec.ID))
		if usage != nil {
			diagnostic.Where(requestexecution.ResponseBodyIsNil())
		}
		return diagnostic.SetErrorMessage(nativeTurnUsageMarker + string(audit)).Modify(biz.PreserveExecutionTime).Exec(txCtx)
	})
	if err != nil && !errors.Is(err, errNativeSettlementClaim) {
		if claimed && persistCtx.Err() == nil {
			// The ledger/status transaction rolled back, or its commit outcome
			// is unknown. Preserve the wire evidence for reconciliation without
			// claiming a bill, completing the execution or replaying anything.
			// Never overwrite a concurrent successful commit. A database outage
			// can prevent this diagnostic too; the caller still receives failure.
			if usage != nil {
				receipt = nativeTurnUsageReceipt{State: "unposted", Counters: receipt.Counters}
			}
			audit, _ := json.Marshal(receipt)
			_ = s.RequestService.RunInTransaction(persistCtx, func(txCtx context.Context) error {
				return ent.FromContext(txCtx).RequestExecution.UpdateOneID(exec.ID).Where(
					requestexecution.RequestIDEQ(req.ID), requestexecution.StatusEQ(requestexecution.StatusProcessing),
				).SetErrorMessage("Native turn settlement not posted\n" + nativeTurnUsageMarker + string(audit)).Select(requestexecution.FieldID).Exec(txCtx)
			})
		}
		return errNativeSettlementPersist
	}
	if tracker := s.capacity.tracker; err == nil && tracker != nil && usage != nil {
		tracker.AddTokens(exec.ChannelID, usage.TotalTokens)
	}
	return err
}
