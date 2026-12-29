package axo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

// One neutral destination reports both the exit IP and its country. No model
// calls, location lookup on a second service, redirects or direct retry.
const proxyTraceURL = "https://www.cloudflare.com/cdn-cgi/trace"

var (
	errProxyTrace          = errors.New("exit measurement failed")
	errProxyTraceTransport = errors.New("exit transport failed")
)

type proxyMeasurement struct {
	Status    string     `json:"status"`
	IP        string     `json:"ip,omitempty"`
	Region    string     `json:"region,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	LatencyMS *int64     `json:"latency_ms,omitempty"`
}

func readProxyTrace(client *http.Client, req *http.Request) (string, string, error) {
	res, err := client.Do(req)
	if err != nil {
		return "", "", errors.Join(errProxyTrace, errProxyTraceTransport)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", errProxyTrace
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(body) > 4096 {
		return "", "", errProxyTrace
	}
	var addr netip.Addr
	var region string
	for line := range bytes.SplitSeq(body, []byte{'\n'}) {
		key, val, _ := bytes.Cut(bytes.TrimSpace(line), []byte{'='})
		switch string(key) {
		case "ip":
			if addr.IsValid() {
				return "", "", errProxyTrace
			}
			addr, err = netip.ParseAddr(string(val))
			if err != nil || addr.Zone() != "" {
				return "", "", errProxyTrace
			}
			addr = addr.Unmap()
			if !addr.IsGlobalUnicast() || addr.IsPrivate() {
				return "", "", errProxyTrace
			}
		case "loc":
			if len(val) == 2 && val[0] >= 'A' && val[0] <= 'Z' && val[1] >= 'A' && val[1] <= 'Z' && string(val) != "XX" {
				region = string(val)
			}
		}
	}
	if !addr.IsValid() {
		return "", "", errProxyTrace
	}
	return addr.String(), region, nil
}

func restProbeClient(raw string) (*http.Client, error) {
	if raw == "" {
		return nil, errors.New("proxy URL is required")
	}
	if err := restValidateProxy(raw); err != nil {
		return nil, err
	}
	client := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{
		Type:                   httpclient.ProxyTypeURL,
		URL:                    raw,
		DisableConnectionReuse: true,
	}).GetNativeClient()
	client.Timeout = restExitTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, nil
}

func measureProxy(ctx context.Context, target proxyHealthTarget) proxyMeasurement {
	return measureProxyWith(ctx, target, proxyTraceURL, restProbeClient, 300*time.Millisecond)
}

func measureProxyWith(
	ctx context.Context,
	target proxyHealthTarget,
	traceURL string,
	buildClient func(string) (*http.Client, error),
	retryDelay time.Duration,
) proxyMeasurement {
	if target.ProxyURL == "" {
		return proxyMeasurement{Status: "unavailable"}
	}
	started := time.Now()
	result := proxyMeasurement{Status: "unavailable"}
	for attempt := range 2 {
		if attempt > 0 {
			if retryDelay > 0 {
				timer := time.NewTimer(retryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					goto done
				case <-timer.C:
				}
			}
			started = time.Now()
		}
		client, err := buildClient(target.ProxyURL)
		if err != nil {
			break
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, traceURL, nil)
		var ip, region string
		if reqErr == nil {
			ip, region, err = readProxyTrace(client, req)
		} else {
			err = reqErr
		}
		client.CloseIdleConnections()
		if err == nil {
			result.Status, result.IP, result.Region = "available", ip, region
			break
		}
		if ctx.Err() != nil || !errors.Is(err, errProxyTraceTransport) {
			break
		}
	}
done:
	finished := time.Now()
	at, ms := finished.UTC(), finished.Sub(started).Milliseconds()
	result.CheckedAt, result.LatencyMS = &at, &ms
	return result
}

