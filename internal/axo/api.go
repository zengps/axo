package axo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

const restDBTimeout = 3 * time.Second
const restExitTimeout = 15 * time.Second

var restDatabase struct {
	sync.RWMutex
	client   *ent.Client
	channels func() []*ent.Channel
}

// SetEnabledChannelProvider lets the server supply its in-memory enabled channel
// cache to AnyKeys, avoiding a SQLite scan on every OMP /v1/messages request.
func SetEnabledChannelProvider(provider func() []*ent.Channel) {
	restDatabase.Lock()
	restDatabase.channels = provider
	restDatabase.Unlock()
}

type ChannelEgressUpdater func(context.Context, int, objects.ChannelEgressSettings, *[]objects.OverrideOperation) (*ent.Channel, error)
type ChannelAPIFormats func(*ent.Channel) []string

type restAPI struct {
	client            *ent.Client
	updateEgress      ChannelEgressUpdater
	channelAPIFormats ChannelAPIFormats
}

type restAccountInput struct {
	Name         string  `json:"name"`
	Site         string  `json:"site"`
	DisplayGroup *string `json:"display_group,omitempty"`
	ProxyURL     string  `json:"proxy_url"`
	Remark       string  `json:"remark"`
}

func (input restAccountInput) account(id int) Account {
	account := Account{ID: id, Name: input.Name, Site: input.Site, ProxyURL: input.ProxyURL, Remark: input.Remark}
	if input.DisplayGroup != nil {
		account.DisplayGroup = *input.DisplayGroup
	}
	return account
}

// RegisterRoutes adds the owner-only surface to the host's JWT-protected group.
// Its DB reference is also the sole source for the pre-selection Any identity.
func RegisterRoutes(group *gin.RouterGroup, client *ent.Client, updater ChannelEgressUpdater, formats ChannelAPIFormats) {
	restDatabase.Lock()
	restDatabase.client = client
	restDatabase.channels = nil
	restDatabase.Unlock()
	api := restAPI{client: client, updateEgress: updater, channelAPIFormats: formats}
	group.Use(restOwner)
	registerProxyHealthRoutes(group, api)
	group.GET("/proxy-traffic", api.proxyTraffic)
	group.GET("/proxy-ip-stats", api.proxyIPStats)
	exits := newExitPortControls(configuredExitControllers(), api.exitPortRows)
	group.GET("/exit-ports", api.listExitPorts(exits.managed, exits.scoped))
	group.GET("/exit-ports/:port/node", exits.get)
	group.POST("/exit-ports/:port/select", exits.selectNode)
	group.GET("/state", api.state)
	group.GET("/channel-exit-options", api.channelExitOptions)
	group.GET("/status", api.status)
	group.POST("/accounts", api.createAccount)
	group.PUT("/accounts/:id", api.updateAccount)
	group.PUT("/accounts/:id/exit-preset", api.setAccountExitPreset)
	group.DELETE("/accounts/:id", api.deleteAccount)
	group.POST("/account-groups/rename", api.renameAccountGroup)
	group.PUT("/accounts/:id/display-group", api.moveAccountGroup)
	group.PUT("/channels/:id", api.updateChannel)
	group.GET("/api-key-profiles", api.apiKeyProfiles)
	group.PUT("/api-key-profiles/:id", api.updateAPIKeyProfile)
	group.POST("/accounts/:id/check-exit", api.checkExit)
}

func restOwner(c *gin.Context) {
	owner, ok := contexts.GetUser(c.Request.Context())
	if !ok || owner == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	if !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "an activated system owner is required"})
		return
	}
	c.Next()
}

func restStore(c *gin.Context) *runtimeStore {
	store, err := activeStore()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "axo runtime is not initialized"})
		return nil
	}
	return store
}

func restID(c *gin.Context) (int, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id must be a positive integer"})
		return 0, false
	}
	return id, true
}

func restDecode(c *gin.Context, input any) bool {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON request or unknown fields"})
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "request must contain exactly one JSON object"})
		return false
	}
	return true
}

