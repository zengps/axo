//go:build !linux

package main

import "os"

func policyOwnerIsRoot(os.FileInfo) bool { return false }
