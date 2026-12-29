package orchestrator

// failoverBurstPressure is deliberately in ordering-weight points, not percent
// headroom: one occupied slot out of five costs one point instead of fourteen.
// Nearby preferences can share work before saturation without an idle channel
// ten weight points behind jumping ahead after the first admission.
const failoverBurstPressure = 5.0

// newFailoverBurstStrategy changes only below-capacity concurrency scoring. The
// regular strategy still owns RPM/TPM, cooldown, full-capacity and queue scoring;
// its pure scoreValues path is shared by production, debug and read-only preview.
// This is not admission or a reservation: simultaneous selections may observe
// the same free slots. The per-channel limiter remains the hard authority.
// Unset concurrency has no inferred capacity and therefore no occupancy penalty.
func newFailoverBurstStrategy(tracker *ChannelRequestTracker, manager *ChannelLimiterManager) *RateLimitAwareStrategy {
	strategy := NewRateLimitAwareStrategy(tracker, manager)
	strategy.failoverBurst = true
	return strategy
}