func (api restAPI) channels(ctx context.Context) ([]*ent.Channel, error) {
	if api.client == nil {
		return nil, errors.New("database unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, restDBTimeout)
	defer cancel()
	return api.client.Channel.Query().Where(channel.DeletedAtEQ(0), channel.StatusNEQ(channel.StatusArchived)).Order(channel.ByID()).All(ctx)
}

func (api restAPI) channel(c *gin.Context, id int) *ent.Channel {
	if api.client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return nil
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), restDBTimeout)
	defer cancel()
	ch, err := api.client.Channel.Query().Where(channel.IDEQ(id), channel.DeletedAtEQ(0), channel.StatusNEQ(channel.StatusArchived)).Only(ctx)
	if ent.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
		return nil
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load channel"})
		return nil
	}
	return ch
}

func (api restAPI) state(c *gin.Context) {
	s := restStore(c)
	if s == nil {
		return
	}
	channels, err := api.channels(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load channels"})
		return
	}
	view := s.restStateView(channels)
	if api.channelAPIFormats != nil {
		for i, ch := range channels {
			view.Channels[i].APIFormats = api.channelAPIFormats(ch)
		}
	}
	c.JSON(http.StatusOK, view)
}

func (api restAPI) status(c *gin.Context) {
	s := restStore(c)
	if s == nil {
		return
	}
	channels, err := api.channels(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load channels"})
		return
	}
	view := s.restStatusView(channels)
	c.JSON(http.StatusOK, view)
}

func (api restAPI) createAccount(c *gin.Context) {
	s := restStore(c)
	if s == nil {
		return
	}
	var input restAccountInput
	if !restDecode(c, &input) {
		return
	}
	account := input.account(0)
	if err := normalizeAccount(&account); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	claude, err := uuid.NewRandom()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create account identity"})
		return
	}
	codex, err := uuid.NewRandom()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create account identity"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	account.ID = s.reserveAccountIDLocked()
	next.NextAccountID = account.ID + 1
	next.Accounts[account.ID] = storedAccount{Account: account, ClaudeNamespace: claude.String(), CodexNamespace: codex.String()}
	if err := s.saveLocked(next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save account"})
		return
	}
	c.JSON(http.StatusCreated, publicAccount(account))
}

func (api restAPI) updateAccount(c *gin.Context) {
	id, ok := restID(c)
	if !ok {
		return
	}
	s := restStore(c)
	if s == nil {
		return
	}
	var input restAccountInput
	if !restDecode(c, &input) {
		return
	}
	account := input.account(id)
	if err := normalizeAccount(&account); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	channels, err := api.channels(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load channels"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, exists := s.state.Accounts[id]
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
		return
	}
	// Old forms send the displayed URL when editing metadata. A matching
	// redacted endpoint (even a blank projection of an unsafe legacy value)
	// never authorizes dropping the underlying address or authentication.
	if stored.ProxyURL != "" && account.ProxyURL == publicAccount(stored.Account).ProxyURL {
		account.ProxyURL = stored.ProxyURL
	}
	// Older callers omit display_group; only an explicit empty string restores site grouping.
	if input.DisplayGroup == nil {
		account.DisplayGroup = stored.DisplayGroup
	}
	next := cloneState(s.state)
	if account.ProxyURL == "" {
		for _, ch := range channels {
			if ChannelConfigFor(ch).Isolation != "strict" {
				continue
			}
			for digest, bound := range channelBindings(ch) {
				if bound == id && restCredentialIDs(ch)[digest] {
					c.JSON(http.StatusConflict, gin.H{"error": "cannot remove the explicit exit of an account bound to a strict channel"})
					return
				}
			}
		}
	}
	stored.Account = account // Identity namespaces are immutable and never decoded from HTTP.
	next.Accounts[id] = stored
	if err := s.saveLocked(next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save account"})
		return
	}
	c.JSON(http.StatusOK, publicAccount(account))
}

// Display groups are derived from account metadata, never independent identity records.
// Renaming takes the displayed member IDs, so a title collision only merges the view.
func (api restAPI) renameAccountGroup(c *gin.Context) {
	var input struct {
		AccountIDs   []int  `json:"account_ids"`
		DisplayGroup string `json:"display_group"`
	}
	if !restDecode(c, &input) {
		return
	}
	input.DisplayGroup = strings.TrimSpace(input.DisplayGroup)
	if len(input.AccountIDs) == 0 || input.DisplayGroup == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "account_ids and a non-empty display_group are required"})
		return
	}
	setAccountDisplayGroup(c, input.AccountIDs, input.DisplayGroup)
}

