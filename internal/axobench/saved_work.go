package axobench

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func (r Run) canRecoverWork() bool {
	return !r.Native && r.Status == "failed" && !r.Artifact && r.Requests > 0 && (r.CLI == "claude" || r.CLI == "codex")
}

func readEvents(path string) ([]Event, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var events []Event
	err = json.Unmarshal(raw, &events)
	return events, err
}

// Older summaries recorded only the CLI's final return. Project saved work
// into list/detail responses without rewriting history or reading every log
// on every refresh. Requesting the preview itself still requires its evidence.
func (s *Service) includeSavedWork(project int, r *Run, events []Event) {
	if !r.canRecoverWork() {
		return
	}
	path := filepath.Join(s.dir(project), r.ID+".events")
	if cached, ok := s.savedWork.Load(path); ok {
		r.Artifact = cached.(bool)
		return
	}
	if events == nil {
		var err error
		events, err = readEvents(path)
		if err != nil {
			return
		}
	}
	r.Artifact = confirmedWork(r.CLI, events) != ""
	s.savedWork.Store(path, r.Artifact)
}

var (
	documentStart = regexp.MustCompile(`(?i)^(?:<!doctype\s+html\s*>\s*)?<html(?:\s|>)`)
	documentEnd   = regexp.MustCompile(`(?i)</html>`)
)

// Only a complete, single HTML document counts as delivered work. Plain text,
// markdown, fragments or multiple concatenated documents are not artifacts.
func isHTMLDocument(html string) bool {
	if len(html) == 0 || len(html) > 4<<20 {
		return false
	}
	doc := strings.TrimSpace(strings.TrimPrefix(html, "\uFEFF"))
	if !documentStart.MatchString(doc) {
		return false
	}
	end := documentEnd.FindStringIndex(doc)
	return end != nil && end[1] == len(doc)
}

// Only the two native document tools can attest to a saved checkpoint.
// A model answer, an in-progress write, or a read result alone is not proof.
func confirmedWork(cli string, events []Event) string {
	prefix := ""
	if cli == "claude" {
		prefix = "mcp__bench__"
	}
	var saved string
	for i := 0; i < len(events); {
		if events[i].Kind != "tool" {
			i++
			continue
		}
		start := i
		for i < len(events) && events[i].Kind == "tool" {
			i++
		}
		if i == len(events) || events[i].Kind != "result" {
			continue
		}
		call := strings.TrimSpace(joinChunks(events[start:i]))
		start = i
		for i < len(events) && events[i].Kind == "result" {
			i++
		}
		result := joinChunks(events[start:i])
		name, args, _ := strings.Cut(call, " ")
		switch name {
		case prefix + "write_index_html":
			if result != "Saved index.html" {
				continue
			}
			// An acknowledged replacement supersedes the previous file even
			// when its contents are incomplete and cannot be previewed.
			saved = ""
			var input map[string]string
			if json.Unmarshal([]byte(args), &input) != nil || len(input) != 1 {
				continue
			}
			html := input["html"]
			if isHTMLDocument(html) {
				saved = html
			}
		case prefix + "read_index_html":
			if result != saved {
				saved = ""
			}
		}
	}
	return saved
}

func joinChunks(events []Event) string {
	if len(events) == 1 {
		return events[0].Text
	}
	var text strings.Builder
	for _, event := range events {
		text.WriteString(event.Text)
	}
	return text.String()
}
