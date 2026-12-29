package gql

import (
	"context"
	"slices"

	entgo "entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/graphql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
)

func requestListQuery(ctx context.Context, q *ent.RequestQuery, order *ent.RequestOrder) *ent.RequestQuery {
	// Ent collects the node's columns when it sees edges.node. With only
	// edge cursors there is no node to collect, not a request for every column.
	// Check field names (not aliases) so that an aliased node is never starved.
	if fc := graphql.GetFieldContext(ctx); fc != nil {
		op := graphql.GetOperationContext(ctx)
		hasNode := slices.ContainsFunc(graphql.CollectFields(op, fc.Field.Selections, nil), func(f graphql.CollectedField) bool {
			return f.Name == "edges" && slices.ContainsFunc(graphql.CollectFields(op, f.Selections, nil), func(e graphql.CollectedField) bool {
				return e.Name == "node"
			})
		})
		if !hasNode {
			q.Select(request.FieldID) // Paginate also selects the sort field for value cursors.
		}
	}
	if order == nil || order.Field == ent.DefaultRequestOrder.Field {
		q.Modify(deferRequestPageColumns)
	}
	return q
}

// For the legacy ID-ordered project list, SQLite ranks candidates from
// (project_id, created_at, rowid). Asking for status etc. in that sort can
// seek into the payload-bearing records for the entire project. Rank just
// rowids, then retrieve the collected fields for the page in the same stmt.
func deferRequestPageColumns(s *sql.Selector) {
	if s.Dialect() != dialect.SQLite || s.P() == nil || s.HasJoins() {
		return
	}
	qc := entgo.QueryFromContext(s.Context())
	if qc == nil || qc.Op != entgo.OpQueryAll || qc.Limit == nil || qc.Offset != nil || (len(qc.Fields) == 1 && qc.Fields[0] == request.FieldID) {
		return
	}
	// Modifiers run AFTER the caller's where, privacy predicates, cursors,
	// ORDER and LIMIT. Do not reconstruct those or narrow Paginate's COUNT.
	// The outer ORDER remains necessary: IN does not preserve subquery order.
	id := s.C(request.FieldID)
	page := s.Clone().Select(id)
	s.SetP(sql.In(id, page))
}
