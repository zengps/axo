package gql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	gqlclient "github.com/99designs/gqlgen/client"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func setupTestQueryResolver(t *testing.T) (*queryResolver, context.Context, *ent.Client) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=1")
	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	resolver := &queryResolver{&Resolver{client: client}}

	return resolver, ctx, client
}

func TestQueryResolver_AllChannelSummarys_ProjectProfileUsesIntersection(t *testing.T) {
	resolver, ctx, client := setupTestQueryResolver(t)
	defer client.Close()

	idOnlyChannel, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("ID Only").
		SetCredentials(objects.ChannelCredentials{APIKey: "key-1"}).
		SetSupportedModels([]string{"id-only-model"}).
		SetDefaultTestModel("id-only-model").
		SetStatus(channel.StatusEnabled).
		Save(ctx)
	require.NoError(t, err)

	matchingChannel, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("Matching").
		SetCredentials(objects.ChannelCredentials{APIKey: "key-2"}).
		SetSupportedModels([]string{"matching-model"}).
		SetDefaultTestModel("matching-model").
		SetStatus(channel.StatusEnabled).
		SetTags([]string{"allowed"}).
		Save(ctx)
	require.NoError(t, err)

	projectEntity, err := client.Project.Create().
		SetName("Project A").
		SetDescription("test project").
		SetProfiles(&objects.ProjectProfiles{
			ActiveProfile: "production",
			Profiles: []objects.ProjectProfile{
				{
					Name:        "production",
					ChannelIDs:  []int{idOnlyChannel.ID, matchingChannel.ID},
					ChannelTags: []string{"allowed"},
				},
			},
		}).
		Save(ctx)
	require.NoError(t, err)

	projectCtx := contexts.WithProjectID(ctx, projectEntity.ID)

	channels, err := resolver.AllChannelSummarys(projectCtx, nil)
	require.NoError(t, err)
	require.Len(t, channels, 1)
	require.Equal(t, matchingChannel.ID, channels[0].ID)
}

func TestQueryResolver_AllChannelSummarys_RequiresChannelReadScopeWithoutProject(t *testing.T) {
	resolver, ctx, client := setupTestQueryResolver(t)
	defer client.Close()

	_, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("Protected").
		SetCredentials(objects.ChannelCredentials{APIKey: "key"}).
		SetSupportedModels([]string{"protected-model"}).
		SetDefaultTestModel("protected-model").
		SetStatus(channel.StatusEnabled).
		Save(ctx)
	require.NoError(t, err)

	unauthorizedCtx := ent.NewContext(context.Background(), client)
	_, err = resolver.AllChannelSummarys(unauthorizedCtx, nil)
	require.Error(t, err)
}

