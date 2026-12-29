package axo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

type exitPortRow struct {
	Address             string `json:"address"`
	Port                int    `json:"port"`
	Listener            string `json:"listener"`
	Control             string `json:"control"`
	ChannelCount        int    `json:"channel_count"`
	EnabledChannelCount int    `json:"enabled_channel_count"`
	AccountCount        int    `json:"account_count"`
}

var errExitInventory = errors.New("exit port inventory unavailable")
var exitIPv4Loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// A nonzero port with an invalid addr represents the literal localhost name.
// Keep it distinct from either IP family: no DNS lookup confers control rights.
type exitEndpoint struct {
	addr netip.Addr
	port uint16
}

func (ep exitEndpoint) address() string {
	if !ep.addr.IsValid() {
		return "localhost:" + strconv.Itoa(int(ep.port))
	}
	return netip.AddrPortFrom(ep.addr, ep.port).String()
}

// Only the parsed authority can contribute an endpoint. Never use a prefix
// match, a redacted URL as a display address, or the channel's upstream URL.
func exitProxyEndpoint(raw string) exitEndpoint {
	if raw == "" {
		return exitEndpoint{}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") {
		return exitEndpoint{}
	}
	var port uint16
	switch u.Scheme {
	case "http":
		port = 80
	case "https":
		port = 443
	case "socks5", "socks5h":
		port = 1080
	default:
		return exitEndpoint{}
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return exitEndpoint{}
		}
		port = uint16(n)
	}
	host := u.Hostname()
	name := strings.TrimSuffix(host, ".")
	if u.Host[0] != '[' && len(name) == len("localhost") && strings.EqualFold(name, "localhost") {
		return exitEndpoint{port: port}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() || (ip.Is6() && u.Host[0] != '[') {
		return exitEndpoint{}
	}
	// Do not echo arbitrary IPv6 zone text. Keep mapped IPv4 as an alias, not
	// as the literal IPv4 management address.
	return exitEndpoint{ip.WithZone(""), port}
}

type exitPortGroup struct {
	fixed bool
	rows  map[netip.Addr]*exitPortRow
}

type exitInventory map[uint16]*exitPortGroup

func (inv exitInventory) row(ep exitEndpoint, fixed bool) *exitPortRow {
	g := inv[ep.port]
	if g == nil {
		g = &exitPortGroup{rows: make(map[netip.Addr]*exitPortRow)}
		inv[ep.port] = g
	}
	g.fixed = g.fixed || fixed
	row := g.rows[ep.addr]
	if row == nil {
		row = &exitPortRow{Address: ep.address(), Port: int(ep.port)}
		g.rows[ep.addr] = row
	}
	return row
}

// One Ent SELECT with the same membership and caller privacy policy as
// restAPI.channels. Extract JSON paths in the DB; model lists, override bodies,
// provider cookies, OAuth refresh/identity data and unrelated credentials stay out.
type exitChannelRecord struct {
	Status    channel.Status
	BaseURL   string               `sql:"base_url"`
	ProxyType httpclient.ProxyType `sql:"proxy_type"`
	ProxyURL  string               `sql:"proxy_url"`
	Isolation string
	Bindings  []byte
	APIKey    string `sql:"api_key"`
	APIKeys   []byte `sql:"api_keys"`
	OAuth     bool
	Disabled  []byte `sql:"disabled_api_keys"`
}

func exitChannelColumns(s *sql.Selector) {
	path := func(column string, names ...string) sql.Querier {
		return sqljson.ValuePath(s.C(column), sqljson.Path(names...), sqljson.Unquote(true))
	}
	// Only an absent/null proxy inherits environment; an object with a
	// missing or invalid type is not evidence of an effective exit.
	s.AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
		b.WriteString("CASE WHEN ").Join(sqljson.ValueIsNotNull(s.C(channel.FieldSettings), sqljson.Path("proxy"))).
			WriteString(" THEN COALESCE(").Join(path(channel.FieldSettings, "proxy", "type")).
			WriteString(", '') ELSE 'environment' END")
	}), "proxy_type").
		AppendSelectExprAs(path(channel.FieldSettings, "proxy", "url"), "proxy_url").
		AppendSelectExprAs(path(channel.FieldSettings, "axoEgress", "config", "isolation"), "isolation").
		AppendSelectExprAs(path(channel.FieldSettings, "axoEgress", "bindings"), "bindings").
		AppendSelectExprAs(path(channel.FieldCredentials, "apiKey"), "api_key").
		AppendSelectExprAs(path(channel.FieldCredentials, "apiKeys"), "api_keys").
		AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
			p := sqljson.Path("oauth", "access_token")
			b.WriteString("CASE WHEN ").Join(sqljson.ValueIsNotNull(s.C(channel.FieldCredentials), p)).
				WriteString(" AND LENGTH(").Join(path(channel.FieldCredentials, "oauth", "access_token")).
				WriteString(") > 0 THEN 1 ELSE 0 END")
		}), "oauth")
}

