package registry

import "testing"

func TestStandardHTTPSExplicitChannelSelection(t *testing.T) {
	for _, value := range []string{"", "  ", "40, 90"} {
		ids, err := parseStandardChannels(value)
		if err != nil || ids[61] || ids[0] || ids[40] != (value == "40, 90") || ids[90] != ids[40] {
			t.Fatalf("unexpected channel selection for %q: %v, %v", value, ids, err)
		}
	}
	for _, value := range []string{"*", "40,*", "0", "-90", "+40", "040", "40,,90", "40,90,", "40-90", "40,40", "999999999999999999999"} {
		ids, err := parseStandardChannels(value)
		if err == nil || len(ids) != 0 {
			t.Fatalf("invalid selection partially trusted: %q", value)
		}
	}
}
