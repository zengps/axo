//go:build windows

package axobench

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const coverEntryCSP = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline' 'unsafe-eval' blob: data:; " +
	"style-src 'unsafe-inline' data:; img-src data: blob:; media-src data: blob:; font-src data: blob:; " +
	"worker-src blob:; connect-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"

var coverBrowsers = []string{
	`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
	`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
	`C:\Program Files\Google\Chrome\Application\chrome.exe`,
	`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
}

func coverBrowserExecutable() (string, error) {
	for _, path := range coverBrowsers {
		if regular(path) {
			return path, nil
		}
	}
	return "", ErrNoCover
}

// captureCover renders an offline, sandboxed 1280x720 PNG first-screen cover
// inside a temporary profile and kill-on-close Windows Job Object. All browser
// traffic is forced through an ephemeral loopback proxy that serves only the
// synthetic entry document and rejects every other host, path, or CONNECT.
func captureCover(ctx context.Context, html string) ([]byte, error) {
	browser, err := coverBrowserExecutable()
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()

	payload := []byte(html)
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet &&
				strings.EqualFold(r.Host, "bench.invalid") &&
				r.URL.Path == "/entry.html" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Content-Security-Policy", coverEntryCSP)
				w.Header().Set("Referrer-Policy", "no-referrer")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	tmpDir, err := os.MkdirTemp("", "axo-bench-cover-*")
	if err != nil {
		return nil, err
	}
	defer removeDirWithRetry(tmpDir)

	userDataDir := filepath.Join(tmpDir, "profile")
	outPath := filepath.Join(tmpDir, "cover.png")

	args := []string{
		"--headless=new",
		"--hide-crash-restore-bubble",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-default-apps",
		"--disable-extensions",
		"--disable-sync",
		"--no-first-run",
		"--no-default-browser-check",
		"--mute-audio",
		"--hide-scrollbars",
		"--window-size=1280,720",
		"--force-device-scale-factor=1",
		"--user-data-dir=" + userDataDir,
		"--proxy-server=http://" + ln.Addr().String(),
		"--proxy-bypass-list=<-loopback>",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
		"--virtual-time-budget=1200",
		"--screenshot=" + outPath,
		"http://bench.invalid/entry.html",
	}

	if err := runBrowserInJob(ctx, browser, tmpDir, args); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(outPath)
	if err != nil || !isValidPNG(data) {
		return nil, ErrNoCover
	}
	return data, nil
}

func runBrowserInJob(ctx context.Context, exe, workDir string, args []string) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(job)

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		return err
	}

	application, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	cwd, err := windows.UTF16PtrFromString(workDir)
	if err != nil {
		return err
	}
	cmd, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{exe}, args...)))
	if err != nil {
		return err
	}

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(application, cmd, nil, nil, false, flags, nil, cwd, &si, &pi); err != nil {
		return fmt.Errorf("启动缩略图渲染进程: %w", err)
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)

	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		return err
	}

	defer func() {
		_ = windows.TerminateJobObject(job, 1)
		_, _ = windows.WaitForSingleObject(pi.Process, 2000)
	}()

	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		return err
	}

	done := make(chan error, 1)
	go func() {
		_, waitErr := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		if waitErr != nil {
			done <- waitErr
			return
		}
		var code uint32
		if err := windows.GetExitCodeProcess(pi.Process, &code); err != nil {
			done <- err
			return
		}
		if code != 0 {
			done <- fmt.Errorf("缩略图渲染进程退出码 %d", code)
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = windows.TerminateJobObject(job, 1)
		<-done
		return ctx.Err()
	}
}
