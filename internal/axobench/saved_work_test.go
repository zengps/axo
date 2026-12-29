package axobench

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBenchSavedWorkSurvivesFailedContinuation(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		t.Run(cli, func(t *testing.T) {
			s := New(t.TempDir())
			defer s.Close()
			prefix := ""
			if cli == "claude" {
				prefix = "mcp__bench__"
			}
			const doc = "<!DOCTYPE html>\n<html lang=\"zh\"><body>库存交接单</body></html>\n"
			const failure = "HTTP 409"
			run := Run{ID: uuid.NewString(), CLI: cli, Status: "failed", Error: failure, Requests: 2, Artifact: true}
			require.NoError(t, os.MkdirAll(s.dir(1), 0700))
			base := filepath.Join(s.dir(1), run.ID)
			args, err := json.Marshal(map[string]string{"html": doc})
			require.NoError(t, err)
			events := []Event{
				{1, "tool", prefix + "write_index_html "}, {2, "tool", string(args[:2])}, {3, "tool", string(args[2:])},
				{4, "result", "Saved index.html"}, {5, "tool", "\n" + prefix + "read_index_html {}"}, {6, "result", doc},
			}
			require.NoError(t, save(base+".json", run))
			require.NoError(t, save(base+".events", events))
			require.NoError(t, os.WriteFile(base+".html", []byte(doc), 0600))
			check := func(archive *Service) {
				runs, err := archive.List(1)
				require.NoError(t, err)
				require.Len(t, runs, 1)
				require.True(t, runs[0].Artifact)
				require.Equal(t, "failed", runs[0].Status)
				require.Equal(t, failure, runs[0].Error)
				detail, err := archive.Get(1, run.ID, 1000)
				require.NoError(t, err)
				require.Empty(t, detail.Events)
				require.Equal(t, runs[0], detail.Run)
				html, err := archive.Artifact(1, run.ID)
				require.NoError(t, err)
				require.Equal(t, doc, html)
				_, err = archive.Artifact(2, run.ID)
				require.ErrorIs(t, err, ErrMissing)
			}
			check(s)
			// Pre-fix archive: only the acknowledged write and readback survive.
			legacy, err := s.record(1, run.ID)
			require.NoError(t, err)
			legacy.Artifact = false
			require.NoError(t, save(base+".json", legacy))
			require.NoError(t, os.Remove(base+".html"))
			archive := New(s.root)
			defer archive.Close()
			check(archive)
			original, err := archive.record(1, run.ID)
			require.NoError(t, err)
			require.Equal(t, legacy, original)
			require.NoFileExists(t, base+".html")
		})
	}
}

func TestBenchRecoveryRequiresConfirmedDocument(t *testing.T) {
	write := Event{1, "tool", `write_index_html {"html":"<html>saved</html>"}`}
	ack := Event{2, "result", "Saved index.html"}
	read := Event{3, "tool", `read_index_html {}`}
	for _, test := range []struct {
		name   string
		events []Event
	}{
		{"no receipt", []Event{write}},
		{"model echo", []Event{{1, "text", write.Text}, ack}},
		{"wrong tool", []Event{{1, "tool", "other " + write.Text}, ack}},
		{"failed save", []Event{write, {2, "error", ack.Text}}},
		{"mismatched read", []Event{write, ack, read, {4, "result", "<html>different</html>"}}},
		{"truncated replacement", []Event{write, ack, {3, "tool", `write_index_html {"html":"<html>incomplete"}`}, ack}},
		{"multiple documents", []Event{{1, "tool", `write_index_html {"html":"<html></html><html></html>"}`}, ack}},
		{"over byte limit", []Event{{1, "tool", `write_index_html {"html":"<html>` + strings.Repeat("糖", (4<<20)/3) + `</html>"}`}, ack}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Empty(t, confirmedWork("codex", test.events))
		})
	}
	require.Empty(t, confirmedWork("claude", []Event{write, ack}))
	require.Equal(t, "<html>saved</html>", confirmedWork("codex", []Event{write, ack, write}))
}
