package biz

import (
	"strings"
	"sync"
	"time"
)

const (
	groupSpeedLimit    = 12 // Base weight points, not availability-debt levels.
	groupSpeedInterval = 10 * time.Minute
	groupSpeedDecay    = 2
	maxGroupSpeedKeys  = 4096
)

type groupSpeedStore struct {
	mu      sync.RWMutex
	routes  map[groupRouteKey]groupRouteSpeed
	sweptAt time.Time
}

type groupRouteSpeed struct {
	lastSample time.Time // Also a short-lived high-water mark after recovery.
	lastSlow   time.Time // A fast sample clears confirmation; neutral ones do not renew it.
	raised     time.Time // Decay is anchored to the last confirmed slow sample, not the last read/write.
	points     int       // At raised, less any subsequent fast-sample repayments.
}

func (s groupRouteSpeed) penalty(at time.Time) int {
	if s.points == 0 {
		return 0
	}
	if at.Before(s.lastSample) {
		at = s.lastSample // A clock rollback must not undo an already observed recovery.
	}
	return max(0, s.points-groupSpeedDecay*int(at.Sub(s.raised)/groupSpeedInterval))
}

// groupSpeedChange compares like workloads. Treat implausible counters/timing as
// no evidence (not even a fast recovery); the bounds also keep duration math safe.
func groupSpeedChange(elapsed time.Duration, input, output int64) (int, bool) {
	if elapsed <= 0 || elapsed > time.Hour || input <= 0 || input > 4<<20 || output <= 0 || output > 256<<10 {
		return 0, false
	}
	// The thresholds already budget for an ordinary prompt and a short reply.
	// Credit only additional work: 8 generated tokens/s and 256 input tokens/s.
	adjusted := elapsed - time.Duration(max(0, output-256))*(time.Second/8) - time.Duration(max(0, input-4096))*(time.Second/256)
	switch {
	case adjusted >= 180*time.Second:
		return 3, true
	case adjusted >= 150*time.Second:
		return 2, true
	case adjusted >= 90*time.Second:
		return 1, true
	case adjusted <= 60*time.Second:
		return -3, true
	default:
		return 0, true
	}
}

// ObserveSpeed accepts one confirmed, completed ordinary text/tool success.
// The caller must prove the single provider attempt's duration (no queue, retry
// or consumer delay) and both positive provider usage counts. outputTokens is
// total generation work: do not add reasoning again if already included.
// at is the attempt's completion time, not a later callback/replay time.
func (h *GroupFailoverHealth) ObserveSpeed(group string, channelID int, actual string, elapsed time.Duration, inputTokens, outputTokens int64, at time.Time) {
	if h == nil || channelID <= 0 || strings.TrimSpace(group) == "" || strings.TrimSpace(actual) == "" || at.IsZero() {
		return
	}
	change, valid := groupSpeedChange(elapsed, inputTokens, outputTokens)
	if !valid {
		return
	}
	s := &h.speed
	key := groupRouteKey{group, actual, channelID}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.expire(at)
	d, found := s.routes[key]
	if found {
		// No execution IDs are retained. If independent attempts have the exact
		// same completion time, conservatively use only the first one.
		if !at.After(d.lastSample) {
			return
		}
	} else {
		// An old completion for an already swept key cannot restart confirmation.
		// At capacity, retain tracked routes; admit new keys after an expiry sweep.
		if s.sweptAt.Sub(at) >= groupSpeedInterval || len(s.routes) >= maxGroupSpeedKeys {
			return
		}
		if s.routes == nil {
			s.routes = make(map[groupRouteKey]groupRouteSpeed)
		}
	}

	switch {
	case change > 0:
		if !d.lastSlow.IsZero() && at.Sub(d.lastSlow) < groupSpeedInterval {
			d.points = min(groupSpeedLimit, d.penalty(at)+change)
			d.raised = at
		}
		d.lastSlow = at
	case change < 0:
		// Subtraction from the base commutes with idle decay. A quick success
		// must not restart a partially elapsed ten-minute recovery interval.
		d.points = max(0, d.points+change)
		d.lastSlow = time.Time{}
	}
	d.lastSample = at
	s.routes[key] = d
}

// Called under the write lock, at most once per interval. Keep recent healthy
// watermarks too: otherwise two delayed slow callbacks could undo a fast recovery.
func (s *groupSpeedStore) expire(at time.Time) {
	if !s.sweptAt.IsZero() && at.Sub(s.sweptAt) < groupSpeedInterval {
		return
	}
	for key, d := range s.routes {
		if at.Sub(d.lastSample) >= groupSpeedInterval && d.penalty(at) == 0 {
			delete(s.routes, key)
		}
	}
	s.sweptAt = at
}

// SpeedPenalty is a read-only, instance-local deduction from the route's base
// weight. Previews never refresh evidence, allocate state or delay idle recovery.
func (h *GroupFailoverHealth) SpeedPenalty(group string, channelID int, actual string, at time.Time) int {
	if h == nil || at.IsZero() {
		return 0
	}
	s := &h.speed
	s.mu.RLock()
	d := s.routes[groupRouteKey{group, actual, channelID}]
	s.mu.RUnlock()
	return d.penalty(at)
}
