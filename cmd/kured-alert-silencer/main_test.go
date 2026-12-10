package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTiming(t *testing.T) {
	timing, err := parseTiming("2h", "15m", "10m")
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour, timing.Cap)
	assert.Equal(t, 15*time.Minute, timing.Grace)
	assert.Equal(t, 10*time.Minute, timing.Lease)

	_, err = parseTiming("2h", "0s", "2m")
	assert.NoError(t, err, "no recovery grace and the shortest lease are allowed")

	for _, tt := range []struct{ name, cap, grace, lease string }{
		{"cap not a duration", "2", "15m", "10m"},
		{"grace not a duration", "2h", "soon", "10m"},
		{"lease not a duration", "2h", "15m", ""},
		{"zero cap", "0s", "15m", "10m"},
		{"negative grace", "2h", "-1m", "10m"},
		{"lease shorter than four reconcile ticks", "2h", "15m", "90s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseTiming(tt.cap, tt.grace, tt.lease)
			assert.Error(t, err)
		})
	}
}
