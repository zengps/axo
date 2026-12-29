package biz

import (
	"sync"
	"time"
)

const (
	groupDebtLimit = 8
	groupDebtAge   = 10 * time.Minute
	maxGroupDebts  = 4096
	// Bounded per route. Do not retain bodies, trace IDs or request objects.
	maxGroupRecoveries = 64
)

type groupRouteKey struct {
	inbound, actual string
	channelID       int
}

// A successful exchange can only tell us about the channel and upstream
// model actually used. Index debts by that pair, not by the client alias.
type groupFailoverTarget struct {
	channelID int
	actual    string
}

// GroupRecoveryStep records changes after the first recovery. A positive
// credit is an answer, a negative credit a relapse. Aliases share a sequence.
type GroupRecoveryStep struct {
	Sequence uint64
	Credit   int
}

// GroupFailoverSnapshot separates the naturally aged queue position from
// remaining debt. Steps is an immutable prefix; writers only ever append.
type GroupFailoverSnapshot struct {
	Base           int
	Debt           int
	RelapseDebt    int
	LastFailure    time.Time
	Anchor         time.Time
	AnchorSequence uint64
	Steps          []GroupRecoveryStep
}

type groupRouteDebt struct {
	base, level    int
	relapseLevel   int
	lastFailure    time.Time
	anchor         time.Time
	anchorSequence uint64
	steps          []GroupRecoveryStep
}

func (d groupRouteDebt) snapshot(now time.Time) GroupFailoverSnapshot {
	if d.base == 0 {
		return GroupFailoverSnapshot{}
	}
	age := max(0, int(now.Sub(d.lastFailure)/groupDebtAge))
	if age >= max(d.base, d.level) {
		return GroupFailoverSnapshot{}
	}
	relapseDebt := 0
	if d.relapseLevel > 0 {
		relapseDebt = max(0, d.relapseLevel-age)
	}
	return GroupFailoverSnapshot{Base: max(1, d.base-age), Debt: max(0, d.level-age), RelapseDebt: relapseDebt,
		LastFailure: d.lastFailure, Anchor: d.anchor, AnchorSequence: d.anchorSequence, Steps: d.steps[:len(d.steps):len(d.steps)]}
}

// GroupFailoverHealth stores only impaired or recently recovering routes. State is shared by this
// instance's protocol handlers, never persisted into configured channel weights.
// The zero value is ready for use. Preview reads do not create or refresh debt.
type GroupFailoverHealth struct {
	mu        sync.RWMutex
	routes    map[groupFailoverTarget]map[string]groupRouteDebt
	entries   int // Limit impaired routes, not just distinct targets.
	sequence  uint64
	nextSweep time.Time

	speed  groupSpeedStore // Recent success evidence, independent of availability debt.
	checks checkHistory
}

func (h *GroupFailoverHealth) Debt(group string, channelID int, actual string, now time.Time) int {
	return h.DebtSnapshot(group, channelID, actual, now).Debt
}

// DebtSnapshot reads the level and its failure time together. Expired entries never break ties.
func (h *GroupFailoverHealth) DebtSnapshot(group string, channelID int, actual string, now time.Time) GroupFailoverSnapshot {
	if h == nil {
		return GroupFailoverSnapshot{}
	}
	h.mu.RLock()
	local := h.routes[groupFailoverTarget{channelID, actual}][group]
	h.mu.RUnlock()
	return local.snapshot(now)
}

// Observe applies a terminal business attempt: a failure adds two steps, a
// confirmed answer restores two locally and one for each matching peer.
func (h *GroupFailoverHealth) Observe(group string, channelID int, actual string, success bool, now time.Time) {
	if h == nil || group == "" || actual == "" || channelID <= 0 {
		return
	}
	if success {
		h.RecoverAttempt(group, channelID, actual, now, now)
		return
	}
	h.fail(groupFailoverTarget{channelID, actual}, group, now)
}

