package codex

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWroteRequestFrame(t *testing.T) {
	const nonce = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const frame = "\x00" + nonce + "\n"
	const response = "HTTP/1.1 200 OK\r\nX-Wrote-Request-Nonce: " + nonce + "\r\n\r\n" + frame + "\xffbody"
	for _, tc := range []struct {
		name, stdout, remaining string
		wrote                   bool
	}{
		{"coalesced-header-and-body", frame + response, response, true},
		{"complete-dispatch-no-response", frame, "", true},
		{"only-consume-first-frame", frame + frame, frame, true},
		{"legacy-http-with-fake-header-and-body", response, response, false},
		{"another-invocation", "\x00BADNONCE\n" + response, "\x00BADNONCE\n" + response, false},
		{"truncated-frame", frame[:len(frame)-1], frame[:len(frame)-1], false},
		{"wrong-terminator", "\x00" + nonce + "\r\n", "\x00" + nonce + "\r\n", false},
		{"no-output", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, src := range []io.Reader{strings.NewReader(tc.stdout), iotest.OneByteReader(strings.NewReader(tc.stdout))} {
				r := bufio.NewReader(src)
				if got := consumeWroteRequest(r, nonce); got != tc.wrote {
					t.Fatalf("dispatch = %v, want %v", got, tc.wrote)
				}
				if left, err := io.ReadAll(r); err != nil || string(left) != tc.remaining {
					t.Fatalf("remaining bytes = %q, %v; want %q", left, err, tc.remaining)
				}
			}
		})
	}
}
