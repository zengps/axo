package gql

import (
	"context"
	"fmt"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
)

// channelTestContext associates admin tests with a real logging project before
// the normal pipeline persists them. Project queries retain the caller's access
// checks; a test must never guess an ID or silently choose one of many projects.
// The tester enforces the one-attempt budget at dispatch, not via this audit source.
func channelTestContext(ctx context.Context, client *ent.Client) (context.Context, error) {
	if scopedClient := ent.FromContext(ctx); scopedClient != nil {
		client = scopedClient
	}
	if projectID, ok := contexts.GetProjectID(ctx); ok {
		if _, err := client.Project.Query().Where(
			project.IDEQ(projectID), project.StatusEQ(project.StatusActive),
		).Only(ctx); err != nil {
			return nil, fmt.Errorf("invalid channel test project: %w", err)
		}
		return contexts.WithSource(ctx, request.SourceTest), nil
	}

	projects := client.Project.Query().Where(project.StatusEQ(project.StatusActive))
	loggingProject, err := projects.Clone().Where(project.NameEQ("Default")).Only(ctx)
	if ent.IsNotFound(err) {
		loggingProject, err = projects.Only(ctx)
	}
	if err != nil {
		if ent.IsNotFound(err) || ent.IsNotSingular(err) {
			return nil, fmt.Errorf("channel test requires X-Project-ID when no unambiguous active project is available")
		}
		return nil, fmt.Errorf("failed to resolve channel test project: %w", err)
	}

	ctx = contexts.WithProjectID(ctx, loggingProject.ID)
	return contexts.WithSource(ctx, request.SourceTest), nil
}
