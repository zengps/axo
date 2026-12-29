package pipeline

import (
	"errors"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// ErrExcludedRoute means final request transformation resolved a candidate to
// an already consumed route. No send took place and no upstream error changed.
var ErrExcludedRoute = errors.New("candidate resolves to an excluded route")

// PreservedHTTPError returns a raw transport error whose executor explicitly
// opted out of protocol/error-policy rewriting and timeout replacement.
func PreservedHTTPError(err error) *httpclient.Error {
	marker, ok := errors.AsType[interface{ error; PreserveHTTPError() bool }](err)
	if !ok || !marker.PreserveHTTPError() {
		return nil
	}
	httpErr, _ := errors.AsType[*httpclient.Error](err)
	return httpErr
}

func isLocalAdmissionError(err error) bool {
	marker, ok := errors.AsType[interface{ error; LocalAdmission() bool }](err)
	return ok && marker.LocalAdmission()
}

func (p *pipeline) preservedExecutorError(err error) error {
	if isLocalAdmissionError(err) {
		return err
	}
	if PreservedHTTPError(err) != nil {
		return WrapUpstreamError(err)
	}
	return nil
}

// AttemptErrorFinalizer can restrict retries after a one-shot dispatch. Only a
// router that has excluded the original site may allow an independent route.
type AttemptErrorFinalizer interface {
	FinalizeAttemptError(*llm.Request, error) error
}
