package axo

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const (
	sharedExitPort     = 7979
	sharedExitSelector = "AXO-SHARED"
	sharedExitURL      = "http://localhost/proxies/" + sharedExitSelector
	sharedExitSocket   = "/run/axo-shared-egress/controller.sock"
	sharedExitToken    = "/etc/axo-shared-egress/control.token"
	sharedExitMaxReply = 128 << 10

	sharedExitUnavailable   = "unavailable"
	sharedExitConflict      = "conflict"
	sharedExitInvalidNode   = "invalid_node"
)

type sharedExitState struct {
	Available bool     `json:"available"`
	Port      int      `json:"port"`
	Selected  string   `json:"selected"`
	Choices   []string `json:"choices"`
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

type sharedExitSelection struct {
	node, expected string
}

type sharedExit struct {
	client  *http.Client
	token   func() (string, bool)
	gate    chan struct{}
	port    int
	scoped  bool
	allowed func(context.Context) string
	approvedHosts func() ([]string, bool)
}

// All route registrations in this process control the same selector. Constructing
// the client does not read credentials, contact the socket or start a listener.
var localSharedExit = sync.OnceValue(func() *sharedExit {
	return newLocalExit(sharedExitPort, sharedExitSocket, readSharedExitToken)
})

func configuredSharedExit() *sharedExit {
	if runtime.GOOS != "linux" || os.Getenv("AXO_SHARED_EXIT_ENABLED") != "1" {
		return nil
	}
	return localSharedExit()
}

func newExitController(port int, transport http.RoundTripper, token func() (string, bool)) *sharedExit {
	return &sharedExit{
		client: &http.Client{
			Transport: transport,
			Timeout:   2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		token: token,
		gate:  make(chan struct{}, 1),
		port:  port,
		approvedHosts: readApprovedExitHosts,
	}
}

func sharedExitRead(r io.Reader, limit int64) ([]byte, bool) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	return b, err == nil && int64(len(b)) <= limit
}

func readSharedExitToken() (string, bool) {
	return readExitToken(sharedExitToken)
}

func readExitToken(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	// Permit a service group to read the file, not to replace its contents.
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0o037 != 0 {
		return "", false
	}
	b, ok := sharedExitRead(f, 1024)
	if !ok {
		return "", false
	}
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = bytes.TrimSuffix(b[:n-1], []byte{'\r'})
	}
	// RFC 6750 b64token; never propagate file contents or parser errors.
	base := bytes.TrimRight(b, "=")
	if len(base) == 0 {
		return "", false
	}
	for _, c := range base {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~+/", c) >= 0) {
			return "", false
		}
	}
	return string(b), true
}

func (s *sharedExit) request(ctx context.Context, method, token string, body io.Reader) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, method, sharedExitURL, body)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.ContentLength > sharedExitMaxReply {
		return nil, false
	}
	if method == http.MethodPut {
		// A write acknowledgement is never the observed selection.
		n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, sharedExitMaxReply+1))
		return nil, err == nil && n <= sharedExitMaxReply
	}
	return sharedExitRead(resp.Body, sharedExitMaxReply)
}

