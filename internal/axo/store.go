package axo

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tidwall/sjson"
	"os"
	"path/filepath"
	"sync"

	"github.com/looplj/axonhub/internal/egress/plainstats"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ingress/omp"
)

var ErrNotInitialized = errors.New("axo runtime is not initialized")

type Account struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Site string `json:"site"`
	// DisplayGroup only organizes the UI; empty keeps the real site as its default heading.
	DisplayGroup string `json:"display_group,omitempty"`
	ProxyURL     string `json:"proxy_url"`
	Remark       string `json:"remark"`
}

type storedAccount struct {
	Account
	ClaudeNamespace string `json:"claude_namespace"`
	CodexNamespace  string `json:"codex_namespace"`
}

type diskState struct {
	Version                int                   `json:"version"`
	NextAccountID          int                   `json:"next_account_id"`
	Accounts               map[int]storedAccount `json:"accounts"`
	LegacyChannels         json.RawMessage       `json:"channels,omitempty"` // migration input only; never read by runtime
	APIKeyProfiles         map[int]string        `json:"api_key_profiles"`
	EgressSettingsMigrated bool                  `json:"egress_settings_migrated,omitempty"`
}

type runtimeStore struct {
	mu                  sync.RWMutex
	stateDir            string
	duduAdmission       *duduAdmission // one site-wide lane for all executors in this instance
	path                string
	state               diskState
	raw                 []byte
	salt                []byte
	catalog             *profiles.Catalog
	profileSamples      map[string]plainstats.Capture // immutable startup measurements
	profileViewMu       sync.Mutex
	profileViewCache    map[string]profileViewCacheEntry
	registry            *registry.Registry
	auxRegistry         *registry.Registry
	proxyHealth         *proxyHealthService
	traffic             *trafficLedger
	ipStats             *ipStatsLedger
	closed              bool
	nextAccountID       int
	accountTransactions map[*ent.Tx][]storedAccount
}

var current struct {
	sync.RWMutex
	store *runtimeStore
}

