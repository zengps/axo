package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/scheduler"
	"github.com/looplj/axonhub/llm"
)

const referencePriceURL = "https://models.dev/api.json"
const referencePriceKey = "axo_reference_model_prices"
const maxReferencePriceResponse = 32 << 20

var ErrReferencePriceBusy = errors.New("model prices are already updating")
var ErrInvalidReferencePriceSnapshot = errors.New("invalid reference model price snapshot")

// Use the developers' entries in the aggregate catalog, not reseller markups.
var referenceFamilies = map[string][]string{
	"openai": {"gpt", "o"}, "anthropic": {"claude"}, "google": {"gemini", "gemma"},
	"deepseek": {"deepseek"}, "xai": {"grok"}, "alibaba": {"qwen", "qvq"},
	"zhipuai": {"glm"}, "minimax": {"minimax"}, "moonshotai": {"kimi"},
	"v0": {"v0"}, "xiaomi": {"mimo"},
}

// ReferencePriceRates retains the distinction between an unquoted item and an
// explicitly free item. All quoted rates are USD per million tokens.
type ReferencePriceRates struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  *float64 `json:"cache_read,omitempty"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
}

type ReferencePriceTier struct {
	ReferencePriceRates
	Tier struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	} `json:"tier"`
}

type ReferencePrice struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	ReferencePriceRates
	Tiers           []ReferencePriceTier `json:"tiers,omitempty"`
	ContextOver200k *ReferencePriceRates `json:"context_over_200k,omitempty"`
}

// UnmarshalJSON rejects tier conditions that this estimator cannot interpret;
// otherwise encoding/json would silently discard them and use a cheaper band.
func (p *ReferencePrice) UnmarshalJSON(data []byte) error {
	type plain ReferencePrice
	var next plain
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for key, value := range fields {
		if key == "tiers" {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return ErrInvalidReferencePriceSnapshot
			}
			decoder := json.NewDecoder(bytes.NewReader(value))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&next.Tiers); err != nil {
				return fmt.Errorf("unsupported reference price tiers: %w", err)
			}
			var conditions []struct{ Tier map[string]json.RawMessage }
			if err := json.Unmarshal(value, &conditions); err != nil {
				return err
			}
			for _, condition := range conditions {
				if raw, present := condition.Tier["type"]; present && (bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || bytes.Equal(bytes.TrimSpace(raw), []byte(`""`))) {
					return ErrInvalidReferencePriceSnapshot
				}
			}
		} else if strings.Contains(key, "tier") || strings.Contains(key, "context") {
			if key != "context_over_200k" || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return ErrInvalidReferencePriceSnapshot
			}
			decoder := json.NewDecoder(bytes.NewReader(value))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&next.ContextOver200k); err != nil {
				return fmt.Errorf("unsupported legacy context price: %w", err)
			}
		}
	}
	*p = ReferencePrice(next)
	return nil
}

type ReferencePriceIssue struct {
	Model     string `json:"model"`
	Provider  string `json:"provider"`
	Reason    string `json:"reason"`
	Retained  bool   `json:"retained"`
	canRetain bool
}

type ReferencePriceSnapshot struct {
	Source        string                `json:"source"`
	IntervalHours int                   `json:"interval_hours"`
	UpdatedAt     *time.Time            `json:"updated_at"`
	Prices        []ReferencePrice      `json:"prices"`
	Issues        []ReferencePriceIssue `json:"issues,omitempty"`
}

type referencePriceBand struct {
	over  int64
	price objects.ModelPrice
}

type referencePriceState struct {
	view   ReferencePriceSnapshot
	prices map[string][]referencePriceBand
}

// ReferencePriceService publishes immutable, last-good snapshots. No request
// dispatch or usage-log write performs network I/O for pricing.
type ReferencePriceService struct {
	system      *SystemService
	client      *http.Client
	state       atomic.Pointer[referencePriceState]
	mu          sync.Mutex // serializes administrative writes and scheduled refresh
	lastAttempt time.Time
}

func NewReferencePriceService(system *SystemService) *ReferencePriceService {
	s := &ReferencePriceService{
		system: system,
		client: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		lastAttempt: time.Now(),
	}
	s.state.Store(&referencePriceState{view: ReferencePriceSnapshot{Source: referencePriceURL, IntervalHours: 24, Prices: []ReferencePrice{}}})
	return s
}

func (s *ReferencePriceService) Snapshot() ReferencePriceSnapshot { return s.state.Load().view }

func (s *ReferencePriceService) lookup(modelID string, usage *llm.Usage) (objects.ModelPrice, bool) {
	bands := s.state.Load().prices[modelID]
	if len(bands) == 0 {
		return objects.ModelPrice{}, false
	}
	// PromptTokens is the normalized total input, including cache reads/writes.
	// These are whole-request context bands, not progressive per-item tiers.
	for i := len(bands) - 1; i > 0; i-- {
		if usage.PromptTokens > bands[i].over {
			return bands[i].price, true
		}
	}
	return bands[0].price, true
}

func (s *ReferencePriceService) Register(ctx context.Context, sched *scheduler.Scheduler) error {
	value, err := authz.RunWithSystemBypass(ctx, "reference-model-prices", func(ctx context.Context) (string, error) {
		return s.system.getSystemValue(ctx, referencePriceKey)
	})
	if err == nil {
		var view ReferencePriceSnapshot
		if err := json.Unmarshal([]byte(value), &view); err != nil {
			return fmt.Errorf("read reference model prices: %w", err)
		}
		view.Source = referencePriceURL
		if view.IntervalHours < 0 || view.IntervalHours > 168 {
			return errors.New("invalid stored model price refresh interval")
		}
		prices, err := normalizeReferencePrices(view.Prices)
		if err != nil {
			return fmt.Errorf("read reference model prices: %w", err)
		}
		view.Prices = prices
		if view.UpdatedAt != nil {
			s.lastAttempt = *view.UpdatedAt
		}
		s.state.Store(buildReferencePriceState(view))
	} else if !ent.IsNotFound(err) {
		return err
	}
	return sched.Register(ctx, scheduler.TaskSpec{
		Name: "axo-reference-price-refresh", Description: "Refresh public model reference prices when due", FixRate: time.Minute,
	}, s.refreshIfDue)
}

func (s *ReferencePriceService) refreshIfDue(ctx context.Context) {
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	view := s.Snapshot()
	if view.IntervalHours == 0 {
		return
	}
	if time.Since(s.lastAttempt) < time.Duration(view.IntervalHours)*time.Hour {
		return
	}
	if _, err := s.refreshLocked(ctx); err != nil {
		log.Warn(ctx, "model price refresh failed; keeping last successful prices", log.Cause(err))
	}
}

func (s *ReferencePriceService) save(ctx context.Context, next *referencePriceState) error {
	data, err := json.Marshal(next.view)
	if err != nil {
		return err
	}
	_, err = authz.RunWithSystemBypass(ctx, "reference-model-prices", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.system.setSystemValue(ctx, referencePriceKey, string(data))
	})
	if err == nil {
		s.state.Store(next)
	}
	return err
}

func (s *ReferencePriceService) SetInterval(ctx context.Context, hours int) (ReferencePriceSnapshot, error) {
	if hours < 0 || hours > 168 {
		return ReferencePriceSnapshot{}, errors.New("invalid model price refresh interval")
	}
	if !s.mu.TryLock() {
		return ReferencePriceSnapshot{}, ErrReferencePriceBusy
	}
	defer s.mu.Unlock()
	next := *s.state.Load()
	next.view.IntervalHours = hours
	return next.view, s.save(ctx, &next)
}

// ImportReferencePriceSnapshot installs an existing development snapshot without
// contacting the price source or changing historical usage records.
func (s *ReferencePriceService) ImportReferencePriceSnapshot(ctx context.Context, view ReferencePriceSnapshot) (ReferencePriceSnapshot, error) {
	if view.Source != referencePriceURL || view.IntervalHours < 0 || view.IntervalHours > 168 ||
		view.UpdatedAt == nil || view.UpdatedAt.IsZero() || len(view.Prices) == 0 {
		return ReferencePriceSnapshot{}, ErrInvalidReferencePriceSnapshot
	}
	prices, err := normalizeReferencePrices(view.Prices)
	if err != nil {
		return ReferencePriceSnapshot{}, err
	}
	view.Prices = prices
	if !s.mu.TryLock() {
		return ReferencePriceSnapshot{}, ErrReferencePriceBusy
	}
	defer s.mu.Unlock()
	if err := s.save(ctx, buildReferencePriceState(view)); err != nil {
		return ReferencePriceSnapshot{}, err
	}
	s.lastAttempt = *view.UpdatedAt
	return view, nil
}

func (s *ReferencePriceService) Refresh(ctx context.Context) (ReferencePriceSnapshot, error) {
	if !s.mu.TryLock() {
		return ReferencePriceSnapshot{}, ErrReferencePriceBusy
	}
	defer s.mu.Unlock()
	return s.refreshLocked(ctx)
}

// One anonymous catalog request per refresh, independent of channel and provider counts.
func (s *ReferencePriceService) fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, referencePriceURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", req.URL.Host, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReferencePriceResponse+1))
	if len(body) > maxReferencePriceResponse {
		return nil, fmt.Errorf("%s price response is too large", req.URL.Host)
	}
	return body, err
}

func (s *ReferencePriceService) refreshLocked(ctx context.Context) (ReferencePriceSnapshot, error) {
	s.lastAttempt = time.Now()
	fetchCtx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	body, err := s.fetch(fetchCtx)
	if err != nil {
		return ReferencePriceSnapshot{}, err
	}
	prices, issues, err := parseReferencePrices(body)
	if err != nil {
		return ReferencePriceSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return ReferencePriceSnapshot{}, err
	}
	view := s.Snapshot()
	if len(issues) > 0 {
		count := len(prices)
		prices = retainValidatedBands(ctx, view.Prices, prices, issues)
		if len(prices) > count {
			slices.SortFunc(prices, func(a, b ReferencePrice) int { return strings.Compare(a.Model, b.Model) })
		}
	}
	now := time.Now().UTC()
	view.UpdatedAt, view.Prices, view.Issues = &now, prices, issues
	if err := s.save(ctx, buildReferencePriceState(view)); err != nil {
		return ReferencePriceSnapshot{}, err
	}
	return view, nil
}

func retainValidatedBands(ctx context.Context, previous, prices []ReferencePrice, issues []ReferencePriceIssue) []ReferencePrice {
	for i := range issues {
		issue := &issues[i]
		// A previously flattened base price cannot prove a context quote safe.
		// Retain only previously validated bands for the same developer and model.
		for _, old := range previous {
			if issue.canRetain && old.Model == issue.Model && old.Provider == issue.Provider && len(old.Tiers) > 0 {
				prices = append(prices, old)
				issue.Retained = true
				break
			}
		}
		log.Warn(ctx, "reference price quote quarantined", log.String("model_id", issue.Model), log.String("provider", issue.Provider), log.String("reason", issue.Reason))
	}
	return prices
}

func buildReferencePriceState(view ReferencePriceSnapshot) *referencePriceState {
	byModel := make(map[string][]referencePriceBand, len(view.Prices))
	for _, p := range view.Prices {
		if _, exists := byModel[p.Model]; exists {
			// Ambiguous final candidates must never become last-writer-wins.
			byModel[p.Model] = nil
			continue
		}
		bands := make([]referencePriceBand, 1, len(p.Tiers)+1)
		bands[0].price = referenceRatesToModelPrice(p.ReferencePriceRates)
		for _, tier := range p.Tiers {
			bands = append(bands, referencePriceBand{over: tier.Tier.Size, price: referenceRatesToModelPrice(tier.ReferencePriceRates)})
		}
		byModel[p.Model] = bands
	}
	return &referencePriceState{view: view, prices: byModel}
}

func referenceRatesToModelPrice(rates ReferencePriceRates) objects.ModelPrice {
	items := make([]objects.ModelPriceItem, 0, 4)
	add := func(code objects.PriceItemCode, rate *float64) {
		if rate != nil {
			items = append(items, objects.ModelPriceItem{ItemCode: code, Pricing: objects.Pricing{
				Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromFloat(*rate)),
			}})
		}
	}
	add(objects.PriceItemCodeUsage, rates.Input)
	add(objects.PriceItemCodeCompletion, rates.Output)
	add(objects.PriceItemCodePromptCachedToken, rates.CacheRead)
	add(objects.PriceItemCodeWriteCachedTokens, rates.CacheWrite)
	return objects.ModelPrice{Items: items}
}

func validReferenceRates(rates ReferencePriceRates) bool {
	if rates.Input == nil || rates.Output == nil {
		return false
	}
	for _, rate := range []*float64{rates.Input, rates.Output, rates.CacheRead, rates.CacheWrite} {
		if rate != nil && (*rate < 0 || math.IsNaN(*rate) || math.IsInf(*rate, 0)) {
			return false
		}
	}
	return true
}

func equalReferenceRates(a, b ReferencePriceRates) bool {
	equal := func(x, y *float64) bool { return (x == nil && y == nil) || (x != nil && y != nil && *x == *y) }
	return equal(a.Input, b.Input) && equal(a.Output, b.Output) && equal(a.CacheRead, b.CacheRead) && equal(a.CacheWrite, b.CacheWrite)
}

func normalizeReferencePrice(p ReferencePrice) (ReferencePrice, error) {
	if !validReferenceRates(p.ReferencePriceRates) {
		return ReferencePrice{}, ErrInvalidReferencePriceSnapshot
	}
	p.Tiers = slices.Clone(p.Tiers)
	for i := range p.Tiers {
		tier := &p.Tiers[i]
		// models.dev's authored schema defaults an omitted type to context.
		if tier.Tier.Type == "" {
			tier.Tier.Type = "context"
		}
		if tier.Tier.Type != "context" || tier.Tier.Size <= 0 || !validReferenceRates(tier.ReferencePriceRates) {
			return ReferencePrice{}, ErrInvalidReferencePriceSnapshot
		}
	}
	slices.SortFunc(p.Tiers, func(a, b ReferencePriceTier) int {
		if a.Tier.Size < b.Tier.Size {
			return -1
		}
		if a.Tier.Size > b.Tier.Size {
			return 1
		}
		return 0
	})
	for i := 1; i < len(p.Tiers); i++ {
		if p.Tiers[i-1].Tier.Size == p.Tiers[i].Tier.Size && !equalReferenceRates(p.Tiers[i-1].ReferencePriceRates, p.Tiers[i].ReferencePriceRates) {
			return ReferencePrice{}, fmt.Errorf("%w: conflicting context price tiers", ErrInvalidReferencePriceSnapshot)
		}
	}
	p.Tiers = slices.CompactFunc(p.Tiers, func(a, b ReferencePriceTier) bool { return a.Tier.Size == b.Tier.Size })
	if p.ContextOver200k != nil {
		if !validReferenceRates(*p.ContextOver200k) {
			return ReferencePrice{}, ErrInvalidReferencePriceSnapshot
		}
		if len(p.Tiers) == 0 {
			tier := ReferencePriceTier{ReferencePriceRates: *p.ContextOver200k}
			tier.Tier.Type, tier.Tier.Size = "context", 200000
			p.Tiers = []ReferencePriceTier{tier}
		} else if len(p.Tiers) != 1 || p.Tiers[0].Tier.Size < 200000 || !equalReferenceRates(p.Tiers[0].ReferencePriceRates, *p.ContextOver200k) {
			return ReferencePrice{}, fmt.Errorf("%w: conflicting context price aliases", ErrInvalidReferencePriceSnapshot)
		}
		// models.dev packages/core/src/generate.ts creates this legacy mirror
		// for a unique context tier >= 200k; tiers.size is the exact threshold.
		p.ContextOver200k = nil
	}
	return p, nil
}

func normalizeReferencePrices(prices []ReferencePrice) ([]ReferencePrice, error) {
	next := make([]ReferencePrice, 0, len(prices))
	seen := make(map[string]bool, len(prices))
	for _, p := range prices {
		if _, ok := referenceFamilies[p.Provider]; !ok || strings.TrimSpace(p.Model) == "" || seen[p.Model] {
			return nil, ErrInvalidReferencePriceSnapshot
		}
		p, err := normalizeReferencePrice(p)
		if err != nil {
			return nil, err
		}
		seen[p.Model] = true
		next = append(next, p)
	}
	return next, nil
}

func parseReferencePrices(body []byte) ([]ReferencePrice, []ReferencePriceIssue, error) {
	var providers map[string]struct {
		Models map[string]struct {
			ID, Family string
			Modalities struct{ Output []string }
			Cost       json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, nil, fmt.Errorf("invalid models.dev price catalog: %w", err)
	}
	var prices []ReferencePrice
	var issues []ReferencePriceIssue
	counts := make(map[string]int)
	for provider, prefixes := range referenceFamilies {
		for _, m := range providers[provider].Models {
			family := strings.ToLower(m.Family)
			if m.ID == "" || strings.Contains(strings.ToLower(m.ID), "embed") || strings.Contains(family, "embed") || !slices.Contains(m.Modalities.Output, "text") {
				continue
			}
			if !slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(family, prefix) }) {
				continue
			}
			counts[m.ID]++
			var p ReferencePrice
			if err := json.Unmarshal(m.Cost, &p); err != nil {
				issues = append(issues, ReferencePriceIssue{Model: m.ID, Provider: provider, Reason: err.Error()})
				continue
			}
			if !validReferenceRates(p.ReferencePriceRates) {
				continue
			}
			p.Model, p.Provider = m.ID, provider
			p, err := normalizeReferencePrice(p)
			if err != nil {
				issues = append(issues, ReferencePriceIssue{Model: m.ID, Provider: provider, Reason: err.Error()})
				continue
			}
			prices = append(prices, p)
		}
	}
	for model, count := range counts {
		if count > 1 {
			issues = slices.DeleteFunc(issues, func(issue ReferencePriceIssue) bool { return issue.Model == model })
			issues = append(issues, ReferencePriceIssue{Model: model, Reason: "ambiguous model identifier in price source"})
		}
	}
	for i := range issues {
		issues[i].canRetain = counts[issues[i].Model] == 1
	}
	prices = slices.DeleteFunc(prices, func(p ReferencePrice) bool { return counts[p.Model] != 1 })
	if len(prices) == 0 && len(issues) == 0 {
		return nil, nil, errors.New("models.dev returned no usable reference prices")
	}
	slices.SortFunc(prices, func(a, b ReferencePrice) int { return strings.Compare(a.Model, b.Model) })
	slices.SortFunc(issues, func(a, b ReferencePriceIssue) int { return strings.Compare(a.Model, b.Model) })
	return prices, issues, nil
}
