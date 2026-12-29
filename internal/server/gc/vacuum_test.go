package gc

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	_ "github.com/jackc/pgx/v5/stdlib"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/datastorage"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/trace"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestWorker_runVacuum_Disabled(t *testing.T) {
	t.Parallel()

	w := &Worker{Config: Config{VacuumEnabled: false}}
	require.NoError(t, w.runVacuum(context.Background()))
}

func TestWorker_runVacuum_SQLite(t *testing.T) {
	t.Parallel()

	// Distinct DSN per subtest so the in-memory DBs don't collide.
	for _, full := range []bool{false, true} {
		name := "vacuum"
		if full {
			name = "vacuum_full_ignored_on_sqlite"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dsn := "file:vac_" + name + "?mode=memory&_fk=1"
			client := enttest.NewEntClient(t, "sqlite3", dsn)
			t.Cleanup(func() { _ = client.Close() })

			w := &Worker{Ent: client, Config: Config{VacuumEnabled: true, VacuumFull: full}}
			require.NoError(t, w.runVacuum(context.Background()))
		})
	}
}

// TestWorker_runVacuum_Postgres exercises the real pgx code path that previously
// failed with "mismatched param and argument count". Gated on AXONHUB_TEST_PG_DSN
// because the project has no in-process Postgres harness.
func TestWorker_runVacuum_Postgres(t *testing.T) {
	dsn := os.Getenv("AXONHUB_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("AXONHUB_TEST_PG_DSN not set; skipping real-Postgres VACUUM check")
	}

	for _, full := range []bool{false, true} {
		name := "vacuum"
		if full {
			name = "vacuum_full"
		}
		t.Run(name, func(t *testing.T) {
			client := newPostgresEntClient(t, dsn)
			t.Cleanup(func() { _ = client.Close() })

			w := &Worker{Ent: client, Config: Config{VacuumEnabled: true, VacuumFull: full}}
			require.NoError(t, w.runVacuum(context.Background()))
		})
	}
}

type wrappedTestDriver struct {
	dialect.Driver
}

func (d *wrappedTestDriver) Unwrap() dialect.Driver { return d.Driver }

func TestUnwrapSQLDriver(t *testing.T) {
	t.Parallel()

	sqlDB, err := sql.Open("sqlite3", "file:unwrap_test?mode=memory")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	base := entsql.OpenDB(dialect.SQLite, sqlDB)
	wrapped := dialect.Debug(&wrappedTestDriver{Driver: base})

	require.Same(t, base, unwrapSQLDriver(wrapped))
	require.Nil(t, unwrapSQLDriver(nil))
}

