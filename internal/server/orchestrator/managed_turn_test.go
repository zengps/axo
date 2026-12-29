package orchestrator

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func turnKeyProfile(model, mapped string, ids ...int) *objects.APIKeyProfiles {
	return &objects.APIKeyProfiles{ActiveProfile: "active", Profiles: []objects.APIKeyProfile{{
		Name: "active", ModelIDs: []string{model}, ModelMappings: []objects.ModelMapping{{From: model, To: mapped}}, ChannelIDs: ids,
	}}}
}

func TestManagedResponsesTurnsReadCurrentProfiles(t *testing.T) {
	f := newManagedRoutingFixture(t)
	first, second, third := f.candidates[0].Channel.ID, f.candidates[1].Channel.ID, f.candidates[2].Channel.ID
	f.project = f.db.Project.UpdateOne(f.project).SetProfiles(&objects.ProjectProfiles{ActiveProfile: "old", Profiles: []objects.ProjectProfile{{Name: "old", ChannelIDs: []int{first, third}}}}).SaveX(f.ctx)
	key, _ := f.key(t, "Selected", first, second, third)
	key = f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("old", "first-group", first)).SaveX(f.ctx)
	key.Edges.Project = f.project
	ctx := shared.WithResponsesWebSocket(contexts.WithAPIKey(f.ctx, key))
	settings := biz.NewSystemService(biz.SystemServiceParams{Ent: f.db})
	start := func(model string) (*PersistenceState, error) {
		// Same authenticated connection, separate Process state per normalized response.create.
		state := &PersistenceState{APIKey: key, CandidateSelector: &staticChannelSelector{candidates: f.candidates}, ModelMapper: NewModelMapper()}
		in, _ := NewPersistentTransformers(state, responses.NewInboundTransformer())
		req, err := in.TransformRequest(ctx, &httpclient.Request{Body: []byte(fmt.Sprintf(`{"model":%q,"input":"fixture","stream":true}`, model))})
		if err != nil {
			return nil, err
		}
		for _, m := range []pipeline.Middleware{checkApiKeyModelAccess(in), applyModelMapping(in), selectCandidates(in, nil, settings)} {
			req, err = m.OnInboundLlmRequest(ctx, req)
			if err != nil {
				return nil, err
			}
		}
		return state, nil
	}
	prior, err := start("old")
	require.NoError(t, err)
	require.Equal(t, "first-group", prior.OriginalModel)
	require.Equal(t, f.candidates[:1], prior.ChannelModelsCandidates)
	f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("new", "second-group", first, second)).SaveX(f.ctx)
	f.db.Project.UpdateOne(f.project).SetProfiles(&objects.ProjectProfiles{ActiveProfile: "new", Profiles: []objects.ProjectProfile{{Name: "new", ChannelIDs: []int{second, third}}}}).SaveX(f.ctx)
	_, err = start("old")
	require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
	next, err := start("new")
	require.NoError(t, err)
	require.Equal(t, "second-group", next.OriginalModel)
	require.Equal(t, f.candidates[1:2], next.ChannelModelsCandidates)
	require.ErrorIs(t, prior.managedTurn.authorize(ctx, first), biz.ErrManagedRouteDenied)
	unchanged, _ := contexts.GetAPIKey(ctx)
	require.Same(t, key, unchanged)
	require.Equal(t, []string{"old"}, unchanged.GetActiveProfile().ModelIDs)
	require.Same(t, f.project, unchanged.Edges.Project)
	require.Equal(t, "old", unchanged.Edges.Project.Profiles.ActiveProfile)
	require.Equal(t, []int{first, third}, unchanged.Edges.Project.GetActiveProfile().ChannelIDs)
}

