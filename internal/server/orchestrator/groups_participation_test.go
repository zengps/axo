package orchestrator

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestRoutingParticipationLegacyFallbackStickyAndManual(t *testing.T) {
	ctx, client := setupTest(t)
	first := routingTestChannel(t, ctx, client, "first", "group-a", 100, channel.StatusEnabled)
	first = client.Channel.UpdateOne(first).SetSupportedModels([]string{"group-a", "group-b"}).
		SetSettings(&objects.ChannelSettings{AxoExcludedRoutingGroups: []string{"group-a"}}).SaveX(ctx)
	second := routingTestChannel(t, ctx, client, "second", "group-a", 10, channel.StatusEnabled)
	second = client.Channel.UpdateOne(second).SetSupportedModels([]string{"group-a", "group-b"}).SaveX(ctx)
	o := routingTestOrchestrator(t, client, first, second)
	selector := o.channelSelector.(*DefaultSelector)
	request := &llm.Request{Model: "group-a", APIFormat: llm.APIFormatOpenAIChatCompletion}
	selected, err := selector.Select(ctx, request)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, second.ID, selected[0].Channel.ID)

	request.Model = "group-b"
	selected, err = selector.Select(ctx, request)
	require.NoError(t, err)
	require.Len(t, selected, 2)

	request.Model = "group-a"
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 3, TraceStickyMode: biz.TraceStickyPreferPreviousChannel}}
	trace := &ent.Trace{ID: 10}
	sticky := WithTraceStickyLoadBalancedSelector(selector,
		NewLoadBalancer(policy, o.ChannelService, NewRoundRobinStrategy(o.ChannelService)), policy,
		&fakePreviousChannelProvider{traceChannelIDs: map[int]int{trace.ID: first.ID}})
	selected, err = sticky.Select(contexts.WithTrace(ctx, trace), request)
	require.NoError(t, err)
	require.Len(t, selected, 1, "excluded channel must not enter round-robin or retry fallback")
	require.Equal(t, second.ID, selected[0].Channel.ID)
	require.False(t, selected[0].TraceSticky)

	manual := NewSpecifiedChannelSelector(o.ChannelService, objects.GUID{ID: first.ID})
	selected, err = manual.Select(ctx, request)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, first.ID, selected[0].Channel.ID)

	second = client.Channel.UpdateOne(second).SetSettings(&objects.ChannelSettings{AxoExcludedRoutingGroups: []string{"group-a"}}).SaveX(ctx)
	o.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{{Channel: first}, {Channel: second}})
	selected, err = selector.Select(ctx, request)
	require.NoError(t, err)
	require.Empty(t, selected, "legacy fallback must not resurrect excluded members")
}

func TestRoutingParticipationAssociationsAndPreview(t *testing.T) {
	ctx, client := setupTest(t)
	target := routingTestChannel(t, ctx, client, "associated", "upstream", 10, channel.StatusEnabled)
	target = client.Channel.UpdateOne(target).SetSupportedModels([]string{"upstream", "group-a"}).
		SetSettings(&objects.ChannelSettings{AxoExcludedRoutingGroups: []string{"group-a"}}).SaveX(ctx)
	for _, name := range []string{"group-a", "group-b"} {
		client.Model.Create().SetModelID(name).SetName(name).SetDeveloper("test").SetIcon("test").SetGroup("test").
			SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{
				Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: target.ID, ModelID: "upstream"},
			}}}).SaveX(ctx)
	}
	o := routingTestOrchestrator(t, client, target)
	selector := o.channelSelector.(*DefaultSelector)
	for _, name := range []string{"group-a", "group-b"} {
		selected, err := selector.Select(ctx, &llm.Request{Model: name, APIFormat: llm.APIFormatOpenAIChatCompletion})
		require.NoError(t, err)
		if name == "group-a" {
			require.Empty(t, selected, "association exhaustion must not fall back to channel model entries")
		} else {
			require.Len(t, selected, 1)
		}
		for _, strategy := range []string{"adaptive", "failover", "circuit-breaker", "round-robin"} {
			preview, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: name, Strategy: &strategy, Stream: lo.ToPtr(false), PromptTokens: lo.ToPtr(0), APIFormat: llm.APIFormatOpenAIChatCompletion})
			require.NoError(t, err)
			require.Len(t, preview.Members, 1, "disabled participation retains a visible configuration reference")
			row := preview.Members[0]
			require.Equal(t, name == "group-b", row.ParticipationEnabled)
			require.Equal(t, name == "group-b", row.Eligible)
			require.True(t, row.Enabled, "group participation must not change channel status")
			if name == "group-a" {
				require.Equal(t, "participation-disabled", row.Health)
				require.Contains(t, row.EligibilityReason, "participation")
				require.Nil(t, row.RankMin)
				require.Nil(t, row.Score)
				require.Equal(t, "known-unavailable", preview.Availability)
			}
		}
	}
	key := &ent.APIKey{Profiles: &objects.APIKeyProfiles{ActiveProfile: "test", Profiles: []objects.APIKeyProfile{{Name: "test", ModelMappings: []objects.ModelMapping{{From: "alias", To: "group-a"}}}}}}
	preview, err := o.PreviewRouting(contexts.WithAPIKey(ctx, key), RoutingPreviewRequest{InboundModel: "alias", APIFormat: llm.APIFormatOpenAIChatCompletion})
	require.NoError(t, err)
	require.Equal(t, "group-a", preview.MappedModel)
	require.False(t, preview.Members[0].ParticipationEnabled)
	require.False(t, preview.Members[0].Eligible)
}

