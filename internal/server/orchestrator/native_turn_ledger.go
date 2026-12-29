package orchestrator

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

// AXO's quota, request detail and backup treat a usage row as one logical
// request. Price each physical dispatch independently (tier/per-call prices
// cannot be applied to summed tokens), then fold its bill into the request row
// inside the same transaction as the execution receipt. Nothing can observe a
// second committed bill. The transport serializes phases; the DB claim makes
// re-entry on a settled execution impossible even with a second callback.
func (p *PersistentOutboundTransformer) postNativePhaseUsage(ctx context.Context, exec *ent.RequestExecution, u *llm.Usage, receipt *nativeTurnUsageReceipt) error {
	db := ent.FromContext(ctx)
	if db == nil || ent.TxFromContext(ctx) == nil || u == nil || receipt == nil {
		return errNativeSettlementInput
	}
	r := p.state.Request
	if err := db.Request.UpdateOneID(r.ID).Where(request.ProjectIDEQ(r.ProjectID), request.APIKeyIDEQ(r.APIKeyID)).SetUpdatedAt(time.Now()).Select(request.FieldID).Exec(ctx); err != nil {
		return err
	}
	lookupCtx := authz.WithSystemBypass(ctx, "native settlement: read only the admitted request bill")
	prior, err := db.UsageLog.Query().Where(usagelog.RequestIDEQ(r.ID), usagelog.ProjectIDEQ(r.ProjectID), usagelog.APIKeyIDEQ(r.APIKeyID)).Only(lookupCtx)
	if err != nil && !ent.IsNotFound(err) {
		return err
	}
	if prior != nil && (prior.ProjectID != r.ProjectID || prior.APIKeyID != r.APIKeyID || prior.ModelID != exec.ModelID || prior.ChannelID != exec.ChannelID || prior.Format != r.Format || prior.Source != usagelog.Source(r.Source)) {
		return errNativeSettlementInput
	}
	phase, err := p.state.UsageLogService.CreateUsageLog(ctx, biz.CreateUsageLogParams{
		RequestID: r.ID, ProjectID: r.ProjectID, APIKeyID: &r.APIKeyID, ChannelID: exec.ChannelID, ActualModelID: exec.ModelID,
		Format: r.Format, Source: usagelog.Source(r.Source), Usage: u,
	})
	if err != nil {
		return err
	}
	receipt.State, receipt.UsageLogID = "recorded", phase.ID
	receipt.Cost, receipt.CostItems, receipt.PriceReferenceID = phase.TotalCost, phase.CostItems, phase.CostPriceReferenceID
	if prior == nil {
		return nil
	}
	// All validated component counters are bounded by total_tokens. Reject
	// overflow rather than persisting a wrapped negative customer balance.
	if prior.TotalTokens < 0 || phase.TotalTokens < 0 || math.MaxInt64-prior.TotalTokens < phase.TotalTokens {
		return errNativeSettlementInput
	}
	upd := db.UsageLog.UpdateOneID(prior.ID).AddPromptTokens(phase.PromptTokens).AddCompletionTokens(phase.CompletionTokens).
		AddTotalTokens(phase.TotalTokens).AddPromptCachedTokens(phase.PromptCachedTokens).AddPromptWriteCachedTokens(phase.PromptWriteCachedTokens).
		AddCompletionReasoningTokens(phase.CompletionReasoningTokens).SetCostItems(append(prior.CostItems, phase.CostItems...))
	// total_cost is the posted amount, not an estimate for an unpriced phase.
	// Null + known keeps the known subtotal; all-unknown stays null. Each
	// phase receipt independently distinguishes a true zero from no price.
	if prior.TotalCost == nil {
		upd.SetNillableTotalCost(phase.TotalCost)
	} else if phase.TotalCost != nil {
		upd.SetTotalCost(decimal.NewFromFloat(*prior.TotalCost).Add(decimal.NewFromFloat(*phase.TotalCost)).InexactFloat64())
	}
	if prior.CostPriceReferenceID != phase.CostPriceReferenceID {
		upd.ClearCostPriceReferenceID() // no single price revision covers all phases
	}
	if err := upd.Select(usagelog.FieldID).Exec(ctx); err != nil {
		return err
	}
	if err := db.UsageLog.DeleteOneID(phase.ID).Exec(ctx); err != nil {
		return err
	}
	receipt.UsageLogID = prior.ID
	return nil
}

// Own the single final-generation posting at the regular delivery boundary,
// not in the transport. The response body and normal completion metrics are
// still written by the normal success middleware. The receipt CAS guards an
// accidental second callback before it can modify the logical bill.
func (e *nativeTurnTransport) postFinalUsage(ctx context.Context, body []byte, stream bool) error {
	receipt, usage := nativeReportedUsage(nativeMeterRoot(body), len(body) != 0, stream)
	exec := e.out.state.RequestExec
	if usage == nil {
		return e.out.auditNativeFinalUsage(ctx, exec, receipt)
	}
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := e.out.state.RequestService.RunInTransaction(persistCtx, func(txCtx context.Context) error {
		db := ent.FromContext(txCtx)
		claim := db.RequestExecution.UpdateOneID(exec.ID).Where(requestexecution.StatusEQ(requestexecution.StatusProcessing),
			requestexecution.RequestIDEQ(e.out.state.Request.ID), requestexecution.Or(requestexecution.ErrorMessageIsNil(), requestexecution.ErrorMessageEQ("")))
		if err := claim.SetUpdatedAt(time.Now()).Select(requestexecution.FieldID).Exec(txCtx); err != nil {
			return err
		}
		if err := e.out.postNativePhaseUsage(txCtx, exec, usage, &receipt); err != nil {
			return err
		}
		audit, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		return db.RequestExecution.UpdateOneID(exec.ID).SetErrorMessage(nativeTurnUsageMarker + string(audit)).Select(requestexecution.FieldID).Exec(txCtx)
	})
	if err != nil {
		return errNativeSettlementPersist
	}
	return nil
}
