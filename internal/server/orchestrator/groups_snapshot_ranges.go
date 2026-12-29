package orchestrator

// routingRankRange describes the full fallback-list position in the captured
// context, before retry top-K truncation. It is never a recorded selection.
type routingRankRange struct {
	Min        int
	Max        int
	TopKStatus string
}

// routingRankRanges compares native score intervals without drawing jitter or
// invoking a load balancer. Association priority precedes all bucket ordering;
// affinity precedes priority. Failover hard availability/debt and round-robin
// health partitions precede their native scores. Only an explicit native
// input-order tie mode resolves equal scores and weights; other ties remain ranges.
func routingRankRanges(scores []RoutingScore, input []*ChannelModelsCandidate, sticky *ChannelModelsCandidate, lb *LoadBalancer, topK int) []routingRankRange {
	ranges := make([]routingRankRange, len(scores))
	weightTieBreaker := lb != nil && lb.weightTieBreaker
	healthPartition := lb != nil && lb.roundRobinHealthFilter != nil
	var inputOrder map[*ChannelModelsCandidate]int
	if lb != nil && !lb.weightTieBreaker {
		inputOrder = make(map[*ChannelModelsCandidate]int, len(input))
		for i, candidate := range input {
			inputOrder[candidate] = i
		}
	}
	stickyIndex := -1
	if sticky != nil {
		for i, score := range scores {
			if score.Candidate.Channel.ID == sticky.Channel.ID && score.Candidate.Priority == sticky.Priority {
				stickyIndex = i
				break
			}
		}
	}
	tieOrder := func(i, j int) int {
		left, right := scores[i].Candidate, scores[j].Candidate
		if weightTieBreaker && left.Channel.OrderingWeight != right.Channel.OrderingWeight {
			if left.Channel.OrderingWeight > right.Channel.OrderingWeight {
				return -1
			}
			return 1
		}
		if inputOrder != nil {
			leftIndex, leftOK := inputOrder[left]
			rightIndex, rightOK := inputOrder[right]
			if leftOK && rightOK && leftIndex != rightIndex {
				if leftIndex < rightIndex {
					return -1
				}
				return 1
			}
		}
		return 0
	}
	compare := func(i, j int) int {
		left, right := scores[i], scores[j]
		if i == stickyIndex {
			return -1
		}
		if j == stickyIndex {
			return 1
		}
		if left.Candidate.Priority < right.Candidate.Priority {
			return -1
		}
		if left.Candidate.Priority > right.Candidate.Priority {
			return 1
		}
		if lb != nil {
			if order := lb.compareFailoverTiers(left.failoverTier, right.failoverTier); order != 0 {
				return order
			}
		}
		if healthPartition {
			leftHealth, rightHealth := healthRank(left.Health), healthRank(right.Health)
			if leftHealth < rightHealth {
				return -1
			}
			if leftHealth > rightHealth {
				return 1
			}
		}
		if left.Score > right.ScoreMax {
			return -1
		}
		if left.Score == right.ScoreMax {
			if right.ScoreMax > right.Score {
				return -1
			} // right upper bound is exclusive.
			if left.ScoreMax > left.Score {
				if tieOrder(i, j) < 0 {
					return -1
				}
				return 0 // equality at left's inclusive minimum is a possible tie.
			}
			return tieOrder(i, j)
		}
		if right.Score > left.ScoreMax {
			return 1
		}
		if right.Score == left.ScoreMax {
			if left.ScoreMax > left.Score || tieOrder(i, j) > 0 {
				return 1
			}
			return 0 // equality at right's inclusive minimum is a possible tie.
		}
		return 0 // overlapping score intervals can produce either order.
	}
	for i := range ranges {
		ranges[i] = routingRankRange{Min: 1, Max: len(scores), TopKStatus: "outside"}
	}
	for i := range scores {
		for j := range i {
			switch compare(i, j) {
			case -1:
				ranges[j].Min++
				ranges[i].Max--
			case 1:
				ranges[i].Min++
				ranges[j].Max--
			}
		}
	}
	for i := range ranges {
		if ranges[i].Max <= topK {
			ranges[i].TopKStatus = "within"
		} else if ranges[i].Min <= topK {
			ranges[i].TopKStatus = "possible"
		}
	}
	return ranges
}
