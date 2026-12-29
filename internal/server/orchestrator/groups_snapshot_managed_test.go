package orchestrator

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

func managedPreviewInput(model string) RoutingPreviewRequest {
	return RoutingPreviewRequest{
		InboundModel: model, APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat,
		Strategy: lo.ToPtr(biz.LoadBalancerStrategyRoundRobin), Stream: lo.ToPtr(false), PromptTokens: lo.ToPtr(0),
	}
}

func requireManagedPreviewRanks(t *testing.T, preview *RoutingPreview, ids ...int) map[int]RoutingPreviewMember {
	t.Helper()
	eligible := []int{}
	members := make(map[int]RoutingPreviewMember, len(preview.Members))
	for _, member := range preview.Members {
		members[member.ChannelID] = member
		if member.Eligible {
			eligible = append(eligible, member.ChannelID)
			require.NotNil(t, member.RankMin)
			require.NotNil(t, member.RankMax)
			require.Equal(t, len(eligible), *member.RankMin)
			require.Equal(t, len(eligible), *member.RankMax)
			require.NotNil(t, member.Score)
		} else {
			require.Nil(t, member.RankMin)
			require.Nil(t, member.RankMax)
			require.Nil(t, member.Score)
			require.Nil(t, member.ScoreMax)
			require.Empty(t, member.ScoreParts)
			require.Empty(t, member.StickySource)
			require.Equal(t, "excluded", member.TopKStatus)
			require.NotEmpty(t, member.EligibilityReason)
		}
	}
	require.Equal(t, append([]int{}, ids...), eligible)
	return members
}

func TestRoutingPreviewManagedFreshModelAccess(t *testing.T) {
	f := newManagedRoutingFixture(t)
	first := f.db.Channel.GetX(f.ctx, f.candidates[0].Channel.ID)
	second := f.db.Channel.GetX(f.ctx, f.candidates[1].Channel.ID)
	selected, _ := f.key(t, "Selected", first.ID, second.ID)
	selected = f.db.APIKey.UpdateOne(selected).SetProfiles(&objects.APIKeyProfiles{
		ActiveProfile: "old", Profiles: []objects.APIKeyProfile{{
			Name: "old", ModelIDs: []string{"old-alias"}, ModelMappings: []objects.ModelMapping{{From: "old-alias", To: "missing"}},
		}},
	}).SaveX(f.ctx)
	selected.Edges.Project = f.project
	o := routingTestOrchestrator(t, f.db, first, second)
	f.db.APIKey.UpdateOneID(selected.ID).SetProfiles(&objects.APIKeyProfiles{
		ActiveProfile: "current", Profiles: []objects.APIKeyProfile{{
			Name: "current", ModelIDs: []string{"current-alias"}, ModelMappings: []objects.ModelMapping{{From: "current-alias", To: "fixture"}},
		}},
	}).SaveX(f.ctx)
	ctx := contexts.WithAPIKey(f.owner, selected)

	preview, err := o.PreviewRouting(ctx, managedPreviewInput("current-alias"))
	require.NoError(t, err)
	require.Equal(t, "fixture", preview.MappedModel)
	requireManagedPreviewRanks(t, preview, first.ID, second.ID)
	for _, name := range []string{"old-alias", "fixture"} {
		denied, err := o.PreviewRouting(ctx, managedPreviewInput(name))
		require.ErrorContains(t, err, "not allowed")
		require.Nil(t, denied)
	}
	require.Equal(t, "old", selected.Profiles.ActiveProfile)
}

