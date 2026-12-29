//go:build !windows

package axobench

import "context"

func captureCover(context.Context, string) ([]byte, error) {
	return nil, ErrNoCover
}
