package httpclient

import (
	"context"
	"io"
	"net/http"
)

// BodyMeter is per attempt. It receives application payload sizes only, never
// content, headers or URLs. Custom transports meter their final payload instead
// of the outer HTTP envelope (which may be rewritten or folded from SSE).
type BodyMeter func(upload, download int)

type bodyMeterKey struct{}
type bodyMeterContext struct {
	meter  BodyMeter
	custom bool
}

func WithBodyMeter(ctx context.Context, meter BodyMeter, custom bool) context.Context {
	return context.WithValue(ctx, bodyMeterKey{}, bodyMeterContext{meter, custom})
}

func BodyMeterFrom(ctx context.Context) BodyMeter {
	m, _ := ctx.Value(bodyMeterKey{}).(bodyMeterContext)
	return m.meter
}

type meteredBody struct {
	io.ReadCloser
	meter  BodyMeter
	upload bool
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.upload {
			b.meter(n, 0)
		} else {
			b.meter(0, n)
		}
	}
	return n, err
}

func MeterResponse(ctx context.Context, resp *http.Response) {
	if m := BodyMeterFrom(ctx); m != nil && resp.Body != nil && resp.Body != http.NoBody {
		resp.Body = &meteredBody{ReadCloser: resp.Body, meter: m}
	}
}

// Keep the original transport, cancellation and replay policy. Count only what
// the transport reads, including a replay via an already-present GetBody.
func (hc *HttpClient) exchange(req *http.Request) (*http.Response, error) {
	m, _ := req.Context().Value(bodyMeterKey{}).(bodyMeterContext)
	if m.meter == nil || m.custom {
		return hc.client.Do(req)
	}
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = &meteredBody{ReadCloser: req.Body, meter: m.meter, upload: true}
		if get := req.GetBody; get != nil {
			req.GetBody = func() (io.ReadCloser, error) {
				body, err := get()
				if err != nil {
					return nil, err
				}
				return &meteredBody{ReadCloser: body, meter: m.meter, upload: true}, nil
			}
		}
	}
	resp, err := hc.client.Do(req)
	if err == nil {
		MeterResponse(req.Context(), resp)
	}
	return resp, err
}
