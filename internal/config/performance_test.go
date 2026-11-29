package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The performance preference is off by default: a deployment that never
// mentions it behaves exactly as it did before.
func TestPerformanceDefaultsToDisabled(t *testing.T) {
	cleanEnv(t)

	cfg, err := Load()
	require.NoError(t, err)
	assert.False(t, cfg.Performance.Enabled)
	assert.Equal(t, "total_latency", cfg.Performance.Metric)
	assert.Equal(t, 24*time.Hour, cfg.Performance.Window)
	assert.Equal(t, 20, cfg.Performance.MinSamples)
	assert.Equal(t, 2*time.Hour, cfg.Performance.MaxAge)
}

// The performance block is an ordinary setting: a file sets it, the
// environment overrides it.
func TestLoadPerformanceSettings(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
performance:
  enabled: true
  metric: ttft
  window: 6h
  min_samples: 5
  max_age: 30m
  min_improvement_ms: 25
  min_improvement_ratio: 0.2
  sustained_window: 10m
  cooldown: 1h
`))

	cfg, err := Load()
	require.NoError(t, err)
	assert.True(t, cfg.Performance.Enabled)
	assert.Equal(t, "ttft", cfg.Performance.Metric)
	assert.Equal(t, 6*time.Hour, cfg.Performance.Window)
	assert.Equal(t, 5, cfg.Performance.MinSamples)
	assert.Equal(t, 30*time.Minute, cfg.Performance.MaxAge)
	assert.Equal(t, 25.0, cfg.Performance.MinImprovementMS)
	assert.Equal(t, 0.2, cfg.Performance.MinImprovementRatio)
	assert.Equal(t, 10*time.Minute, cfg.Performance.SustainedWindow)
	assert.Equal(t, time.Hour, cfg.Performance.Cooldown)
}

// The cross-field rules only judge a deployment that turned the preference
// on: a disabled block with odd thresholds is not an error, because nothing
// reads it.
func TestPerformanceValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mutate  func(*Performance)
		wantErr string
	}{
		{
			name:    "no samples",
			mutate:  func(p *Performance) { p.MinSamples = 0 },
			wantErr: "performance.min_samples",
		},
		{
			name:    "no improvement threshold",
			mutate:  func(p *Performance) { p.MinImprovementMS = 0; p.MinImprovementRatio = 0 },
			wantErr: "at least one improvement threshold",
		},
		{
			name:    "sustained window longer than the window",
			mutate:  func(p *Performance) { p.SustainedWindow = 48 * time.Hour },
			wantErr: "must not exceed performance.window",
		},
		{
			name:    "unknown metric",
			mutate:  func(p *Performance) { p.Metric = "throughput" },
			wantErr: "performance.metric",
		},
		{
			name: "valid",
			mutate: func(p *Performance) {
				p.Enabled = true
				p.MinSamples = 5
				p.MinImprovementMS = 50
				p.MinImprovementRatio = 0.1
				p.SustainedWindow = 15 * time.Minute
				p.Window = 24 * time.Hour
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Performance.Enabled = true
			cfg.Performance.Metric = "total_latency"
			cfg.Performance.Window = 24 * time.Hour
			cfg.Performance.MinSamples = 20
			cfg.Performance.MaxAge = 2 * time.Hour
			cfg.Performance.MinImprovementMS = 50
			cfg.Performance.MinImprovementRatio = 0.1
			cfg.Performance.SustainedWindow = 15 * time.Minute
			cfg.Performance.Cooldown = 30 * time.Minute
			tt.mutate(&cfg.Performance)

			err := cfg.validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// A disabled preference is not judged by thresholds it does not use.
func TestPerformanceValidationSkipsDisabled(t *testing.T) {
	cfg := Default()
	cfg.Performance.Enabled = false
	cfg.Performance.MinSamples = 0
	cfg.Performance.MinImprovementMS = 0
	cfg.Performance.MinImprovementRatio = 0
	cfg.Performance.SustainedWindow = 48 * time.Hour

	require.NoError(t, cfg.validate())
}
