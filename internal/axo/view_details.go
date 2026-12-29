package axo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/looplj/axonhub/internal/egress/claude"
	"github.com/looplj/axonhub/internal/egress/codex"
	"github.com/looplj/axonhub/internal/egress/plainstats"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/wire"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

// Read existing anchors only. In particular, never call Identity/LoadOrCreate:
// visiting the panel must not create a seed, rotate an installation or prune sessions.
func readAccountIdentities(dir string, accounts []AccountView) {
	if len(accounts) == 0 {
		return
	}
	seed, seedErr := claude.ReadSeed(filepath.Join(dir, "claude-seed.bin"))
	var stored struct {
		Installations map[string]string `json:"installations"`
	}
	raw, stateErr := os.ReadFile(filepath.Join(dir, "codex-state.json"))
	if stateErr == nil {
		stateErr = json.Unmarshal(raw, &stored)
	}
	for i := range accounts {
		identity := &accounts[i].Identity
		identity.ClaudeDeviceID, identity.CodexInstallationID, identity.Error = "", "", ""
		if seed != nil && identity.ClaudeNamespace != "" {
			identity.ClaudeDeviceID = claude.ProfileDigestHex(seed, identity.ClaudeNamespace, "device", "")
		}
		if stateErr == nil {
			identity.CodexInstallationID = stored.Installations[identity.CodexNamespace]
		}
		if seedErr != nil && !errors.Is(seedErr, os.ErrNotExist) {
			identity.Error = "Claude identity file is unavailable"
		}
		if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
			if identity.Error != "" {
				identity.Error += "; "
			}
			identity.Error += "Codex identity file is unavailable"
		}
	}
}

type profileViewCacheKey struct {
	id          string
	family      string
	source      string
	isDefault   bool
	transport   string
	ja3         string
	capture     string
	captureOK   bool
	captureMod  int64
	captureSize int64
	overrides   string
}

type profileViewCacheEntry struct {
	key  profileViewCacheKey
	view ProfileView
}

func statSignature(path string) (bool, int64, int64) {
	if path == "" {
		return false, 0, 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, 0, 0
	}
	return true, info.ModTime().UnixNano(), info.Size()
}

func profileViewKeyFor(entry profiles.Entry) profileViewCacheKey {
	capOK, capMod, capSize := statSignature(entry.Capture)
	return profileViewCacheKey{
		id: entry.ID, family: entry.Family, source: entry.Source, isDefault: entry.Default,
		transport: entry.Transport, ja3: entry.JA3,
		capture: entry.Capture, captureOK: capOK, captureMod: capMod, captureSize: capSize,
		overrides: string(entry.Overrides),
	}
}
func cloneProfileView(view ProfileView) ProfileView {
	view.TLSALPN = append([]string{}, view.TLSALPN...)
	view.ObservedALPN = append([]string{}, view.ObservedALPN...)
	view.HeaderOrder = append([]string{}, view.HeaderOrder...)
	return view
}

func applyLocalHelperCapture(view *ProfileView, entry profiles.Entry) {
	if entry.Family != profiles.FamilyCodexCLI || entry.Transport == profiles.TransportUTLS || runtime.GOOS != "windows" {
		return
	}
	// Only Windows executes the helper. Its local sample is not an
	// observed handshake for this profile's current upstream request.
	captured := plainstats.HelperCapture()
	view.ObservedError = captured.Err
	if captured.Done && captured.Err == "" && (captured.JA3 != "" || captured.JA4 != "") {
		view.ObservedJA3, view.ObservedJA3String, view.ObservedJA4 = captured.JA3, captured.JA3String, captured.JA4
		view.ObservedALPN = append([]string{}, captured.ALPN...)
		view.ObservedSource = "local-helper-sample"
	}
}