// Initialize accepts an explicit absolute directory. Identity files never inherit
// another installation's working directory; axo.json sits beside this directory.
// Repeating the same active directory is idempotent. Switching requires Shutdown.
func Initialize(stateDir string) error {
	if !filepath.IsAbs(stateDir) {
		return errors.New("axo stateDir must be an explicit absolute path")
	}
	stateDir = filepath.Clean(stateDir)
	current.Lock()
	defer current.Unlock()
	if current.store != nil {
		if current.store.stateDir == stateDir {
			return nil
		}
		return errors.New("axo is already initialized with another state directory")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	catalog, err := profiles.Load(stateDir)
	if err != nil {
		return fmt.Errorf("load axo profiles: %w", err)
	}
	salt, err := omp.LoadSalt(filepath.Join(stateDir, "omp-device-salt"))
	if err != nil {
		return fmt.Errorf("load axo OMP salt: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	s := &runtimeStore{stateDir: stateDir, path: filepath.Join(filepath.Dir(stateDir), "axo.json"), salt: salt, catalog: catalog}
	s.duduAdmission = newDuduAdmission(stateDir)
	s.state = diskState{Version: 1, NextAccountID: 1, Accounts: map[int]storedAccount{}, APIKeyProfiles: map[int]string{}}
	data, err := os.ReadFile(s.path)
	s.raw = data
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(data, &s.state); err != nil {
			return fmt.Errorf("decode axo.json: %w", err)
		}
		if s.state.Version != 1 {
			return fmt.Errorf("unsupported axo.json version %d", s.state.Version)
		}
		if s.state.Accounts == nil || s.state.APIKeyProfiles == nil {
			return errors.New("axo.json maps must not be null")
		}
		for id, a := range s.state.Accounts {
			if id != a.ID || id < 1 || a.ClaudeNamespace == "" || a.CodexNamespace == "" {
				return fmt.Errorf("invalid persisted account %d", id)
			}
			if err := normalizeAccount(&a.Account); err != nil {
				return fmt.Errorf("account %d: %w", id, err)
			}
			if id >= s.state.NextAccountID {
				s.state.NextAccountID = id + 1
			}
		}
		for id, profile := range s.state.APIKeyProfiles {
			if id < 1 || (profile != "omp" && profile != "default") {
				return errors.New("invalid persisted API key client profile")
			}
		}
	} else if err := s.saveLocked(s.state); err != nil {
		return err
	}
	helper := filepath.Join(filepath.Dir(executable), "codex_xport.exe")
	plainstats.Measure(helper)
	s.profileSamples = measureUTLSProfiles(catalog.List())
	s.registry = registry.New(registry.PersonaFactory(stateDir, helper))
	s.auxRegistry = registry.New(registry.PersonaFactory(stateDir, helper))
	s.traffic = openTrafficLedger(filepath.Join(filepath.Dir(stateDir), "proxy-traffic.json"))
	s.ipStats = openIPStatsLedger(filepath.Join(filepath.Dir(stateDir), "proxy-ip-stats.json"))
	current.store = s
	return nil
}

func activeStore() (*runtimeStore, error) {
	current.RLock()
	s := current.store
	current.RUnlock()
	if s == nil {
		return nil, ErrNotInitialized
	}
	return s, nil
}

func Initialized() bool { _, err := activeStore(); return err == nil }

func Shutdown() {
	current.Lock()
	s := current.store
	current.store = nil
	current.Unlock()
	if s != nil {
		s.mu.Lock()
		health := s.proxyHealth
		s.closed = true
		s.registry.Close()
		s.auxRegistry.Close()
		s.mu.Unlock()
		if health != nil {
			health.stop()
		}
		s.traffic.stop()
		s.ipStats.stop()
	}
}

func ClientProfile(id int) string {
	s, err := activeStore()
	if err != nil {
		return "default"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.APIKeyProfiles[id] == "omp" {
		return "omp"
	}
	return "default"
}

func OMPSalt() ([]byte, error) {
	s, err := activeStore()
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), s.salt...), nil
}

// saveLocked commits a complete candidate snapshot before publishing it in memory.
// The temporary file is in the destination directory, so rename is same-volume.
func (s *runtimeStore) saveLocked(next diskState) error {
	if s.closed {
		return ErrNotInitialized
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if len(s.raw) != 0 {
		var previous, candidate map[string]json.RawMessage
		old, err := json.Marshal(s.state)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(old, &previous); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &candidate); err != nil {
			return err
		}
		data = append([]byte(nil), s.raw...)
		for key, value := range candidate {
			var compact bytes.Buffer
			if err := json.Compact(&compact, value); err != nil {
				return err
			}
			if bytes.Equal(previous[key], compact.Bytes()) {
				continue
			}
			data, err = sjson.SetRawBytes(data, key, compact.Bytes())
			if err != nil {
				return err
			}
		}
		for key := range previous {
			if _, present := candidate[key]; !present {
				data, err = sjson.DeleteBytes(data, key)
				if err != nil {
					return err
				}
			}
		}
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".axo-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		return err
	}
	s.state = next
	s.raw = data
	return nil
}

func cloneState(state diskState) diskState {
	next := state
	next.LegacyChannels = append(json.RawMessage(nil), state.LegacyChannels...)
	next.Accounts = make(map[int]storedAccount, len(state.Accounts))
	for id, a := range state.Accounts {
		next.Accounts[id] = a
	}
	next.APIKeyProfiles = make(map[int]string, len(state.APIKeyProfiles))
	for id, profile := range state.APIKeyProfiles {
		next.APIKeyProfiles[id] = profile
	}
	return next
}

// clearLegacyChannels drops the legacy disk channel map after its settings have
// been committed to and read back from the host database.
func (s *runtimeStore) clearLegacyChannels() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.EgressSettingsMigrated && len(s.state.LegacyChannels) == 0 {
		return nil
	}
	next := cloneState(s.state)
	next.LegacyChannels = nil
	next.EgressSettingsMigrated = true
	return s.saveLocked(next)
}

func (s *runtimeStore) legacyChannels() json.RawMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append(json.RawMessage(nil), s.state.LegacyChannels...)
}
