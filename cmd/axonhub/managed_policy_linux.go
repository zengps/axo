//go:build linux

package main

import (
	"os"
	"syscall"
)

func policyOwnerIsRoot(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}
