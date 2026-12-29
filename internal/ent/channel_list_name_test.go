package ent

import (
	"cmp"
	"slices"
	"strings"
	"testing"
)

func TestChannelListNameKey(t *testing.T) {
	tests := []struct {
		name, family, ordinal string
	}{
		{" ", "", "1"},
		{"any", "any", "1"},
		{"Any1", "any", "1"},
		{"any2", "any", "2"},
		{"any10", "any", "10"},
		{" any  002 ", "any", "2"},
		{"any-astra", "any-astra", "1"},
		{"ANY2 - ASTRA", "any-astra", "2"},
		{"any-gemini", "any-gemini", "1"},
		{"any2-gemini", "any-gemini", "2"},
		{"any3-gemini", "any-gemini", "3"},
		{"福利站2-Fable", "福利站-fable", "2"},
		{"福利站2-GPT", "福利站-gpt", "2"},
		{"any2-GPT-4", "any-gpt-4", "2"},
		{"any2-GPT4", "any-gpt4", "2"},
		{"any-GPT4", "any-gpt4", "1"},
		{"林夕2-5.5", "林夕-5.5", "2"},
		{"林夕-5.5", "林夕-5.5", "1"},
		{"AI 福利站-Gemini", "ai 福利站-gemini", "1"},
		{"AI	福利站　02 - Gemini", "ai 福利站-gemini", "2"},
		{"AI福利站-Gemini", "ai福利站-gemini", "1"},
		{"AG-GPT 2", "ag-gpt", "2"},
		{"AG-GPT-4 2", "ag-gpt-4", "2"},
		{"Example Station 10", "example station", "10"},
		{"Example (backup) 2", "example (backup)", "2"},
		{"any2-gemini 3", "any2-gemini", "3"},
		{"any 2 3", "any 2", "3"},
		{"any Gemini", "any gemini", "1"},
		{"any００２", "any００２", "1"},
		{"any-2", "any-2", "1"},
		{"any.2", "any.2", "1"},
		{"any 2.1-gpt", "any 2.1-gpt", "1"},
		{"GPT-4", "gpt-4", "1"},
		{"GPT - 4", "gpt-4", "1"},
		{"GPT-5.5", "gpt-5.5", "1"},
		{"V2", "v2", "1"},
		{"V2-Astra", "v2-astra", "1"},
		{"Site v2", "site v2", "1"},
		{"Site V02 - Gemini", "site v02-gemini", "1"},
		{"Site/V2", "site/v2", "1"},
		{"Site v2 3", "site v2", "3"},
		{"Site v2-Gemini 3", "site v2-gemini", "3"},
		{"Rev2", "rev", "2"},
		{"v2.1", "v2.1", "1"},
		{"5.5", "5.5", "1"},
		{"02", "02", "1"},
		{"02-gemini", "02-gemini", "1"},
		{"42 2", "42 2", "1"},
	}
	for _, tt := range tests {
		want := channelNameKey{family: tt.family, ordinal: tt.ordinal}
		if got := channelListNameKey(tt.name); got != want {
			t.Errorf("channelListNameKey(%q) = %+v; want %+v", tt.name, got, want)
		}
	}
}

func TestChannelListNameKeyCompare(t *testing.T) {
	nines := strings.Repeat("9", 1024)
	powerOfTen := "1" + strings.Repeat("0", 1024)
	groups := [][]string{
		{"any0", "any 000"},
		{"any", "ANY 01", "any1"},
		{"any2", "any 02", "any" + strings.Repeat("0", 1024) + "2"},
		{"any10"},
		{"any" + nines},
		{"any" + powerOfTen, "any 00" + powerOfTen},
		{"any" + powerOfTen[:len(powerOfTen)-1] + "1"},
		{"any-astra", "ANY 001 - ASTRA"},
		{"any2-astra", "any 02-astra"},
		{"any - Gemini", "any1-gemini"},
		{"any2-gemini", "any 02 - GEMINI"},
		{"any3-gemini"},
		{"gpt-4"},
		{"gpt-5.5"},
	}
	keys := make([][]channelNameKey, len(groups))
	for i, group := range groups {
		for _, name := range group {
			keys[i] = append(keys[i], channelListNameKey(name))
		}
	}
	for i, left := range keys {
		for j, right := range keys {
			want := cmp.Compare(i, j)
			for a, lhs := range left {
				for b, rhs := range right {
					if got := cmp.Compare(lhs.compare(rhs), 0); got != want {
						t.Errorf("comparison sign for group %d item %d vs group %d item %d = %d; want %d", i, a, j, b, got, want)
					}
				}
			}
		}
	}
}

func TestChannelListNameFamilyOrderWithWeightAndID(t *testing.T) {
	// Exercise the key as a secondary list sort: group only equal-weight rows,
	// then preserve the caller's ID tie break for equivalent names.
	type row struct {
		name       string
		weight, id int
	}
	rows := []row{
		{"any3-gemini", 10, 1},
		{"any2-astra", 10, 2},
		{"any10", 10, 3},
		{"any", 10, 4},
		{"any2", 10, 5},
		{"any-gemini", 10, 6},
		{"any2-gemini", 10, 7},
		{"any-astra", 10, 8},
		{"any 01", 10, 9},
		{"any4-gemini", 11, 10},
		{"alpha", 9, 11},
	}
	keys := make(map[int]channelNameKey, len(rows))
	for _, r := range rows {
		keys[r.id] = channelListNameKey(r.name)
	}
	slices.SortFunc(rows, func(a, b row) int {
		if c := cmp.Compare(b.weight, a.weight); c != 0 {
			return c
		}
		if c := keys[a.id].compare(keys[b.id]); c != 0 {
			return c
		}
		return cmp.Compare(b.id, a.id)
	})
	got := make([]string, len(rows))
	for i, r := range rows {
		got[i] = r.name
	}
	want := []string{
		"any4-gemini",
		"any 01", "any", "any2", "any10",
		"any-astra", "any2-astra",
		"any-gemini", "any2-gemini", "any3-gemini",
		"alpha",
	}
	if !slices.Equal(got, want) {
		t.Errorf("sorted names = %q; want %q", got, want)
	}
}
