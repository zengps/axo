package middleware_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/internal/tracing"
)

func holdHTTPSystem(t *testing.T, policy biz.RetryPolicy) *biz.SystemService {
	t.Helper()
	// Seed only the in-memory settings cache: no database, listener or upstream.
	cache := xcache.NewMemoryWithOptions[ent.System](0, 0)
	policy.TraceStickyMode = biz.TraceStickyPreferPreviousChannel
	encoded, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, cache.Set(t.Context(), "system:"+biz.SystemKeyRetryPolicy, ent.System{Value: string(encoded)}))
	return &biz.SystemService{Cache: cache}
}

func holdHTTPMiddleware(system *biz.SystemService) gin.HandlerFunc {
	return middleware.WithRequestHold(func(ctx context.Context, path string) (context.Context, func()) {
		return orchestrator.BeginRequestLifecycle(ctx, path, system)
	}, orchestrator.HasRequestHold)
}

func holdHTTPTimeout() gin.HandlerFunc {
	return middleware.WithConditionalTimeout(10*time.Millisecond, func(ctx context.Context, _ string) bool {
		return orchestrator.HasRequestHold(ctx)
	})
}

func holdHTTPAuthentication(c *gin.Context) {
	ctx := contexts.WithAPIKey(c.Request.Context(), &ent.APIKey{ID: 1})
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

type closeInterruptedBody struct {
	closed chan struct{}
	once   sync.Once
}

func (b *closeInterruptedBody) Read([]byte) (int, error) {
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *closeInterruptedBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// Like net/http's HTTP/1 body, Close must acquire the active Read's lock.
// Closing the body without first interrupting the read deadlocks this fixture.
type deadlineInterruptedBody struct {
	mu          sync.Mutex
	interrupted chan struct{}
	closed      bool
}

func (b *deadlineInterruptedBody) Read([]byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	<-b.interrupted
	return 0, os.ErrDeadlineExceeded
}

func (b *deadlineInterruptedBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return nil
}

type holdDeadlineRecorder struct {
	*httptest.ResponseRecorder
	body      *deadlineInterruptedBody
	once      sync.Once
	deadlines []time.Time
}

func (w *holdDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	if !deadline.IsZero() {
		w.once.Do(func() { close(w.body.interrupted) })
	}
	return nil
}

func TestWithRequestHoldInterruptsBlockedIngressBody(t *testing.T) {
	for _, transport := range []string{"close_only", "http1_read_deadline"} {
		for _, cancellation := range []string{"hold_limit", "caller_cancel"} {
			t.Run(transport+"/"+cancellation, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true, HoldMaxWaitSeconds: 1})
					parent, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)
					var wantCause error = context.DeadlineExceeded
					wantElapsed := time.Second
					if cancellation == "caller_cancel" {
						wantCause = errors.New("caller disconnected")
						wantElapsed = 250 * time.Millisecond
						timer := time.AfterFunc(wantElapsed, func() { cancel(wantCause) })
						defer timer.Stop()
					}

					var body io.ReadCloser = &closeInterruptedBody{closed: make(chan struct{})}
					recorder := httptest.NewRecorder()
					var writer http.ResponseWriter = recorder
					var deadlineWriter *holdDeadlineRecorder
					if transport == "http1_read_deadline" {
						lockedBody := &deadlineInterruptedBody{interrupted: make(chan struct{})}
						deadlineWriter = &holdDeadlineRecorder{ResponseRecorder: recorder, body: lockedBody}
						body, writer = lockedBody, deadlineWriter
					}
					request := httptest.NewRequest(http.MethodPost, "/v1/messages", body).WithContext(parent)
					var readErr error
					var held context.Context
					handlerCalled := false
					router := gin.New()
					router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system))
					// OMP/trace body readers execute here, before the ordinary timeout.
					router.Use(func(c *gin.Context) {
						held = c.Request.Context()
						_, readErr = io.ReadAll(c.Request.Body)
						c.Abort()
					})
					router.Use(holdHTTPTimeout())
					router.POST("/v1/messages", func(c *gin.Context) { handlerCalled = true })

					start := time.Now()
					router.ServeHTTP(writer, request)
					require.Equal(t, wantElapsed, time.Since(start))
					require.True(t, orchestrator.HasRequestHold(held))
					require.ErrorIs(t, context.Cause(held), wantCause)
					require.Error(t, readErr)
					require.False(t, handlerCalled)
					require.Empty(t, recorder.Body.String(), "the lifetime middleware must not fabricate an error or heartbeat")
					if deadlineWriter != nil {
						require.True(t, deadlineWriter.body.closed)
						require.Equal(t, []time.Time{start.Add(wantElapsed), {}}, deadlineWriter.deadlines,
							"expire the read before Close, then clear it before the connection can be reused")
					}
				})
			})
		}
	}
}

