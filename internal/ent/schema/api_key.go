package schema

import (
	"context"
	"fmt"

	"entgo.io/contrib/entgql"
	"entgo.io/ent"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	gen "github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
)

type APIKey struct {
	ent.Schema
}

// The note affects historical attribution. Guard both assignment and clearing,
// including generic mutations; the managed directory binding is never editable.
func (APIKey) Hooks() []ent.Hook {
	return []ent.Hook{
		func(next ent.Mutator) ent.Mutator {
			return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
				if m.Op().Is(ent.OpUpdate | ent.OpUpdateOne) {
					_, assigned := m.Field("recipient_label")
					if assigned || m.FieldCleared("recipient_label") {
						principal, authenticated := authz.GetPrincipal(ctx)
						owner, hasUser := contexts.GetUser(ctx)
						_, hasKey := contexts.GetAPIKey(ctx)
						projectID, selected := contexts.GetProjectID(ctx)
						if !m.Op().Is(ent.OpUpdateOne) || !authenticated || !principal.IsUser() || principal.UserID == nil ||
							principal.APIKeyID != nil || hasKey || !hasUser || owner.ID <= 0 || owner.ID != *principal.UserID ||
							!owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 || !selected || projectID <= 0 ||
							(principal.ProjectID != nil && *principal.ProjectID != projectID) {
							return nil, fmt.Errorf("API key recipient label is immutable outside an authenticated system owner edit")
						}
						m.(*gen.APIKeyMutation).Where(apikey.ProjectIDEQ(projectID), apikey.ManagedRecipientIDIsNil(),
							apikey.TypeIn(apikey.TypeUser, apikey.TypeServiceAccount), apikey.DeletedAtEQ(0))
					}
					_, assigned = m.Field("managed_recipient_id")
					if assigned || m.FieldCleared("managed_recipient_id") {
						return nil, fmt.Errorf("API key managed recipient is immutable")
					}
				}
				return next.Mutate(ctx, m)
			})
		},
	}
}

func (APIKey) Mixin() []ent.Mixin {
	return []ent.Mixin{
		TimeMixin{},
		schematype.SoftDeleteMixin{},
	}
}

func (APIKey) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id").
			StorageKey("api_keys_by_user_id"),
		index.Fields("project_id").
			StorageKey("api_keys_by_project_id"),
		index.Fields("key").
			StorageKey("api_keys_by_key").
			Unique(),
	}
}

func (APIKey) Fields() []ent.Field {
	return []ent.Field{
		field.Int("user_id").Optional().Immutable().
			Annotations(
				entgql.Skip(entgql.SkipMutationCreateInput, entgql.SkipMutationUpdateInput),
			).Comment("The creator of the API key"),
		field.Int("project_id").
			Immutable().
			Default(1).
			Comment("Project ID, default to 1 for backward compatibility").
			Annotations(
				entgql.Skip(entgql.SkipMutationUpdateInput),
			),
		field.String("key").
			Annotations(
				entgql.Skip(entgql.SkipMutationCreateInput, entgql.SkipMutationUpdateInput),
			),
		field.String("name").
			Annotations(entgql.OrderField("NAME")),
		field.String("recipient_label").
			Optional().
			Nillable().
			Validate(schematype.ValidateRecipientLabel).
			Comment("Current project-local note for usage grouping, not a login identity or access grant"),
		field.String("managed_recipient_id").
			Optional().
			Nillable().
			Immutable().
			Sensitive().
			Validate(func(id string) error {
				parsed, err := uuid.Parse(id)
				if err != nil || parsed == uuid.Nil || parsed.String() != id {
					return fmt.Errorf("managed recipient ID must be a canonical nonzero UUID")
				}
				return nil
			}).
			Comment("Server-private immutable binding to a managed recipient").
			Annotations(entgql.Skip(entgql.SkipAll)),
		field.Enum("type").
			Values("user", "service_account", "noauth", "personal").
			Default("user").
			Comment("API Key type: user, service_account, noauth, or personal").Annotations(
			entgql.Skip(entgql.SkipMutationUpdateInput),
		),
		field.Enum("status").Values("enabled", "disabled", "archived").Default("enabled").Annotations(
			entgql.Skip(entgql.SkipMutationCreateInput, entgql.SkipMutationUpdateInput),
		),
		field.Strings("scopes").
			Comment("API Key specific scopes. For user type: default read_channels, write_requests (immutable). For service_account: custom scopes.").
			Default([]string{"read_channels", "write_requests"}).
			Optional(),
		field.JSON("profiles", &objects.APIKeyProfiles{}).
			Default(&objects.APIKeyProfiles{}).
			Optional().
			Annotations(
				entgql.Skip(entgql.SkipMutationCreateInput, entgql.SkipMutationUpdateInput),
			),
		field.Strings("allowed_ips").
			Comment("IP CIDR allowlist for this API key. If non-empty, only requests from matching source IPs are accepted.").
			Default([]string{}).
			Optional(),
	}
}

func (APIKey) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Unique().
			Immutable().
			Annotations(
				entgql.Skip(entgql.SkipMutationCreateInput, entgql.SkipMutationUpdateInput),
				entgql.Directives(forceResolver()),
			).
			Ref("api_keys").Field("user_id"),
		edge.From("project", Project.Type).
			Unique().
			Immutable().
			Required().
			Annotations(
				entgql.Skip(entgql.SkipMutationUpdateInput),
			).
			Ref("api_keys").Field("project_id"),
		edge.To("requests", Request.Type).
			Annotations(
				entgql.Skip(entgql.SkipMutationCreateInput, entgql.SkipMutationUpdateInput),
				entgql.RelayConnection(),
			),
	}
}

func (APIKey) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entgql.QueryField(),
		entgql.RelayConnection(),
		entgql.Mutations(entgql.MutationCreate(), entgql.MutationUpdate()),
	}
}

// Policy 定义 APIKey 的权限策略.
func (APIKey) Policy() ent.Policy {
	return scopes.Policy{
		Query: scopes.QueryPolicy{
			scopes.UserPersonalAPIKeyReadRule(scopes.ScopeReadAPIKeys), // User 主体：project_id 过滤 + personal key 仅创建者可见
			scopes.APIKeyProjectScopeReadRule(scopes.ScopeReadAPIKeys), // API key 主体：用于 OpenAPI 走 service account 读 APIKey
			scopes.OwnerRule(), // owner 用户可以访问所有 API Keys
		},
		Mutation: scopes.MutationPolicy{
			scopes.UserProjectScopeWriteRule(scopes.ScopeWriteAPIKeys),   // 需要 API Keys 写入权限
			scopes.APIKeyProjectScopeWriteRule(scopes.ScopeWriteAPIKeys), // API key scope + project 校验
			scopes.OwnerRule(), // owner 用户可以修改所有 API Keys
		},
	}
}
