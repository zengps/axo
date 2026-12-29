package axo

import (
	"context"
	"net/http"
	"sort"
	"strconv"

	"entgo.io/ent/dialect"
	"github.com/gin-gonic/gin"
)

type channelExitPresetOption struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type channelExitAccountOption struct {
	ID            int     `json:"id"`
	Name          string  `json:"name"`
	Site          string  `json:"site"`
	ExitURL       *string `json:"exitURL"`
	ChannelIDs    []int   `json:"channelIDs"`
	BindingCount  int     `json:"bindingCount"`
	Revision      string  `json:"revision"`
	EditSupported bool    `json:"editSupported"`
}

type channelExitProfileOption struct {
	ID     string `json:"id"`
	Family string `json:"family"`
}

type channelExitOptionList struct {
	Presets  []channelExitPresetOption  `json:"presets"`
	Accounts []channelExitAccountOption `json:"accounts"`
	Profiles []channelExitProfileOption `json:"profiles"`
}

// No /state payload, health check, provider keys, transport identity, or other
// instance's settings cache. Plain channel creation never needs this route.
func (api restAPI) channelExitOptions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	s := restStore(c)
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), restDBTimeout)
	defer cancel()
	presets, err := savedExitPresets(ctx, api.client)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "could not load account exit presets"})
		return
	}
	used := make(profileUsage)
	refs, _, err := scanAccountExitReferences(ctx, api.client, 0, used)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "could not load account exit references"})
		return
	}
	scope := localAccountExitScope()
	view := channelExitOptionList{Presets: make([]channelExitPresetOption, 0, len(presets)), Profiles: []channelExitProfileOption{}}
	count := make(map[string]int, len(presets))
	for _, p := range presets {
		count[p.URL]++
	}
	for _, p := range presets {
		if count[p.URL] == 1 && scope.selectable(p.URL) {
			view.Presets = append(view.Presets, channelExitPresetOption{Name: exitOptionLabel(p.Name, "未命名出口", p.Username, p.Password), URL: p.URL})
		}
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account exit store unavailable"})
		return
	}
	view.Accounts = make([]channelExitAccountOption, 0, len(s.state.Accounts))
	sqlite := api.client.Driver().Dialect() == dialect.SQLite
	for _, account := range s.state.Accounts {
		bound := refs[account.ID]
		a := channelExitAccountOption{ID: account.ID, ChannelIDs: []int{}, BindingCount: len(bound), Revision: accountExitRevision(s.salt, account, bound), EditSupported: sqlite}
		var username, password string
		if u, ok := parseAccountExitEndpoint(account.ProxyURL); ok {
			if u.User != nil {
				username = u.User.Username()
				password, _ = u.User.Password()
			}
			if scope.allows(u) {
				endpoint := accountExitWithoutAuth(account.ProxyURL)
				a.ExitURL = &endpoint
			}
		}
		a.Name = exitOptionLabel(account.Name, "账号 "+strconv.Itoa(account.ID), username, password)
		a.Site = exitOptionLabel(account.Site, "", username, password)
		seen := make(map[int]bool, len(bound))
		for _, ref := range bound {
			if ref.Archived {
				a.EditSupported = false
			}
			if !seen[ref.ChannelID] {
				a.ChannelIDs = append(a.ChannelIDs, ref.ChannelID)
				seen[ref.ChannelID] = true
			}
		}
		sort.Ints(a.ChannelIDs)
		view.Accounts = append(view.Accounts, a)
	}
	catalog := s.catalog
	s.mu.RUnlock()
	sort.Slice(view.Accounts, func(i, j int) bool { return view.Accounts[i].ID < view.Accounts[j].ID })
	for _, profile := range used.visible(catalog.List()) {
		view.Profiles = append(view.Profiles, channelExitProfileOption{ID: profile.ID, Family: profile.Family})
	}
	c.JSON(http.StatusOK, view)
}
