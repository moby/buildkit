package logs

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLogSpeedLimit(t *testing.T) {
	t.Setenv("BUILDKIT_STEP_LOG_MAX_SPEED", "")
	t.Setenv("BUILDKIT_STEP_LOG_MAX_SIZE", "")

	synctest.Test(t, func(t *testing.T) {
		sw := &streamWriter{created: time.Now()}
		limit := defaultMaxLogSpeed
		require.Equal(t, 1, sw.checkLimit(1))
		require.Equal(t, limit-1, sw.checkLimit(limit-1))

		time.Sleep(time.Second)
		require.Equal(t, 0, sw.checkLimit(1))

		// The clipped byte still counts toward the cumulative limit.
		time.Sleep(time.Nanosecond)
		require.Equal(t, limit-1, sw.checkLimit(limit))
	})
}