func (h *GroupFailoverHealth) fail(target groupFailoverTarget, group string, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	full := h.entries >= maxGroupDebts
	if !now.Before(h.nextSweep) || full && h.routes[target][group].base == 0 {
		for route, groups := range h.routes {
			for alias, d := range groups {
				state := d.snapshot(now)
				if state.Base == 0 || full && state.Debt == 0 {
					delete(groups, alias)
					h.entries--
				}
			}
			if len(groups) == 0 {
				delete(h.routes, route)
			}
		}
		h.nextSweep = now.Add(groupDebtAge)
	}
	groups := h.routes[target]
	d, exists := groups[group]
	if !exists {
		if h.entries >= maxGroupDebts {
			return
		}
		if groups == nil {
			if h.routes == nil {
				h.routes = make(map[groupFailoverTarget]map[string]groupRouteDebt)
			}
			groups = make(map[string]groupRouteDebt)
			h.routes[target] = groups
		}
		h.entries++
	}
	if now.Before(d.lastFailure) {
		now = d.lastFailure
	}
	before := d.snapshot(now)
	level := min(groupDebtLimit, before.Debt+2)
	h.sequence++ // A new failure anchor and all movement steps share the same order.
	// Collapse pure failure runs into a single anchor. After a recovery,
	// retain its actual progress while the new level stays within the prior
	// outage depth: a slip debits the reached position instead of resetting to
	// the deepest earlier point. Sinking deeper than before.Base or hitting
	// saturation starts a fresh failure anchor at the tail of that level.
	if len(before.Steps) > 0 && len(before.Steps) < maxGroupRecoveries && level <= before.Base && level < groupDebtLimit {
		d.base, d.level, d.relapseLevel, d.lastFailure = before.Base, level, level, now
		d.steps = append(d.steps, GroupRecoveryStep{Sequence: h.sequence, Credit: -2})
		groups[group] = d
		return
	}
	groups[group] = groupRouteDebt{base: level, level: level, lastFailure: now, anchor: now, anchorSequence: h.sequence}
}

// RecoverAttempt restores two steps in the originating group and one in
// each group using this same upstream model and channel.
func (h *GroupFailoverHealth) RecoverAttempt(group string, channelID int, actual string, started, now time.Time) {
	if group != "" {
		h.recover(groupFailoverTarget{channelID, actual}, group, true, started, now)
	}
}

// RecoverExchange preserves local transport recovery without treating an
// unconfirmed answer as evidence for other groups.
func (h *GroupFailoverHealth) RecoverExchange(group string, channelID int, actual string, started, now time.Time) {
	if group != "" {
		h.recover(groupFailoverTarget{channelID, actual}, group, false, started, now)
	}
}

func (h *GroupFailoverHealth) recover(target groupFailoverTarget, group string, peers bool, started, now time.Time) {
	if h == nil || target.channelID <= 0 || target.actual == "" || started.IsZero() || now.Before(started) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	groups := h.routes[target]
	if len(groups) == 0 {
		return
	}
	h.sequence++
	for alias, d := range groups {
		// A slow earlier success cannot erase a failure that happened while
		// it was in flight. Check freshness independently for each alias.
		if (!peers && alias != group) || started.Before(d.lastFailure) {
			continue
		}
		steps := 1
		if group != "" && alias == group {
			steps = 2
		}
		prior := d.snapshot(now)
		if prior.Base == 0 || len(d.steps) == maxGroupRecoveries && prior.Debt == 0 {
			delete(groups, alias)
			h.entries--
			continue
		}
		if len(d.steps) == maxGroupRecoveries {
			// Rebase at the last relapse, never drop a new win or mutate a
			// published slice. A full journal with debt necessarily has a loss.
			for i := len(d.steps) - 1; i >= 0; i-- {
				if d.steps[i].Credit < 0 {
					d.base, d.relapseLevel = d.relapseLevel, 0
					d.anchor, d.anchorSequence = d.lastFailure, d.steps[i].Sequence
					d.steps = d.steps[i+1 : len(d.steps) : len(d.steps)]
					break
				}
			}
		}
		// Repayment commutes with idle decay. Keep the anchor even when the
		// last debt point clears, so that reply cannot jump an entire queue.
		d.level = max(0, d.level-steps)
		d.steps = append(d.steps, GroupRecoveryStep{Sequence: h.sequence, Credit: steps})

		groups[alias] = d
	}
	if len(groups) == 0 {
		delete(h.routes, target)
	}
}
