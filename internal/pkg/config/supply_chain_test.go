// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package config

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSovereignSupplyChainInvariants(t *testing.T) {
	repoRoot, err := filepath.Abs("../../..")
	require.NoError(t, err)

	// Zero vendored or Docker-checking directories allowed.
	for _, bannedDir := range []string{"act", "vendor", "third_party", "internal/pkg/envcheck", "scripts/s6"} {
		_, statErr := os.Stat(filepath.Join(repoRoot, bannedDir))
		assert.Truef(t, os.IsNotExist(statErr), "banned directory %q must not exist in runner", bannedDir)
	}

	goModBytes, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	require.NoError(t, err)
	goMod := string(goModBytes)

	assert.Contains(t, goMod, "module github.com/hanzoai/runner", "go.mod must declare canonical module github.com/hanzoai/runner")
	assert.NotContains(t, goMod, "replace ", "go.mod must not contain replace directives")
	assert.Contains(t, goMod, "\ngo 1.27.5\n", "go.mod must match the native Go toolchain")
	assert.Contains(t, goMod, "github.com/hanzoai/act v1.1.1\n", "go.mod must require github.com/hanzoai/act v1.1.1")
	assert.Contains(t, goMod, "hanzo.ai/git/modules/actions/runner", "go.mod must require canonical hanzo.ai/git/modules/actions/runner")

	goSumBytes, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	require.NoError(t, err)
	goSum := string(goSumBytes)

	bannedInModAndSum := []string{
		"github.com/docker/",
		"github.com/moby/",
		"google.golang.org/grpc",
		"github.com/gogo/protobuf",
		"github.com/prometheus/client_golang",
		"gotest.tools/v3",
	}
	for _, mod := range bannedInModAndSum {
		assert.NotContainsf(t, goMod, mod, "go.mod must never reference %q", mod)
		assert.NotContainsf(t, goSum, mod, "go.sum must never reference %q", mod)
	}

	// Verify zero protobuf/docker/moby/grpc packages are compiled into runner.
	cmd := exec.Command("go", "list", "-deps", "./...")
	cmd.Dir = repoRoot
	depsOut, err := cmd.Output()
	require.NoError(t, err)
	compiledDeps := string(depsOut)
	for _, bannedPkg := range []string{
		"github.com/docker/",
		"github.com/moby/",
		"google.golang.org/grpc",
		"google.golang.org/protobuf",
		"github.com/gogo/protobuf",
		"github.com/prometheus/client_golang",
	} {
		assert.NotContainsf(t, compiledDeps, bannedPkg, "compiled package graph must never link %q", bannedPkg)
	}

	legacyName := "git" + "-runner"

	// Zero Kubernetes .svc DNS strings and zero legacy git-runner strings anywhere in source files.
	// Factory may place a symlink at the checkout path. Open the directory
	// once and walk from inside it, keeping file reads under that root.
	root, err := os.OpenRoot(repoRoot)
	require.NoError(t, err)
	defer root.Close()
	var sawMain bool
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		base := filepath.Base(path)
		if base == "supply_chain_test.go" || base == "test-runner.sh" {
			return nil
		}
		data, rerr := root.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if path == "main.go" {
			sawMain = true
		}
		content := string(data)
		for _, banned := range []string{".svc.cluster.local", ".hanzo.svc", ".svc:", ".svc\"", legacyName} {
			assert.NotContainsf(t, content, banned, "file %s must not contain legacy token %q", path, banned)
		}
		if strings.HasSuffix(path, ".go") {
			assert.NotContainsf(t, content, ".svc/", "file %s must not contain .svc/ URL; use .zt", path)
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, sawMain, "the source check must reach the runner entry point")
}
