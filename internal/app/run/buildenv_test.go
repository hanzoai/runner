// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package run

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestApplyDefaultBuildEnv(t *testing.T) {
	t.Run("defaults_and_mounted_cache", func(t *testing.T) {
		cacheDir := t.TempDir()
		envs := map[string]string{}
		ApplyDefaultBuildEnv(envs, func(string) (string, bool) { return "", false }, cacheDir)

		assert.Equal(t, "-p=2", envs["GOFLAGS"])
		assert.Equal(t, "2", envs["CARGO_BUILD_JOBS"])
		assert.Equal(t, filepath.Join(cacheDir, "gomod"), envs["GOMODCACHE"])
		assert.Equal(t, filepath.Join(cacheDir, "pnpm"), envs["PNPM_STORE_PATH"])
	})

	t.Run("absent_cache_dir_omits_cache_paths", func(t *testing.T) {
		envs := map[string]string{}
		ApplyDefaultBuildEnv(envs, func(string) (string, bool) { return "", false }, filepath.Join(t.TempDir(), "missing"))

		assert.Equal(t, "-p=2", envs["GOFLAGS"])
		assert.Equal(t, "2", envs["CARGO_BUILD_JOBS"])
		_, hasGoMod := envs["GOMODCACHE"]
		_, hasPnpm := envs["PNPM_STORE_PATH"]
		assert.False(t, hasGoMod)
		assert.False(t, hasPnpm)
	})

	t.Run("preserves_explicit_and_process_overrides", func(t *testing.T) {
		cacheDir := t.TempDir()
		envs := map[string]string{
			"GOFLAGS": "-p=1 -mod=readonly",
		}
		proc := map[string]string{
			"CARGO_BUILD_JOBS": "1",
			"GOMODCACHE":       "/custom/gomod",
		}
		ApplyDefaultBuildEnv(envs, func(k string) (string, bool) {
			v, ok := proc[k]
			return v, ok
		}, cacheDir)

		assert.Equal(t, "-p=1 -mod=readonly", envs["GOFLAGS"])
		assert.Equal(t, "1", envs["CARGO_BUILD_JOBS"])
		assert.Equal(t, "/custom/gomod", envs["GOMODCACHE"])
		assert.Equal(t, filepath.Join(cacheDir, "pnpm"), envs["PNPM_STORE_PATH"])
	})
}
