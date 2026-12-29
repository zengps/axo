package gql

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
)

// Only Query.requests.Paginate loads these list labels under the same caller
// and project as the field resolver. Don't trust a preloaded edge on an object
// supplied by some other resolver, or use a partial row for computed fields.
func canReuseRequestListEdge(ctx context.Context, path ...string) bool {
	fc := graphql.GetFieldContext(ctx)
	if fc == nil || !graphql.HasOperationContext(ctx) {
		return false
	}
	op := graphql.GetOperationContext(ctx)
	for _, f := range graphql.CollectFields(op, fc.Field.Selections, nil) {
		switch f.Name {
		case "id", "name", "email", "firstName", "lastName", "__typename":
		default:
			return false
		}
	}
	for i := len(path) - 1; i >= 0; i-- {
		name := path[i]
		if fc.Field.Field == nil || fc.Field.Name != name || fc.Field.Alias != name {
			return false
		}
		fc = fc.Parent
		for fc != nil && fc.Index != nil {
			fc = fc.Parent
		}
		if fc == nil || fc.Field.Field == nil {
			return false
		}
		// Ent has one slot for a to-one edge. Another alias of it (or an
		// ancestor like apiKey) may have selected a different set of columns.
		for _, sibling := range graphql.CollectFields(op, fc.Field.Selections, nil) {
			if sibling.Name == name && sibling.Alias != name {
				return false
			}
		}
	}
	return fc.Object == "Query" && fc.Field.Name == "requests"
}
