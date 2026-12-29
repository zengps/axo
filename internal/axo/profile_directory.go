package axo

import (
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/objects"
)

// Only the admin directory is filtered. Never remove a stored profile: a
// channel restored from the archive must still resolve its original ID.
type profileUsage map[string]int

func (u profileUsage) add(config objects.ChannelEgressConfig) {
	switch config.Persona {
	case profiles.FamilyClaudeCode, profiles.FamilyCodexCLI:
		if config.ProfileID != "" {
			u[config.ProfileID]++
		} else {
			u["default:"+config.Persona]++
		}
	}
}

func (u profileUsage) count(entry profiles.Entry) int {
	n := u[entry.ID]
	if entry.Default {
		n += u["default:"+entry.Family]
	}
	return n
}

var clientRelease = regexp.MustCompile(`^(claude-code|codex-cli|codex-exec|codex-desktop)-(\d+\.\d+\.\d+)(-.*)?$`)

// Offer one rollback per entrypoint and platform, even when the last channel
// has migrated. A newer Windows CLI must not hide Linux, exec or SDK builds.
func (u profileUsage) visible(entries []profiles.Entry) []profiles.Entry {
	type releases struct{ current, previous *semver.Version }
	tracks := make(map[string]releases)
	type ranked struct {
		track   string
		version *semver.Version
	}
	versions := make([]ranked, len(entries))
	for i := range entries {
		p := &entries[i]
		if strings.HasSuffix(p.ID, "-sim") {
			continue
		}
		m := clientRelease.FindStringSubmatch(p.ID)
		if m == nil {
			continue
		}
		v, err := semver.StrictNewVersion(m[2])
		if err != nil {
			continue
		}
		key := m[1] + m[3]
		versions[i] = ranked{key, v}
		pair := tracks[key]
		if pair.current == nil || v.GreaterThan(pair.current) {
			pair.previous, pair.current = pair.current, v
		} else if pair.previous == nil || v.GreaterThan(pair.previous) {
			pair.previous = v
		}
		tracks[key] = pair
	}
	out := entries[:0] // Catalog.List returns a private slice.
	for i, item := range versions {
		p := &entries[i]
		pair := tracks[item.track]
		if p.Default || u[p.ID] != 0 || (!strings.HasSuffix(p.ID, "-sim") &&
			(item.version == nil || item.version == pair.current || item.version == pair.previous)) {
			out = append(out, *p)
		}
	}
	return out
}
