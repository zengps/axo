package axo

import (
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

// ChannelConfigFor reads the selected channel snapshot, never a second disk
// configuration. It does not mutate cached settings; compatibility switches are
// off unless explicitly configured. Migration preserves existing choices.
func ChannelConfigFor(ch *ent.Channel) objects.ChannelEgressConfig {
	var config objects.ChannelEgressConfig
	if ch != nil && ch.Settings != nil && ch.Settings.AxoEgress != nil {
		config = ch.Settings.AxoEgress.Config
	}
	objects.NormalizeChannelEgressConfig(&config)
	return config
}
