package axo

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm/httpclient"
)

const (
	duduAdmissionURL      = "https://wududu.edu.kg/v1/chat/completions"
	duduAdmissionTag      = "gemini-tool-continuity"
	duduAdmissionInterval = 60 * time.Second
)

// DuduAdmissionApplies requires an explicit channel opt-in and the fixed site.
// Refuse bad overrides for matching channels; tagged channels on other sites
// can still use the separate tool-continuity feature without admission here.
func DuduAdmissionApplies(ch *ent.Channel, targetURL string) bool {
	if ch == nil || ch.Type != channel.TypeGeminiOpenai || !slices.Contains(ch.Tags, duduAdmissionTag) {
		return false
	}
	return IsDuduSite(targetURL) || IsDuduSite(ch.BaseURL)
}

// IsDuduSite also identifies same-site fallback aliases, independent of adapter or tag.
func IsDuduSite(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "wududu.edu.kg")
}

// ValidateDuduAdmissionRequest checks the final wire request, independently of
// caller authentication, tool traffic, and the selected protocol adapter.
func ValidateDuduAdmissionRequest(ch *ent.Channel, request *httpclient.Request) error {
	if request == nil || !DuduAdmissionApplies(ch, request.URL) {
		return nil
	}
	if request.Method != http.MethodPost || request.URL != duduAdmissionURL || len(request.Query) != 0 {
		return NewDuduAdmissionError("dudu_endpoint_refused", "Dudu requires its fixed HTTPS Chat endpoint without query parameters", nil)
	}
	return nil
}

// DuduAdmissionError is an explicit local refusal, never a provider signal.
// Without a router that can exclude the site, a refusal must be returned as-is.
type DuduAdmissionError struct {
	HTTPError *httpclient.Error
	Cause     error
}

func (e *DuduAdmissionError) Error() string { return string(e.HTTPError.Body) }
func (e *DuduAdmissionError) Unwrap() []error { return []error{e.HTTPError, e.Cause} }
func (*DuduAdmissionError) AllowIndependentRoute() bool { return false }
func (*DuduAdmissionError) PreserveHTTPError() bool { return true }
func (*DuduAdmissionError) LocalAdmission() bool { return true }

// NewDuduAdmissionError reports a refusal without a retryable upstream 429.
func NewDuduAdmissionError(code, message string, cause error) *DuduAdmissionError {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"type": "local_admission_error", "code": code, "message": message}})
	return &DuduAdmissionError{
		Cause: cause,
		HTTPError: &httpclient.Error{
			StatusCode: http.StatusServiceUnavailable,
			Status:     http.StatusText(http.StatusServiceUnavailable),
			Headers:    http.Header{"Content-Type": {"application/json"}},
			Body:       body,
		},
	}
}

func duduAdmissionWait(until, now time.Time, inFlight bool) *DuduAdmissionError {
	reason := "rolling 60-second send interval or upstream Retry-After"
	if inFlight {
		reason = "another request is still in flight"
	}
	message := "Dudu was not sent: " + reason
	if until.After(now) {
		message += "; not before " + until.UTC().Format(time.RFC3339Nano)
	}
	e := NewDuduAdmissionError("dudu_local_wait", message, nil)
	e.HTTPError.StatusCode = http.StatusTooManyRequests
	e.HTTPError.Status = http.StatusText(http.StatusTooManyRequests)
	if until.After(now) {
		seconds := until.Unix() - now.Unix()
		if until.Nanosecond() > now.Nanosecond() {
			seconds++
		}
		e.HTTPError.Headers.Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	return e
}

type duduAdmissionFailure struct{ err error }

func (e *duduAdmissionFailure) Error() string {
	var raw *httpclient.Error
	if errors.As(e.err, &raw) {
		return "Dudu upstream returned HTTP " + strconv.Itoa(raw.StatusCode)
	}
	return "Dudu upstream transport failed"
}
func (e *duduAdmissionFailure) Unwrap() error { return e.err }
func (*duduAdmissionFailure) AllowIndependentRoute() bool { return false }
func (*duduAdmissionFailure) PreserveHTTPError() bool { return true }