func TestRoutingParticipationConditionalAssociations(t *testing.T) {
	ctx, client := setupTest(t)
	target := routingTestChannel(t, ctx, client, "conditional", "upstream", 10, channel.StatusEnabled)
	target = client.Channel.UpdateOne(target).SetSettings(&objects.ChannelSettings{AxoExcludedRoutingGroups: []string{"group-a"}}).SaveX(ctx)
	resolved := []*resolvedAssociationCandidate{{
		channel: &biz.Channel{Channel: target},
		models:  []biz.ChannelModelEntry{{RequestModel: "upstream", ActualModel: "upstream"}},
		when: &objects.ModelAssociationWhen{Enabled: true, Condition: &objects.Condition{
			Type: objects.ConditionTypeCondition, Field: "stream", Operator: "eq", Value: true,
		}},
	}}
	for _, name := range []string{"group-a", "group-b"} {
		selected := filterResolvedCandidatesForRequest(ctx, &llm.Request{Model: name, Stream: lo.ToPtr(true), APIFormat: llm.APIFormatOpenAIChatCompletion}, resolved)
		if name == "group-a" {
			require.Empty(t, selected)
		} else {
			require.Len(t, selected, 1)
		}
	}
}

func TestGroupWithdrawalAfterSelectionSkipsOnlyThatFallback(t *testing.T) {
	ctx, db := setupTest(t)
	first := routingTestChannel(t, ctx, db, "active", "group-a", 100, channel.StatusEnabled)
	second := routingTestChannel(t, ctx, db, "standby", "group-a", 50, channel.StatusEnabled)
	system := newTestSystemService(db)
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: db, SystemService: system})
	t.Cleanup(channels.Stop)
	require.NoError(t, channels.ReloadEnabledChannelsCache(ctx))
	sel := NewDefaultSelector(channels, newTestModelService(db), system)
	s := &PersistenceState{CandidateSelector: sel, OriginalModel: "group-a"}
	in := &PersistentInboundTransformer{state: s}
	_, err := selectCandidates(in, nil, system).OnInboundLlmRequest(ctx, &llm.Request{Model: "group-a", APIFormat: llm.APIFormatOpenAIChatCompletion})
	require.NoError(t, err)
	var a, b *ChannelModelsCandidate
	for _, c := range s.ChannelModelsCandidates {
		switch c.Channel.ID {
		case first.ID:
			a = c
		case second.ID:
			b = c
		}
	}
	require.NotNil(t, a)
	require.NotNil(t, b)
	s.ChannelModelsCandidates, s.CurrentCandidate = []*ChannelModelsCandidate{a, b}, a
	require.NoError(t, channels.SetRoutingGroupParticipation(ctx, first.ID, "group-a", false))
	_, err = recheckGroupAfterQueue(s).OnOutboundRawRequest(ctx, &httpclient.Request{})
	require.ErrorIs(t, err, ErrNoAvailableCandidates)
	require.True(t, LocalAdmissionError(err))
	require.False(t, (&PersistentOutboundTransformer{state: s}).CanRetry(err))
	require.Equal(t, 1, s.nextCandidateIndex(0))
	s.CurrentCandidate = b
	_, err = recheckGroupAfterQueue(s).OnOutboundRawRequest(ctx, &httpclient.Request{})
	require.NoError(t, err)
	require.True(t, channels.GetEnabledChannel(first.ID).Settings.RoutingParticipationEnabled("group-b"))
}
