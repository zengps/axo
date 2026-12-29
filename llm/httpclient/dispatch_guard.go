package httpclient

import "context"

type dispatchGuardKey struct{}

// WithDispatchGuard adds a request-local check for a transport that can wait
// after the caller's admission check. Nested guards are checked in order.
func WithDispatchGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	if prior, _ := ctx.Value(dispatchGuardKey{}).(func(context.Context) error); prior != nil {
		current := guard
		guard = func(ctx context.Context) error {
			if err := prior(ctx); err != nil {
				return err
			}
			return current(ctx)
		}
	}
	return context.WithValue(ctx, dispatchGuardKey{}, guard)
}

// CheckDispatchGuard revalidates before a new upstream connection or send.
func CheckDispatchGuard(ctx context.Context) error {
	if guard, _ := ctx.Value(dispatchGuardKey{}).(func(context.Context) error); guard != nil {
		return guard(ctx)
	}
	return nil
}
