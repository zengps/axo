package axobench

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// A window owns one loopback address and one short-lived credential. The only
// thing reachable through that address is the already-authorized BenchPin.
func windowHandler(host, key, cli string, serve Serve) http.Handler {
	path := "/v1/responses"
	if cli == "claude" {
		path = "/v1/messages"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host || r.Method != http.MethodPost || r.URL.Path != path || r.Header.Get("Origin") != "" {
			http.NotFound(w, r)
			return
		}
		bearer := r.Header.Get("Authorization")
		authorized := subtle.ConstantTimeCompare([]byte(bearer), []byte("Bearer "+key)) == 1
		if cli == "claude" {
			authorized = subtle.ConstantTimeCompare([]byte(r.Header.Get("X-AXO-Window")), []byte(key)) == 1
		}
		if !authorized {
			http.Error(w, "invalid window credential", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
		if err != nil {
			http.Error(w, "cannot read client request", http.StatusBadRequest)
			return
		}
		// No CLI identity, authentication or proxy headers cross this boundary.
		headers := http.Header{"Content-Type": r.Header.Values("Content-Type"), "Anthropic-Beta": r.Header.Values("Anthropic-Beta")}
		serve(r.Context(), w, headers, body)
	})
}

func desktopQuestion(desktop string) (string, error) {
	return readQuestion(filepath.Join(desktop, desktopQuestionName))
}

func readQuestion(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("无法读取题目：" + filepath.Base(path))
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 128<<10))
	if err != nil || !utf8.Valid(data) || len(data) == 128<<10 {
		return "", errors.New("题目太长或不是 UTF-8 文本：" + filepath.Base(path))
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
		return "", errors.New("请填写题目：" + filepath.Base(path))
	}
	return text, nil
}

var longContextClaude = regexp.MustCompile(`(?i)^claude-(?:sonnet-4(?:-[5-9])?|opus-4-[6-9]|(?:sonnet|opus)-[5-9](?:-\d)?)(?:-\d{8})?$`)

func claudeBaseArgs(input Input, base string) ([]string, map[string]string) {
	model := input.Model
	if longContextClaude.MatchString(model) {
		model += "[1m]"
	}
	route := map[string]string{
		"ANTHROPIC_BASE_URL": base, "ANTHROPIC_MODEL": model,
		"ANTHROPIC_AUTH_TOKEN": "axo-local", "ANTHROPIC_API_KEY": "",
	}
	for _, family := range []string{"HAIKU", "SONNET", "OPUS", "FABLE"} {
		route["ANTHROPIC_DEFAULT_"+family+"_MODEL"] = input.Model
	}
	settings, _ := json.Marshal(map[string]any{"env": route})
	env := map[string]string{"NO_PROXY": "localhost,127.0.0.1,::1"}
	return []string{"--settings", string(settings), "--model", model}, env
}

func codexBaseArgs(input Input, base string) []string {
	return []string{
		"-c", `model_provider="axo_bench"`,
		"-c", `model_providers.axo_bench.name="AXO"`,
		"-c", `model_providers.axo_bench.base_url="` + base + `/v1"`,
		"-c", `model_providers.axo_bench.env_key="AXO_BENCH_API_KEY"`,
		"-c", `model_providers.axo_bench.wire_api="responses"`,
		"-c", `model_providers.axo_bench.supports_websockets=false`,
		"-c", `model_context_window=1000000`,
		"--model", input.Model,
	}
}

// The question is one positional argument, never a command, stdin pipe, clipboard
// edit or instruction injected into a previously open conversation.
func windowArgs(input Input, channel, question, base, key string) ([]string, map[string]string) {
	prompt := "AXO 渠道：" + channel + "\n模型：" + input.Model + "\n\n" + question
	if input.CLI == "claude" {
		args, env := claudeBaseArgs(input, base)
		// User settings may supply another gateway's bearer token. Override
		// routing explicitly; the actual one-window secret stays off argv.
		env["ANTHROPIC_CUSTOM_HEADERS"] = "X-AXO-Window: " + key
		return append(args, prompt), env
	}
	return append(codexBaseArgs(input, base), prompt), map[string]string{"NO_PROXY": "localhost,127.0.0.1,::1", "AXO_BENCH_API_KEY": key}
}

