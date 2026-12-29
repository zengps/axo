//go:build windows

package axobench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Only the service operator can set the package directories. Never resolve
// them relative to a generated task's working directory or the user's PATH.
var (
	claudePackage = os.Getenv("AXO_CLAUDE_PACKAGE_DIR")
	codexPackage  = os.Getenv("AXO_CODEX_PACKAGE_DIR")
)

func CheckClient(cli string) error {
	_, err := clientExecutable(cli)
	return err
}

func InstalledVersions() map[string]string {
	versions := make(map[string]string, 2)
	for cli, dir := range map[string]string{"claude": claudePackage, "codex": codexPackage} {
		if CheckClient(cli) == nil {
			if version := packageVersion(filepath.Join(dir, "package.json")); version != "" {
				versions[cli] = version
			}
		}
	}
	return versions
}

// Resolve the installed packages on each launch. Do not execute a shell, a
// browser-supplied path, or a stale copy of a previously installed client.
func clientExecutable(cli string) (string, error) {
	var choices []string
	switch cli {
	case "claude":
		if !filepath.IsAbs(claudePackage) {
			return "", errors.New("请将 AXO_CLAUDE_PACKAGE_DIR 设为本机 Claude Code 包的绝对路径")
		}
		choices = []string{filepath.Join(claudePackage, "bin", "claude.exe")}
	case "codex":
		if !filepath.IsAbs(codexPackage) {
			return "", errors.New("请将 AXO_CODEX_PACKAGE_DIR 设为本机 Codex CLI 包的绝对路径")
		}
		vendor := codexPackage + `\node_modules\@openai\codex-win32-x64\vendor\x86_64-pc-windows-msvc\`
		choices = []string{vendor + `bin\codex.exe`, vendor + `codex\codex.exe`}
	default:
		return "", errors.New("请选择 Claude Code 或 Codex CLI")
	}
	for _, path := range choices {
		if regular(path) {
			return path, nil
		}
	}
	return "", fmt.Errorf("找不到本机 %s 客户端", cli)
}

func regular(path string) bool { f, err := os.Stat(path); return err == nil && f.Mode().IsRegular() }
