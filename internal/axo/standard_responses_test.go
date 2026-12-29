package axo

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestStandardResponsesRouteAdmission(t *testing.T) {
	const base = "https://responses.example"
	conf := testConfig(objects.ChannelEgressConfig{Persona: "codex-cli", ProfileID: "codex-cli-retained", Gate: "basic", Auth: "bearer", Instructions: "fold", Isolation: IsolationStrict})
	fixture := func() *ent.Channel {
		return &ent.Channel{Type: channel.TypeOpenaiResponses, BaseURL: base + "/v1", Credentials: objects.ChannelCredentials{APIKeys: []string{"test-first", "test-second"}},
			Endpoints: []objects.ChannelEndpoint{{APIFormat: "openai/responses", BaseURL: base, Path: "/v1/responses"}},
			Settings: &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{
				{Op: "set", Path: "user-agent"}, {Op: "set", Path: "originator"}, {Op: "set", Path: "x-codex-beta-features"}, {Op: "set", Path: "x-openai-internal-codex-responses-lite"},
			}},
		}
	}
	for _, explicit := range []bool{true, false} {
		ch := fixture()
		if !explicit {
			ch.Endpoints = nil
		}
		route, err := standardResponsesURL(ch, conf)
		require.NoError(t, err)
		require.Equal(t, base+"/v1/responses", route)
	}
	for name, change := range map[string]func(*ent.Channel, *objects.ChannelEgressConfig){
		"client provider": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.Type = channel.TypeCodex },
		"chat provider":   func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.Type = channel.TypeOpenai },
		"OAuth": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Credentials.OAuth = &objects.OAuthCredentials{AccessToken: "test"}
		},
		"legacy OAuth": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Credentials.APIKey = `{"access_token":"test"}`
		},
		"OAuth in key array": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Credentials.APIKeys[1] = `{"access_token":"test"}`
		},
		"sentinel": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Credentials.APIKeys[0] = objects.OAuthCredentialRef
		},
		"no API key": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.Credentials = objects.ChannelCredentials{} },
		"plain HTTP": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.BaseURL = "http://responses.example" },
		"private backend": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.BaseURL = "https://chatgpt.com/backend-api/codex"
		},
		"cookie domain": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.BaseURL = "https://chatgpt.com/v1" },
		"URL credentials": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.BaseURL = "https://test@responses.example/v1"
		},
		"raw mode": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.BaseURL += "##" },
		"alternate authority": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Endpoints[0].BaseURL = "https://other.example"
		},
		"alternate resource": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Endpoints[0].Path = "/backend-api/codex/responses"
		},
		"query": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.Endpoints[0].Path += "?query" },
		"WS":    func(ch *ent.Channel, _ *objects.ChannelEgressConfig) { ch.Endpoints[0].Transport = "websocket" },
		"other protocol": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Endpoints = append(ch.Endpoints, objects.ChannelEndpoint{APIFormat: "openai/chat_completions"})
		},
		"special gate":              func(_ *ent.Channel, c *objects.ChannelEgressConfig) { c.Gate = "ag" },
		"non-bearer authentication": func(_ *ent.Channel, c *objects.ChannelEgressConfig) { c.Auth = "x-api-key" },
		"identity template":         func(_ *ent.Channel, c *objects.ChannelEgressConfig) { c.HeaderTemplateID = "dedicated-client" },
		"session cookie": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Settings.HeaderOverrideOperations[0].Path = "Cookie"
		},
		"replace authentication": func(ch *ent.Channel, _ *objects.ChannelEgressConfig) {
			ch.Settings.HeaderOverrideOperations[1].Path = "authorization"
		},
		"environment proxy": func(_ *ent.Channel, c *objects.ChannelEgressConfig) { c.Isolation = IsolationStandard },
	} {
		t.Run(name, func(t *testing.T) {
			ch, c := fixture(), conf
			change(ch, &c)
			route, err := standardResponsesURL(ch, c)
			require.Error(t, err)
			require.Empty(t, route)
		})
	}
}
