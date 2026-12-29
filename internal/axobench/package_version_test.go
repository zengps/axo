package axobench

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBenchLocalPackageVersion(t *testing.T) {
	file := filepath.Join(t.TempDir(), "package.json")
	require.Empty(t, packageVersion(file))
	for _, tc := range []struct{ manifest, want string }{
		{`{"version":"1.2.9"}`, "1.2.9"},
		{`{"version":"1.2.10-rc.1"}`, "1.2.10-rc.1"},
		{`{"version":"not a version"}`, ""},
		{`{"version":`, ""},
	} {
		require.NoError(t, os.WriteFile(file, []byte(tc.manifest), 0600))
		require.Equal(t, tc.want, packageVersion(file))
	}
}
