//go:build linux

package biz

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
)

// A saved profile alone must not enable a route. Two otherwise identical,
// explicitly selected ordinary API accounts may be enabled by their owner;
// clicking Enable has no probe, no synthetic model call, and no effect on peers.
func TestChannelService_StandardHTTPSEnable(t *testing.T) {
	const child = "AXO_TEST_BIZ_STANDARD_ENABLE_CHILD"
	if os.Getenv(child) != "1" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestChannelService_StandardHTTPSEnable$", "-test.timeout=45s")
		cmd.Env = append(os.Environ(), child+"=1", registry.StandardHTTPSChannelsEnv+"=1,2")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	const origin = "https://ordinary.example.invalid"
	for id := 1; id <= 3; id++ {
		key := fmt.Sprintf("synthetic-api-%d", id)
		bound := []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID(key), AccountID: 1}}
		ch, err := svc.CreateChannel(ctx, ent.CreateChannelInput{
			Type: channel.TypeOpenaiResponses, Name: fmt.Sprintf("ordinary-%d", id), BaseURL: lo.ToPtr(origin + "/v1"),
			Credentials: objects.ChannelCredentials{APIKey: key},
			Endpoints:   []objects.ChannelEndpoint{{APIFormat: "openai/responses", BaseURL: origin, Path: "/v1/responses"}},
			Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
				Config: objects.ChannelEgressConfig{Persona: "codex-cli", ProfileID: "synthetic-codex", Gate: "basic", Auth: "bearer", Instructions: "fold", Isolation: "strict"}, Bindings: bound,
			}},
		})
		require.NoError(t, err)
		require.Equal(t, id, ch.ID)
		require.Equal(t, channel.StatusDisabled, ch.Status)
		_, err = svc.UpdateChannelStatus(ctx, ch.ID, channel.StatusEnabled)
		want := channel.StatusEnabled
		if id == 3 {
			require.ErrorContains(t, err, "Windows SChannel")
			want = channel.StatusDisabled
		} else {
			require.NoError(t, err)
		}
		stored := client.Channel.GetX(ctx, ch.ID)
		require.Equal(t, want, stored.Status)
		require.Equal(t, ch.Credentials, stored.Credentials)
		require.Equal(t, ch.Settings, stored.Settings)
		require.Equal(t, bound, stored.Settings.AxoEgress.Bindings)
	}
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}
