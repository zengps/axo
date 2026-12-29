package axo

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	exitPortFixed     = "account_fixed"
	exitPortUnmanaged = "unmanaged"
	exitPortScoped    = "scoped"
	exitApprovedHosts = "/etc/axo-egress-ports/approved-hosts.json"
)

// Independent of controller attestations: an explicitly scoped data port must
// never receive strict-account credentials, even when its controller is down.
// Parsed once at route initialization (or first resolver use), never per request.
var configuredScopedExitPorts = sync.OnceValue(func() map[int]bool {
	if runtime.GOOS != "linux" {
		return nil
	}
	ports, ok := registeredExitPorts("", os.Getenv("AXO_SCOPED_EXIT_PORTS"))
	if !ok {
		return nil
	}
	return ports
})


// Host registration does not provision proxies or assign exits to accounts.
// Ordinary and scoped HTTPS registries are mutually exclusive; malformed CSV or
// overlap rejects both additional registries. 7979 retains its own ordinary
// opt-in and paths. Scoped snapshots must match the root-managed host manifest.
var localManagedExits = sync.OnceValue(func() map[int]*sharedExit {
	ports, ok := registeredExitPorts(os.Getenv("AXO_MANAGED_EXIT_PORTS"), os.Getenv("AXO_SCOPED_EXIT_PORTS"))
	if !ok {
		return nil
	}
	controllers := make(map[int]*sharedExit, len(ports))
	for port, scoped := range ports {
		socket, token := exitPortPaths(port)
		controllers[port] = newLocalExit(port, socket, func() (string, bool) {
			if !trustedExitDirectory(path.Dir(socket)) || !trustedExitDirectory(path.Dir(token)) {
				return "", false
			}
			info, err := os.Lstat(socket)
			if err != nil || info.Mode()&os.ModeSocket == 0 {
				return "", false
			}
			return readExitToken(token)
		})
		controllers[port].scoped = scoped
	}
	return controllers
})

func configuredExitControllers() map[int]*sharedExit {
	configuredScopedExitPorts()
	controllers := make(map[int]*sharedExit)
	if runtime.GOOS != "linux" {
		return controllers
	}
	for port, controller := range localManagedExits() {
		controllers[port] = controller
	}
	if controller := configuredSharedExit(); controller != nil {
		controllers[sharedExitPort] = controller
	}
	return controllers
}

func canonicalExitPort(raw string) (int, bool) {
	port, err := strconv.Atoi(raw)
	return port, err == nil && port > 0 && port <= 65535 && strconv.Itoa(port) == raw
}

func managedExitPorts(raw string) ([]int, bool) {
	if raw == "" {
		return nil, true
	}
	fields := strings.Split(raw, ",")
	ports := make([]int, 0, len(fields))
	seen := make(map[int]bool, len(fields))
	for _, field := range fields {
		port, ok := canonicalExitPort(field)
		if !ok || seen[port] || port == sharedExitPort {
			return nil, false
		}
		seen[port] = true
		ports = append(ports, port)
	}
	return ports, true
}

func registeredExitPorts(ordinaryCSV, scopedCSV string) (map[int]bool, bool) {
	ordinary, ordinaryOK := managedExitPorts(ordinaryCSV)
	scoped, scopedOK := managedExitPorts(scopedCSV)
	if !ordinaryOK || !scopedOK {
		return nil, false
	}
	ports := make(map[int]bool, len(ordinary)+len(scoped))
	for _, port := range ordinary {
		ports[port] = false
	}
	for _, port := range scoped {
		if _, duplicate := ports[port]; duplicate {
			return nil, false
		}
		ports[port] = true
	}
	return ports, true
}

func exitPortPaths(port int) (string, string) {
	number := strconv.Itoa(port)
	return "/run/axo-egress-ports/" + number + "/controller.sock", "/etc/axo-egress-ports/" + number + "/control.token"
}

// The fixed directory chain must not contain symlinks or group/other-writable
// directories. Socket/token paths are never supplied by an HTTP client.
func trustedExitDirectory(directory string) bool {
	for directory != "/" {
		info, err := os.Lstat(directory)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
			return false
		}
		directory = path.Dir(directory)
	}
	return true
}

// FileInfo.Sys differs across build targets. Registration is Linux-only; an
// absent Linux uid field fails closed instead of trusting a portable fake uid.
func rootOwnedExitFile(info os.FileInfo) bool {
	v := reflect.ValueOf(info.Sys())
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return false
	}
	v = v.Elem()
	if v.Kind() != reflect.Struct {
		return false
	}
	uid := v.FieldByName("Uid")
	return uid.IsValid() && uid.Kind() == reflect.Uint32 && uid.Uint() == 0
}

func readApprovedExitHosts() ([]string, bool) {
	if runtime.GOOS != "linux" {
		return nil, false
	}
	for directory := path.Dir(exitApprovedHosts); ; directory = path.Dir(directory) {
		info, err := os.Lstat(directory)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0o022 != 0 || !rootOwnedExitFile(info) {
			return nil, false
		}
		if directory == "/" {
			break
		}
	}
	info, err := os.Lstat(exitApprovedHosts)
	if err != nil || !info.Mode().IsRegular() || !rootOwnedExitFile(info) || info.Mode().Perm()&0o022 != 0 {
		return nil, false
	}
	f, err := os.Open(exitApprovedHosts)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !rootOwnedExitFile(opened) || opened.Mode().Perm()&0o022 != 0 {
		return nil, false
	}
	b, ok := sharedExitRead(f, 4<<10)
	if !ok {
		return nil, false
	}
	return decodeApprovedExitHosts(b)
}

