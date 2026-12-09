//go:build !linux

package hostmetrics

import "fmt"

type unixStatfs struct {
	Blocks uint64
	Bavail uint64
	Bsize  int64
}

func statfs(path string, st *unixStatfs) error {
	return fmt.Errorf("host metrics sampling requires linux (got non-linux host for %s)", path)
}
