package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

type testPinnedRefusal struct{ recover func(context.Context) (PinnedAttempt, error) }

func (e *testPinnedRefusal) Error() string { return "pinned upstream refusal" }
func (e *testPinnedRefusal) RecoverPinned(ctx context.Context) (PinnedAttempt, error) {
	return e.recover(ctx)
}

func TestPinnedRecoverySharesOrdinaryBudgetAndCannotReenterHold(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		budget, ordinary             int
		enterHold, continuationFails bool
		wantCompact, wantFinal       int
	}{
		{name: "not_enough_budget", budget: 1},
		{name: "ordinary_retry_spent", budget: 2, ordinary: 1},
		{name: "two_slots_left", budget: 3, ordinary: 1, wantCompact: 1, wantFinal: 1},
		{name: "failed_final_is_terminal", budget: 5, continuationFails: true, wantCompact: 1, wantFinal: 1},
		{name: "prior_hold_refresh_no_new_allowance", budget: 5, enterHold: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, compact, final, held := 0, 0, 0, 0
			ordinaryErr := errors.New("ordinary retryable failure")
			out := &mockOutbound{canRetry: func(error) bool { return true }}
			refusal := &testPinnedRefusal{recover: func(context.Context) (PinnedAttempt, error) {
				compact++
				return func(context.Context) (*httpclient.Request, Executor, error) {
					return &httpclient.Request{}, &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
						final++
						if tc.continuationFails {
							return nil, ordinaryErr
						}
						return &httpclient.Response{}, nil
					}}, nil
				}, nil
			}}
			exec := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				initial++
				if initial <= tc.ordinary {
					return nil, ordinaryErr
				}
				return nil, refusal
			}}
			blocked := tc.enterHold
			p := NewFactory(exec).Pipeline(&mockInbound{}, out, WithRetry(4, tc.budget, 0), WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
				held++
				return tc.enterHold && held == 1, nil
			}), WithMiddlewares(OnLlmRequest("initial capacity", func(_ context.Context, r *llm.Request) (*llm.Request, error) {
				if blocked {
					blocked = false
					return r, ordinaryErr
				}
				return r, nil
			})))
			_, err := p.Process(t.Context(), &httpclient.Request{})
			if tc.wantFinal == 1 && !tc.continuationFails {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, tc.ordinary+1, initial)
			require.Equal(t, tc.wantCompact, compact)
			require.Equal(t, tc.wantFinal, final)
			require.Equal(t, tc.enterHold, held == 1)
		})
	}
}

func TestPinnedRecoveryCancelDuringCompactCannotGenerate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refusal := &testPinnedRefusal{recover: func(c context.Context) (PinnedAttempt, error) {
		cancel()
		<-c.Done()
		return nil, context.Cause(c)
	}}
	calls := 0
	exec := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		calls++
		return nil, refusal
	}}
	p := NewFactory(exec).Pipeline(&mockInbound{}, &mockOutbound{}, WithRetry(5, 2, time.Millisecond))
	_, err := p.Process(ctx, &httpclient.Request{})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}