func sharedExitDisplayName(name string) bool {
	const maxRunes = 256
	if len(name) > maxRunes*utf8.UTFMax {
		return false
	}
	label := strings.TrimSpace(name)
	if label == "" || strings.Contains(name, "://") || strings.HasPrefix(label, "//") {
		return false
	}
	if _, tail, ok := strings.Cut(label, ":"); ok {
		if strings.Contains(tail, "@") { // user:password@host without a scheme
			return false
		}
		// Also reject absolute URIs without :// (file:/..., data:..., etc.).
		// A colon followed by a space in a display label is not a URI.
		if tail != "" && tail[0] != ' ' {
			if u, err := url.ParseRequestURI(label); err == nil && u.IsAbs() {
				return false
			}
		}
	}
	for _, reserved := range [...]string{"DIRECT", "REJECT", "REJECT-DROP", "REJECT-TINYGIF", "COMPATIBLE", "PASS", "GLOBAL", sharedExitSelector} {
		if strings.EqualFold(label, reserved) {
			return false
		}
	}
	n := 0
	for _, r := range name {
		n++
		// encoding/json substitutes RuneError for malformed surrogate pairs.
		if n > maxRunes || r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

type exitSelector struct {
	Type string   `json:"type"`
	Now  string   `json:"now"`
	All  []string `json:"all"`
	AllowedHosts []string `json:"allowed_hosts"`
}

// Scoped replies are an attestation, not ordinary optional controller metadata.
// Reject omitted, duplicate, differently-cased and additional fields rather
// than allowing a lenient JSON decoder to weaken the exact scope contract.
func scopedExitSelector(b []byte, port int, approved []string) (exitSelector, bool) {
	d := json.NewDecoder(bytes.NewReader(b))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return exitSelector{}, false
	}
	var selector exitSelector
	var scope string
	var dataPort int
	seen := uint8(0)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return exitSelector{}, false
		}
		var bit uint8
		var value any
		switch key {
		case "type":
			bit, value = 1, &selector.Type
		case "now":
			bit, value = 2, &selector.Now
		case "all":
			bit, value = 4, &selector.All
		case "scope":
			bit, value = 8, &scope
		case "data_port":
			bit, value = 16, &dataPort
		case "allowed_hosts":
			bit, value = 32, &selector.AllowedHosts
		default:
			return exitSelector{}, false
		}
		if seen&bit != 0 || d.Decode(value) != nil {
			return exitSelector{}, false
		}
		seen |= bit
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return exitSelector{}, false
	}
	_, err := d.Token()
	return selector, err == io.EOF && seen == 63 && scope == "ordinary_https_only" && dataPort == port && canonicalExitHosts(selector.AllowedHosts) && slices.Equal(selector.AllowedHosts, approved)
}

func (s *sharedExit) snapshot(ctx context.Context, token string) (sharedExitState, bool) {
	b, ok := s.request(ctx, http.MethodGet, token, nil)
	if !ok || !utf8.Valid(b) {
		return sharedExitState{}, false
	}
	var selector exitSelector
	if s.scoped {
		approved, valid := s.approvedHosts()
		if !valid || !canonicalExitHosts(approved) {
			return sharedExitState{}, false
		}
		selector, ok = scopedExitSelector(b, s.port, approved)
	} else {
		ok = json.Unmarshal(b, &selector) == nil
		selector.AllowedHosts = nil
	}
	if !ok || selector.Type != "Selector" {
		return sharedExitState{}, false
	}
	// Provisioning supplies permitted leaves. Only project their display names;
	// never enumerate the controller or return its other proxy/provider fields.
	choices := selector.All[:0]
	seen := make(map[string]struct{}, len(selector.All))
	for _, name := range selector.All {
		if _, dup := seen[name]; dup || !sharedExitDisplayName(name) || strings.Contains(name, token) {
			continue
		}
		seen[name] = struct{}{}
		choices = append(choices, name)
	}
	if _, ok := seen[selector.Now]; !ok {
		return sharedExitState{}, false
	}
	return sharedExitState{Available: true, Port: s.port, Selected: selector.Now, Choices: choices, AllowedHosts: selector.AllowedHosts}, true
}

