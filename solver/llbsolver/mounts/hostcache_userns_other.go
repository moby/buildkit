//go:build !linux && !windows

package mounts

func unmappedUID() int {
	return -1
}
