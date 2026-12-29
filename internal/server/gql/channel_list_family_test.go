package gql

import (
	"bytes"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	gqlclient "github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestQueryChannelsFamilyOrder(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", "file:channel_list_family_order?mode=memory&_fk=0")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	var queries []string
	db := enttest.NewClient(t, enttest.WithOptions(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)), ent.Debug(),
		ent.Log(func(v ...any) { queries = append(queries, fmt.Sprint(v...)) })), enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	ids := make(map[string]int)
	for _, name := range []string{"any3-gemini", "any2-GPT", "林夕2-5.5", "any2-astra", "any10", "any-gemini", "any2-Fable", "any", "any2-gemini", "any-astra", "林夕-5.5", "any-Fable", "any2", "any-GPT", "any 01", "AG-GPT 10", "AG-GPT 2", "any4-gemini", "any3"} {
		weight, model, created := 50, "match", stamp
		switch name {
		case "any3":
			weight, model = 0, "other"
		case "any4-gemini":
			weight = 75
		case "any 01":
			created = created.Add(time.Hour)
		}
		ids[name] = db.Channel.Create().SetType(channel.TypeOpenai).SetName(name).SetOrderingWeight(weight).
			SetCreatedAt(created).SetSupportedModels([]string{model}).SetDefaultTestModel(model).
			SetCredentials(objects.ChannelCredentials{APIKey: "test-only"}).SetRemark("page detail").SaveX(ctx).ID
	}
	svc := biz.NewChannelServiceForTest(db)
	t.Cleanup(svc.Stop)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: svc})
	cli := gqlclient.New(handler.Graphql, func(req *gqlclient.Request) {
		req.HTTP = req.HTTP.WithContext(authz.WithTestBypass(req.HTTP.Context()))
	})
	// Exercise real field collection, aliases, and opaque GraphQL serialization.
	// Returning only ID + remark keeps name, date and weight out of the node.
	const query = `query ($input: QueryChannelInput!) { queryChannels(input: $input) {
		rows: edges { cursor channel: node { id remark } } count: totalCount
		info: pageInfo { startCursor endCursor hasPreviousPage hasNextPage }
	} }`
	type page struct {
		Rows []struct {
			Cursor  string
			Channel struct{ ID, Remark string }
		}
		Count int
		Info  struct {
			StartCursor, EndCursor       *string
			HasPreviousPage, HasNextPage bool
		}
	}
	type result struct{ QueryChannels page }
	order := func(field, dir string) map[string]string { return map[string]string{"field": field, "direction": dir} }
	weightDesc, weightAsc := order("ORDERING_WEIGHT", "DESC"), order("ORDERING_WEIGHT", "ASC")
	nameAsc, nameDesc := order("NAME", "ASC"), order("NAME", "DESC")
	createdAsc, createdDesc := order("CREATED_AT", "ASC"), order("CREATED_AT", "DESC")
	post := func(primary, secondary map[string]string, args map[string]any) page {
		t.Helper()
		input := map[string]any{"orderBy": primary, "secondaryOrderBy": secondary}
		for k, v := range args {
			input[k] = v
		}
		var got result
		require.NoError(t, cli.Post(query, &got, gqlclient.Var("input", input)))
		return got.QueryChannels
	}
	labels := make(map[string]string, len(ids))
	for name, id := range ids {
		labels[fmt.Sprintf("gid://axonhub/%s/%d", ent.TypeChannel, id)] = name
	}
	expect := func(p page, want []string, count int, prev, next bool) {
		t.Helper()
		require.Equal(t, count, p.Count)
		require.Equal(t, prev, p.Info.HasPreviousPage)
		require.Equal(t, next, p.Info.HasNextPage)
		require.Len(t, p.Rows, len(want))
		for i, r := range p.Rows {
			require.Equal(t, want[i], labels[r.Channel.ID])
			require.Equal(t, "page detail", r.Channel.Remark)
		}
		if len(want) == 0 {
			require.Nil(t, p.Info.StartCursor)
			require.Nil(t, p.Info.EndCursor)
		} else {
			require.Equal(t, &p.Rows[0].Cursor, p.Info.StartCursor)
			require.Equal(t, &p.Rows[len(want)-1].Cursor, p.Info.EndCursor)
		}
	}
	normal := []string{"AG-GPT 2", "AG-GPT 10", "any 01", "any", "any2", "any10", "any-astra", "any2-astra", "any-Fable", "any2-Fable", "any-gemini", "any2-gemini", "any3-gemini", "any-GPT", "any2-GPT", "林夕-5.5", "林夕2-5.5"}
	weighted := slices.Concat([]string{"any4-gemini"}, normal, []string{"any3"})
	n := len(weighted)
	// Page boundaries fall inside both the bare-name and the Gemini families.
	var pages []page
	for i := 0; i < n; i += 4 {
		args := map[string]any{"first": 4}
		if i != 0 {
			args["after"] = *pages[len(pages)-1].Info.EndCursor
		}
		p := post(weightDesc, nameAsc, args)
		expect(p, weighted[i:min(i+4, n)], n, i != 0, i+4 < n)
		pages = append(pages, p)
	}
	for i := len(pages) - 1; i > 0; i-- {
		p := post(weightDesc, nameAsc, map[string]any{"last": 4, "before": *pages[i].Info.StartCursor})
		expect(p, weighted[(i-1)*4:i*4], n, i > 1, true)
	}
	first, end := pages[0], pages[len(pages)-1]
	expect(post(weightDesc, nameAsc, map[string]any{"last": 2}), weighted[n-2:], n, true, false)
	expect(post(weightDesc, nameAsc, map[string]any{"first": 4, "after": *first.Info.EndCursor, "before": *pages[2].Info.StartCursor}), weighted[4:8], n, true, true)

	global := []string{"AG-GPT 2", "AG-GPT 10", "any 01", "any", "any2", "any3", "any10", "any-astra", "any2-astra", "any-Fable", "any2-Fable", "any-gemini", "any2-gemini", "any3-gemini", "any4-gemini", "any-GPT", "any2-GPT", "林夕-5.5", "林夕2-5.5"}
	expect(post(nameAsc, createdDesc, nil), global, n, false, false) // default UI: no implicit weight
	global[2], global[3] = global[3], global[2]                      // equal family + ordinal: ID ASC or time ASC
	expect(post(nameAsc, nil, nil), global, n, false, false)
	expect(post(nameAsc, createdAsc, nil), global, n, false, false)
	reverse := slices.Clone(weighted)
	slices.Reverse(reverse)
	i := slices.Index(reverse, "any") // NAME reverses, creation-time fallback still DESC
	reverse[i], reverse[i+1] = reverse[i+1], reverse[i]
	expect(post(weightAsc, nameDesc, nil), reverse, n, false, false)
	expect(post(weightDesc, nameAsc, map[string]any{"model": "match", "first": 1}), weighted[:n-1], n-1, false, false)
	expect(post(nameAsc, createdAsc, map[string]any{"model": "absent", "last": 0}), nil, 0, false, false)

	for _, arg := range []string{"first", "last"} {
		expect(post(weightDesc, nameAsc, map[string]any{arg: 0}), nil, n, arg == "last", arg == "first")
		expect(post(weightDesc, nameAsc, map[string]any{arg: 0, "where": map[string]any{"name": "no such channel"}}), nil, 0, false, false)
	}
	expect(post(weightDesc, nameAsc, map[string]any{"first": 0, "after": *end.Info.EndCursor}), nil, n, true, false)
	expect(post(weightDesc, nameAsc, map[string]any{"last": 0, "before": *first.Info.StartCursor}), nil, n, false, true)
	expect(post(weightDesc, nameAsc, map[string]any{"first": 4, "after": *end.Info.EndCursor}), nil, n, true, false)
	expect(post(weightDesc, nameAsc, map[string]any{"last": 4, "before": *first.Info.StartCursor}), nil, n, false, true)

	wire := func(id int, value any) string {
		t.Helper()
		var b bytes.Buffer
		MarshalCursor(ent.Cursor{ID: id, Value: value}).MarshalGQL(&b)
		s, err := strconv.Unquote(b.String())
		require.NoError(t, err)
		return s
	}
	for _, old := range []struct {
		primary, secondary map[string]string
		cursor             string
	}{
		{nameAsc, nil, wire(ids["any2"], "any2")},
		{weightDesc, nameAsc, wire(ids["any2"], []any{"ordering_weight:DESC/name:ASC", 50, "any2", stamp})},
		{weightAsc, nameDesc, *end.Info.EndCursor},
	} {
		var got result
		err := cli.Post(query, &got, gqlclient.Var("input", map[string]any{"orderBy": old.primary, "secondaryOrderBy": old.secondary, "after": old.cursor}))
		require.ErrorContains(t, err, "STALE_CHANNEL_NAME_CURSOR")
	}
	// Non-name orders still consume previously issued compound tuples and the
	// original weight-only cursor. Those SQL paths use the unaliased selection.
	plain := strings.NewReplacer("rows: edges", "edges", "channel: node", "node", "count: totalCount", "totalCount", "info: pageInfo", "pageInfo").Replace(query)
	for _, legacy := range []struct {
		secondary map[string]string
		value     any
	}{
		{nil, "75/" + stamp.Format(time.RFC3339Nano)},
		{createdDesc, []any{"ordering_weight:DESC/created_at:DESC", 75, stamp}},
	} {
		var got struct {
			QueryChannels struct {
				Edges []struct {
					Cursor string
					Node   struct{ ID, Remark string }
				}
				TotalCount int
				PageInfo   map[string]any
			}
		}
		require.NoError(t, cli.Post(plain, &got, gqlclient.Var("input", map[string]any{"orderBy": weightDesc, "secondaryOrderBy": legacy.secondary, "first": 1, "after": wire(ids["any4-gemini"], legacy.value)})))
		require.Len(t, got.QueryChannels.Edges, 1)
		require.Equal(t, "any 01", labels[got.QueryChannels.Edges[0].Node.ID])
	}

	queries = nil
	expect(post(weightDesc, nameAsc, map[string]any{"first": 1}), weighted[:1], n, false, true)
	var ranked, hydrated bool
	for _, stmt := range queries {
		if !strings.Contains(stmt, "SELECT") || !strings.Contains(stmt, "FROM `channels`") {
			continue
		}
		for _, col := range []string{"credentials", "settings", "supported_models", "disabled_api_keys"} {
			require.NotContains(t, stmt, col)
		}
		if strings.Contains(stmt, "`remark`") {
			hydrated = true
			require.Contains(t, stmt, "`channels`.`id` IN (?)") // one page ID, not a lookahead or the full list
		} else if strings.Contains(stmt, "`channels`.`name`") {
			ranked = true
		}
	}
	require.True(t, ranked && hydrated, "expected a lean sort scan and a separate page read: %v", queries)
}
