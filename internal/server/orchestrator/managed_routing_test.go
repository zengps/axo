package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

type managedRoutingFixture struct {
	db         *ent.Client
	ctx        context.Context
	owner      context.Context
	project    *ent.Project
	candidates []*ChannelModelsCandidate
}

func newManagedRoutingFixture(t *testing.T) managedRoutingFixture {
	t.Helper()
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	db := enttest.NewEntClient(t, "sqlite3", "file:managed-route?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	project := db.Project.Create().SetName("Fixture project").SaveX(ctx)
	owner := db.User.Create().SetEmail("fixture@example.invalid").SetPassword("fixture").SetIsOwner(true).SetStatus(user.StatusActivated).SaveX(ctx)
	fixture := managedRoutingFixture{db: db, ctx: ctx, project: project, owner: contexts.WithProjectID(contexts.WithUser(ctx, owner), project.ID)}
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("fixture-%d", i)
		row := db.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetStatus(channel.StatusEnabled).
			SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").
			SetBaseURL("https://" + name + ".invalid/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-upstream"}).SaveX(ctx)
		candidate := duduFailoverCandidate(t, row.ID, row.BaseURL, row.Type)
		candidate.Channel.Channel = row
		fixture.candidates = append(fixture.candidates, candidate)
	}
	return fixture
}

func (f managedRoutingFixture) key(t *testing.T, name string, ids ...int) (*ent.APIKey, biz.ManagedRecipientMetadata) {
	t.Helper()
	recipient, err := biz.CreateManagedRecipient(f.owner, f.db, name, ids)
	require.NoError(t, err)
	key := f.db.APIKey.Create().SetProjectID(f.project.ID).SetName(name).SetKey("fixture-digest-" + name).
		SetManagedRecipientID(recipient.ID).SaveX(f.ctx)
	key.Edges.Project = f.project
	return key, recipient
}

func TestManagedCandidateRoutingIntersection(t *testing.T) {
	f := newManagedRoutingFixture(t)
	first, second, third := f.candidates[0], f.candidates[1], f.candidates[2]
	one, _ := f.key(t, "One", first.Channel.ID, second.Channel.ID)
	two, _ := f.key(t, "Two", second.Channel.ID, third.Channel.ID)
	f.db.Project.UpdateOne(f.project).SetProfiles(&objects.ProjectProfiles{ActiveProfile: "chosen", Profiles: []objects.ProjectProfile{{
		Name: "chosen", ChannelIDs: []int{first.Channel.ID, third.Channel.ID},
	}}}).SaveX(f.ctx)
	selector := &staticChannelSelector{candidates: f.candidates}
	settings := biz.NewSystemService(biz.SystemServiceParams{Ent: f.db})
	for _, tc := range []struct {
		key  *ent.APIKey
		want *ChannelModelsCandidate
	}{{one, first}, {two, third}} {
		turn, err := beginManagedRoutingTurn(f.ctx, tc.key, "fixture", 0)
		require.NoError(t, err)
		state := &PersistenceState{APIKey: turn.key, managedTurn: turn, CandidateSelector: selector}
		middleware := selectCandidates(&PersistentInboundTransformer{state: state}, nil, settings)
		_, err = middleware.OnInboundLlmRequest(f.ctx, &llm.Request{Model: "fixture", APIFormat: llm.APIFormatGeminiContents})
		require.NoError(t, err)
		require.Equal(t, []*ChannelModelsCandidate{tc.want}, state.ChannelModelsCandidates)
	}
	require.Equal(t, []*ChannelModelsCandidate{first, second, third}, selector.candidates)
}