func TestTraceBodyReadAtHoldDeadlineIsTransportOnly(t *testing.T) {
	for _, config := range []tracing.Config{{ClaudeCodeTraceEnabled: true}, {ExtraTraceBodyFields: []string{"correlation"}}} {
		synctest.Test(t, func(t *testing.T) {
			system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true, HoldMaxWaitSeconds: 1})
			router := gin.New()
			router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system), middleware.WithTrace(config, nil))
			router.POST("/v1/messages", func(*gin.Context) { t.Fatal("timed-out upload reached generation") })
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/messages", &closeInterruptedBody{closed: make(chan struct{})}))
			require.Equal(t, http.StatusGatewayTimeout, w.Code)
			require.Equal(t, "0", w.Header().Get("Content-Length"))
			require.Equal(t, "false", w.Header().Get("X-Should-Retry"))
			require.Empty(t, w.Body.Bytes())
		})
	}
}

func TestWithRequestHoldKeepsOrdinaryTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name          string
		path          string
		policy        biz.RetryPolicy
		authenticated bool
		source        entrequest.Source
	}{
		{name: "A_alone", path: "/v1/messages", policy: biz.RetryPolicy{OMPErrorInterception: true}, authenticated: true},
		{name: "disabled", path: "/v1/messages", authenticated: true},
		{name: "other_endpoint", path: "/v1/embeddings", policy: biz.RetryPolicy{HoldOnTotalFailure: true}, authenticated: true},
		{name: "unauthenticated", path: "/v1/messages", policy: biz.RetryPolicy{HoldOnTotalFailure: true}},
		{name: "probe_source", path: "/v1/messages", policy: biz.RetryPolicy{HoldOnTotalFailure: true}, authenticated: true, source: entrequest.SourceTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				system := holdHTTPSystem(t, tc.policy)
				parent := t.Context()
				if tc.authenticated {
					parent = contexts.WithAPIKey(parent, &ent.APIKey{ID: 1})
				}
				if tc.source != "" {
					parent = contexts.WithSource(parent, tc.source)
				}
				body := &closeInterruptedBody{closed: make(chan struct{})}
				request := httptest.NewRequest(http.MethodPost, tc.path, body).WithContext(parent)
				var beforeTimeout, handlerContext context.Context
				router := gin.New()
				router.Use(holdHTTPMiddleware(system))
				router.Use(func(c *gin.Context) { beforeTimeout = c.Request.Context(); c.Next() })
				router.Use(holdHTTPTimeout())
				router.POST(tc.path, func(c *gin.Context) {
					handlerContext = c.Request.Context()
					<-handlerContext.Done()
				})

				start := time.Now()
				router.ServeHTTP(httptest.NewRecorder(), request)
				require.Same(t, parent, beforeTimeout, "non-B must not allocate a replacement context")
				require.False(t, orchestrator.HasRequestHold(handlerContext))
				require.ErrorIs(t, handlerContext.Err(), context.DeadlineExceeded)
				require.Equal(t, 10*time.Millisecond, time.Since(start))
				require.NoError(t, parent.Err())
				select {
				case <-body.closed:
					t.Fatal("non-B body ownership changed")
				default:
				}
			})
		})
	}
}

func TestWithRequestHoldBypassesOrdinaryTimeoutAndCleansUp(t *testing.T) {
	for _, seconds := range []int{0, 1} {
		t.Run((time.Duration(seconds) * time.Second).String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true, HoldMaxWaitSeconds: seconds})
				body := &closeInterruptedBody{closed: make(chan struct{})}
				request := httptest.NewRequest(http.MethodPost, "/v1/responses", body)
				var held context.Context
				router := gin.New()
				router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system), holdHTTPTimeout())
				router.POST("/v1/responses", func(c *gin.Context) {
					held = c.Request.Context()
					c.String(http.StatusOK, "first")
					time.Sleep(100 * time.Millisecond)
					require.NoError(t, held.Err(), "ordinary total timeout must not cut off B's response")
					c.String(http.StatusOK, "last")
				})

				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				require.Equal(t, "firstlast", recorder.Body.String())
				require.ErrorIs(t, held.Err(), context.Canceled, "the context must be cleaned up only after the whole response")
				time.Sleep(2 * time.Second)
				synctest.Wait()
				select {
				case <-body.closed:
					t.Fatal("normal cleanup or an abandoned timer interrupted the completed request's body")
				default:
				}
			})
		})
	}
}