func (s *runtimeStore) readCachedProfileView(entry profiles.Entry) ProfileView {
	key := profileViewKeyFor(entry)
	s.profileViewMu.Lock()
	if cached, ok := s.profileViewCache[entry.ID]; ok && cached.key == key {
		view := cloneProfileView(cached.view)
		s.profileViewMu.Unlock()
		applyLocalHelperCapture(&view, entry)
		return view
	}
	s.profileViewMu.Unlock()

	base := readProfileViewStatic(entry)
	s.profileViewMu.Lock()
	if s.profileViewCache == nil {
		s.profileViewCache = make(map[string]profileViewCacheEntry)
	}
	s.profileViewCache[entry.ID] = profileViewCacheEntry{key: key, view: cloneProfileView(base)}
	s.profileViewMu.Unlock()
	applyLocalHelperCapture(&base, entry)
	return base
}

// Read the final loaded header template and separate it from TLS configuration
// and existing measurements. This function never initiates a capture or identity write.
func readProfileView(entry profiles.Entry) ProfileView {
	view := readProfileViewStatic(entry)
	applyLocalHelperCapture(&view, entry)
	return view
}

func readProfileViewStatic(entry profiles.Entry) ProfileView {
	view := ProfileView{
		ID: entry.ID, Family: entry.Family, Source: entry.Source, IsDefault: entry.Default,
		TLSALPN: []string{}, ObservedALPN: []string{}, HeaderOrder: []string{},
	}
	switch entry.Family {
	case profiles.FamilyClaudeCode:
		view.TLSStack = "uTLS"
		view.TLSConfig = "Captured ClientHello; runtime SNI/ALPN and session resumption may change the handshake"
		profile, err := claude.LoadProfile(entry.Capture)
		if err != nil {
			view.Error = "Cannot read Claude capture"
		} else {
			view.HeaderOrderSource = "configured-template"
			view.HeaderOrder = make([]string, 0, len(profile.HeaderOrder))
			for _, header := range profile.HeaderOrder {
				view.HeaderOrder = append(view.HeaderOrder, header.Name)
				if view.UserAgent == "" && strings.EqualFold(header.Name, "User-Agent") {
					view.UserAgent = header.Value
				}
			}
		}
		if entry.JA3 != "" {
			view.TemplateJA3, view.TemplateFingerprintSource = entry.JA3, "configured-template"
		}
		fingerprint, err := wire.FingerprintHex(entry.ClientHelloHex)
		if err != nil {
			if view.Error != "" {
				view.Error += "; "
			}
			view.Error += "Cannot decode captured ClientHello"
		} else {
			view.TemplateJA3, view.TemplateJA3String, view.TemplateJA4 = fingerprint.JA3, fingerprint.JA3String, fingerprint.JA4
			view.TemplateFingerprintSource = "captured-template"
			view.TLSALPN = append(view.TLSALPN, fingerprint.ALPN...)
		}
		if len(entry.ALPN) > 0 {
			view.TLSALPN = append([]string(nil), entry.ALPN...)
		}
	case profiles.FamilyCodexCLI:
		if entry.Transport == profiles.TransportUTLS {
			view.TLSStack = "uTLS"
			view.TLSConfig = "Captured ClientHello (portable uTLS); runtime SNI/ALPN and session resumption may change the handshake"
			if entry.JA3 != "" {
				view.TemplateJA3, view.TemplateFingerprintSource = entry.JA3, "configured-template"
			}
			fingerprint, err := wire.FingerprintHex(entry.ClientHelloHex)
			if err != nil {
				view.Error = "Cannot decode captured ClientHello"
			} else {
				view.TemplateJA3, view.TemplateJA3String, view.TemplateJA4 = fingerprint.JA3, fingerprint.JA3String, fingerprint.JA4
				view.TemplateFingerprintSource = "captured-template"
				view.TLSALPN = append(view.TLSALPN, fingerprint.ALPN...)
			}
			if len(entry.ALPN) > 0 {
				view.TLSALPN = append([]string(nil), entry.ALPN...)
			}
			profile, err := codex.LoadProfile(entry.Capture, entry.Overrides)
			if err != nil {
				if view.Error != "" {
					view.Error += "; "
				}
				view.Error += "Cannot read Codex capture"
			} else {
				view.HeaderOrder = append(view.HeaderOrder, profile.HeaderOrder...)
				view.HeaderOrderSource = "configured-template"
				view.UserAgent = profile.StaticHeaders["user-agent"]
			}
			return view
		}
		view.TLSStack = "Windows SChannel (codex_xport)"
		if runtime.GOOS != "windows" {
			view.TLSConfig = "Windows-only profile; not used by the Linux standard HTTPS backend"
			return view
		}
		view.TLSConfig = "TLS 1.2; no ALPN; a new helper process for each exchange"
		if entry.JA3 != "" {
			view.TemplateJA3, view.TemplateFingerprintSource = entry.JA3, "configured-template"
		}
		if entry.ClientHelloHex != "" {
			if fingerprint, err := wire.FingerprintHex(entry.ClientHelloHex); err == nil {
				view.TemplateJA3, view.TemplateJA3String, view.TemplateJA4 = fingerprint.JA3, fingerprint.JA3String, fingerprint.JA4
				view.TemplateFingerprintSource = "captured-template"
			} else {
				view.Error = "Cannot decode captured ClientHello"
			}
		}
		profile, err := codex.LoadProfile(entry.Capture, entry.Overrides)
		if err != nil {
			if view.Error != "" {
				view.Error += "; "
			}
			view.Error += "Cannot read Codex capture"
		} else {
			view.HeaderOrder = append(view.HeaderOrder, profile.HeaderOrder...)
			view.HeaderOrderSource = "configured-template"
			view.UserAgent = profile.StaticHeaders["user-agent"]
		}
	}
	return view
}

