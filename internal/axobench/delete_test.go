package axobench

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBenchDeleteFinishedArchive(t *testing.T) {
	s := New(t.TempDir())
	defer s.Close()
	for _, project := range []int{1, 2} {
		require.NoError(t, os.MkdirAll(s.dir(project), 0700))
	}
	seed := func(project int, run Run, events []Event) string {
		base := filepath.Join(s.dir(project), run.ID)
		require.NoError(t, save(base+".json", run))
		require.NoError(t, save(base+".events", events))
		if run.Artifact {
			require.NoError(t, os.WriteFile(base+".html", []byte("<html>saved</html>"), 0600))
		}
		return base
	}
	failed := Run{ID: uuid.NewString(), CLI: "codex", Requests: 2, Status: "failed", Artifact: true}
	base := seed(1, failed, nil)
	seed(2, failed, nil)
	require.ErrorIs(t, s.DeleteRun(1, "../2/"+failed.ID), ErrMissing)
	require.ErrorIs(t, s.DeleteRun(3, failed.ID), ErrMissing)
	require.NoError(t, s.DeleteRun(1, failed.ID))
	for _, suffix := range []string{".json", ".events", ".html"} {
		require.NoFileExists(t, base+suffix)
	}
	require.ErrorIs(t, s.DeleteRun(1, failed.ID), ErrMissing)
	_, err := s.Get(1, failed.ID, 0)
	require.ErrorIs(t, err, ErrMissing)
	other, err := s.Artifact(2, failed.ID)
	require.NoError(t, err)
	require.Equal(t, "<html>saved</html>", other)

	failed.Artifact = false
	failed.ID = uuid.NewString()
	legacy := seed(1, failed, []Event{{1, "tool", `write_index_html {"html":"<html>first</html>"}`}, {2, "result", "Saved index.html"}})
	detail, err := s.Get(1, failed.ID, 0)
	require.NoError(t, err)
	require.True(t, detail.Run.Artifact)
	require.NoError(t, s.DeleteRun(1, failed.ID))
	require.NoFileExists(t, legacy+".events")
	_, err = s.Artifact(1, failed.ID)
	require.ErrorIs(t, err, ErrMissing)

	failed.ID = uuid.NewString()
	plain := seed(1, failed, nil)
	require.NoError(t, os.Remove(plain+".events"))
	require.NoError(t, s.DeleteRun(1, failed.ID))

	completed := Run{ID: uuid.NewString(), Status: "completed", Artifact: true}
	stopped := Run{ID: uuid.NewString(), Status: "stopped"}
	work := seed(1, completed, nil)
	seed(1, stopped, nil)
	require.NoError(t, s.DeleteRun(1, completed.ID))
	for _, suffix := range []string{".json", ".events", ".html"} {
		require.NoFileExists(t, work+suffix)
	}
	_, err = s.Artifact(1, completed.ID)
	require.ErrorIs(t, err, ErrMissing)
	runs, err := s.List(1)
	require.NoError(t, err)
	require.Equal(t, []Run{stopped}, runs)
	require.NoError(t, s.DeleteRun(1, stopped.ID))
	runs, err = s.List(1)
	require.NoError(t, err)
	require.Empty(t, runs)

	for _, status := range []string{"running", "unknown"} {
		protected := Run{ID: uuid.NewString(), Status: status, Artifact: true}
		name := seed(1, protected, nil)
		require.ErrorIs(t, s.DeleteRun(1, protected.ID), ErrNotFinished)
		require.FileExists(t, name+".json")
		require.FileExists(t, name+".events")
		require.FileExists(t, name+".html")
	}
}

func save(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}