func TestRoutingPreviewManagedFreshProfileIntersection(t *testing.T) {
	for _, mode := range []string{"channel-ids", "key-tags", "project-tags", "both-tags"} {
		t.Run(mode, func(t *testing.T) {
			f := newManagedRoutingFixture(t)
			first := f.db.Channel.GetX(f.ctx, f.candidates[0].Channel.ID)
			second := f.db.Channel.GetX(f.ctx, f.candidates[1].Channel.ID)
			third := f.db.Channel.GetX(f.ctx, f.candidates[2].Channel.ID)
			selected, _ := f.key(t, "Selected", first.ID, second.ID, third.ID)
			keyProfile := objects.APIKeyProfile{Name: "current"}
			projectProfile := objects.ProjectProfile{Name: "current"}
			switch mode {
			case "channel-ids":
				keyProfile.ChannelIDs = []int{first.ID, second.ID}
				projectProfile.ChannelIDs = []int{second.ID, third.ID}
			case "key-tags":
				keyProfile.ChannelTags = []string{"key-grant"}
			case "project-tags":
				projectProfile.ChannelTags = []string{"project-grant"}
			case "both-tags":
				keyProfile.ChannelTags = []string{"key-grant"}
				projectProfile.ChannelTags = []string{"project-grant"}
			}
			// The cache has the opposite tag decision from persisted configuration.
			first.Tags = []string{"key-grant", "project-grant"}
			third.Tags = []string{"key-grant", "project-grant"}
			o := routingTestOrchestrator(t, f.db, first, second, third)
			f.db.Channel.UpdateOneID(second.ID).SetTags([]string{"key-grant", "project-grant"}).SaveX(f.ctx)
			f.db.APIKey.UpdateOneID(selected.ID).SetProfiles(&objects.APIKeyProfiles{
				ActiveProfile: "current", Profiles: []objects.APIKeyProfile{keyProfile},
			}).SaveX(f.ctx)
			f.db.Project.UpdateOneID(f.project.ID).SetProfiles(&objects.ProjectProfiles{
				ActiveProfile: "current", Profiles: []objects.ProjectProfile{projectProfile},
			}).SaveX(f.ctx)

			preview, err := o.PreviewRouting(contexts.WithAPIKey(f.owner, selected), managedPreviewInput("fixture"))
			require.NoError(t, err)
			members := requireManagedPreviewRanks(t, preview, second.ID)
			for _, id := range []int{first.ID, third.ID} {
				require.Contains(t, members[id].EligibilityReason, "current API-key/project channel restrictions")
			}
		})
	}
}

func TestRoutingPreviewManagedLiveScopeBeforeSticky(t *testing.T) {
	f := newManagedRoutingFixture(t)
	first := f.db.Channel.UpdateOneID(f.candidates[0].Channel.ID).SetOrderingWeight(20).SetTags([]string{"grant"}).SaveX(f.ctx)
	second := f.db.Channel.UpdateOneID(f.candidates[1].Channel.ID).SetOrderingWeight(80).SetTags([]string{"grant"}).SaveX(f.ctx)
	foreign := f.db.Channel.UpdateOneID(f.candidates[2].Channel.ID).SetOrderingWeight(100).SetTags([]string{"grant"}).SaveX(f.ctx)
	add := func(name string) *ent.Channel {
		row := routingTestChannel(t, f.ctx, f.db, name, "fixture", 100, channel.StatusEnabled)
		return f.db.Channel.UpdateOne(row).SetTags([]string{"grant"}).SaveX(f.ctx)
	}
	disabled, revoked, missing, incompatible := add("disabled-stale"), add("revoked-tag"), add("missing-cache"), add("stream-forbidden")
	incompatible = f.db.Channel.UpdateOne(incompatible).SetPolicies(objects.ChannelPolicies{Stream: objects.CapabilityPolicyForbid}).SaveX(f.ctx)
	selected, _ := f.key(t, "Selected", first.ID, second.ID, disabled.ID, revoked.ID, missing.ID, incompatible.ID)
	selected = f.db.APIKey.UpdateOne(selected).SetProfiles(&objects.APIKeyProfiles{
		ActiveProfile: "grant", Profiles: []objects.APIKeyProfile{{Name: "grant", ChannelTags: []string{"grant"}}},
	}).SaveX(f.ctx)
	o := routingTestOrchestrator(t, f.db, foreign, disabled, revoked, incompatible, first, second)
	f.db.Channel.UpdateOneID(disabled.ID).SetStatus(channel.StatusDisabled).SaveX(f.ctx)
	f.db.Channel.UpdateOneID(revoked.ID).SetTags([]string{"revoked"}).SaveX(f.ctx)
	o.RequestService = newTestRequestServiceForChannels(f.db, o.SystemService)
	require.NoError(t, o.SystemService.SetRetryPolicy(f.ctx, &biz.RetryPolicy{
		Enabled: true, MaxChannelRetries: 1, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel,
	}))
	trace := f.db.Trace.Create().SetProjectID(f.project.ID).SetTraceID("managed-preview-trace").SaveX(f.ctx)
	f.db.Request.Create().SetProjectID(f.project.ID).SetTraceID(trace.ID).SetChannelID(foreign.ID).SetModelID("fixture").SetRequestBody([]byte(`{}`)).SetStatus(request.StatusCompleted).SaveX(f.ctx)
	o.RequestService.RememberSuccessfulFailoverChannel(f.ctx, trace.ID, trace.ThreadID, foreign.ID)
	ctx := contexts.WithTrace(contexts.WithAPIKey(f.owner, selected), trace)
	input := managedPreviewInput("fixture")
	input.Strategy, input.Stream, input.TraceID = lo.ToPtr(biz.LoadBalancerStrategyFailover), lo.ToPtr(true), &trace.TraceID

	preview, err := o.PreviewRouting(ctx, input)
	require.NoError(t, err)
	members := requireManagedPreviewRanks(t, preview, second.ID, first.ID)
	require.Equal(t, "eligible", preview.Availability)
	require.Len(t, members, 7)
	require.Contains(t, members[foreign.ID].EligibilityReason, "managed recipient grant")
	require.Contains(t, members[revoked.ID].EligibilityReason, "current API-key/project channel restrictions")
	require.Contains(t, members[disabled.ID].EligibilityReason, "disabled")
	require.Equal(t, "disabled", members[disabled.ID].Health)
	require.Equal(t, "missing-cache", members[missing.ID].Health)
	require.Contains(t, members[incompatible.ID].EligibilityReason, "stream policy")
	require.Empty(t, members[first.ID].StickySource)
	require.Empty(t, members[second.ID].StickySource)
	require.Equal(t, 1, f.db.Request.Query().CountX(f.ctx))
	require.Zero(t, f.db.RequestExecution.Query().CountX(f.ctx))
}