func decodeApprovedExitHosts(b []byte) ([]string, bool) {
	var hosts []string
	if len(b) > 4<<10 || json.Unmarshal(b, &hosts) != nil || !canonicalExitHosts(hosts) {
		return nil, false
	}
	return hosts, true
}

// Exact public DNS spellings only: no URLs, IP literals, search-domain names,
// wildcard labels or local/reserved suffixes. No DNS/network probe is performed.
func canonicalExitHosts(hosts []string) bool {
	if len(hosts) == 0 || len(hosts) > 16 {
		return false
	}
	for _, host := range hosts {
		if len(host) > 253 || net.ParseIP(host) != nil {
			return false
		}
		labels := strings.Split(host, ".")
		if len(labels) < 2 {
			return false
		}
		for _, label := range labels {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return false
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return false
				}
			}
		}
		tld := labels[len(labels)-1]
		if len(tld) < 2 || tld[0] < 'a' || tld[0] > 'z' {
			return false
		}
		switch tld {
		case "localhost", "local", "localdomain", "internal", "intranet", "lan", "home", "arpa", "test", "invalid", "onion":
			return false
		}
	}
	slices.Sort(hosts)
	for i := 1; i < len(hosts); i++ {
		if hosts[i] == hosts[i-1] {
			return false
		}
	}
	return true
}

func newLocalExit(port int, socket string, token func() (string, bool)) *sharedExit {
	dialer := &net.Dialer{Timeout: time.Second}
	return newExitController(port, &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
		IdleConnTimeout:        30 * time.Second,
	}, token)
}

type exitPortControls struct {
	controllers map[int]*sharedExit
	managed     map[int]bool
	scoped      map[int]bool
	rows        func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error)
}

func newExitPortControls(controllers map[int]*sharedExit, rows func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error)) *exitPortControls {
	exits := &exitPortControls{
		controllers: make(map[int]*sharedExit, len(controllers)),
		managed:     make(map[int]bool, len(controllers)),
		scoped:      make(map[int]bool, len(controllers)),
		rows:        rows,
	}
	for port, controller := range controllers {
		if controller == nil || controller.port != port || port < 1 || port > 65535 || controller.scoped && port == sharedExitPort {
			continue
		}
		// A route-local guard shares the original controller's gate and client.
		// Registering routes twice cannot bypass serialization or replace a guard.
		guarded := *controller
		guarded.allowed = func(ctx context.Context) string { return exits.allowed(ctx, port) }
		exits.controllers[port] = &guarded
		if controller.scoped {
			exits.scoped[port] = true
		} else {
			exits.managed[port] = true
		}
	}
	return exits
}

func (exits *exitPortControls) allowed(ctx context.Context, port int) string {
	rows, err := exits.rows(ctx, exits.managed, exits.scoped)
	if err != nil || ctx.Err() != nil {
		return sharedExitUnavailable
	}
	var target *exitPortRow
	matches := 0
	for i := range rows {
		row := &rows[i]
		if row.Port != port {
			continue
		}
		// A scoped socket only controls its proved HTTPS data plane, not the
		// same-number account endpoint represented by another address.
		if exits.scoped[port] && row.Address != "127.0.0.1:"+strconv.Itoa(port) {
			continue
		}
		if row.Control == exitPortFixed {
			return exitPortFixed
		}
		matches++
		target = row
	}
	// A bare port is never permission to control a different host, IPv6 loopback
	// or an ambiguous same-number endpoint. Inventory must attest one exact exit.
	if matches != 1 || target.Address != "127.0.0.1:"+strconv.Itoa(port) {
		return exitPortUnmanaged
	}
	if exits.scoped[port] {
		if target.Control != exitPortScoped {
			return exitPortUnmanaged
		}
	} else if !exits.managed[port] || target.Control != "managed" {
		return exitPortUnmanaged
	}
	if target.Listener != "listening" {
		return sharedExitUnavailable
	}
	return ""
}

func exitPortParameter(c *gin.Context) (int, bool) {
	port, ok := canonicalExitPort(c.Param("port"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_port"})
	}
	return port, ok
}

func (exits *exitPortControls) get(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	port, ok := exitPortParameter(c)
	if !ok {
		return
	}
	if controller := exits.controllers[port]; controller != nil {
		controller.get(c)
		return
	}
	c.JSON(http.StatusOK, sharedExitState{Port: port, Choices: []string{}, Reason: exits.allowed(c.Request.Context(), port)})
}

func (exits *exitPortControls) selectNode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	port, ok := exitPortParameter(c)
	if !ok {
		return
	}
	if controller := exits.controllers[port]; controller != nil {
		controller.selectNode(c)
		return
	}
	reason := exits.allowed(c.Request.Context(), port)
	status := http.StatusForbidden
	if reason == sharedExitUnavailable {
		status = http.StatusServiceUnavailable
	}
	c.JSON(status, gin.H{"error": reason})
}