func TestManagedRoutingRevocationStopsRetryAndHold(t *testing.T) {
	for _, mode := range []string{"same-channel", "fallback", "hold", "outbound-queue"} {
		t.Run(mode, func(t *testing.T) {
			f := newManagedRoutingFixture(t)
			key, recipient := f.key(t, "Friend", f.candidates[0].Channel.ID, f.candidates[1].Channel.ID)
			var calls int
			revoke := func() error {
				return biz.UpdateManagedRecipient(f.owner, f.db, recipient.ID, []int{}, true, recipient.Revision)
			}
			state := &PersistenceState{APIKey: key, OriginalModel: "fixture", ChannelModelsCandidates: f.candidates[:2], CandidateSelector: &staticChannelSelector{candidates: f.candidates}}
			inbound, outbound := NewPersistentTransformers(state, openai.NewInboundTransformer())
			executor := &duduFailoverExecutor{outbound: outbound, do: func(_ context.Context, _ *httpclient.Request, _ int) (*httpclient.Response, error) {
				calls++
				if err := revoke(); err != nil {
					return nil, err
				}
				return nil, &httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte(`{"error":{"message":"temporary unavailable"}}`)}
			}}
			ctx := contexts.WithAPIKey(f.ctx, key)
			var opts []pipeline.Option
			switch mode {
			case "same-channel":
				opts = append(opts, pipeline.WithRetry(1, 1, 0))
			case "fallback":
				opts = append(opts, pipeline.WithRetry(1, 0, 0))
			case "hold":
				var hold *requestHold
				ctx, hold = newHoldRecoveryFixture(t, ctx, 0)
				hold.state = state
				hold.initialDelay, hold.pollInterval = time.Millisecond, time.Second
				hold.outbound = outbound
				hold.selectCandidates = selectCandidates(inbound, nil, biz.NewSystemService(biz.SystemServiceParams{Ent: f.db}))
				opts = append(opts, pipeline.WithExhaustedRecovery(hold.recover))
			case "outbound-queue":
				opts = append(opts, pipeline.WithMiddlewares(pipeline.OnRawRequest("offline-revocation-while-queued", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
					return req, revoke()
				})))
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, opts...)
			_, err := pipe.Process(ctx, buildTestRequest("fixture", "synthetic", false))
			require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
			if mode == "outbound-queue" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestManagedResponsesReferenceIsOwnedAndPinned(t *testing.T) {
	f := newManagedRoutingFixture(t)
	channelID := f.candidates[1].Channel.ID
	one, _ := f.key(t, "Owner", f.candidates[0].Channel.ID, channelID)
	two, _ := f.key(t, "Other", channelID)
	prior := f.db.Request.Create().SetStatus(request.StatusCompleted).SetProjectID(f.project.ID).SetAPIKeyID(one.ID).
		SetChannelID(channelID).SetModelID("fixture").SetExternalID("resp_prior").SetFormat(llm.APIFormatOpenAIResponseWebSocket.String()).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(f.ctx)
	f.db.RequestExecution.Create().SetStatus(requestexecution.StatusCompleted).SetProjectID(f.project.ID).SetRequestID(prior.ID).
		SetChannelID(channelID).SetModelID("fixture").SetExternalID("resp_prior").SetFormat(llm.APIFormatOpenAIResponse.String()).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(f.ctx)
	body := []byte(`{"model":"fixture","previous_response_id":"resp_prior","input":"hello"}`)
	pin, err := managedResponsesChannel(f.ctx, one, body)
	require.NoError(t, err)
	require.Equal(t, channelID, pin)
	turn, err := beginManagedRoutingTurn(f.ctx, one, "fixture", pin)
	require.NoError(t, err)
	scope, err := turn.selectionScope(f.ctx, "fixture")
	require.NoError(t, err)
	selector := managedCandidateSelector{wrapped: &staticChannelSelector{candidates: f.candidates}, liveIDs: scope.LiveChannelIDs}
	selected, err := selector.Select(f.ctx, &llm.Request{Model: "fixture"})
	require.NoError(t, err)
	require.Equal(t, []*ChannelModelsCandidate{f.candidates[1]}, selected)
	_, err = managedResponsesChannel(f.ctx, two, body)
	require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
	for _, body := range []string{
		`{"previous_response_id":"resp_unknown"}`,
		`{"previous_response_id":"resp_prior","PREVIOUS_RESPONSE_ID":"resp_unknown"}`,
		`{"input":[{"type":"item_reference","id":"item_private"}]}`,
		`{"conversation":{"id":"conv_private"}}`,
	} {
		_, err = managedResponsesChannel(f.ctx, one, []byte(body))
		require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
	}
}
