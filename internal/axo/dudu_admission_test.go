package axo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

type duduFixtureTransport func(*http.Request) (*http.Response, error)

func (f duduFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type duduFixtureOutbound struct {
	transformer.Outbound
	retries int
}

func (o *duduFixtureOutbound) HasMoreChannels() bool { return true }
func (o *duduFixtureOutbound) NextChannel(_ context.Context) error { o.retries++; return nil }
func (o *duduFixtureOutbound) CanRetry(error) bool { return true }
func (o *duduFixtureOutbound) PrepareForRetry(_ context.Context) error { o.retries++; return nil }

func TestDuduAdmissionPreserves429AndRestartWait(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Date(2026, 11, 27, 10, 0, 59, 0, time.UTC)
			lane := newDuduAdmission(dir)
			lane.now = func() time.Time { return now }
			const rawBody = "station cooldown: try later\n"
			count := 0
			wire := &duduAdmissionTransport{lane: lane, credentialID: CredentialID("fixture"), next: duduFixtureTransport(func(req *http.Request) (*http.Response, error) {
				count++
				require.Nil(t, req.GetBody, "buffered POST must not be replayable")
				require.Equal(t, "fixture-UA", req.UserAgent())
				return &http.Response{StatusCode: 429, Status: "429 Too Many Requests", Header: http.Header{
					"Retry-After": {"900"}, "Content-Type": {"text/plain"},
				}, Body: io.NopCloser(strings.NewReader(rawBody))}, nil
			})}
			out, err := openai.NewOutboundTransformer("https://wududu.edu.kg/v1", "fixture")
			require.NoError(t, err)
			retryOut := &duduFixtureOutbound{Outbound: out}
			pipe := pipeline.NewFactory(httpclient.NewHttpClientWithClient(&http.Client{Transport: wire})).Pipeline(openai.NewInboundTransformer(), retryOut,
				pipeline.WithRetry(1, 1, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
					t.Error("429 entered exhausted recovery")
					return false, nil
				}))
			request := func() *httpclient.Request {
				body := `{"model":"fixture","messages":[{"role":"user","content":"fixture"}]`
				if stream {
					body += `,"stream":true`
				}
				return &httpclient.Request{Headers: http.Header{"Content-Type": {"application/json"}, "User-Agent": {"fixture-UA"}}, Body: []byte(body + "}")}
			}
			_, err = pipe.Process(t.Context(), request())
			require.Error(t, err)
			raw := pipeline.PreservedHTTPError(err)
			require.NotNil(t, raw)
			require.True(t, pipeline.IsUpstreamError(err))
			require.Equal(t, 429, raw.StatusCode)
			require.Equal(t, rawBody, string(raw.Body))
			require.Equal(t, "900", raw.Headers.Get("Retry-After"))

			// Reload from disk after the generic five-minute limit but before
			// the full station delay. The next exchange must never reach next.
			now = now.Add(10 * time.Minute)
			wire.lane = newDuduAdmission(dir)
			wire.lane.now = func() time.Time { return now }
			_, err = pipe.Process(t.Context(), request())
			local, ok := errors.AsType[*DuduAdmissionError](err)
			require.True(t, ok, "%v", err)
			require.False(t, pipeline.IsUpstreamError(err))
			require.Contains(t, local.Error(), "Dudu was not sent")
			require.Equal(t, "300", local.HTTPError.Headers.Get("Retry-After"))
			require.Equal(t, 1, count)
			require.Zero(t, retryOut.retries)
		})
	}
}

func TestDuduAdmissionHoldsUntilBodyClose(t *testing.T) {
	lane := newDuduAdmission(t.TempDir())
	now := time.Date(2026, 11, 27, 10, 0, 59, 0, time.UTC)
	lane.now = func() time.Time { return now }
	wire := &duduAdmissionTransport{lane: lane, credentialID: CredentialID("fixture"), next: duduFixtureTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("fixture"))}, nil
	})}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, duduAdmissionURL, strings.NewReader("fixture"))
	require.NoError(t, err)
	r.Header.Set("Authorization", "Bearer fixture")
	resp, err := wire.RoundTrip(r)
	require.NoError(t, err)
	now = now.Add(time.Second) // crossed a natural-minute boundary
	_, err = wire.RoundTrip(r)
	require.ErrorContains(t, err, "still in flight")
	now = now.Add(time.Minute)
	_, err = wire.RoundTrip(r)
	require.ErrorContains(t, err, "still in flight")
	require.NoError(t, resp.Body.Close())
	resp, err = wire.RoundTrip(r)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}
