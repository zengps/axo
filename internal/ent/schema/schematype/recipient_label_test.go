package schematype

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeRecipientLabel(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
		bad   bool
	}{
		{name: "Chinese identifier", input: "  领用人-张三  ", want: "领用人-张三"},
		{name: "blank", input: "　 ", want: ""},
		{name: "64 Unicode characters", input: strings.Repeat("人", 64), want: strings.Repeat("人", 64)},
		{name: "65 Unicode characters", input: strings.Repeat("人", 65), bad: true},
		{name: "embedded newline", input: "甲\n乙", bad: true},
		{name: "edge newline", input: "甲\n", bad: true},
		{name: "control only", input: "\t", bad: true},
		{name: "zero width format", input: "甲\u200b乙", bad: true},
		{name: "Unicode line separator", input: "甲\u2028乙", bad: true},
		{name: "invalid UTF8", input: "\xff", bad: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeRecipientLabel(&tt.input)
			if tt.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.want == "" {
				require.Nil(t, got)
			} else {
				require.NotNil(t, got)
				require.Equal(t, tt.want, *got)
			}
		})
	}
	got, err := NormalizeRecipientLabel(nil)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestValidateRecipientLabelRejectsNoncanonicalStorage(t *testing.T) {
	for _, label := range []string{"", " 人", "人 ", "甲\n乙"} {
		require.Error(t, ValidateRecipientLabel(label))
	}
}