// The deadline includes queueing. Keep the precondition, write and observation
// together; a second owner using the same old expected must not overwrite it.
func (s *sharedExit) control(ctx context.Context, change *sharedExitSelection) (sharedExitState, string) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return sharedExitState{}, sharedExitUnavailable
	}
	if s.allowed != nil {
		if reason := s.allowed(ctx); reason != "" {
			return sharedExitState{}, reason
		}
	}
	token, ok := s.token()
	if !ok || token == "" {
		return sharedExitState{}, sharedExitUnavailable
	}
	state, ok := s.snapshot(ctx, token)
	if !ok {
		return sharedExitState{}, sharedExitUnavailable
	}
	if change == nil {
		return state, ""
	}
	if change.expected != state.Selected {
		return sharedExitState{}, sharedExitConflict
	}
	if !slices.Contains(state.Choices, change.node) {
		return sharedExitState{}, sharedExitInvalidNode
	}
	body, err := json.Marshal(struct {
		Name string `json:"name"`
	}{Name: change.node})
	if err != nil {
		return sharedExitState{}, sharedExitUnavailable
	}
	// Account binding and listener state may change while the controller is read.
	// Revalidate immediately before writing, still under this port's own gate.
	if s.allowed != nil {
		if reason := s.allowed(ctx); reason != "" {
			return sharedExitState{}, reason
		}
	}
	if s.scoped {
		// Re-attest the narrow data-plane scope after the inventory check. A
		// changed scope, port or allowlist cannot authorize even one write.
		state, ok = s.snapshot(ctx, token)
		if !ok {
			return sharedExitState{}, sharedExitUnavailable
		}
		if state.Selected != change.expected {
			return sharedExitState{}, sharedExitConflict
		}
		if !slices.Contains(state.Choices, change.node) {
			return sharedExitState{}, sharedExitInvalidNode
		}
	}
	// A timed-out write might still switch the route. Do not reuse an IP
	// sample from the previously selected node after an attempted change.
	if store, err := activeStore(); err == nil {
		store.mu.RLock()
		health := store.proxyHealth
		store.mu.RUnlock()
		if health != nil { defer health.invalidatePort(s.port) }
	}
	if _, ok := s.request(ctx, http.MethodPut, token, bytes.NewReader(body)); !ok {
		return sharedExitState{}, sharedExitUnavailable
	}
	state, ok = s.snapshot(ctx, token)
	if !ok {
		return sharedExitState{}, sharedExitUnavailable
	}
	if state.Selected != change.node {
		return sharedExitState{}, sharedExitConflict
	}
	return state, ""
}

// Struct decoding folds key case and accepts repeated fields. Require exactly
// one object containing both literal keys and only nonempty string values.
func decodeSharedExitSelection(r io.Reader) (sharedExitSelection, bool) {
	b, ok := sharedExitRead(r, 8<<10)
	if !ok || !utf8.Valid(b) {
		return sharedExitSelection{}, false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return sharedExitSelection{}, false
	}
	var change sharedExitSelection
	for range 2 {
		key, err := d.Token()
		if err != nil {
			return sharedExitSelection{}, false
		}
		var value string
		if d.Decode(&value) != nil || value == "" {
			return sharedExitSelection{}, false
		}
		switch key {
		case "node":
			change.node = value
		case "expected":
			change.expected = value
		default:
			return sharedExitSelection{}, false
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || change.node == "" || change.expected == "" {
		return sharedExitSelection{}, false
	}
	_, err := d.Token()
	return change, err == io.EOF
}

func (s *sharedExit) get(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	state, reason := s.control(c.Request.Context(), nil)
	if reason != "" {
		state = sharedExitState{Port: s.port, Choices: []string{}, Reason: reason}
	}
	c.JSON(http.StatusOK, state)
}

func (s *sharedExit) selectNode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if media, _, err := mime.ParseMediaType(c.GetHeader("Content-Type")); err != nil || media != "application/json" {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "invalid_request"})
		return
	}
	change, ok := decodeSharedExitSelection(c.Request.Body)
	if !ok || !sharedExitDisplayName(change.expected) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if !sharedExitDisplayName(change.node) {
		c.JSON(http.StatusBadRequest, gin.H{"error": sharedExitInvalidNode})
		return
	}
	state, failure := s.control(c.Request.Context(), &change)
	switch failure {
	case "":
		c.JSON(http.StatusOK, state)
	case sharedExitInvalidNode:
		c.JSON(http.StatusBadRequest, gin.H{"error": failure})
	case sharedExitConflict:
		c.JSON(http.StatusConflict, gin.H{"error": failure})
	case exitPortFixed, exitPortUnmanaged:
		c.JSON(http.StatusForbidden, gin.H{"error": failure})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": sharedExitUnavailable})
	}
}