func TestWorker_ReclaimSQLiteIncrementalAndKeepMonthlyMetadata(t *testing.T) {
	t.Parallel()

	dbFile := filepath.Join(t.TempDir(), "gc-incremental.db")
	dsn := "file:" + filepath.ToSlash(dbFile) + "?cache=shared&_fk=1&_pragma=journal_mode(WAL)"
	sqlDB, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	_, err = sqlDB.Exec("PRAGMA auto_vacuum = INCREMENTAL; VACUUM;")
	require.NoError(t, err)

	baseDrv := entsql.OpenDB(dialect.SQLite, sqlDB)
	client := ent.NewClient(ent.Driver(&wrappedTestDriver{Driver: baseDrv}))
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Schema.Create(context.Background()))

	cacheCfg := xcache.Config{Mode: xcache.ModeMemory}
	systemService := biz.NewSystemService(biz.SystemServiceParams{CacheConfig: cacheCfg})
	dataStorageService := biz.NewDataStorageService(biz.DataStorageServiceParams{
		SystemService: systemService,
		CacheConfig:   cacheCfg,
		Client:        client,
	})

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))

	_, err = client.DataStorage.Create().
		SetName("primary").
		SetDescription("primary db").
		SetPrimary(true).
		SetType(datastorage.TypeDatabase).
		SetSettings(&objects.DataStorageSettings{}).
		SetStatus(datastorage.StatusActive).
		Save(ctx)
	require.NoError(t, err)

	proj, err := client.Project.Create().
		SetName("storage-test").
		SetStatus(project.StatusActive).
		Save(ctx)
	require.NoError(t, err)

	retainedTrace, err := client.Trace.Create().
		SetProjectID(proj.ID).
		SetTraceID("tr-retained").
		SetStatus(trace.StatusRetained).
		Save(ctx)
	require.NoError(t, err)

	bigBody := objects.JSONRawMessage(`{"payload":"` + strings.Repeat("A", 120*1024) + `"}`)
	bigChunks := []objects.JSONRawMessage{objects.JSONRawMessage(`{"delta":"` + strings.Repeat("B", 16*1024) + `"}`)}
	oldAt := time.Now().AddDate(0, 0, -10)
	recentAt := time.Now().Add(-24 * time.Hour)

	var oldReqIDs []int
	var oldExecIDs []int
	for range 12 {
		req, err := client.Request.Create().
			SetProjectID(proj.ID).
			SetCreatedAt(oldAt).
			SetModelID("gpt-6.3-astra").
			SetFormat("openai/responses").
			SetSource(request.SourceAPI).
			SetStatus(request.StatusCompleted).
			SetStream(true).
			SetClientIP("127.0.0.1").
			SetRequestBody(bigBody).
			SetResponseBody(bigBody).
			SetResponseChunks(bigChunks).
			Save(ctx)
		require.NoError(t, err)
		oldReqIDs = append(oldReqIDs, req.ID)

		exec, err := client.RequestExecution.Create().
			SetProjectID(proj.ID).
			SetRequestID(req.ID).
			SetCreatedAt(oldAt).
			SetModelID("gpt-6.3-astra").
			SetFormat("openai/responses").
			SetStatus(requestexecution.StatusCompleted).
			SetStream(true).
			SetRequestBody(bigBody).
			SetResponseBody(bigBody).
			SetResponseChunks(bigChunks).
			Save(ctx)
		require.NoError(t, err)
		oldExecIDs = append(oldExecIDs, exec.ID)
	}

	recentReq, err := client.Request.Create().
		SetProjectID(proj.ID).
		SetCreatedAt(recentAt).
		SetModelID("gpt-6.3-astra").
		SetFormat("openai/responses").
		SetSource(request.SourceAPI).
		SetStatus(request.StatusCompleted).
		SetStream(true).
		SetClientIP("127.0.0.1").
		SetRequestBody(bigBody).
		Save(ctx)
	require.NoError(t, err)

	retainedReq, err := client.Request.Create().
		SetProjectID(proj.ID).
		SetTraceID(retainedTrace.ID).
		SetCreatedAt(oldAt).
		SetModelID("gpt-6.3-astra").
		SetFormat("openai/responses").
		SetSource(request.SourceAPI).
		SetStatus(request.StatusCompleted).
		SetStream(true).
		SetClientIP("127.0.0.1").
		SetRequestBody(bigBody).
		Save(ctx)
	require.NoError(t, err)

	retainedExec, err := client.RequestExecution.Create().
		SetProjectID(proj.ID).
		SetRequestID(retainedReq.ID).
		SetCreatedAt(oldAt).
		SetModelID("gpt-6.3-astra").
		SetFormat("openai/responses").
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetRequestBody(bigBody).
		SetResponseBody(bigBody).
		SetResponseChunks(bigChunks).
		Save(ctx)
	require.NoError(t, err)

	_, err = sqlDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	sizeBefore, err := os.Stat(dbFile)
	require.NoError(t, err)

	// VacuumEnabled=false verifies incremental_vacuum still reclaims space automatically.
	w := &Worker{
		SystemService:      systemService,
		DataStorageService: dataStorageService,
		Ent:                client,
		Config:             Config{CRON: "0 2 * * *", VacuumEnabled: false},
	}

	require.NoError(t, w.RunCleanupNow(ctx, TriggerGcCleanupInput{
		RequestBodiesCleanupDays:  3,
		ResponseBodiesCleanupDays: 3,
		ResponseChunksCleanupDays: 3,
		RequestsCleanupDays:       35,
		UsageLogsCleanupDays:      35,
	}))

	// Monthly metadata rows survive while old non-retained payloads are stripped.
	totalReqs, err := client.Request.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 14, totalReqs)

	for _, id := range oldReqIDs {
		got := client.Request.GetX(ctx, id)
		require.JSONEq(t, `{}`, string(got.RequestBody))
		require.JSONEq(t, `{}`, string(got.ResponseBody))
		require.Empty(t, got.ResponseChunks)
	}
	for _, id := range oldExecIDs {
		got := client.RequestExecution.GetX(ctx, id)
		require.JSONEq(t, `{}`, string(got.RequestBody))
		require.JSONEq(t, `{}`, string(got.ResponseBody))
		require.Empty(t, got.ResponseChunks)
	}

	// Recent (<3d) and retained trace payloads stay intact.
	require.Equal(t, string(bigBody), string(client.Request.GetX(ctx, recentReq.ID).RequestBody))
	require.Equal(t, string(bigBody), string(client.Request.GetX(ctx, retainedReq.ID).RequestBody))
	gotRetExec := client.RequestExecution.GetX(ctx, retainedExec.ID)
	require.Equal(t, string(bigBody), string(gotRetExec.RequestBody))
	require.Equal(t, string(bigBody), string(gotRetExec.ResponseBody))
	require.Len(t, gotRetExec.ResponseChunks, 1)

	var freePages int
	require.NoError(t, sqlDB.QueryRow("PRAGMA freelist_count").Scan(&freePages))
	require.Zero(t, freePages, "incremental_vacuum should return freed pages to OS")

	sizeAfter, err := os.Stat(dbFile)
	require.NoError(t, err)
	require.Less(t, sizeAfter.Size(), sizeBefore.Size()/2, "physical SQLite file should shrink after stripping old bodies")

	// Directly verify runSQLiteIncrementalVacuum drains up to sqliteIncrementalVacuumPages
	// in a single step rather than one page per statement.
	_, err = sqlDB.Exec("CREATE TABLE vac_probe (payload BLOB)")
	require.NoError(t, err)
	blob := strings.Repeat("Z", 32*1024)
	for range 40 {
		_, err = sqlDB.Exec("INSERT INTO vac_probe(payload) VALUES (?)", blob)
		require.NoError(t, err)
	}
	_, err = sqlDB.Exec("DELETE FROM vac_probe")
	require.NoError(t, err)

	var probeFree int
	require.NoError(t, sqlDB.QueryRow("PRAGMA freelist_count").Scan(&probeFree))
	require.Greater(t, probeFree, 200)
	require.Less(t, probeFree, sqliteIncrementalVacuumPages)

	steps, reclaimed, err := w.runSQLiteIncrementalVacuum(ctx, baseDrv)
	require.NoError(t, err)
	require.Equal(t, 1, steps, "PRAGMA incremental_vacuum(4096) should reclaim a whole batch in one query step")
	require.Equal(t, probeFree, reclaimed)

	require.NoError(t, sqlDB.QueryRow("PRAGMA freelist_count").Scan(&freePages))
	require.Zero(t, freePages)

	// Concurrency guard: holding runMu skips an overlapping cleanup call immediately.
	w.runMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.runCleanup(ctx, true, map[string]int{biz.CleanupResourceRequestBodies: 1})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		w.runMu.Unlock()
		t.Fatal("concurrent runCleanup should skip instead of blocking")
	}
	w.runMu.Unlock()
	require.Equal(t, string(bigBody), string(client.Request.GetX(ctx, recentReq.ID).RequestBody))
}

