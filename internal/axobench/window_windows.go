//go:build windows

package axobench

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func desktopPath() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Desktop, windows.KF_FLAG_DEFAULT)
}

// Build from the desktop user's environment, not the gateway's service flags,
// project credentials, pipes or console. Windows variable names ignore case.
func windowEnvironment(overrides map[string]string) ([]uint16, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return nil, err
	}
	defer token.Close()
	entries, err := token.Environ(false)
	if err != nil {
		return nil, err
	}
	keep := entries[:0]
	for _, entry := range entries {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if _, ok := overrides[upper]; ok || strings.HasPrefix(upper, "ANTHROPIC_") || strings.HasPrefix(upper, "CLAUDE_CODE_USE_") ||
			upper == "CLAUDE_CONFIG_DIR" || upper == "CODEX_HOME" ||
			strings.HasPrefix(upper, "OPENAI_") || upper == "CODEX_API_KEY" || upper == "AXO_BENCH_API_KEY" {
			continue
		}
		keep = append(keep, entry)
	}
	for k, v := range overrides {
		keep = append(keep, k+"="+v)
	}
	slices.SortFunc(keep, func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	return utf16.Encode([]rune(strings.Join(keep, "\x00") + "\x00\x00")), nil
}

func batchEnvSlice(overrides map[string]string) ([]string, error) {
	block, err := windowEnvironment(overrides)
	if err != nil {
		return nil, errors.New("无法加载桌面用户环境")
	}
	return strings.Split(strings.TrimRight(string(utf16.Decode(block)), "\x00"), "\x00"), nil
}

func startBatchNative(ctx context.Context, req batchRequest) (<-chan error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil || session == 0 {
		return nil, errors.New("请在已登录的 Windows 桌面运行本机 AXO")
	}
	if info, err := os.Stat(req.dir); err != nil || !info.IsDir() {
		return nil, errors.New("找不到本次专项工作目录")
	}
	if len(req.messages) == 0 {
		return nil, errors.New("缺少保活任务消息")
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		var err error
		switch req.cli {
		case "claude":
			err = runClaudeBatch(ctx, req)
		case "codex":
			err = runCodexBatch(ctx, req)
		default:
			err = errors.New("请选择 Claude Code 或 Codex CLI")
		}
		if err != nil {
			done <- err
		}
	}()
	return done, nil
}

func runClaudeBatch(ctx context.Context, req batchRequest) error {
	configDir := filepath.Join(req.dir, ".claude-config")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return errors.New("无法创建专项客户端隔离目录")
	}
	env := make(map[string]string, len(req.env)+1)
	for k, v := range req.env {
		env[k] = v
	}
	env["CLAUDE_CONFIG_DIR"] = configDir
	envList, err := batchEnvSlice(env)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, req.exe, req.baseArgs...)
	cmd.Dir = req.dir
	cmd.Env = envList
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errors.New("无法建立专项客户端输入管道")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return errors.New("无法建立专项客户端输出管道")
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return errors.New("无法运行本机客户端：" + err.Error())
	}
	if err := driveClaudeBatch(messageWriter{stdin, req.onSent}, stdin.Close, stdout, req.messages, req.channel, req.model); err != nil {
		_ = cmd.Process.Kill()
		_ = stdin.Close()
		_ = cmd.Wait()
		if ctx.Err() != nil {
			return errors.New("原生客户端已退出")
		}
		return err
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return errors.New("原生客户端已退出")
		}
		return errors.New("原生客户端未完成；请手动运行查看详情")
	}
	return nil
}

func codexTurnArgs(baseArgs []string, threadID string) []string {
	args := []string{"exec"}
	if threadID != "" {
		args = append(args, "resume")
	}
	args = append(args, "--skip-git-repo-check", "--json")
	args = append(args, baseArgs...)
	if threadID != "" {
		args = append(args, threadID)
	}
	return append(args, "-")
}

func runCodexTurn(ctx context.Context, req batchRequest, envList []string, message string, threadID *string) error {
	cmd := exec.CommandContext(ctx, req.exe, codexTurnArgs(req.baseArgs, *threadID)...)
	cmd.Dir = req.dir
	cmd.Env = envList
	cmd.Stdout = &codexOutputScanner{onThread: func(id string) {
		if *threadID == "" {
			*threadID = id
		}
	}}
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errors.New("无法建立专项客户端输入管道")
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return errors.New("无法运行本机客户端：" + err.Error())
	}
	_, writeErr := (messageWriter{stdin, req.onSent}).Write([]byte(message))
	_ = stdin.Close()
	if writeErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return errors.New("无法写入专项客户端输入")
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return errors.New("原生客户端已退出")
		}
		return errors.New("原生客户端未完成；请手动运行查看详情")
	}
	return nil
}

func runCodexBatch(ctx context.Context, req batchRequest) error {
	codexHome := filepath.Join(req.dir, ".codex-home")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		return errors.New("无法创建专项客户端隔离目录")
	}
	env := make(map[string]string, len(req.env)+1)
	for k, v := range req.env {
		env[k] = v
	}
	env["CODEX_HOME"] = codexHome
	envList, err := batchEnvSlice(env)
	if err != nil {
		return err
	}
	// The whole per-run CODEX_HOME is removed with the workspace after exit.
	threadID := ""
	for i, message := range req.messages {
		if i == 0 {
			message = "AXO 渠道：" + req.channel + "\n模型：" + req.model + "\n\n" + message
		} else if threadID == "" {
			return errors.New("Codex 未返回会话标识，无法继续追问")
		}
		if err := runCodexTurn(ctx, req, envList, message, &threadID); err != nil {
			return err
		}
	}
	return nil
}

func startNative(ctx context.Context, dir, exe string, args []string, env map[string]string) (<-chan error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil || session == 0 {
		return nil, errors.New("请在已登录的 Windows 桌面运行本机 AXO")
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, errors.New("找不到本次专项工作目录")
	}
	cmd, err := windows.UTF16FromString(windows.ComposeCommandLine(append([]string{exe}, args...)))
	if err != nil || len(cmd) > 32767 {
		return nil, errors.New("题目超出 Windows 命令行长度，请缩短桌面测试题")
	}
	block, err := windowEnvironment(env)
	if err != nil {
		return nil, errors.New("无法加载桌面用户环境")
	}
	// No STARTF_USESTDHANDLES: a new console must supply all three real TTY
	// handles, even if AXO itself was started with redirected stdio.
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Title = windows.StringToUTF16Ptr("AXO · 专项测试")
	var pi windows.ProcessInformation
	err = windows.CreateProcess(windows.StringToUTF16Ptr(exe), &cmd[0], nil, nil, false,
		windows.CREATE_NEW_CONSOLE|windows.CREATE_UNICODE_ENVIRONMENT, &block[0], windows.StringToUTF16Ptr(dir), &si, &pi)
	if err != nil {
		return nil, errors.New("无法打开本机客户端：" + err.Error())
	}
	windows.CloseHandle(pi.Thread)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer windows.CloseHandle(pi.Process)
		var code uint32
		if _, err := windows.WaitForSingleObject(pi.Process, windows.INFINITE); err != nil ||
			windows.GetExitCodeProcess(pi.Process, &code) != nil || code != 0 {
			done <- errors.New("原生客户端异常退出；详情见终端")
		}
	}()
	return done, nil
}
