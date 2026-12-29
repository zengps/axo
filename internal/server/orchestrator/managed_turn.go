package orchestrator

import (
	"context"
	"slices"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
)

// A turn is one model request, not an HTTP connection, WS session, attempt or
// hold round. Its configured ceiling includes authorized channels that are
// temporarily offline. A later grant or remapping takes effect on a new turn.
// No mutable connection context or provider-transformed request is used here.
type managedRoutingTurn struct {
	key         *ent.APIKey
	clientModel string
	mappedModel string
	channelIDs  []int
}

func beginManagedRoutingTurn(ctx context.Context, key *ent.APIKey, clientModel string, pin int) (*managedRoutingTurn, error) {
	scope, err := biz.LoadManagedRoutingScope(ctx, ent.FromContext(ctx), key)
	if err != nil || scope == nil || len(scope.ChannelIDs) == 0 || !managedModelAllowed(scope.Key, clientModel) {
		return nil, biz.ErrManagedRouteDenied
	}
	ids := scope.ChannelIDs
	if pin != 0 {
		if !slices.Contains(ids, pin) {
			return nil, biz.ErrManagedRouteDenied
		}
		ids = []int{pin}
	}
	return &managedRoutingTurn{
		key: scope.Key, channelIDs: ids, clientModel: clientModel,
		mappedModel: (&ModelMapper{}).MapModel(ctx, scope.Key, clientModel),
	}, nil
}

func managedModelAllowed(key *ent.APIKey, clientModel string) bool {
	profile := key.GetActiveProfile()
	return clientModel != "" && (profile == nil || len(profile.ModelIDs) == 0 || slices.Contains(profile.ModelIDs, clientModel))
}

func (t *managedRoutingTurn) admitsModel(ctx context.Context, key *ent.APIKey) bool {
	return managedModelAllowed(key, t.clientModel) && (&ModelMapper{}).MapModel(ctx, key, t.clientModel) == t.mappedModel
}

// Rebuild both sets for selection/recovery; neither may expand beyond the
// turn's initial scope (or the owner of a verified provider-side reference).
func (t *managedRoutingTurn) selectionScope(ctx context.Context, mappedModel string) (*biz.ManagedRoutingScope, error) {
	if t == nil || mappedModel == "" || mappedModel != t.mappedModel {
		return nil, biz.ErrManagedRouteDenied
	}
	scope, err := biz.LoadManagedRoutingScope(ctx, ent.FromContext(ctx), t.key)
	if err != nil || scope == nil || !t.admitsModel(ctx, scope.Key) {
		return nil, biz.ErrManagedRouteDenied
	}
	outside := func(id int) bool {
		_, ok := slices.BinarySearch(t.channelIDs, id)
		return !ok
	}
	scope.ChannelIDs = slices.DeleteFunc(scope.ChannelIDs, outside)
	if len(scope.ChannelIDs) == 0 {
		return nil, biz.ErrManagedRouteDenied
	}
	scope.LiveChannelIDs = slices.DeleteFunc(scope.LiveChannelIDs, outside)
	return scope, nil
}

type managedChannelOffline struct{}

func (managedChannelOffline) Error() string        { return ErrNoAvailableCandidates.Error() }
func (managedChannelOffline) Unwrap() error        { return ErrNoAvailableCandidates }
func (managedChannelOffline) LocalAdmission() bool { return true }

// Called before transforming an attempt, after admission queues, and by inner
// executors before each new send. Never replay or attempt to retract a stream.
func (t *managedRoutingTurn) authorize(ctx context.Context, id int) error {
	if t == nil || !slices.Contains(t.channelIDs, id) {
		return biz.ErrManagedRouteDenied
	}
	scope, err := biz.ManagedChannelScope(ctx, ent.FromContext(ctx), t.key, id, t.mappedModel)
	if err != nil || scope == nil || !t.admitsModel(ctx, scope.Key) {
		return biz.ErrManagedRouteDenied
	}
	if len(scope.LiveChannelIDs) == 0 {
		return managedChannelOffline{}
	}
	return nil
}