func TestAllChannelSummarysProjectionPreservesProfileAndArchive(t *testing.T) {
	var queries []string
	sqlDB, err := sql.Open("sqlite3", "file:summary_projection?mode=memory&_fk=0")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	db := enttest.NewClient(t, enttest.WithOptions(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)),
		ent.Debug(), ent.Log(func(v ...any) { queries = append(queries, fmt.Sprint(v...)) })),
		enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	for _, fixture := range []struct {
		name   string
		status channel.Status
		tags   []string
	}{
		{"visible", channel.StatusDisabled, []string{"visible"}},
		{"archived", channel.StatusArchived, []string{"visible"}},
		{"hidden", channel.StatusEnabled, []string{"hidden"}},
	} {
		db.Channel.Create().SetType(channel.TypeOpenai).SetName(fixture.name).
			SetCredentials(objects.ChannelCredentials{APIKey: "fixture-private-key"}).
			SetSupportedModels([]string{"fixture-model"}).SetDefaultTestModel("fixture-model").
			SetStatus(fixture.status).SetTags(fixture.tags).SaveX(ctx)
	}
	proj := db.Project.Create().SetName("summary-project").SetProfiles(&objects.ProjectProfiles{
		ActiveProfile: "visible", Profiles: []objects.ProjectProfile{{Name: "visible", ChannelTags: []string{"visible"}}},
	}).SaveX(ctx)
	handler := NewGraphqlHandlers(Dependencies{Ent: db})
	client := gqlclient.New(handler.Graphql, func(req *gqlclient.Request) {
		req.HTTP = req.HTTP.WithContext(contexts.WithProjectID(authz.WithTestBypass(req.HTTP.Context()), proj.ID))
	})
	type summary struct {
		Name            string
		Status          string
		SupportedModels []string
	}
	var result struct{ Selected []summary }
	queries = nil
	require.NoError(t, client.Post(`query { selected: allChannelSummarys { ...fields } }
		fragment fields on Channel { name status }`, &result))
	require.Equal(t, []summary{{Name: "visible", Status: "disabled"}}, result.Selected)
	selectedChannels := false
	for _, query := range queries {
		if strings.Contains(query, "SELECT") && strings.Contains(query, "channels") {
			selectedChannels = true
			require.NotContains(t, query, "credentials")
			require.NotContains(t, query, "supported_models")
		}
	}
	require.True(t, selectedChannels)
	result.Selected = nil
	require.NoError(t, client.Post(`{ selected: allChannelSummarys(includeArchived: true) { name status supportedModels } }`, &result))
	require.ElementsMatch(t, []summary{
		{Name: "visible", Status: "disabled", SupportedModels: []string{"fixture-model"}},
		{Name: "archived", Status: "archived", SupportedModels: []string{"fixture-model"}},
	}, result.Selected)
	var aliases struct {
		Selected []struct {
			First, Second string
		}
	}
	queries = nil
	require.NoError(t, client.Post(`{ selected: allChannelSummarys { first: name second: name } }`, &aliases))
	require.Len(t, aliases.Selected, 1)
	require.Equal(t, "visible", aliases.Selected[0].First)
	require.Equal(t, "visible", aliases.Selected[0].Second)
	for _, query := range queries {
		if strings.Contains(query, "SELECT") && strings.Contains(query, "channels") {
			require.Equal(t, 1, strings.Count(query, "`channels`.`name`"), "aliases must not duplicate SQL columns")
		}
	}
	var computed struct {
		Selected []struct {
			AllModelEntries []struct{ RequestModel, ActualModel string }
		}
	}
	require.NoError(t, client.Post(`{ selected: allChannelSummarys { allModelEntries { requestModel actualModel } } }`, &computed))
	require.Len(t, computed.Selected, 1)
	require.Len(t, computed.Selected[0].AllModelEntries, 1)
	require.Equal(t, "fixture-model", computed.Selected[0].AllModelEntries[0].RequestModel)
	require.Equal(t, "fixture-model", computed.Selected[0].AllModelEntries[0].ActualModel)
}

func TestQueryResolver_AllChannelTags_ProjectProfileFiltersVisibleTags(t *testing.T) {
	resolver, ctx, client := setupTestQueryResolver(t)
	defer client.Close()

	_, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("Visible Channel").
		SetCredentials(objects.ChannelCredentials{APIKey: "key-visible"}).
		SetSupportedModels([]string{"visible-model"}).
		SetDefaultTestModel("visible-model").
		SetStatus(channel.StatusEnabled).
		SetTags([]string{"shared", "visible"}).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("Hidden Channel").
		SetCredentials(objects.ChannelCredentials{APIKey: "key-hidden"}).
		SetSupportedModels([]string{"hidden-model"}).
		SetDefaultTestModel("hidden-model").
		SetStatus(channel.StatusEnabled).
		SetTags([]string{"shared", "hidden"}).
		Save(ctx)
	require.NoError(t, err)

	projectEntity, err := client.Project.Create().
		SetName("Project B").
		SetDescription("test project").
		SetProfiles(&objects.ProjectProfiles{
			ActiveProfile: "production",
			Profiles: []objects.ProjectProfile{
				{
					Name:        "production",
					ChannelTags: []string{"visible"},
				},
			},
		}).
		Save(ctx)
	require.NoError(t, err)

	projectCtx := contexts.WithProjectID(ctx, projectEntity.ID)

	tags, err := resolver.AllChannelTags(projectCtx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"shared", "visible"}, lo.Uniq(tags))
}