func TestRoutingPreviewManagedEmptyScopeIsNotWildcard(t *testing.T) {
	for _, mode := range []string{"empty-grant", "disjoint-profiles", "disabled-channel"} {
		t.Run(mode, func(t *testing.T) {
			f := newManagedRoutingFixture(t)
			first := f.db.Channel.GetX(f.ctx, f.candidates[0].Channel.ID)
			second := f.db.Channel.GetX(f.ctx, f.candidates[1].Channel.ID)
			selected, recipient := f.key(t, "Selected", first.ID)
			o := routingTestOrchestrator(t, f.db, first, second)
			switch mode {
			case "empty-grant":
				require.NoError(t, biz.UpdateManagedRecipient(f.owner, f.db, recipient.ID, []int{}, true, recipient.Revision))
			case "disjoint-profiles":
				f.db.APIKey.UpdateOneID(selected.ID).SetProfiles(&objects.APIKeyProfiles{
					ActiveProfile: "current", Profiles: []objects.APIKeyProfile{{Name: "current", ChannelIDs: []int{second.ID}}},
				}).SaveX(f.ctx)
			case "disabled-channel":
				f.db.Channel.UpdateOneID(first.ID).SetStatus(channel.StatusDisabled).SaveX(f.ctx)
			}

			preview, err := o.PreviewRouting(contexts.WithAPIKey(f.owner, selected), managedPreviewInput("fixture"))
			require.NoError(t, err)
			members := requireManagedPreviewRanks(t, preview)
			require.Len(t, members, 3)
			require.Equal(t, "known-unavailable", preview.Availability)
			require.Equal(t, "configured-only", preview.RankingKind)
			require.Contains(t, members[second.ID].EligibilityReason, "managed recipient grant")
			if mode == "disabled-channel" {
				require.Equal(t, "disabled", members[first.ID].Health)
			} else {
				require.Contains(t, members[first.ID].EligibilityReason, "managed recipient grant")
			}
		})
	}
}

func TestRoutingPreviewManagedInvalidBindingFailsClosed(t *testing.T) {
	for _, mode := range []string{"disabled-recipient", "disabled-key", "rotated-key", "foreign-recipient", "archived-project", "policy-disabled"} {
		t.Run(mode, func(t *testing.T) {
			f := newManagedRoutingFixture(t)
			first := f.db.Channel.GetX(f.ctx, f.candidates[0].Channel.ID)
			selected, recipient := f.key(t, "Selected", first.ID)
			o := routingTestOrchestrator(t, f.db, first)
			switch mode {
			case "disabled-recipient":
				require.NoError(t, biz.UpdateManagedRecipient(f.owner, f.db, recipient.ID, []int{first.ID}, false, recipient.Revision))
			case "disabled-key":
				f.db.APIKey.UpdateOneID(selected.ID).SetStatus(apikey.StatusDisabled).SaveX(f.ctx)
			case "rotated-key":
				f.db.APIKey.UpdateOneID(selected.ID).SetKey("fixture-rotated-digest").SaveX(f.ctx)
			case "foreign-recipient":
				_, foreign := f.key(t, "Other", first.ID)
				selected.ManagedRecipientID = &foreign.ID
			case "archived-project":
				f.db.Project.UpdateOneID(f.project.ID).SetStatus(project.StatusArchived).SaveX(f.ctx)
			case "policy-disabled":
				t.Setenv("AXO_MANAGED_RECIPIENTS", "0")
			}

			preview, err := o.PreviewRouting(contexts.WithAPIKey(f.owner, selected), managedPreviewInput("fixture"))
			require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
			require.Nil(t, preview)
		})
	}
}
