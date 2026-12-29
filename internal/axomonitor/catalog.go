package axomonitor

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

// Catalog resolves current host channels. It returns IDs and honest labels,
// never channel credential material, and includes disabled targets for diagnosis.
func (s *Service) Catalog(ctx context.Context) (Catalog, error) {
	ctx = authz.WithSystemBypass(ctx, "axo-monitor-catalog")
	channels, err := s.deps.Client.Channel.Query().
		Where(channel.StatusNEQ(channel.StatusArchived)).
		Select(
			channel.FieldID,
			channel.FieldName,
			channel.FieldType,
			channel.FieldStatus,
			channel.FieldSupportedModels,
			channel.FieldCredentials,
			channel.FieldDisabledAPIKeys,
		).
		Order(channel.ByID()).All(ctx)
	if err != nil {
		return Catalog{}, err
	}
	catalog := Catalog{
		Channels:             []ChannelView{},
		Timezone:             localTimezone(),
		DefaultQuestionTitle: DefaultQuestionTitle,
		DefaultQuestion:      DefaultQuestion,
		DefaultAnswer:        DefaultAnswer,
		DefaultQuestions:     DefaultQuestions(),
		QuestionsRevision:    uninitializedQuestionBankRevision,
	}
	if s.store != nil {
		if shared, initialized, revision := s.store.sharedQuestionBank(); initialized {
			catalog.Questions = &shared
			catalog.QuestionsRevision = revision
		} else {
			catalog.QuestionsRevision = revision
		}
	}
	for _, ch := range channels {
		view := ChannelView{
			ID: ch.ID, Name: ch.Name, Type: string(ch.Type),
			Enabled:     ch.Status == channel.StatusEnabled,
			Models:      append([]string{}, ch.SupportedModels...),
			Credentials: []CredentialView{},
		}
		sort.Strings(view.Models)
		seen := make(map[string]bool)
		for i, ref := range ch.Credentials.GetAllCredentialRefs() {
			id := axo.CredentialID(ref)
			if seen[id] {
				continue
			}
			seen[id] = true
			label := fmt.Sprintf("Key %d", i+1)
			if ref == objects.OAuthCredentialRef {
				label = "OAuth"
			}
			enabled := true
			for _, disabled := range ch.DisabledAPIKeys {
				if disabled.Key == ref && !disabled.IsExpired() {
					enabled = false
					break
				}
			}
			view.Credentials = append(view.Credentials, CredentialView{ID: id, Label: label, Enabled: enabled})
		}
		catalog.Channels = append(catalog.Channels, view)
	}
	slices.SortFunc(catalog.Channels, compareCatalogChannels)
	return catalog, nil
}

func compareCatalogChannels(a, b ChannelView) int {
	if c := ent.CompareChannelListName(a.Name, b.Name); c != 0 {
		return c
	}
	if a.Enabled != b.Enabled {
		if a.Enabled {
			return -1
		}
		return 1
	}
	if c := slices.Compare(a.Models, b.Models); c != 0 {
		return c
	}
	if c := strings.Compare(a.Type, b.Type); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}
func catalogChannelMap(catalog Catalog) map[int]ChannelView {
	byID := make(map[int]ChannelView, len(catalog.Channels))
	for _, ch := range catalog.Channels {
		byID[ch.ID] = ch
	}
	return byID
}

func targetViewFromMap(target Target, byID map[int]ChannelView) Row {
	row := Row{
		Target:          target,
		ChannelName:     "—",
		CredentialLabel: "Missing credential",
		History:         History{Recent: []Sample{}},
	}
	ch, ok := byID[target.ChannelID]
	if !ok {
		row.ConfigurationError = "Channel is missing or archived"
		return row
	}
	row.ChannelName = ch.Name
	row.ChannelEnabled = ch.Enabled
	modelExists := false
	for _, model := range ch.Models {
		if model == target.Model {
			modelExists = true
			break
		}
	}
	if !modelExists {
		row.ConfigurationError = "Model is no longer configured on this channel"
		return row
	}
	for _, credential := range ch.Credentials {
		if credential.ID == target.CredentialID {
			row.CredentialLabel = credential.Label
			row.CredentialEnabled = credential.Enabled
			row.CredentialDisabled = !credential.Enabled
			if row.CredentialDisabled {
				row.ConfigurationError = "Credential is disabled"
				return row
			}
			row.Available = true
			return row
		}
	}
	row.ConfigurationError = "Credential is no longer configured on this channel"
	return row
}

func targetView(target Target, catalog Catalog) Row {
	return targetViewFromMap(target, catalogChannelMap(catalog))
}

func (s *Service) validateInput(ctx context.Context, input TaskInput) (TaskInput, error) {
	input, err := normalizeInputBase(input)
	if err != nil {
		return input, err
	}
	catalog, err := s.Catalog(ctx)
	if err != nil {
		return input, err
	}
	return input, validateTargets(input.Targets, catalogChannelMap(catalog))
}

func validateTargets(targets []Target, channelsByID map[int]ChannelView) error {
	for _, target := range targets {
		row := targetViewFromMap(target, channelsByID)
		if !row.Available {
			return fmt.Errorf("channel %d model %s: %s", target.ChannelID, target.Model, row.ConfigurationError)
		}
	}
	return nil
}
