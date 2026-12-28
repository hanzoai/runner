// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadDefault_RejectsExternalServerWithoutSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
cache:
  enabled: true
  external_server: "http://cache.invalid/"
`), 0o600))

	_, err := LoadDefault(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "external_secret")
}

func TestLoadDefault_AcceptsExternalServerWithSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
cache:
  enabled: true
  external_server: "http://cache.invalid/"
  external_secret: "shh"
`), 0o600))

	_, err := LoadDefault(path)
	require.NoError(t, err)
}

func TestLoadDefault_RequestTimeoutOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("runner:\n  fetch_timeout: 15s\n  shutdown_timeout: 30s\n"), 0o600))
	t.Setenv("RUNNER_FETCH_TIMEOUT", "45s")
	cfg, err := LoadDefault(path)
	require.NoError(t, err)
	assert.Equal(t, 45*time.Second, cfg.Runner.FetchTimeout)
	assert.Equal(t, 30*time.Second, cfg.Runner.ShutdownTimeout)
}

func TestLoadDefault_RequestTimeout(t *testing.T) {
	t.Setenv("RUNNER_FETCH_TIMEOUT", "")
	cfg, err := LoadDefault("")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, cfg.Runner.FetchTimeout)
}

func TestLoadDefault_RefusesAnUnreadableFetchSetting(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-5s"} {
		t.Setenv("RUNNER_FETCH_TIMEOUT", v)
		_, err := LoadDefault("")
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "RUNNER_FETCH_TIMEOUT")
	}
}