func (ch *exitChannelRecord) add(inv exitInventory, accounts map[int]exitEndpoint, envProxy func(string) string) error {
	creds := objects.ChannelCredentials{APIKey: ch.APIKey}
	if ch.OAuth {
		// Membership and disable records use this stable ref, never the token.
		creds.APIKey = objects.OAuthCredentialRef
	} else if len(ch.APIKeys) != 0 && json.Unmarshal(ch.APIKeys, &creds.APIKeys) != nil {
		return errExitInventory
	}
	var enabled []string
	if ch.Status == channel.StatusEnabled {
		var disabled []objects.DisabledAPIKey
		if len(ch.Disabled) != 0 && json.Unmarshal(ch.Disabled, &disabled) != nil {
			return errExitInventory
		}
		enabled = creds.GetEnabledCredentialRefs(disabled)
	}

	// A single channel may mention one endpoint in settings and again for
	// several keys. Only an enabled key's *effective* exit makes it active.
	members := make(map[exitEndpoint]bool)
	configured := exitProxyEndpoint(ch.ProxyURL)
	if configured.port != 0 {
		members[configured] = false
	}
	strict := ch.Isolation == IsolationStrict
	if strict {
		var bindings []objects.ChannelEgressBinding
		if len(ch.Bindings) != 0 && json.Unmarshal(ch.Bindings, &bindings) != nil {
			return errExitInventory
		}
		// Ignore removed keys and explicit unbinds; hash each distinct current
		// ref exactly as saved (whitespace is significant in a nonempty key).
		refs := make(map[string]bool)
		for _, ref := range creds.GetAllCredentialRefs() {
			refs[ref] = false
		}
		for _, ref := range enabled {
			refs[ref] = true
		}
		bound := make(map[string]exitEndpoint, len(bindings))
		for _, binding := range bindings {
			bound[binding.CredentialID] = accounts[binding.AccountID]
		}
		for ref, on := range refs {
			if strings.TrimSpace(ref) != "" {
				if ep := bound[CredentialID(ref)]; ep.port != 0 {
					members[ep] = members[ep] || on
				}
			}
		}
	} else {
		var effective exitEndpoint
		switch ch.ProxyType {
		case httpclient.ProxyTypeEnvironment:
			effective = exitProxyEndpoint(envProxy(ch.BaseURL))
		case httpclient.ProxyTypeURL:
			effective = configured
		}
		if effective.port != 0 {
			members[effective] = slices.ContainsFunc(enabled, func(ref string) bool { return strings.TrimSpace(ref) != "" })
		}
	}
	for ep, on := range members {
		row := inv.row(ep, strict)
		row.ChannelCount++
		if on {
			row.EnabledChannelCount++
		}
	}
	return nil
}

// Publish only a snapshot that brackets the single DB read with the same
// account exits. Don't hold the store lock while waiting for a DB connection:
// a channel-creation transaction can itself be waiting to publish an account.
func (s *runtimeStore) exitProxyURLs() map[int]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	urls := make(map[int]string, len(s.state.Accounts))
	for id := range s.state.Accounts {
		urls[id] = s.state.Accounts[id].ProxyURL
	}
	return urls
}

func (s *runtimeStore) sameExitProxyURLs(urls map[int]string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || len(urls) != len(s.state.Accounts) {
		return false
	}
	for id := range s.state.Accounts {
		if raw, ok := urls[id]; !ok || raw != s.state.Accounts[id].ProxyURL {
			return false
		}
	}
	return true
}

func (api restAPI) exitPortRows(ctx context.Context, managed, scoped map[int]bool) ([]exitPortRow, error) {
	var proc fs.FS
	if runtime.GOOS == "linux" {
		proc = os.DirFS("/proc/net")
	}
	return api.exitPortRowsFrom(ctx, managed, scoped, proc)
}

func (api restAPI) exitPortRowsFrom(ctx context.Context, managed, scoped map[int]bool, proc fs.FS) ([]exitPortRow, error) {
	s, err := activeStore()
	if err != nil || api.client == nil {
		return nil, errExitInventory
	}
	ctx, cancel := context.WithTimeout(ctx, restDBTimeout)
	defer cancel()
	urls := s.exitProxyURLs()
	var channels []exitChannelRecord
	err = api.client.Channel.Query().Where(channel.DeletedAtEQ(0), channel.StatusNEQ(channel.StatusArchived)).
		Select(channel.FieldStatus, channel.FieldBaseURL, channel.FieldDisabledAPIKeys).
		Modify(exitChannelColumns).Scan(ctx, &channels)
	if err != nil || !s.sameExitProxyURLs(urls) {
		return nil, errExitInventory
	}
	inv := make(exitInventory)
	for _, registry := range [2]map[int]bool{managed, scoped} {
		for p, trusted := range registry {
			if trusted && p > 0 && p <= 65535 && managed[p] != scoped[p] {
				inv.row(exitEndpoint{exitIPv4Loopback, uint16(p)}, false)
			}
		}
	}
	accounts := make(map[int]exitEndpoint, len(urls))
	for id, raw := range urls {
		if ep := exitProxyEndpoint(raw); ep.port != 0 {
			accounts[id] = ep
			inv.row(ep, true).AccountCount++
		}
	}
	for i := range channels {
		if err := channels[i].add(inv, accounts, environmentProxyURL); err != nil {
			return nil, errExitInventory
		}
	}
	listeners := readExitListeners(ctx, proc, inv)
	if ctx.Err() != nil {
		return nil, errExitInventory
	}
	rows := make([]exitPortRow, 0, len(inv))
	for port, g := range inv {
		for addr, row := range g.rows {
			row.Listener = listeners.state(addr, port)
			switch {
			// Scoped selection applies only to approved ordinary HTTPS destinations,
			// not to fixed account traffic or to another loopback address.
			case addr == exitIPv4Loopback && scoped[int(port)] && !managed[int(port)]:
				row.Control = "scoped"
			case g.fixed:
				row.Control = "account_fixed"
			case len(g.rows) == 1 && addr == exitIPv4Loopback && managed[int(port)] && !scoped[int(port)]:
				row.Control = "managed"
			default:
				row.Control = "unmanaged"
			}
			rows = append(rows, *row)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Port == rows[j].Port {
			return rows[i].Address < rows[j].Address
		}
		return rows[i].Port < rows[j].Port
	})
	return rows, nil
}

