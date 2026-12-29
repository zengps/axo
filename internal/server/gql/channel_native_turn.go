package gql

import (
	"context"
	"errors"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
)

// Use the mutation transaction for both the omission merge and the write. In
// particular an old writer must not discard a choice made since its form opened.
func (r *mutationResolver) recoveryChannel(ctx context.Context, id int) (*ent.Channel, error) {
	db := ent.FromContext(ctx)
	if db == nil || ent.TxFromContext(ctx) == nil {
		return nil, errors.New("a channel mutation transaction is required")
	}
	return authz.RunWithScopeDecision(ctx, scopes.ScopeWriteChannels, func(queryCtx context.Context) (*ent.Channel, error) {
		return db.Channel.Query().Where(channel.IDEQ(id)).Modify(func(s *sql.Selector) {
			if s.Dialect() != dialect.SQLite {
				s.ForUpdate()
			}
		}).Only(queryCtx)
	})
}

func (r *mutationResolver) createRecoveryInput(ctx context.Context, input *ent.CreateChannelInput, sourceID int) error {
	if input.Settings == nil || input.Settings.AxoEgress == nil {
		return nil
	}
	c := &input.Settings.AxoEgress.Config
	route := ent.Channel{Type: input.Type, Credentials: input.Credentials, Endpoints: input.Endpoints, Tags: input.Tags}
	if input.BaseURL != nil {
		route.BaseURL = *input.BaseURL
	}
	if sourceID != 0 && input.Endpoints == nil && c.NativeTurnRecoveryInput != nil && *c.NativeTurnRecoveryInput {
		src, err := r.recoveryChannel(ctx, sourceID)
		if err != nil {
			return err
		}
		// DuplicateChannel inherits the endpoints, not the source capability.
		route.Endpoints = src.Endpoints
	}
	return axo.ResolveNativeTurnRecovery(c, false, &route)
}

func (r *mutationResolver) updateRecoveryInput(ctx context.Context, id int, input *ent.UpdateChannelInput) error {
	if input.Settings == nil || input.Settings.AxoEgress == nil {
		return nil // ordinary settings writes already preserve the entire egress block
	}
	ch, err := r.recoveryChannel(ctx, id)
	if err != nil {
		return err
	}
	saved := axo.ChannelConfigFor(ch).NativeTurnRecovery
	if input.Type != nil {
		ch.Type = *input.Type
	}
	if input.BaseURL != nil {
		ch.BaseURL = *input.BaseURL
	}
	if input.Credentials != nil {
		ch.Credentials = *input.Credentials
	}
	if input.Endpoints != nil {
		ch.Endpoints = input.Endpoints
	}
	if input.Tags != nil {
		ch.Tags = input.Tags
	}
	return axo.ResolveNativeTurnRecovery(&input.Settings.AxoEgress.Config, saved, ch)
}

// Bulk creation cannot declare per-channel compact endpoints.
func resolveBulkRecoveryInput(settings *objects.ChannelSettings) error {
	if settings == nil || settings.AxoEgress == nil {
		return nil
	}
	return axo.ResolveNativeTurnRecovery(&settings.AxoEgress.Config, false, nil)
}