func TestWorker_UTCCutoffMatchesSQLiteStoredTimestamps(t *testing.T) {
	t.Parallel()

	worker, ctx, client, proj := setupBodyCleanupWorker(t)
	cst := time.FixedZone("UTC+8", 8*3600)
	// 2026-12-16 19:00:00+08:00 == 2026-12-16 11:00:00 UTC.
	// A non-UTC cutoff would shift SQLite string comparisons 8 hours forward.
	worker.nowFunc = func() time.Time {
		return time.Date(2026, 12, 16, 19, 0, 0, 0, cst)
	}

	bodyBoundary := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	metaBoundary := time.Date(2026, 11, 11, 11, 0, 0, 0, time.UTC)

	body := objects.JSONRawMessage(`{"prompt":"boundary-check"}`)
	resp := objects.JSONRawMessage(`{"reply":"boundary-check"}`)

	seed := func(createdAt time.Time) (*ent.Request, *ent.RequestExecution, *ent.UsageLog) {
		req := client.Request.Create().
			SetProjectID(proj.ID).
			SetCreatedAt(createdAt).
			SetModelID("gpt-6.3-astra").
			SetFormat("openai/responses").
			SetSource(request.SourceAPI).
			SetStatus(request.StatusCompleted).
			SetStream(false).
			SetClientIP("127.0.0.1").
			SetRequestBody(body).
			SetResponseBody(resp).
			SaveX(ctx)
		exec := client.RequestExecution.Create().
			SetProjectID(proj.ID).
			SetRequestID(req.ID).
			SetCreatedAt(createdAt).
			SetModelID("gpt-6.3-astra").
			SetFormat("openai/responses").
			SetStatus(requestexecution.StatusCompleted).
			SetStream(false).
			SetRequestBody(body).
			SetResponseBody(resp).
			SaveX(ctx)
		ul := client.UsageLog.Create().
			SetProjectID(proj.ID).
			SetRequestID(req.ID).
			SetChannelID(1).
			SetModelID("gpt-6.3-astra").
			SetCreatedAt(createdAt).
			SetPromptTokens(10).
			SetCompletionTokens(5).
			SetTotalTokens(15).
			SetTotalCost(0.25).
			SaveX(ctx)
		return req, exec, ul
	}

	expiredMetaReq, _, expiredMetaUsage := seed(metaBoundary.Add(-time.Second))
	boundaryMetaReq, _, boundaryMetaUsage := seed(metaBoundary)
	insideMetaReq, _, insideMetaUsage := seed(metaBoundary.Add(4 * time.Hour))
	expiredBodyReq, expiredBodyExec, _ := seed(bodyBoundary.Add(-time.Second))
	boundaryBodyReq, boundaryBodyExec, _ := seed(bodyBoundary)
	insideBodyReq, insideBodyExec, _ := seed(bodyBoundary.Add(4 * time.Hour))

	input := TriggerGcCleanupInput{
		RequestsCleanupDays:       35,
		UsageLogsCleanupDays:      35,
		RequestBodiesCleanupDays:  3,
		ResponseBodiesCleanupDays: 3,
		ResponseChunksCleanupDays: 3,
	}

	preview, err := worker.PreviewCleanup(ctx, input)
	require.NoError(t, err)
	byType := make(map[string]GcCleanupPreviewItem, len(preview))
	for _, item := range preview {
		require.Equal(t, time.UTC, item.CutoffTime.Location(), "preview cutoff for %s must be UTC", item.ResourceType)
		byType[item.ResourceType] = item
	}
	require.Equal(t, 1, byType[biz.CleanupResourceRequests].EstimatedCount)
	require.Equal(t, 1, byType[biz.CleanupResourceUsageLogs].EstimatedCount)
	// The three oldest pairs and the pair one second beyond the body window.
	for _, resource := range []string{biz.CleanupResourceRequestBodies, biz.CleanupResourceResponseBodies, biz.CleanupResourceResponseChunks} {
		require.Equal(t, bodyBoundary, byType[resource].CutoffTime)
		require.Equal(t, 8, byType[resource].EstimatedCount)
	}

	// Direct non-UTC argument to previewBodyCleanup must also normalize to UTC.
	directItem, err := worker.previewBodyCleanup(ctx, biz.CleanupResourceRequestBodies, 3, time.Date(2026, 12, 16, 19, 0, 0, 0, cst))
	require.NoError(t, err)
	require.Equal(t, time.UTC, directItem.CutoffTime.Location())
	require.Equal(t, 8, directItem.EstimatedCount)

	require.NoError(t, worker.RunCleanupNow(ctx, input))

	// 35-day metadata boundary: only >35d UTC row deleted; 34d20h row kept.
	exists, err := client.Request.Query().Where(request.IDEQ(expiredMetaReq.ID)).Exist(ctx)
	require.NoError(t, err)
	require.False(t, exists)
	exists, err = client.UsageLog.Query().Where(usagelog.IDEQ(expiredMetaUsage.ID)).Exist(ctx)
	require.NoError(t, err)
	require.False(t, exists)

	exists, err = client.Request.Query().Where(request.IDEQ(insideMetaReq.ID)).Exist(ctx)
	require.NoError(t, err)
	require.True(t, exists)
	exists, err = client.UsageLog.Query().Where(usagelog.IDEQ(insideMetaUsage.ID)).Exist(ctx)
	require.NoError(t, err)
	require.True(t, exists)

	// Exactly 35 days retains the bill and metadata, but not its old body.
	require.JSONEq(t, `{}`, string(client.Request.GetX(ctx, boundaryMetaReq.ID).RequestBody))
	require.Equal(t, boundaryMetaReq.ID, client.UsageLog.GetX(ctx, boundaryMetaUsage.ID).RequestID)
	billed := client.UsageLog.Query().Where(usagelog.TotalTokensEQ(15), usagelog.TotalCostEQ(0.25)).CountX(ctx)
	require.Equal(t, 5, billed)

	// Exactly 72 hours must not be stripped either.
	require.JSONEq(t, string(body), string(client.Request.GetX(ctx, boundaryBodyReq.ID).RequestBody))
	require.JSONEq(t, string(resp), string(client.RequestExecution.GetX(ctx, boundaryBodyExec.ID).ResponseBody))

	// 3-day body boundary: 72h00m01s row stripped; 68h row kept intact.
	require.JSONEq(t, `{}`, string(client.Request.GetX(ctx, expiredBodyReq.ID).RequestBody))
	require.JSONEq(t, `{}`, string(client.RequestExecution.GetX(ctx, expiredBodyExec.ID).RequestBody))
	require.JSONEq(t, string(body), string(client.Request.GetX(ctx, insideBodyReq.ID).RequestBody))
	require.JSONEq(t, string(resp), string(client.Request.GetX(ctx, insideBodyReq.ID).ResponseBody))
	require.JSONEq(t, string(body), string(client.RequestExecution.GetX(ctx, insideBodyExec.ID).RequestBody))
	require.JSONEq(t, string(resp), string(client.RequestExecution.GetX(ctx, insideBodyExec.ID).ResponseBody))
}

func newPostgresEntClient(t *testing.T, dsn string) *ent.Client {
	t.Helper()

	sqlDB, err := sql.Open("pgx", dsn)
	require.NoError(t, err)

	require.NoError(t, sqlDB.PingContext(context.Background()))

	return ent.NewClient(ent.Driver(entsql.OpenDB("postgres", sqlDB)))
}