func claudeBatchArgs(input Input, base, key string) ([]string, map[string]string) {
	args, env := claudeBaseArgs(input, base)
	env["ANTHROPIC_CUSTOM_HEADERS"] = "X-AXO-Window: " + key
	batchArgs := []string{"--print", "--no-session-persistence", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"}
	return append(batchArgs, args...), env
}

func codexBatchArgs(input Input, base, key string) ([]string, map[string]string) {
	return codexBaseArgs(input, base), map[string]string{"NO_PROXY": "localhost,127.0.0.1,::1", "AXO_BENCH_API_KEY": key}
}

func claudeBatchMessage(message string, index int, channel, model string) ([]byte, error) {
	if index == 0 {
		message = "AXO 渠道：" + channel + "\n模型：" + model + "\n\n" + message
	}
	line, err := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": message},
	})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// driveClaudeBatch sends each message as its own user turn in one Claude Code
// process, waiting for that turn's result event before writing the next message.
func driveClaudeBatch(stdin io.Writer, closeStdin func() error, stdout io.Reader, messages []string, channel, model string) error {
	if len(messages) == 0 {
		_ = closeStdin()
		return errors.New("缺少保活任务消息")
	}
	first, err := claudeBatchMessage(messages[0], 0, channel, model)
	if err != nil {
		_ = closeStdin()
		return err
	}
	if _, err := stdin.Write(first); err != nil {
		_ = closeStdin()
		return errors.New("无法写入专项客户端输入")
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	turn := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || gjson.GetBytes(line, "type").Str != "result" {
			continue
		}
		subtype := gjson.GetBytes(line, "subtype").Str
		if gjson.GetBytes(line, "is_error").Bool() || (subtype != "" && subtype != "success") {
			_ = closeStdin()
			return errors.New("原生客户端返回错误结果")
		}
		turn++
		if turn >= len(messages) {
			_ = closeStdin()
			continue
		}
		payload, err := claudeBatchMessage(messages[turn], turn, channel, model)
		if err != nil {
			_ = closeStdin()
			return err
		}
		if _, err := stdin.Write(payload); err != nil {
			_ = closeStdin()
			return errors.New("无法写入专项客户端输入")
		}
	}
	_ = closeStdin()
	if err := scanner.Err(); err != nil {
		return errors.New("读取专项客户端输出失败")
	}
	if turn < len(messages) {
		return errors.New("原生客户端未完成全部跟进消息")
	}
	return nil
}

// codexOutputScanner captures the first thread.started id from codex exec --json
// without buffering large tool arguments or forwarding client output.
type codexOutputScanner struct {
	onThread func(string)
	line     []byte
	skip     bool
}

const maxCodexEventLine = 1 << 20

func (s *codexOutputScanner) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		line, rest, whole := bytes.Cut(p, []byte{'\n'})
		if !s.skip {
			if len(s.line)+len(line) <= maxCodexEventLine {
				s.line = append(s.line, line...)
				if whole {
					s.scanLine(s.line)
				}
			} else {
				s.skip = true
			}
		}
		if whole {
			s.line, s.skip = s.line[:0], false
		}
		p = rest
	}
	return total, nil
}

func (s *codexOutputScanner) scanLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || gjson.GetBytes(line, "type").Str != "thread.started" {
		return
	}
	if id := gjson.GetBytes(line, "thread_id").Str; id != "" && s.onThread != nil {
		s.onThread(id)
	}
}

type batchRequest struct {
	dir      string
	exe      string
	cli      string
	model    string
	channel  string
	baseArgs []string
	env      map[string]string
	messages []string
	onSent   func()
}

// Both batch drivers write exactly one complete prompt per Write call.
type messageWriter struct {
	stdin  io.Writer
	onSent func()
}

func (w messageWriter) Write(p []byte) (int, error) {
	n, err := w.stdin.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err == nil {
		w.onSent()
	}
	return n, err
}

type batchStarter func(ctx context.Context, req batchRequest) (<-chan error, error)

func (s *Service) ActiveWindows() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.windows
}

// Manual artwork tests open a terminal. Keepalive and scheduled tests run
// the installed client in batch mode so completion can be observed.
func (s *Service) Launch(project int, channel string, input Input, scheduled bool, serve Serve) (Run, error) {
	exe, err := clientExecutable(input.CLI)
	if err != nil {
		return Run{}, err
	}
	var desktop string
	if !s.reading {
		desktop, err = desktopPath()
		if err != nil {
			return Run{}, errors.New("无法定位当前用户的桌面")
		}
	}
	return s.openRun(project, exe, channel, input, desktop, scheduled, serve, startNative)
}

