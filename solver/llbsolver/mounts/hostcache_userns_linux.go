package mounts

import (
	"os"
	"strconv"
	"strings"

	"github.com/moby/sys/userns"
)

// unmappedUID returns the uid that files owned by users outside the daemon's
// user namespace appear to have, or -1 outside a user namespace. Root's files
// look the same as any other unmapped user's, so a rootless daemon has to
// trust such parent directories.
func unmappedUID() int {
	if !userns.RunningInUserNS() {
		return -1
	}
	dt, err := os.ReadFile("/proc/sys/kernel/overflowuid")
	if err != nil {
		return -1
	}
	uid, err := strconv.Atoi(strings.TrimSpace(string(dt)))
	if err != nil {
		return -1
	}
	return uid
}
