package axobench

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func fakePNG(tag string) []byte {
	return append(append([]byte(nil), pngSignature...), []byte("FAKE"+tag)...)
}

func TestBenchCoverCacheDedupAndProjectIsolation(t *testing.T) {
	s := New(t.TempDir())
	defer s.Close()
	require.NoError(t, os.MkdirAll(s.dir(1), 0700))

	id := uuid.NewString()
	base := filepath.Join(s.dir(1), id)
	require.NoError(t, save(base+".json", Run{ID: id, Status: "completed", Artifact: true}))
	require.NoError(t, os.WriteFile(base+".html", []byte("<!doctype html><html><body>ok</body></html>"), 0600))

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	s.renderCover = func(ctx context.Context, html string) ([]byte, error) {
		require.Contains(t, html, "<body>ok</body>")
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return fakePNG("1"), nil
	}

	// Two concurrent callers share one singleflight render.
	var wg sync.WaitGroup
	results := make([][]byte, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = s.Cover(t.Context(), 1, id)
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, fakePNG("1"), results[0])
	require.Equal(t, fakePNG("1"), results[1])
	require.Equal(t, int32(1), calls.Load())
	require.FileExists(t, base+".png")

	// Cached cover serves from disk without calling renderCover again.
	cached, err := s.Cover(t.Context(), 1, id)
	require.NoError(t, err)
	require.Equal(t, fakePNG("1"), cached)
	require.Equal(t, int32(1), calls.Load())

	// Wrong project or path traversal is rejected.
	_, err = s.Cover(t.Context(), 2, id)
	require.ErrorIs(t, err, ErrMissing)
	_, err = s.Cover(t.Context(), 2, "../1/"+id)
	require.ErrorIs(t, err, ErrMissing)

	// Deleting the run deletes the cached PNG sidecar too.
	require.NoError(t, s.DeleteRun(1, id))
	require.NoFileExists(t, base+".png")
}

func TestBenchCoverRejectsNonArtifactAndConcurrentDeleteLeavesNoOrphan(t *testing.T) {
	s := New(t.TempDir())
	defer s.Close()
	require.NoError(t, os.MkdirAll(s.dir(1), 0700))

	noWorkID := uuid.NewString()
	require.NoError(t, save(filepath.Join(s.dir(1), noWorkID+".json"), Run{ID: noWorkID, Status: "failed", Artifact: false}))
	_, err := s.Cover(t.Context(), 1, noWorkID)
	require.ErrorIs(t, err, ErrMissing)

	runningID := uuid.NewString()
	require.NoError(t, save(filepath.Join(s.dir(1), runningID+".json"), Run{ID: runningID, Status: "running", Artifact: true}))
	_, err = s.Cover(t.Context(), 1, runningID)
	require.ErrorIs(t, err, ErrMissing)

	// Invalid PNG bytes are never persisted.
	badID := uuid.NewString()
	badBase := filepath.Join(s.dir(1), badID)
	require.NoError(t, save(badBase+".json", Run{ID: badID, Status: "completed", Artifact: true}))
	require.NoError(t, os.WriteFile(badBase+".html", []byte("<html></html>"), 0600))
	s.renderCover = func(context.Context, string) ([]byte, error) { return []byte("not-a-png"), nil }
	_, err = s.Cover(t.Context(), 1, badID)
	require.ErrorIs(t, err, ErrNoCover)
	require.NoFileExists(t, badBase+".png")

	// Concurrent DeleteRun while rendering must leave zero orphan PNGs on disk.
	raceID := uuid.NewString()
	raceBase := filepath.Join(s.dir(1), raceID)
	require.NoError(t, save(raceBase+".json", Run{ID: raceID, Status: "completed", Artifact: true}))
	require.NoError(t, os.WriteFile(raceBase+".html", []byte("<html></html>"), 0600))
	inRender := make(chan struct{})
	finishRender := make(chan struct{})
	s.renderCover = func(context.Context, string) ([]byte, error) {
		close(inRender)
		<-finishRender
		return fakePNG("race"), nil
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := s.Cover(t.Context(), 1, raceID)
		errCh <- err
	}()
	<-inRender
	require.NoError(t, s.DeleteRun(1, raceID))
	close(finishRender)
	require.ErrorIs(t, <-errCh, ErrMissing)
	require.NoFileExists(t, raceBase+".png")
}