func (api restAPI) moveAccountGroup(c *gin.Context) {
	id, ok := restID(c)
	if !ok {
		return
	}
	var input struct {
		DisplayGroup *string `json:"display_group"`
	}
	if !restDecode(c, &input) {
		return
	}
	if input.DisplayGroup == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "display_group is required; use an empty string for the site default"})
		return
	}
	setAccountDisplayGroup(c, []int{id}, strings.TrimSpace(*input.DisplayGroup))
}

func setAccountDisplayGroup(c *gin.Context, ids []int, name string) {
	s := restStore(c)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[int]bool, len(ids))
	for _, id := range ids {
		if id < 1 || seen[id] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "account_ids must contain distinct positive IDs"})
			return
		}
		if _, exists := s.state.Accounts[id]; !exists {
			c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
			return
		}
		seen[id] = true
	}
	next := cloneState(s.state)
	accounts := make([]Account, 0, len(ids))
	for _, id := range ids {
		stored := next.Accounts[id]
		stored.DisplayGroup = name
		next.Accounts[id] = stored
		accounts = append(accounts, publicAccount(stored.Account))
	}
	// One atomic snapshot, with no channel writes, identity creation or proxy changes.
	if err := s.saveLocked(next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save display group"})
		return
	}
	c.JSON(http.StatusOK, accounts)
}

func (api restAPI) deleteAccount(c *gin.Context) {
	id, ok := restID(c)
	if !ok {
		return
	}
	s := restStore(c)
	if s == nil {
		return
	}
	channels, err := api.channels(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load channels"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.state.Accounts[id]; !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
		return
	}
	next := cloneState(s.state)
	for _, ch := range channels {
		for digest, bound := range channelBindings(ch) {
			if bound == id && restCredentialIDs(ch)[digest] {
				c.JSON(http.StatusConflict, gin.H{"error": "account is still bound to a channel credential"})
				return
			}
		}
	}
	delete(next.Accounts, id)
	if err := s.saveLocked(next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not delete account"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (api restAPI) updateChannel(c *gin.Context) {
	id, ok := restID(c)
	if !ok {
		return
	}
	s := restStore(c)
	if s == nil {
		return
	}
	var input struct {
		Config *struct {
			objects.ChannelEgressConfig
			NativeTurnRecovery *bool `json:"native_turn_recovery"`
		} `json:"config"`
		Bindings                 []objects.ChannelEgressBinding `json:"bindings"`
		DefaultAccountID         int                            `json:"default_account_id"`
		HeaderOverrideOperations *[]objects.OverrideOperation   `json:"header_override_operations"`
	}
	if !restDecode(c, &input) {
		return
	}
	if input.Config == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "config is required"})
		return
	}
	ch := api.channel(c, id)
	if ch == nil {
		return
	}
	egress := objects.ChannelEgressSettings{Config: input.Config.ChannelEgressConfig, Bindings: input.Bindings, DefaultAccountID: input.DefaultAccountID}
	egress.Config.NativeTurnRecoveryInput = input.Config.NativeTurnRecovery
	if api.updateEgress == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "host channel updater is unavailable"})
		return
	}
	updated, err := api.updateEgress(c.Request.Context(), id, egress, input.HeaderOverrideOperations)
	if err != nil {
		if updated == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.mu.RLock()
	view := restChannelView(updated, s.state.Accounts)
	s.mu.RUnlock()
	if api.channelAPIFormats != nil {
		view.APIFormats = api.channelAPIFormats(updated)
	}
	c.JSON(http.StatusOK, view)
}

func (api restAPI) apiKeyProfiles(c *gin.Context) {
	s := restStore(c)
	if s == nil {
		return
	}
	if api.client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), restDBTimeout)
	defer cancel()
	keys, err := api.client.APIKey.Query().Where(apikey.DeletedAtEQ(0), apikey.StatusNEQ(apikey.StatusArchived)).Select(apikey.FieldID, apikey.FieldName).Order(apikey.ByID()).All(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load API keys"})
		return
	}
	views := make([]APIKeyProfileView, 0, len(keys))
	s.mu.RLock()
	for _, key := range keys {
		profile := s.state.APIKeyProfiles[key.ID]
		if profile != "omp" {
			profile = "default"
		}
		views = append(views, APIKeyProfileView{ID: key.ID, Name: key.Name, ClientProfile: profile})
	}
	s.mu.RUnlock()
	c.JSON(http.StatusOK, views)
}

