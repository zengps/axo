//go:build !windows

package axobench

import (
	"context"
	"errors"
)

var errNoRunner = errors.New("请从 Windows 本机面板打开客户端")

func clientExecutable(string) (string, error) { return "", errNoRunner }
func CheckClient(string) error                { return errNoRunner }
func InstalledVersions() map[string]string    { return nil }
func desktopPath() (string, error)            { return "", errNoRunner }
func startNative(context.Context, string, string, []string, map[string]string) (<-chan error, error) {
	return nil, errNoRunner
}
func startBatchNative(context.Context, batchRequest) (<-chan error, error) {
	return nil, errNoRunner
}