func TestQueryChannelsSecondaryOrderPagination(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:channel_secondary_order?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	base := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	const same = `Group/A · 渠道 "1"`
	var ids []string
	for _, row := range []struct {
		name                 string
		weight, day, deleted int
		model                string
	}{
		{"Group/B", 10, 2, 0, "match"},
		{same, 10, 3, 0, "match"},
		{"00-low", 1, 10, 0, "other"},
		{same, 10, 1, 1, "match"},
		{same, 10, 3, 2, "match"},
		{"Z-high", 20, 0, 0, "match"},
	} {
		ch := db.Channel.Create().SetType(channel.TypeOpenai).SetName(row.name).SetDeletedAt(row.deleted).
			SetOrderingWeight(row.weight).SetCreatedAt(base.AddDate(0, 0, row.day)).
			SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{row.model}).
			SetDefaultTestModel(row.model).SetStatus(channel.StatusDisabled).SaveX(ctx)
		ids = append(ids, fmt.Sprintf("gid://axonhub/%s/%d", ent.TypeChannel, ch.ID))
	}
	service := biz.NewChannelServiceForTest(db)
	t.Cleanup(service.Stop)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: service})
	cli := gqlclient.New(handler.Graphql, func(req *gqlclient.Request) {
		// Active names are unique. Include historical versions in this fixture
		// to exercise exact equal names/timestamps, without altering the index.
		req.HTTP = req.HTTP.WithContext(schematype.SkipSoftDelete(authz.WithTestBypass(req.HTTP.Context())))
	})
	// Deliberately do not request the sort columns: the cursor must still carry them.
	const query = `query ($input: QueryChannelInput!) { queryChannels(input: $input) {
		edges { node { id } } totalCount pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
	} }`
	type edge struct{ Node struct{ ID string } }
	type page struct {
		Edges      []edge
		TotalCount int
		PageInfo   struct {
			HasPreviousPage, HasNextPage bool
			StartCursor, EndCursor       string
		}
	}
	type result struct{ QueryChannels page }
	read := func(primary, secondary map[string]string, args map[string]any) page {
		t.Helper()
		input := map[string]any{"orderBy": primary, "secondaryOrderBy": secondary}
		for k, v := range args {
			input[k] = v
		}
		var got result
		require.NoError(t, cli.Post(query, &got, gqlclient.Var("input", input)))
		return got.QueryChannels
	}
	pageIDs := func(p page) []string {
		return lo.Map(p.Edges, func(e edge, _ int) string { return e.Node.ID })
	}
	weightDesc := map[string]string{"field": "ORDERING_WEIGHT", "direction": "DESC"}
	nameAsc := map[string]string{"field": "NAME", "direction": "ASC"}
	first := read(weightDesc, nameAsc, map[string]any{"first": 2})
	require.Equal(t, 6, first.TotalCount)
	require.False(t, first.PageInfo.HasPreviousPage)
	require.True(t, first.PageInfo.HasNextPage)
	require.Equal(t, []string{ids[5], ids[4]}, pageIDs(first))
	middle := read(weightDesc, nameAsc, map[string]any{"first": 2, "after": first.PageInfo.EndCursor})
	require.True(t, middle.PageInfo.HasPreviousPage)
	require.True(t, middle.PageInfo.HasNextPage)
	require.Equal(t, []string{ids[1], ids[3]}, pageIDs(middle))
	last := read(weightDesc, nameAsc, map[string]any{"first": 2, "after": middle.PageInfo.EndCursor})
	require.False(t, last.PageInfo.HasNextPage)
	require.Equal(t, []string{ids[0], ids[2]}, pageIDs(last))
	back := read(weightDesc, nameAsc, map[string]any{"last": 2, "before": middle.PageInfo.StartCursor})
	require.Equal(t, pageIDs(first), pageIDs(back))
	window := read(weightDesc, nameAsc, map[string]any{"first": 2, "after": first.PageInfo.EndCursor, "before": last.PageInfo.StartCursor})
	require.Equal(t, first.TotalCount, window.TotalCount)
	require.Equal(t, pageIDs(middle), pageIDs(window))

	createdAsc := map[string]string{"field": "CREATED_AT", "direction": "ASC"}
	require.Equal(t, []string{ids[5], ids[3], ids[0], ids[4], ids[1], ids[2]}, pageIDs(read(weightDesc, createdAsc, nil)))
	weightAsc := map[string]string{"field": "ORDERING_WEIGHT", "direction": "ASC"}
	nameDesc := map[string]string{"field": "NAME", "direction": "DESC"}
	require.Equal(t, []string{ids[2], ids[0], ids[4], ids[1], ids[3], ids[5]}, pageIDs(read(weightAsc, nameDesc, nil)))
	require.Equal(t, []string{ids[2], ids[4], ids[1], ids[0], ids[3], ids[5]}, pageIDs(read(nil, nameAsc, nil)))
	model := read(weightDesc, nameAsc, map[string]any{"first": 1, "model": "match"})
	require.False(t, model.PageInfo.HasNextPage)
	require.Equal(t, []string{ids[5], ids[4], ids[1], ids[3], ids[0]}, pageIDs(model))

	for _, invalid := range []map[string]any{
		{"orderBy": nameAsc, "secondaryOrderBy": nameDesc},
		{"orderBy": weightDesc, "secondaryOrderBy": nameDesc, "after": first.PageInfo.EndCursor},
	} {
		var got result
		require.Error(t, cli.Post(query, &got, gqlclient.Var("input", invalid)))
	}
}