func TestManagedQueuedProfileChangeStopsDispatch(t *testing.T) {
	for _, change := range []string{"model-access", "model-mapping", "key-channel", "project-channel", "current-tags"} {
		t.Run(change, func(t *testing.T) {
			f := newManagedRoutingFixture(t)
			first, second := f.candidates[0].Channel.ID, f.candidates[1].Channel.ID
			key, _ := f.key(t, "Selected", first, second)
			p := turnKeyProfile("alias", "fixture", first, second)
			p.Profiles[0].ChannelTags, p.Profiles[0].ChannelTagsMatchMode = []string{"blocked"}, objects.ChannelTagsMatchModeNone
			f.db.APIKey.UpdateOne(key).SetProfiles(p).SaveX(f.ctx)
			state := &PersistenceState{APIKey: key, CandidateSelector: &staticChannelSelector{candidates: f.candidates}, ModelMapper: NewModelMapper()}
			in, out := NewPersistentTransformers(state, openai.NewInboundTransformer())
			queued := 0
			changeWhileQueued := pipeline.OnRawRequest("update-managed-test-policy", func(ctx context.Context, req *httpclient.Request) (*httpclient.Request, error) {
				queued++
				switch change {
				case "model-access":
					f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("different", "fixture")).SaveX(ctx)
				case "model-mapping":
					f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("alias", "different")).SaveX(ctx)
				case "key-channel":
					f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("alias", "fixture", second)).SaveX(ctx)
				case "project-channel":
					f.db.Project.UpdateOne(f.project).SetProfiles(&objects.ProjectProfiles{ActiveProfile: "p", Profiles: []objects.ProjectProfile{{Name: "p", ChannelIDs: []int{second}}}}).SaveX(ctx)
				case "current-tags":
					f.db.Channel.UpdateOneID(first).SetTags([]string{"blocked"}).SaveX(ctx)
				}
				return req, nil
			})
			executor := &duduFailoverExecutor{outbound: out}
			pipe := pipeline.NewFactory(executor).Pipeline(in, out, pipeline.WithRetry(2, 2, 0), pipeline.WithMiddlewares(
				checkApiKeyModelAccess(in), applyModelMapping(in), selectCandidates(in, nil, biz.NewSystemService(biz.SystemServiceParams{Ent: f.db})), changeWhileQueued))
			_, err := pipe.Process(contexts.WithAPIKey(f.ctx, key), buildTestRequest("alias", "synthetic", false))
			require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
			require.Equal(t, 1, queued)
			require.Empty(t, executor.calls, "a denial may not try even a previously allowed alternative")
		})
	}
}

func TestManagedGroupExitDuringQueueIsLocalAndGroupScoped(t *testing.T) {
	f := newManagedRoutingFixture(t)
	first := f.candidates[0].Channel.ID
	key, _ := f.key(t, "Selected", first)
	key = f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("alias", "fixture", first)).SaveX(f.ctx)
	ctx := contexts.WithAPIKey(f.ctx, key)
	state := &PersistenceState{APIKey: key, CandidateSelector: &staticChannelSelector{candidates: f.candidates}, ModelMapper: NewModelMapper()}
	in, out := NewPersistentTransformers(state, openai.NewInboundTransformer())
	// Simulate an owner changing participation after selection but before dispatch.
	withdraw := pipeline.OnRawRequest("update-group-participation", func(ctx context.Context, req *httpclient.Request) (*httpclient.Request, error) {
		f.db.Channel.UpdateOneID(first).SetSettings(&objects.ChannelSettings{AxoExcludedRoutingGroups: []string{"fixture"}}).SaveX(f.ctx)
		return req, nil
	})
	executor := &duduFailoverExecutor{outbound: out}
	pipe := pipeline.NewFactory(executor).Pipeline(in, out, pipeline.WithRetry(0, 0, 0), pipeline.WithMiddlewares(
		checkApiKeyModelAccess(in), applyModelMapping(in), selectCandidates(in, nil, biz.NewSystemService(biz.SystemServiceParams{Ent: f.db})), withdraw))
	_, err := pipe.Process(ctx, buildTestRequest("alias", "synthetic", false))
	require.ErrorIs(t, err, ErrNoAvailableCandidates)
	require.True(t, LocalAdmissionError(err))
	require.Empty(t, executor.calls)
	// Participation is not a grant or a global channel switch.
	scope, err := biz.ManagedChannelScope(ctx, f.db, key, first, "other-group")
	require.NoError(t, err)
	require.Equal(t, []int{first}, scope.LiveChannelIDs)
	require.ErrorIs(t, state.managedTurn.authorize(ctx, f.candidates[1].Channel.ID), biz.ErrManagedRouteDenied)
}

