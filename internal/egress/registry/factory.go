package registry

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/looplj/axonhub/internal/egress/claude"
	"github.com/looplj/axonhub/internal/egress/codex"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/wire"
)

// CheckPersonaPlatform keeps Windows SChannel personas on their supported host.
func CheckPersonaPlatform(persona string) error {
	if persona == egress.KindCodexCLI && runtime.GOOS != "windows" {
		if runtime.GOOS == "linux" {
			return fmt.Errorf("codex-cli persona requires Windows SChannel for Windows profiles; on Linux select a portable uTLS Codex profile or list a confirmed ordinary Responses API channel in %s for standard HTTPS (otherwise save disabled only)", StandardHTTPSChannelsEnv)
		}
		return fmt.Errorf("codex-cli persona requires Windows SChannel; runtime backend is unavailable on %s (save disabled only)", runtime.GOOS)
	}
	return nil
}

// CheckPersonaRuntime is local-only: it never opens a transport or a connection.
func CheckPersonaRuntime(persona, helper string) error {
	if err := CheckPersonaPlatform(persona); err != nil {
		return err
	}
	if persona == egress.KindCodexCLI {
		info, err := os.Stat(helper)
		if err != nil || info.IsDir() {
			return fmt.Errorf("codex-cli Windows SChannel helper is unavailable: %s (save disabled only)", helper)
		}
	}
	return nil
}

// PersonaFactory lazily opens the family state. A fresh no-persona install does
// not need a profile catalog, helper or identity seed.
func PersonaFactory(stateDir, helper string) Factory {
	var mu sync.Mutex
	var seed *claude.Seed
	var state *codex.State
	return func(config Config) (egress.Transport, error) {
		if config.StandardResponsesURL != "" {
			selected, err := StandardHTTPSSelected(config.ChannelID)
			if err != nil {
				return nil, err
			}
			if !selected || config.Persona != egress.KindCodexCLI || config.Gate != "basic" || config.Auth != "bearer" || config.Namespace == "" ||
				config.Transport != "" || config.ProfileID != "" || config.CapturePath != "" || config.ClientHelloHex != "" || len(config.ALPN) != 0 || len(config.Overrides) != 0 {
				return nil, fmt.Errorf("standard HTTPS requires an explicitly selected account-bound Linux API route, not a Windows SChannel client profile")
			}
			return newStandardHTTPS(config)
		}
		switch config.Persona {
		case "", "none":
			return newPlain(config)
		case egress.KindClaudeCode:
			if config.Namespace == "" {
				return nil, fmt.Errorf("account %d has no Claude namespace", config.AccountID)
			}
			profile, err := claude.LoadProfile(config.CapturePath)
			if err != nil {
				return nil, fmt.Errorf("Claude profile %q: %w", config.ProfileID, err)
			}
			hello, err := hex.DecodeString(config.ClientHelloHex)
			if err != nil || len(hello) == 0 {
				return nil, fmt.Errorf("Claude profile %q has no valid ClientHello", config.ProfileID)
			}
			mu.Lock()
			if seed == nil {
				seed, err = claude.LoadOrCreateSeed(filepath.Join(stateDir, "claude-seed.bin"))
			}
			identity := seed
			mu.Unlock()
			if err != nil {
				return nil, err
			}
			sender, err := wire.New(wire.Config{ClientHello: hello, ALPN: config.ALPN, ProxyURL: config.ProxyURL,
				DialTimeout: 15 * time.Second, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 1800 * time.Second,
				IdleReadTimeout: 1800 * time.Second, MaxIdleConns: 8, IdleConnTimeout: 45 * time.Second})
			if err != nil {
				return nil, err
			}
			transport, err := claude.New(claude.Options{Profile: profile, Seed: identity, Namespace: config.Namespace,
				Gate: config.Gate, Auth: config.Auth, PinnedBeta: config.PinnedBeta, PinnedVersion: config.PinnedVersion,
				Sender: sender, AccountID: config.AccountID, ProfileID: config.ProfileID, Proxy: RedactProxy(config.ProxyURL), Events: egress.NewRing(100)})
			if err != nil {
				sender.CloseIdleConnections()
			}
			return transport, err
		case egress.KindCodexCLI:
			if config.Transport != profiles.TransportUTLS {
				if err := CheckPersonaRuntime(config.Persona, helper); err != nil {
					return nil, err
				}
			}
			if config.Namespace == "" {
				return nil, fmt.Errorf("account %d has no Codex namespace", config.AccountID)
			}
			profile, err := codex.LoadProfile(config.CapturePath, config.Overrides)
			if err != nil {
				return nil, fmt.Errorf("Codex profile %q: %w", config.ProfileID, err)
			}
			var sender egress.Sender
			if config.Transport == profiles.TransportUTLS {
				hello, err := hex.DecodeString(config.ClientHelloHex)
				if err != nil || len(hello) == 0 {
					return nil, fmt.Errorf("Codex profile %q has no valid ClientHello", config.ProfileID)
				}
				wireSender, err := wire.New(wire.Config{
					ClientHello:           hello,
					ALPN:                  config.ALPN,
					ProxyURL:              config.ProxyURL,
					DialTimeout:           15 * time.Second,
					TLSHandshakeTimeout:   15 * time.Second,
					ResponseHeaderTimeout: 1800 * time.Second,
					IdleReadTimeout:       1800 * time.Second,
					MaxIdleConns:          8,
					IdleConnTimeout:       45 * time.Second,
				})
				if err != nil {
					return nil, err
				}
				sender = wireSender
			}
			mu.Lock()
			if state == nil {
				state, err = codex.OpenState(stateDir)
			}
			identity := state
			mu.Unlock()
			if err != nil {
				if sender != nil {
					sender.CloseIdleConnections()
				}
				return nil, err
			}
			opts := codex.Options{
				Profile:      profile,
				State:        identity,
				Namespace:    config.Namespace,
				Instructions: config.Instructions,
				ProxyURL:     config.ProxyURL,
				AccountID:    config.AccountID,
				ProfileID:    config.ProfileID,
				Events:       egress.NewRing(100),
			}
			if sender != nil {
				opts.Sender = sender
			} else {
				opts.HelperPath = helper
			}
			transport, err := codex.New(opts)
			if err != nil && sender != nil {
				sender.CloseIdleConnections()
			}
			return transport, err
		default:
			return nil, fmt.Errorf("unsupported channel persona %q", config.Persona)
		}
	}
}
