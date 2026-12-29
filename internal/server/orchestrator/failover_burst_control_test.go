package orchestrator

import "testing"

// The old scorer is retained only as an isolated control. It uses the same real
// loopback senders and admission middleware, so a routing-only regression can
// be distinguished from synthetic load or a preview assertion.
func TestFailoverBurstTwentyLegacyHeadroomControl(t *testing.T) {
	candidates := failoverBurstCandidates(failoverBurstDevelopmentShape)
	manager := NewChannelLimiterManager()
	tracker := NewChannelRequestTracker()
	lb := failoverBurstBalancer(manager, tracker, nil)
	lb.strategies[2] = NewRateLimitAwareStrategy(tracker, manager)
	evidence := runFailoverBurstSenders(t, candidates, manager, lb, false)
	usedLowerFront := false
	for _, id := range evidence.Preferred {
		if id > 7 {
			usedLowerFront = true
		}
	}
	if !usedLowerFront {
		t.Fatal("legacy headroom must demonstrate lower weights overtaking the still-available 100-weight front")
	}
	if len(evidence.Sent) <= 7 {
		t.Fatalf("legacy control should spread across more than seven channels, got %v", evidence.Sent)
	}
}
