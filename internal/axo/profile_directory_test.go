package axo

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestProfileDirectoryRetainsCurrentVersionsAndReferences(t *testing.T) {
	f := restSetup(t)
	Shutdown()
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "profiles.json"), []byte(`{
		"default":{"codex-cli":"codex-cli-0.7.0"},
		"profiles":{
			"codex-cli-0.7.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-cli-0.8.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-cli-0.9.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-exec-0.8.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-exec-0.9.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-cli-0.6.0-linux-arm64":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-cli-0.10.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-exec-0.10.0":{"family":"codex-cli","capture":"synthetic.json"},
			"codex-desktop-0.11.0-sim":{"family":"codex-cli","capture":"synthetic.json"},
			"custom":{"family":"codex-cli","capture":"synthetic.json"}
		}
	}`), 0600))
	require.NoError(t, Initialize(f.stateDir))
	for _, setting := range []struct {
		profile string
		status  channel.Status
	}{{"codex-cli-0.8.0", channel.StatusEnabled}, {"codex-cli-0.9.0", channel.StatusDisabled}, {"", channel.StatusEnabled}} {
		ch := restCreateChannel(t, f, "fixture-"+setting.profile, objects.ChannelCredentials{APIKey: "k"})
		config := objects.ChannelEgressConfig{Persona: profiles.FamilyCodexCLI, ProfileID: setting.profile}
		settings := &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: config}}
		ch.Update().SetSettings(settings).SetStatus(setting.status).SaveX(f.ctx)
	}
	want := []string{"codex-cli-0.7.0", "codex-cli-0.8.0", "codex-cli-0.9.0", "codex-cli-0.10.0", "codex-exec-0.9.0", "codex-exec-0.10.0", "codex-cli-0.6.0-linux-arm64", "custom"}
	view := restJSON[StateView](t, restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK))
	var shown, offered []string
	counts := map[string]int{}
	for _, item := range view.Profiles {
		shown = append(shown, item.ID)
		if item.ChannelCount != 0 {
			counts[item.ID] = item.ChannelCount
		}
	}
	options := restJSON[channelExitOptionList](t, restRequest(t, f.router, http.MethodGet, "/channel-exit-options", nil, http.StatusOK))
	for _, item := range options.Profiles {
		offered = append(offered, item.ID)
	}
	require.ElementsMatch(t, want, shown)
	require.Equal(t, shown, offered)
	require.Equal(t, map[string]int{"codex-cli-0.7.0": 1, "codex-cli-0.8.0": 1, "codex-cli-0.9.0": 1}, counts)
	store, err := activeStore()
	require.NoError(t, err)
	_, retained := store.catalog.Get("codex-exec-0.8.0")
	require.True(t, retained, "hiding a version must not break restoration")
}