func (api restAPI) updateAPIKeyProfile(c *gin.Context) {
	id, ok := restID(c)
	if !ok {
		return
	}
	s := restStore(c)
	if s == nil {
		return
	}
	var input struct {
		ClientProfile string `json:"client_profile"`
	}
	if !restDecode(c, &input) {
		return
	}
	if input.ClientProfile != "default" && input.ClientProfile != "omp" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "client_profile must be default or omp"})
		return
	}
	if api.client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), restDBTimeout)
	defer cancel()
	key, err := api.client.APIKey.Query().Where(apikey.IDEQ(id), apikey.DeletedAtEQ(0), apikey.StatusNEQ(apikey.StatusArchived)).Select(apikey.FieldID, apikey.FieldName).Only(ctx)
	if ent.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "API key not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load API key"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	next.APIKeyProfiles[id] = input.ClientProfile
	if err := s.saveLocked(next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save client profile"})
		return
	}
	c.JSON(http.StatusOK, APIKeyProfileView{ID: id, Name: key.Name, ClientProfile: input.ClientProfile})
}

// Construction is separately testable without sending the manual probe.
func restExitClient(raw string) (*http.Client, error) {
	if raw == "" {
		return nil, errors.New("account requires an explicit proxy for an exit check")
	}
	if err := restValidateProxy(raw); err != nil {
		return nil, err
	}
	client := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: raw}).GetNativeClient()
	client.Timeout = restExitTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, nil
}

type restExitResult struct {
	IP         string `json:"ip"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

func (api restAPI) checkExit(c *gin.Context) {
	id, ok := restID(c)
	if !ok {
		return
	}
	s := restStore(c)
	if s == nil {
		return
	}
	s.mu.RLock()
	account, exists := s.state.Accounts[id]
	s.mu.RUnlock()
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
		return
	}
	client, err := restExitClient(account.ProxyURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, restExitResult{Error: err.Error()})
		return
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(c.Request.Context(), restExitTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org?format=json", nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, restExitResult{Error: "could not create exit check"})
		return
	}
	started := time.Now()
	fail := func(status int, message string) {
		c.JSON(status, restExitResult{DurationMS: time.Since(started).Milliseconds(), Error: message})
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			fail(http.StatusGatewayTimeout, "exit check timed out")
		} else {
			fail(http.StatusBadGateway, "exit check failed through the explicit account proxy")
		}
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		fail(http.StatusBadGateway, "exit check returned an unsuccessful response (redirects are not followed)")
		return
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	var result struct {
		IP string `json:"ip"`
	}
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &result) != nil || net.ParseIP(result.IP) == nil {
		fail(http.StatusBadGateway, "exit check returned an invalid IP response")
		return
	}
	c.JSON(http.StatusOK, restExitResult{IP: result.IP, DurationMS: time.Since(started).Milliseconds()})
}

// AnyKeys is a pre-selection estimate, not the eventually selected credential.
// Failure or ambiguity intentionally causes the OMP ingress to use session scope.
// The configured gate is authoritative; URLs and channel names are never guessed.
func AnyKeys() []string {
	restDatabase.RLock()
	client := restDatabase.client
	provider := restDatabase.channels
	restDatabase.RUnlock()

	var channels []*ent.Channel
	if provider != nil {
		channels = provider()
		if len(channels) > 1 {
			ordered := make([]*ent.Channel, len(channels))
			copy(ordered, channels)
			slices.SortFunc(ordered, func(a, b *ent.Channel) int {
				return cmp.Compare(a.ID, b.ID)
			})
			channels = ordered
		}
	} else {
		if client == nil {
			return []string{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), restDBTimeout)
		defer cancel()
		var err error
		channels, err = authz.RunWithSystemBypass(ctx, "axo-any-identity-keys", func(bypassCtx context.Context) ([]*ent.Channel, error) {
			return client.Channel.Query().
				Where(channel.DeletedAtEQ(0), channel.StatusEQ(channel.StatusEnabled)).
				Select(channel.FieldID, channel.FieldSettings, channel.FieldCredentials, channel.FieldDisabledAPIKeys).
				Order(channel.ByID()).
				All(bypassCtx)
		})
		if err != nil {
			return []string{}
		}
	}

	keys := []string{}
	seen := make(map[string]bool)
	for _, ch := range channels {
		if ch == nil || ChannelConfigFor(ch).Gate != "any" {
			continue
		}
		for _, key := range ch.Credentials.GetEnabledCredentialRefs(ch.DisabledAPIKeys) {
			if key == "" || key == objects.OAuthCredentialRef || seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}
