// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hanzoai/runner/internal/pkg/config"
	"github.com/hanzoai/runner/internal/pkg/ver"

	"github.com/spf13/cobra"
)

func Execute(ctx context.Context) {
	if err := command(ctx, "/").Execute(); err != nil {
		os.Exit(1)
	}
}

// The runner's host executor runs inside the build VM. Managed machines
// submit work to Hanzo Factory even while their daemon is unavailable.
func command(ctx context.Context, root string) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:          "runner",
		Short:        "Run Hanzo Factory jobs inside hanzo-vm.",
		Args:         cobra.MaximumNArgs(1),
		Version:      ver.Version(),
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			switch cmd.Name() {
			case "register", "daemon", "exec", "oci-push":
				for _, path := range []string{
					"etc/hanzo/cloud-build",
					"etc/systemd/system/hanzo-vm-k3s.service",
					"etc/systemd/system/hanzo-host-tune.service",
					"Library/LaunchAgents/ai.hanzo.hanzod.plist",
				} {
					if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
						return fmt.Errorf("host execution disabled. Use hanzo build --cloud or hanzo test --cloud")
					}
				}
			}
			return nil
		},
	}
	configFile := ""
	rootCmd.PersistentFlags().StringVarP(&configFile, "config", "c", "", "Config file path")

	// ./runner register
	var regArgs registerArgs
	registerCmd := &cobra.Command{
		Use:   "register",
		Short: "Register a runner to the server",
		Args:  cobra.MaximumNArgs(0),
		RunE:  runRegister(ctx, &regArgs, &configFile), // must use a pointer to regArgs
	}
	registerCmd.Flags().BoolVar(&regArgs.NoInteractive, "no-interactive", false, "Disable interactive mode")
	registerCmd.Flags().StringVar(&regArgs.InstanceAddr, "instance", "", "Hanzo Factory instance address")
	registerCmd.Flags().StringVar(&regArgs.RunnerName, "name", "", "Runner name")
	registerCmd.Flags().StringVar(&regArgs.Labels, "labels", "", "Runner tags, comma separated")
	registerCmd.Flags().StringVar(&regArgs.Owner, "owner", "", "The organization the runner is for, by its name on Hanzo Factory; the credential's own person when unset")
	registerCmd.Flags().BoolVar(&regArgs.Ephemeral, "ephemeral", false, "Configure the runner to be ephemeral and only ever be able to pick a single job (stricter than --once)")
	rootCmd.AddCommand(registerCmd)

	// ./runner daemon
	var daemArgs daemonArgs
	daemonCmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run as a runner daemon",
		Args:  cobra.MaximumNArgs(0),
		RunE:  runDaemon(ctx, &daemArgs, &configFile),
	}
	daemonCmd.Flags().BoolVar(&daemArgs.Once, "once", false, "Run one job then exit")
	rootCmd.AddCommand(daemonCmd)

	// ./runner broker
	var brokerArgs brokerArgs
	brokerCmd := &cobra.Command{
		Use:   "broker",
		Short: "Hold an IAM credential and present it for the runner beside it, so the jobs of that runner never read it",
		Args:  cobra.MaximumNArgs(0),
		RunE:  runBroker(ctx, &brokerArgs),
	}
	brokerCmd.Flags().BoolVar(&brokerArgs.Host, "host", false, "Broker for the runner of a host, which serves its owner's jobs for as long as it runs, instead of the one job of a pod")
	rootCmd.AddCommand(brokerCmd)

	// ./runner exec
	rootCmd.AddCommand(loadExecCmd(ctx))

	// ./runner oci-push
	rootCmd.AddCommand(loadOCIPushCmd(ctx))

	// ./runner generate-config
	rootCmd.AddCommand(&cobra.Command{
		Use:   "generate-config",
		Short: "Generate an example config file",
		Args:  cobra.MaximumNArgs(0),
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Printf("%s", config.Example)
		},
	})

	// ./runner cache-server
	var cacheArgs cacheServerArgs
	cacheCmd := &cobra.Command{
		Use:   "cache-server",
		Short: "Start a cache server for the cache action",
		Args:  cobra.MaximumNArgs(0),
		RunE:  runCacheServer(&configFile, &cacheArgs),
	}
	cacheCmd.Flags().StringVarP(&cacheArgs.Dir, "dir", "d", "", "Cache directory")
	cacheCmd.Flags().StringVarP(&cacheArgs.Host, "host", "s", "", "Host of the cache server")
	cacheCmd.Flags().Uint16VarP(&cacheArgs.Port, "port", "p", 0, "Port of the cache server")
	rootCmd.AddCommand(cacheCmd)

	// hide completion command
	rootCmd.CompletionOptions.HiddenDefaultCmd = true

	return rootCmd
}
