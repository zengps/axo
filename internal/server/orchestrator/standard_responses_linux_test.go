//go:build linux

package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// Exercise the persistent router after the executor returns: an ostensibly
// successful HTTP response can fail decoding and must not revive failover.
func TestStandardResponsesDecodeFailureNeverReplays(t *testing.T) {
	const child = "AXO_TEST_STANDARD_DECODE_CHILD"
	if os.Getenv(child) != "1" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), child+"=1", registry.StandardHTTPSChannelsEnv+"=40,90")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	primary := duduFailoverCandidate(t, 40, "https://primary.invalid/v1", channel.TypeOpenaiResponses)
	primary.APIFormat = string(llm.APIFormatOpenAIResponse)
	primary.Channel.Settings = &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{Persona: "codex-cli"}}}
	out, err := responses.NewOutboundTransformer(primary.Channel.BaseURL, "fixture")
	require.NoError(t, err)
	primary.Channel.Outbound = out
	_, inbound, outbound, executor := newDuduFailoverFixture(t, primary, duduFailoverCandidate(t, 2, "https://backup.invalid/v1", channel.TypeOpenai))
	executor.do = func(_ context.Context, req *httpclient.Request, _ int) (*httpclient.Response, error) {
		return duduFailoverResponse(req, []byte(`{"output":`)), nil
	}
	p := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(2, 2, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
		t.Fatal("standard HTTPS decode failure entered exhausted recovery")
		return false, nil
	}))
	_, err = p.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
	require.Error(t, err)
	require.Equal(t, []int{40}, executor.calls)
}