func TestManagedHoldRechecksWithinConfiguredCeiling(t *testing.T) {
	f := newManagedRoutingFixture(t)
	first, second := f.candidates[0].Channel.ID, f.candidates[1].Channel.ID
	key, recipient := f.key(t, "Selected", first)
	ctx, hold := newHoldRecoveryFixture(t, contexts.WithAPIKey(f.ctx, key), 0)
	o := routingTestOrchestrator(t, f.db, f.candidates[0].Channel.Channel, f.candidates[1].Channel.Channel)
	f.db.Channel.UpdateOneID(first).SetStatus(channel.StatusDisabled).SaveX(f.ctx)
	turn, err := beginManagedRoutingTurn(ctx, key, "fixture", 0)
	require.NoError(t, err)
	state := &PersistenceState{APIKey: turn.key, managedTurn: turn, OriginalModel: "fixture", Request: &ent.Request{ID: 1},
		CandidateSelector: &staticChannelSelector{candidates: f.candidates}, ModelEligibility: o.channelSelector.(*DefaultSelector).IsModelEligibleForRequest}
	in, out := NewPersistentTransformers(state, openai.NewInboundTransformer())
	selection := selectCandidates(in, nil, o.SystemService)
	req := &llm.Request{Model: "fixture", APIFormat: llm.APIFormatOpenAIChatCompletion}
	_, err = selection.OnInboundLlmRequest(ctx, req)
	require.ErrorIs(t, err, ErrNoAvailableCandidates)
	require.True(t, holdableFailure(err))
	require.Empty(t, state.ChannelModelsCandidates)
	eligible, err := state.ModelEligibility(ctx, &llm.Request{Model: "not-configured"}, &biz.ManagedRoutingScope{Key: turn.key, ChannelIDs: []int{first}})
	require.NoError(t, err)
	require.False(t, eligible, "a grant alone is not a configured route for this model")
	// A wider grant during the wait is not permission to move this turn.
	require.NoError(t, biz.UpdateManagedRecipient(f.owner, f.db, recipient.ID, []int{first, second}, true, recipient.Revision))
	_, err = selection.OnInboundLlmRequest(ctx, req)
	require.ErrorIs(t, err, ErrNoAvailableCandidates)
	require.ErrorIs(t, turn.authorize(ctx, first), ErrNoAvailableCandidates)
	require.ErrorIs(t, turn.authorize(ctx, second), biz.ErrManagedRouteDenied)
	f.db.Channel.UpdateOneID(first).SetStatus(channel.StatusEnabled).SaveX(f.ctx)
	hold.state, hold.outbound, hold.selectCandidates, hold.initialDelay = state, out, selection, time.Millisecond
	recovered, err := hold.recover(ctx, req, err)
	require.NoError(t, err)
	require.True(t, recovered)
	require.Equal(t, f.candidates[:1], state.ChannelModelsCandidates)
	// Revocation after recovery invalidates even the cached candidate.
	f.db.APIKey.UpdateOne(key).SetProfiles(turnKeyProfile("fixture", "fixture", second)).SaveX(f.ctx)
	_, err = selection.OnInboundLlmRequest(ctx, req)
	require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
	require.False(t, holdableFailure(err))
	require.Empty(t, state.ChannelModelsCandidates)
}

func TestOrdinaryRoutingNeedsNoManagedStore(t *testing.T) {
	for _, key := range []*ent.APIKey{nil, {ID: 1}} {
		scope, err := biz.LoadManagedRoutingScope(t.Context(), nil, key)
		require.NoError(t, err)
		require.Nil(t, scope)
		require.NoError(t, biz.CheckManagedChannel(t.Context(), nil, key, 1))
	}
}
