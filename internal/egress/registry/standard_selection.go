package registry

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// Only the service operator can select this local transport. Channel settings,
// an incoming request and the presence of a capture are never an opt-in.
const (
	StandardHTTPS            = "standard-https"
	StandardHTTPSChannelsEnv = "AXO_CODEX_LINUX_STANDARD_HTTPS_CHANNEL_IDS"
)

var standardChannels = sync.OnceValues(func() (map[int]bool, error) {
	return parseStandardChannels(os.Getenv(StandardHTTPSChannelsEnv))
})

// Reject the entire list on error, not just the bad entry. Never accept a
// wildcard/range, an unsaved channel, or a name shared by another instance.
func parseStandardChannels(raw string) (map[int]bool, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	ids := make(map[int]bool)
	for part := range strings.SplitSeq(raw, ",") {
		item := strings.TrimSpace(part)
		id, err := strconv.Atoi(item)
		if err != nil || id <= 0 || strconv.Itoa(id) != item || ids[id] {
			return nil, errors.New(StandardHTTPSChannelsEnv + " must contain distinct positive decimal channel IDs separated by commas (no wildcard); no Linux channels selected")
		}
		ids[id] = true
	}
	return ids, nil
}

// StandardHTTPSSelected is a process-local choice, not provider authorization
// or a compatibility verdict. Other platforms do not even parse the list.
func StandardHTTPSSelected(channelID int) (bool, error) {
	if runtime.GOOS != "linux" {
		return false, nil
	}
	ids, err := standardChannels()
	return ids[channelID], err
}