type windowStarter func(ctx context.Context, dir, exe string, args []string, env map[string]string) (<-chan error, error)

func (s *Service) openRun(project int, exe, channel string, input Input, desktop string, scheduled bool, serve Serve, start windowStarter) (Run, error) {
	run, messages, err := s.reserveRun(project, channel, input, desktop, scheduled)
	if err != nil {
		return Run{}, err
	}
	k := runKey{project, run.ID}
	workDir := s.workDir(k)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		err = errors.New("无法建立本机专项测试连接")
		s.closeRun(k, err, false)
		return Run{}, err
	}
	ctx := s.closeCtx
	cancel := func() {}
	batch := scheduled || s.reading
	if batch {
		ctx, cancel = context.WithTimeout(ctx, 45*time.Minute)
	}
	host, key := listener.Addr().String(), rand.Text()
	base := "http://" + host
	server := &http.Server{
		Handler: windowHandler(host, key, input.CLI, s.observe(k, serve)), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	var done <-chan error
	if batch {
		if len(messages) == 0 {
			err = errors.New("缺少保活任务消息")
			cancel()
			_ = listener.Close()
			s.closeRun(k, err, false)
			return Run{}, err
		}
		req := batchRequest{dir: workDir, exe: exe, cli: input.CLI, model: input.Model, channel: channel, messages: messages}
		// Timed bench runs must be able to deliver the HTML without a terminal
		// approval. Keepalive sends messages only and keeps its existing policy.
		switch input.CLI {
		case "claude":
			req.baseArgs, req.env = claudeBatchArgs(input, base, key)
			if !s.reading {
				req.baseArgs = append(req.baseArgs, "--allowedTools", "Write(./*.html)", "Edit(./*.html)")
			}
		case "codex":
			req.baseArgs, req.env = codexBatchArgs(input, base, key)
			if !s.reading {
				// A fresh CODEX_HOME otherwise downgrades workspace-write to read-only on Windows.
				req.baseArgs = append(req.baseArgs, "--sandbox", "workspace-write", "-c", `windows.sandbox="unelevated"`)
			}
		default:
			err = errors.New("请选择 Claude Code 或 Codex CLI")
			cancel()
			_ = listener.Close()
			s.closeRun(k, err, false)
			return Run{}, err
		}
		req.onSent = func() { s.messageSent(k) }
		if s.reading {
			// Keep tool-created temporary files inside this run, not the desktop user's temp directory.
			scratch, pathErr := filepath.Abs(filepath.Join(workDir, ".tmp"))
			if pathErr != nil || os.Mkdir(scratch, 0700) != nil {
				err = errors.New("无法创建保活临时目录")
				cancel()
				_ = listener.Close()
				s.closeRun(k, err, false)
				return Run{}, err
			}
			req.env["TEMP"], req.env["TMP"], req.env["TMPDIR"] = scratch, scratch, scratch
		}
		starter := s.batchStart
		if starter == nil {
			starter = startBatchNative
		}
		done, err = starter(ctx, req)
	} else {
		args, env := windowArgs(input, channel, messages[0], base, key)
		done, err = start(ctx, workDir, exe, args, env)
		if err == nil {
			// The single interactive launch prompt is passed as a positional argument.
			s.messageSent(k)
			run.MessagesSent = new(1)
		}
	}
	if err != nil {
		cancel()
		_ = listener.Close()
		s.closeRun(k, err, false)
		return Run{}, err
	}
	go func() { _ = server.Serve(listener) }()
	go func() {
		defer cancel()
		var exitErr error
		select {
		case exitErr = <-done:
			// Let the final response handler finish its observation before
			// deciding that the client exited without a completed turn.
			drain, stop := context.WithTimeout(context.Background(), 3*time.Second)
			_ = server.Shutdown(drain)
			stop()
		case <-ctx.Done():
			if batch {
				_ = server.Close()
				<-done // CommandContext kills the batch process on cancellation.
				if s.closeCtx.Err() != nil {
					exitErr = errors.New("AXO 已关闭，原生任务未完成")
				} else {
					exitErr = errors.New("任务超时，原生客户端已退出")
				}
			}
		}
		_ = server.Close()
		s.closeRun(k, exitErr, s.closeCtx.Err() != nil)
	}()
	return run, nil
}
