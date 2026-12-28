// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package run

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultReadOnlyCacheDir is the host-mounted read-only shared dependency cache inside hanzo-vm microVMs.
const DefaultReadOnlyCacheDir = "/cache"

// ApplyDefaultBuildEnv populates bounded compiler/linker concurrency defaults (GOFLAGS=-p=2,
// CARGO_BUILD_JOBS=2) and shared read-only /cache paths (GOMODCACHE=/cache/gomod,
// PNPM_STORE_PATH=/cache/pnpm when cacheDir exists) without overriding caller-supplied values.
func ApplyDefaultBuildEnv(envs map[string]string, lookupEnv func(string) (string, bool), cacheDir string) {
	if envs == nil {
		return
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	setIfUnset := func(key, fallback string) {
		if strings.TrimSpace(envs[key]) != "" {
			return
		}
		if v, ok := lookupEnv(key); ok && strings.TrimSpace(v) != "" {
			envs[key] = v
			return
		}
		envs[key] = fallback
	}

	setIfUnset("GOFLAGS", "-p=2")
	setIfUnset("CARGO_BUILD_JOBS", "2")

	if cacheDir != "" {
		if info, err := os.Stat(cacheDir); err == nil && info.IsDir() {
			setIfUnset("GOMODCACHE", filepath.Join(cacheDir, "gomod"))
			setIfUnset("PNPM_STORE_PATH", filepath.Join(cacheDir, "pnpm"))
		}
	}
}
