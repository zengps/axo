package axo

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/llm/httpclient"
)

// Private resolver input to the health worker. Never marshal the proxy URI.
type proxyHealthTarget struct {
	ID       string
	Address  string
	ProxyURL string `json:"-"`
}

var errProxyHealthInventory = errors.New("proxy health inventory unavailable")

// A literal URL is a dial target. Explicit proxy presets take precedence over
// per-account or per-channel overrides sharing the same host:port.
type probeCatalog struct {
	rows       map[string]proxyHealthTarget
	fromPreset map[string]bool
}

func probeDNSHost(host string) bool {
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	if len(host) > 253 || len(labels) == 0 {
		return false
	}
	for _, s := range labels {
		if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
			return false
		}
		for i := range len(s) {
			ch := s[i]
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_') {
				return false
			}
		}
	}
	// Do not reinterpret abbreviated, octal or hexadecimal numeric IP aliases.
	last := labels[len(labels)-1]
	_, err := strconv.ParseUint(last, 0, 64)
	return err != nil && strings.Trim(last, "0123456789") != ""
}

func (c *probeCatalog) add(raw, user, pass string, localOnly bool) {
	if raw == "" || len(raw) > 4096 || raw != strings.TrimSpace(raw) {
		return
	}
	u, err := parseRESTProxy(raw)
	if err != nil {
		return
	}
	host := strings.ToLower(u.Hostname())
	ip, err := netip.ParseAddr(host)
	isIP := err == nil
	if isIP {
		if ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.Unmap().IsLinkLocalUnicast() {
			return
		}
		host = ip.String()
	} else if !probeDNSHost(host) || strings.HasPrefix(u.Host, "[") {
		return
	}
	if host == "localhost." {
		host = "localhost"
	}
	referenceOnly := localOnly && host != "localhost" && !(isIP && ip.Unmap().IsLoopback())
	port := 1080
	switch u.Scheme {
	case "http":
		port = 80
	case "https":
		port = 443
	}
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p) // bounded by parseRESTProxy
	}
	if referenceOnly {
		return
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if u.User != nil && user == "" && pass == "" {
		pw, _ := u.User.Password()
		user, pass = u.User.Username(), pw
	}
	u.Host, u.Path, u.RawPath, u.User = addr, "", "", nil
	if user != "" || pass != "" {
		u.User = url.UserPassword(user, pass)
	}
	via := u.String()
	if c.rows == nil {
		c.rows = make(map[string]proxyHealthTarget)
	}
	if c.fromPreset == nil {
		c.fromPreset = make(map[string]bool)
	}
	if !localOnly {
		if !c.fromPreset[addr] {
			c.rows[addr] = proxyHealthTarget{Address: addr, ProxyURL: via}
			c.fromPreset[addr] = true
		}
		return
	}
	if existing, ok := c.rows[addr]; !ok || existing.ProxyURL == "" {
		c.rows[addr] = proxyHealthTarget{Address: addr, ProxyURL: via}
	}
}

func (c *probeCatalog) targets(salt []byte) []proxyHealthTarget {
	rows := make([]proxyHealthTarget, 0, len(c.rows))
	mac := hmac.New(sha256.New, salt)
	for _, row := range c.rows {
		if row.ProxyURL == "" {
			continue
		}
		mac.Reset()
		mac.Write([]byte("axo:proxy-health:v1\x00"))
		mac.Write([]byte(row.Address))
		mac.Write([]byte{0})
		mac.Write([]byte(row.ProxyURL))
		var digest [sha256.Size]byte
		row.ID = hex.EncodeToString(mac.Sum(digest[:0])[:16])
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Address < rows[j].Address })
	return rows
}

func (api restAPI) proxyHealthTargets(ctx context.Context) ([]proxyHealthTarget, error) {
	s, err := activeStore()
	if err != nil || api.client == nil || len(s.salt) == 0 {
		return nil, errProxyHealthInventory
	}
	ctx, cancel := context.WithTimeout(ctx, restDBTimeout)
	defer cancel()
	c := probeCatalog{rows: make(map[string]proxyHealthTarget), fromPreset: make(map[string]bool)}
	accounts := s.exitProxyURLs()
	// The service's proxy preset record. Select no other system values.
	presets, err := api.client.System.Query().Where(system.KeyEQ("system_proxy_presets"), system.DeletedAtEQ(0)).Select(system.FieldValue).Only(ctx)
	switch {
	case err == nil:
		var entries []struct{ URL, Username, Password string }
		if json.Unmarshal([]byte(presets.Value), &entries) != nil {
			return nil, errProxyHealthInventory
		}
		for _, p := range entries {
			c.add(p.URL, p.Username, p.Password, false)
		}
	case !ent.IsNotFound(err):
		return nil, errProxyHealthInventory
	}
	for _, raw := range accounts {
		c.add(raw, "", "", true)
	}
	// Only project proxy settings; never select provider keys, OAuth, request
	// headers, cookies or model credentials for network diagnostics.
	var channels []struct {
		BaseURL   string `sql:"base_url"`
		Proxy     []byte `sql:"proxy"`
		Isolation string `sql:"isolation"`
	}
	err = api.client.Channel.Query().Where(channel.DeletedAtEQ(0), channel.StatusNEQ(channel.StatusArchived)).
		Select(channel.FieldBaseURL).Modify(func(sel *sql.Selector) {
		sel.AppendSelectExprAs(sqljson.ValuePath(sel.C(channel.FieldSettings), sqljson.Path("proxy")), "proxy").
			AppendSelectExprAs(sqljson.ValuePath(sel.C(channel.FieldSettings), sqljson.Path("axoEgress", "config", "isolation"), sqljson.Unquote(true)), "isolation")
	}).Scan(ctx, &channels)
	if err != nil || !s.sameExitProxyURLs(accounts) {
		return nil, errProxyHealthInventory
	}
	for _, ch := range channels {
		var p *httpclient.ProxyConfig
		if len(ch.Proxy) != 0 && json.Unmarshal(ch.Proxy, &p) != nil {
			return nil, errProxyHealthInventory
		}
		switch {
		case p != nil && p.Type == httpclient.ProxyTypeURL:
			c.add(p.URL, p.Username, p.Password, true)
		case ch.Isolation != IsolationStrict && (p == nil || p.Type == httpclient.ProxyTypeEnvironment):
			c.add(environmentProxyURL(ch.BaseURL), "", "", true)
		}
	}
	return c.targets(s.salt), nil
}