func TestWithRequestHoldUnlimitedStillObservesCallerCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true})
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		timer := time.AfterFunc(2*time.Second, cancel)
		defer timer.Stop()
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(parent)
		var held context.Context
		router := gin.New()
		router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system), holdHTTPTimeout())
		router.POST("/v1/responses", func(c *gin.Context) {
			held = c.Request.Context()
			c.String(http.StatusOK, "first")
			time.Sleep(time.Second)
			require.NoError(t, held.Err())
			c.String(http.StatusOK, "second")
			<-held.Done()
		})

		start := time.Now()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		require.Equal(t, 2*time.Second, time.Since(start))
		require.ErrorIs(t, held.Err(), context.Canceled)
		require.Equal(t, "firstsecond", recorder.Body.String())
	})
}

func TestWithRequestHoldUnwindsAbortAndPanic(t *testing.T) {
	for _, panics := range []bool{false, true} {
		t.Run(map[bool]string{false: "abort", true: "panic"}[panics], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true, HoldMaxWaitSeconds: 1})
				body := &closeInterruptedBody{closed: make(chan struct{})}
				var held context.Context
				router := gin.New()
				router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system))
				router.POST("/v1/messages", func(c *gin.Context) {
					held = c.Request.Context()
					if panics {
						panic("handler failed")
					}
					c.AbortWithStatus(http.StatusBadRequest)
				})
				serve := func() {
					router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", body))
				}
				if panics {
					require.PanicsWithValue(t, "handler failed", serve)
				} else {
					serve()
				}
				require.ErrorIs(t, held.Err(), context.Canceled)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				select {
				case <-body.closed:
					t.Fatal("request teardown left the ingress cancellation callback registered")
				default:
				}
			})
		})
	}
}

func TestWithConditionalTimeoutProbeInterface(t *testing.T) {
	for _, bypass := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "bypass"}[bypass], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				timer := time.AfterFunc(time.Second, cancel)
				defer timer.Stop()
				router := gin.New()
				router.Use(middleware.WithConditionalTimeout(10*time.Millisecond, func(ctx context.Context, path string) bool {
					require.Same(t, parent, ctx)
					require.Equal(t, "/probe", path)
					return bypass
				}))
				var terminal error
				router.POST("/probe", func(c *gin.Context) {
					<-c.Request.Context().Done()
					terminal = c.Request.Context().Err()
				})
				start := time.Now()
				router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/probe", strings.NewReader("{}")).WithContext(parent))
				if bypass {
					require.Equal(t, time.Second, time.Since(start))
					require.ErrorIs(t, terminal, context.Canceled)
				} else {
					require.Equal(t, 10*time.Millisecond, time.Since(start))
					require.ErrorIs(t, terminal, context.DeadlineExceeded)
				}
			})
		})
	}
}

func TestWithRequestHoldSuccessfulHandoffKeepsLongStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		body := &closeInterruptedBody{closed: make(chan struct{})}
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", body).WithContext(parent)
		var timer *time.Timer
		var held context.Context
		cleaned := false
		router := gin.New()
		// Supply a detachable synthetic window so this test isolates HTTP ownership
		// from the orchestrator's separately tested success/handoff decision.
		router.Use(middleware.WithRequestHold(func(ctx context.Context, _ string) (context.Context, func()) {
			ctx, release := context.WithCancelCause(ctx)
			timer = time.AfterFunc(time.Second, func() { release(context.DeadlineExceeded) })
			return ctx, func() {
				cleaned = true
				timer.Stop()
				release(nil)
			}
		}, func(context.Context) bool { return true }))
		router.POST("/v1/responses", func(c *gin.Context) {
			held = c.Request.Context()
			time.Sleep(100 * time.Millisecond)
			require.True(t, timer.Stop(), "successful pre-output handoff disarms only the B timer")
			c.String(http.StatusOK, "first")
			c.Writer.Flush()
			time.Sleep(2 * time.Second)
			require.NoError(t, held.Err(), "the pre-output window must not become a successful stream deadline")
			require.False(t, cleaned, "HTTP still owns the context while reading the stream")
			c.String(http.StatusOK, "last")
			cancel()
			<-held.Done()
			require.ErrorIs(t, context.Cause(held), context.Canceled, "handoff must preserve caller cancellation")
		})

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		require.True(t, cleaned)
		require.Equal(t, "firstlast", recorder.Body.String())
		require.True(t, recorder.Flushed)
	})
}

