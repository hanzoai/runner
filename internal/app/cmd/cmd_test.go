// SPDX-License-Identifier: MIT

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestManagedHost(t *testing.T) {
	// Environment inherited from CI must never confer guest status.
	t.Setenv("CI", "true")
	t.Setenv("HANZO_VM_RUNTIME", "hanzo-vm")
	run := func(root, name string, allowed bool) {
		t.Helper()
		cli := command(t.Context(), root)
		cli.SilenceErrors = true
		sub, _, err := cli.Find([]string{name})
		require.NoError(t, err)
		require.Equal(t, name, sub.Name())
		called := false
		sub.RunE = func(*cobra.Command, []string) error {
			called = true
			return nil
		}
		cli.SetArgs([]string{"--config", "guest.yml", name})
		err = cli.Execute()
		if allowed {
			require.NoError(t, err, name)
		} else {
			require.ErrorContains(t, err, "hanzo test --cloud", name)
		}
		require.Equal(t, allowed, called, name)
	}

	commands := []string{"register", "daemon", "exec", "oci-push"}
	guest := t.TempDir()
	for _, name := range commands {
		run(guest, name, true)
	}
	for _, path := range []string{
		"etc/hanzo/cloud-build",
		"etc/systemd/system/hanzo-vm-k3s.service",
		"etc/systemd/system/hanzo-host-tune.service",
		"Library/LaunchAgents/ai.hanzo.hanzod.plist",
	} {
		host := t.TempDir()
		marker := filepath.Join(host, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(marker), 0o755))
		// Nix store links can be temporarily dangling during an update.
		require.NoError(t, os.Symlink("missing", marker))
		for _, name := range commands {
			run(host, name, false)
		}
		run(host, "generate-config", true)
	}
}
