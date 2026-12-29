package orchestrator

import (
	"cmp"
	"slices"

	"github.com/looplj/axonhub/internal/server/biz"
)

// Keep the existing random draw in the native score, not in a promotion or
// demotion boundary. Debug, production and preview must plan the same slots.
func (t *failoverOrderTier) addStrategy(strategy LoadBalanceStrategy, score float64) {
	if _, random := strategy.(*RandomStrategy); !random {
		t.stableScore += score
	}
	if isHardUnavailableStrategyScore(strategy, score) {
		t.hardUnavailable = true
	}
}

// Yield this many healthy places, not a percentage of a channel's weight.
// The first two independent failures cost 2 then 5 places. Beyond that, scale
// to the actual size of the pool so a long outage reaches even a distant tail.
func failoverYield(level, peers int) int {
	switch {
	case level <= 0:
		return 0
	case level <= 4:
		return min(peers, [...]int{0, 1, 2, 3, 5}[level])
	case peers <= 5:
		return peers
	default:
		return min(peers, 5+((peers-5)*(level-4)+3)/4)
	}
}

type failoverPlace struct {
	tier                   *failoverOrderTier
	channel                *biz.Channel
	priority               int
	native, gap, pos, debt int
}

func (p *failoverPlace) samePool(q *failoverPlace) bool {
	return p.priority == q.priority && p.tier.hardUnavailable == q.tier.hardUnavailable
}

func (p *failoverPlace) clean() bool {
	return p.tier.Base == 0 || (p.debt == 0 && p.pos <= p.native)
}

// planFailover only sees the authorized candidates in this request. No global
// positions, database reads, probe traffic or side effects on the health store.
// With no incident, leave the original partial sort and jitter untouched.
func planFailover[T any](rows []T, get func(*T) (*failoverOrderTier, *biz.Channel, int)) {
	var entries []failoverPlace
	for i := range rows {
		t, _, _ := get(&rows[i])
		if t.Base > 0 {
			entries = make([]failoverPlace, len(rows))
			break
		}
	}
	if entries == nil {
		return
	}
	for i := range rows {
		t, ch, priority := get(&rows[i])
		entries[i] = failoverPlace{tier: t, channel: ch, priority: priority, debt: t.Base}
	}
	slices.SortStableFunc(entries, func(a, b failoverPlace) int {
		if a.priority != b.priority {
			return cmp.Compare(a.priority, b.priority)
		}
		if a.tier.hardUnavailable != b.tier.hardUnavailable {
			if a.tier.hardUnavailable {
				return 1
			}
			return -1
		}
		if a.tier.stableScore != b.tier.stableScore {
			return cmp.Compare(b.tier.stableScore, a.tier.stableScore)
		}
		if a.channel.OrderingWeight != b.channel.OrderingWeight {
			return cmp.Compare(b.channel.OrderingWeight, a.channel.OrderingWeight)
		}
		// Only locates a boundary inside a tie. Native ties within a slot
		// still use the original random draw (or the input-order strategy).
		return cmp.Compare(a.channel.ID, b.channel.ID)
	})
	for len(entries) != 0 {
		end := 1
		for end < len(entries) && entries[0].samePool(&entries[end]) {
			end++
		}
		planFailoverPool(entries[:end])
		entries = entries[end:]
	}
}

func planFailoverPool(pool []failoverPlace) {
	if len(pool) == 1 {
		t := pool[0].tier
		t.recoveredHome = t.Base > 0 && t.Debt == 0
		return
	}
	// Only losses already present at the first movement belong to the
	// baseline. Later failures must not retroactively consume earlier wins.
	firstMove := ^uint64(0)
	count := 0
	for i := range pool {
		steps := pool[i].tier.Steps
		if len(steps) != 0 {
			firstMove = min(firstMove, steps[0].Sequence)
			count += len(steps)
		}
	}
	healthy := 0
	for i := range pool {
		r := &pool[i]
		r.native = i
		if r.tier.AnchorSequence > firstMove {
			r.debt = 0
			count++
		}
		if r.debt == 0 {
			healthy++
		}
	}
	if healthy == len(pool) {
		return
	}
	// Preserve healthy seats and their native order. Failed candidates yield
	// those seats; remaining impaired seats sort by current debt, then arrival.
	ahead := 0
	for i := range pool {
		r := &pool[i]
		if r.debt == 0 {
			r.gap = 2*ahead + 1
			ahead++
		} else {
			r.gap = 2 * min(healthy, ahead+failoverYield(r.debt, len(pool)-1))
		}
	}
	slices.SortStableFunc(pool, func(a, b failoverPlace) int {
		if a.gap != b.gap {
			return cmp.Compare(a.gap, b.gap)
		}
		if a.debt != b.debt {
			return cmp.Compare(a.debt, b.debt)
		}
		return a.tier.Anchor.Compare(b.tier.Anchor)
	})
	order := make([]*failoverPlace, len(pool))
	for i := range pool {
		order[i], pool[i].pos = &pool[i], i
	}
	if count > 0 {
		replayFailoverMoves(order, count)
	}
	orderImpairedSeats(order)
	if count > 0 {
		assignRecoverySlots(order)
		return
	}
	slot := 0
	for i, r := range order {
		if i > 0 && (r.debt != order[i-1].debt || !r.tier.Anchor.Equal(order[i-1].tier.Anchor)) {
			slot++
		}
		r.tier.slot = slot
	}
}