// Literal UA overrides are known without a request. Inherited, templated or
// conditional operations stay unspecified rather than inventing an emitted value.
func plainChannelAgent(ch *ent.Channel) (string, string) {
	agent, source := "", "default"
	if ch.Settings == nil {
		return agent, source
	}
	settings := ch.Settings
	if settings.PassThroughUserAgent != nil {
		if *settings.PassThroughUserAgent {
			source = "client"
		} else {
			agent = "axonhub/1.0"
		}
	}
	ops := settings.HeaderOverrideOperations
	if ops == nil {
		ops = objects.HeaderEntriesToOverrideOperations(settings.OverrideHeaders)
	}
	for _, op := range ops {
		targetsUA, movesUA := false, false
		switch op.Op {
		case objects.OverrideOpSet, objects.OverrideOpDelete:
			targetsUA = strings.EqualFold(op.Path, "User-Agent")
		case objects.OverrideOpRename:
			targetsUA = strings.EqualFold(op.To, "User-Agent")
			movesUA = strings.EqualFold(op.From, "User-Agent")
		case objects.OverrideOpCopy:
			targetsUA = strings.EqualFold(op.To, "User-Agent")
		}
		if !targetsUA && !movesUA {
			continue
		}
		if op.Condition != "" || op.Op == objects.OverrideOpSet && strings.Contains(op.Value, "{{") {
			agent, source = "", "custom"
			continue
		}
		switch {
		case movesUA && !targetsUA, op.Op == objects.OverrideOpDelete,
			op.Op == objects.OverrideOpSet && op.Value == "__AXONHUB_CLEAR__":
			// Deletion leaves the header absent; the plain HTTP builder supplies
			// its default. Only an explicit empty value suppresses that default.
			agent, source = "axonhub/1.0", "default"
		case op.Op == objects.OverrideOpSet:
			agent, source = op.Value, "custom"
			if op.Value == "" {
				source = "removed"
			}
		default:
			agent, source = "", "custom"
		}
	}
	return agent, source
}