func (api restAPI) listExitPorts(managed, scoped map[int]bool) gin.HandlerFunc {
	managed, scoped = maps.Clone(managed), maps.Clone(scoped)
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		rows, err := api.exitPortRows(c.Request.Context(), managed, scoped)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "unavailable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ports": rows})
	}
}

type exitListeners struct {
	bound     map[netip.AddrPort]bool
	tcp, tcp6 bool // complete tables; required to make a negative assertion
}

func readExitListeners(ctx context.Context, proc fs.FS, inv exitInventory) exitListeners {
	var l exitListeners
	if proc == nil || len(inv) == 0 {
		return l
	}
	l.bound = make(map[netip.AddrPort]bool)
	l.tcp = l.readTable(ctx, proc, "tcp", 4, inv)
	l.tcp6 = l.readTable(ctx, proc, "tcp6", 16, inv)
	return l
}

func (l *exitListeners) readTable(ctx context.Context, proc fs.FS, name string, size int, inv exitInventory) bool {
	f, err := proc.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	if !s.Scan() {
		return false
	}
	header := strings.Fields(s.Text())
	if len(header) < 4 || header[0] != "sl" || header[1] != "local_address" || (header[2] != "rem_address" && header[2] != "remote_address") || header[3] != "st" {
		return false
	}
	complete := true
	for s.Scan() {
		if ctx.Err() != nil {
			return false
		}
		var fields [4][]byte
		i := 0
		for field := range bytes.FieldsSeq(s.Bytes()) {
			fields[i] = field
			i++
			if i == len(fields) {
				break
			}
		}
		st, err := strconv.ParseUint(string(fields[3]), 16, 8)
		if err != nil || len(fields[3]) != 2 {
			complete = false
			continue
		}
		if st != 0x0a { // TCP_LISTEN, not an established socket's local/remote port
			continue
		}
		ap, ok := exitProcAddress(fields[1], size)
		if !ok {
			complete = false
		} else if inv[ap.Port()] != nil && (ap.Addr().IsLoopback() || ap.Addr().IsUnspecified()) {
			l.bound[ap] = true
		}
	}
	return complete && s.Err() == nil
}

// procfs prints each network-order 32-bit word in native integer order, also
// for tcp6. Reversing an entire IPv6 address (or assuming little endian) is wrong.
func exitProcAddress(field []byte, size int) (netip.AddrPort, bool) {
	if len(field) != 2*size+5 || field[2*size] != ':' {
		return netip.AddrPort{}, false
	}
	port, err := strconv.ParseUint(string(field[2*size+1:]), 16, 16)
	if err != nil || port == 0 {
		return netip.AddrPort{}, false
	}
	var raw [16]byte
	for off := 0; off < size; off += 4 {
		word, err := strconv.ParseUint(string(field[2*off:2*off+8]), 16, 32)
		if err != nil {
			return netip.AddrPort{}, false
		}
		binary.NativeEndian.PutUint32(raw[off:], uint32(word))
	}
	addr, _ := netip.AddrFromSlice(raw[:size])
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)), true
}

func (l exitListeners) state(addr netip.Addr, port uint16) string {
	has := func(a netip.Addr) bool { return l.bound[netip.AddrPortFrom(a, port)] }
	localhost := !addr.IsValid()
	addr = addr.Unmap()
	if localhost || addr.Is6() {
		if has(netip.IPv6Loopback()) || has(netip.IPv6Unspecified()) {
			return "listening"
		}
	}
	if localhost || addr.Is4() {
		if localhost {
			addr = exitIPv4Loopback
		}
		if has(addr) || has(netip.IPv4Unspecified()) {
			return "listening"
		}
		// :: might also accept IPv4, but procfs does not report IPV6_V6ONLY.
		// tcp6 can also contain explicit IPv4-mapped listeners.
		if !l.tcp || has(netip.IPv6Unspecified()) {
			return "unknown"
		}
	}
	if !l.tcp6 {
		return "unknown"
	}
	return "not_listening"
}