func TestWithRequestHoldCancelsOriginalBodyAfterReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true})
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		original := &closeInterruptedBody{closed: make(chan struct{})}
		replacement := &closeInterruptedBody{closed: make(chan struct{})}
		router := gin.New()
		router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.Request.Body = replacement
			cancel()
			<-original.closed
		})

		request := httptest.NewRequest(http.MethodPost, "/v1/messages", original).WithContext(parent)
		router.ServeHTTP(httptest.NewRecorder(), request)
		select {
		case <-replacement.closed:
			t.Fatal("cancellation closed a replacement body rather than the original transport body")
		default:
		}
	})
}

func TestWithRequestHoldWaitsForBodyInterruptionBeforeReturning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true})
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		body := &delayedCloseBody{closing: make(chan struct{})}
		router := gin.New()
		router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system))
		router.POST("/v1/messages", func(c *gin.Context) {
			cancel()
			<-body.closing
		})

		start := time.Now()
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", body).WithContext(parent)
		router.ServeHTTP(httptest.NewRecorder(), request)
		require.True(t, body.closed, "the callback must finish before Gin or net/http can reuse the writer")
		require.Equal(t, 100*time.Millisecond, time.Since(start))
	})
}

type delayedCloseBody struct {
	closing chan struct{}
	closed  bool
}

func (b *delayedCloseBody) Read([]byte) (int, error) { return 0, io.EOF }

func (b *delayedCloseBody) Close() error {
	close(b.closing)
	time.Sleep(100 * time.Millisecond)
	b.closed = true
	return nil
}

// With B disabled, a slow authenticated POST is still live before Process
// sees its body. It does not occupy a channel or acquire a hold deadline.
func TestRequestActivityBeforeBodyReadWithoutB(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const project = 80103
		ctx := contexts.WithProjectID(contexts.WithAPIKey(t.Context(), &ent.APIKey{ID: 42}), project)
		body := &closeInterruptedBody{closed: make(chan struct{})}
		router := gin.New()
		router.Use(holdHTTPMiddleware(holdHTTPSystem(t, biz.RetryPolicy{})))
		router.POST("/v1/messages", func(c *gin.Context) {
			require.False(t, orchestrator.HasRequestHold(c.Request.Context()))
			_, _ = io.ReadAll(c.Request.Body)
			c.Status(http.StatusBadRequest)
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", body).WithContext(ctx))
		}()
		synctest.Wait()
		before := orchestrator.RequestActivity(project)
		require.Equal(t, 1, before.Total)
		require.Equal(t, 1, before.Other)
		require.Zero(t, before.Admitted)
		require.Zero(t, before.Recovering)
		_ = body.Close()
		<-done
		after := orchestrator.RequestActivity(project)
		require.Zero(t, after.Total)
		require.Equal(t, before.FinishedLastMinute+1, after.FinishedLastMinute)
	})
}

// A real HTTP server configured with WriteTimeout shorter than the hold window
// must still deliver the final 504 + X-Should-Retry: false instead of dropping
// the TCP connection when the hold expires.
func TestWithRequestHoldClearsServerWriteTimeoutForFinal504(t *testing.T) {
	system := holdHTTPSystem(t, biz.RetryPolicy{HoldOnTotalFailure: true, HoldMaxWaitSeconds: 1})
	router := gin.New()
	router.Use(holdHTTPAuthentication, holdHTTPMiddleware(system), holdHTTPTimeout())
	router.POST("/v1/messages", func(c *gin.Context) {
		<-c.Request.Context().Done()
		middleware.AbortTransportFailure(c, http.StatusGatewayTimeout)
	})
	srv := httptest.NewUnstartedServer(router)
	srv.Config.WriteTimeout = 150 * time.Millisecond
	srv.Start()
	defer srv.Close()

	client := srv.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"any"}`))
	require.NoError(t, err, "server WriteTimeout must not drop TCP before 504 is written")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
	require.Equal(t, "false", resp.Header.Get("X-Should-Retry"))
	require.Equal(t, int64(0), resp.ContentLength)
	require.Empty(t, body)
}
