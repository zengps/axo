package ent

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A channelNameKey deliberately leaves equivalent spellings tied. The list's
// remaining sort fields, not the original name, break that tie.
type channelNameKey struct {
	family  string
	ordinal string // canonical decimal digits, with no machine-integer limit
}

func (k channelNameKey) compare(other channelNameKey) int {
	if c := strings.Compare(k.family, other.family); c != 0 {
		return c
	}
	if c := cmp.Compare(len(k.ordinal), len(other.ordinal)); c != 0 {
		return c
	}
	return strings.Compare(k.ordinal, other.ordinal)
}

// CompareChannelListName compares two channel names with AXO's canonical
// family-and-ordinal sort key (matching the Channels list page).
func CompareChannelListName(a, b string) int {
	return channelListNameKey(a).compare(channelListNameKey(b))
}

// A trailing space-separated ordinal (AG-GPT 2) takes precedence. Otherwise,
// only the end of the stem before the first hyphen can hold an ordinal, with
// or without a preceding space (any2, any2-gemini, AI 福利站 2-Gemini).
// The entire suffix remains part of the family: numbers after the hyphen may
// be model versions (GPT-4, 林夕-5.5). Never parse the remaining name again.
func channelListNameKey(name string) channelNameKey {
	name = normalizeChannelListName(name)
	stemEnd := strings.IndexByte(name, '-')
	if stemEnd < 0 {
		stemEnd = len(name)
	} else if family, ordinal := splitChannelListOrdinal(name, true); ordinal != "" {
		return channelNameKey{family: family, ordinal: ordinal}
	}
	if stem, ordinal := splitChannelListOrdinal(name[:stemEnd], false); ordinal != "" {
		return channelNameKey{family: stem + name[stemEnd:], ordinal: ordinal}
	}
	return channelNameKey{family: name, ordinal: "1"}
}

func splitChannelListOrdinal(name string, requireSpace bool) (stem, ordinal string) {
	start := len(name)
	for start > 0 && '0' <= name[start-1] && name[start-1] <= '9' {
		start--
	}
	if start == 0 || start == len(name) {
		return "", ""
	}
	stem = name[:start]
	spaced := stem[len(stem)-1] == ' '
	if spaced {
		stem = stem[:len(stem)-1]
	} else if requireSpace {
		return "", ""
	}

	// A token such as v2 in "site v2-gemini" is a version marker, not an
	// ordinal. A v inside a word (rev2) is not a standalone marker.
	if !spaced && strings.HasSuffix(stem, "v") {
		before, _ := utf8.DecodeLastRuneInString(stem[:len(stem)-1])
		if !unicode.IsLetter(before) && !unicode.IsNumber(before) && !unicode.IsMark(before) {
			return "", ""
		}
	}

	// Attached digits must follow a letter (possibly with a combining mark).
	// An explicit space can also follow a version or closing bracket. In all
	// cases require a letter somewhere in the stem, and don't split after a
	// dot, sign, or hyphen. This leaves numeric and dotted names intact.
	last, _ := utf8.DecodeLastRuneInString(stem)
	switch {
	case unicode.IsLetter(last):
	case unicode.IsMark(last), spaced && (unicode.IsNumber(last) || unicode.Is(unicode.Pe, last)):
		if !strings.ContainsFunc(stem, unicode.IsLetter) {
			return "", ""
		}
	default:
		return "", ""
	}

	ordinal = strings.TrimLeft(name[start:], "0")
	if ordinal == "" {
		ordinal = "0"
	}
	return stem, ordinal
}

// Fold case, collapse whitespace to a single word separator, and ignore
// whitespace padding an ASCII hyphen. Keep word boundaries and punctuation;
// for example, "any gemini" is not another spelling of "any-gemini".
func normalizeChannelListName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if !strings.Contains(name, "  ") && !strings.Contains(name, " -") && !strings.Contains(name, "- ") &&
		!strings.ContainsFunc(name, func(r rune) bool { return r != ' ' && unicode.IsSpace(r) }) {
		return name
	}

	var normalized strings.Builder
	normalized.Grow(len(name))
	space := false
	for word := range strings.FieldsSeq(name) {
		if space && word[0] != '-' {
			normalized.WriteByte(' ')
		}
		normalized.WriteString(word)
		space = word[len(word)-1] != '-'
	}
	return normalized.String()
}