// Movement budgets decide which seats healthy alternatives keep. Among the
// remaining seats, current debt outranks a route's older queue position. Keep
// the planned order within a level, including rotation after repeated losses.
func orderImpairedSeats(order []*failoverPlace) {
	last, count := 0, 0
	inverted := false
	for _, r := range order {
		if r.tier.Base > 0 {
			inverted = inverted || last > r.tier.Debt
			last = r.tier.Debt
			count++
		}
	}
	if !inverted {
		return
	}
	impaired := make([]*failoverPlace, 0, count)
	for _, r := range order {
		if r.tier.Base > 0 {
			impaired = append(impaired, r)
		}
	}
	slices.SortStableFunc(impaired, func(a, b *failoverPlace) int {
		return cmp.Compare(a.tier.Debt, b.tier.Debt)
	})
	for i, r := range order {
		if r.tier.Base > 0 {
			order[i] = impaired[0]
			order[i].pos = i
			impaired = impaired[1:]
		}
	}
}

// Replay the bounded recovery journal using each event's original movement
// budget. Debt order is applied after replay, including natural time aging.
func replayFailoverMoves(order []*failoverPlace, count int) {
	type change struct {
		row         *failoverPlace
		step        biz.GroupRecoveryStep
		bonus       int
		lastRelapse bool
	}
	moves := make([]change, 0, count)
	for _, r := range order {
		if r.debt == 0 && r.tier.Base > 0 {
			moves = append(moves, change{row: r, step: biz.GroupRecoveryStep{Sequence: r.tier.AnchorSequence, Credit: -r.tier.Base}})
		}
		lastNeg := -1
		for idx, step := range r.tier.Steps {
			if step.Credit < 0 {
				lastNeg = idx
			}
		}
		carry := 50
		for idx, step := range r.tier.Steps {
			if step.Credit > 0 {
				carry += min(100, max(0, r.channel.OrderingWeight))
			} else {
				carry = 50
			}
			moves = append(moves, change{r, step, carry / 100, idx == lastNeg})
			carry %= 100
		}
	}
	slices.SortStableFunc(moves, func(a, b change) int { return cmp.Compare(a.step.Sequence, b.step.Sequence) })
	for _, m := range moves {
		r := m.row
		prev := r.debt
		r.debt = max(0, min(8, prev-m.step.Credit))
		if m.step.Credit < 0 {
			// Idle aging runs from lastFailure (the last relapse). Applying it
			// here keeps aged debt aligned even when an earlier recovery clamped
			// r.debt at zero.
			if m.lastRelapse && r.debt > r.tier.RelapseDebt {
				r.debt = r.tier.RelapseDebt
			}
			if r.debt < prev {
				for r.pos > 0 {
					other := order[r.pos-1]
					if other.debt == 0 {
						if r.tier.stableScore < other.tier.stableScore ||
							(r.debt == 0 && r.tier.stableScore == other.tier.stableScore && r.pos <= r.native) ||
							(r.debt > 0 && r.pos <= r.native+failoverYield(r.debt, len(order)-1)) {
							break
						}
					} else if other.debt <= r.debt {
						break
					}
					r.swap(order, other)
				}
				continue
			}
			if r.debt == prev {
				continue
			}
			// New losses give up healthy places and queue behind earlier
			// losses of equal severity. A relapse debits its reached position.
			// After returning to the healthy front, a failure is a fresh loss
			// even if an earlier anchor remains in the journal. A slip while
			// still climbing behind impaired peers debits its reached position.
			recoveredHome := prev == 0 && r.pos <= r.native
			for k := 0; recoveredHome && k < r.pos; k++ {
				if order[k].debt > 0 {
					recoveredHome = false
				}
			}
			newLoss := recoveredHome || m.step.Sequence == r.tier.AnchorSequence
			remaining := max(1, failoverYield(r.debt, len(order)-1)-failoverYield(prev, len(order)-1))
			for r.pos+1 < len(order) {
				next := order[r.pos+1]
				if next.debt > r.debt {
					break
				}
				if remaining == 0 && !(next.debt > 0 && (newLoss || next.debt < r.debt)) {
					break
				}
				r.swap(order, next)
				if remaining > 0 && (!newLoss || next.debt == 0) {
					remaining--
				}
			}
			continue
		}

		for range m.step.Credit + m.bonus {
			if r.pos == 0 {
				break
			}
			other := order[r.pos-1]
			if r.debt > other.debt {
				// A partially recovered primary can reclaim some of the
				// surrendered healthy places, but not all of them.
				if r.pos <= r.native+failoverYield(r.debt, len(order)-1) || r.tier.stableScore < other.tier.stableScore {
					break
				}
			} else if r.debt == other.debt {
				if r.debt > 0 && !r.tier.Anchor.Before(other.tier.Anchor) {
					break
				}
				if r.debt == 0 && (r.tier.stableScore < other.tier.stableScore || r.tier.stableScore == other.tier.stableScore && r.native > other.native) {
					break
				}
			}
			r.swap(order, other)
		}
	}
}

func assignRecoverySlots(order []*failoverPlace) {
	slot := 0
	var minScoreAhead float64
	prevHome := false
	for i, r := range order {
		home := r.clean() && (i == 0 || r.tier.stableScore <= minScoreAhead)
		if i > 0 {
			if !prevHome || !home || order[i-1].tier.stableScore < r.tier.stableScore {
				slot++
			}
		}
		r.tier.slot = slot
		if r.tier.Base > 0 && home {
			r.tier.recoveredHome = true
		}
		if i == 0 || r.tier.stableScore < minScoreAhead {
			minScoreAhead = r.tier.stableScore
		}
		prevHome = home
	}
}

func (r *failoverPlace) swap(order []*failoverPlace, other *failoverPlace) {
	order[r.pos], order[other.pos] = other, r
	r.pos, other.pos = other.pos, r.pos
}
