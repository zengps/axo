package axobench

import (
	"encoding/json"
	"io"
	"os"

	"github.com/Masterminds/semver/v3"
)

func packageVersion(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var pkg struct {
		Version string `json:"version"`
	}
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&pkg) != nil {
		return ""
	}
	if _, err := semver.StrictNewVersion(pkg.Version); err != nil {
		return ""
	}
	return pkg.Version
}
