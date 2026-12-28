// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanzoai/runner/internal/app/claim"
	"github.com/hanzoai/runner/internal/app/run"
	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/config"
	"github.com/hanzoai/runner/internal/pkg/labels"
	"github.com/hanzoai/runner/internal/pkg/metrics"
	"github.com/hanzoai/runner/internal/pkg/ver"

	"github.com/mattn/go-isatty"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

func runDaemon(ctx context.Context, daemArgs *daemonArgs, configFile *string) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadDefault(*configFile)
		if err != nil {
			return fmt.Errorf("invalid configuration: %w", err)
		}

		initLogging(cfg)
		log.Infoln("Starting runner daemon")

		reg, err := config.LoadRegistration(cfg.Runner.File)
		if os.IsNotExist(err) {
			log.Error("registration file not found, please register the runner first")
			return err
		} else if err != nil {
			return fmt.Errorf("failed to load registration file: %w", err)
		}

		lbls := reg.Labels
		if len(cfg.Runner.Labels) > 0 {
			lbls = cfg.Runner.Labels
		}

		ls := labels.Labels{}
		for _, l := range lbls {
			label, err := labels.Parse(l)
			if err != nil {
				log.WithError(err).Warnf("ignored invalid label %q", l)
				continue
			}
			ls = append(ls, label)
		}
		if len(ls) == 0 {
			log.Warn("no labels configured, runner may not be able to pick up jobs")
		}

		if !slices.Equal(reg.Labels, ls.ToStrings()) {
			reg.Labels = ls.ToStrings()
			if err := config.SaveRegistration(cfg.Runner.File, reg); err != nil {
				return fmt.Errorf("failed to save runner config: %w", err)
			}
			log.Infof("labels updated to: %v", reg.Labels)
		}

		// The daemon runs the steps of every job it takes, as itself, so it holds no credential: it
		// reaches Hanzo Factory through a broker (`runner broker`, in a pod's other container or a host's
		// own user) that does, unless RUNNER_REGISTRATION_TOKEN was provided directly.
		if client.BrokerFromEnv() == "" && client.RegistrationTokenFromEnv() == "" {
			return errors.New("HANZO_RUNNER_BROKER names no broker: the daemon holds no credential, and `runner broker` presents it")
		}
		account, err := client.TokensFromEnv()
		if err != nil {
			return err
		}
		cli, err := client.New(reg.Address, reg.UUID, account, cfg.Runner.Insecure, cfg.Runner.FetchTimeout)
		if err != nil {
			return err
		}

		runner := run.NewRunner(cfg, reg, cli)

		// declare the labels of the runner before fetching tasks
		declared, err := runner.Declare(ctx, ls.Names())
		if err != nil {
			log.WithError(err).Error("fail to invoke Declare")
			return err
		}
		log.Infof("runner: %s, with version: %s, with labels: %v, declare successfully",
			declared.Runner.Name, declared.Runner.Version, declared.Runner.Labels)

		if cfg.Metrics.Enabled {
			metrics.Init()
			metrics.RunnerInfo.WithLabelValues(ver.Version(), declared.Runner.Name).Set(1)
			metrics.RegisterUptimeFunc(time.Now())
			metrics.RegisterRunningJobsFunc(runner.RunningCount)
			metrics.StartServer(ctx, cfg.Metrics.Addr)
		}

		_ = daemArgs
		return claim.Run(ctx, cli, runner.Run, cfg.Runner.ShutdownTimeout)
	}
}

type daemonArgs struct {
	Once bool
}

// initLogging setup the global logrus logger.
func initLogging(cfg *config.Config) {
	callPrettyfier := func(f *runtime.Frame) (string, string) {
		// get function name
		s := strings.Split(f.Function, ".")
		funcname := "[" + s[len(s)-1] + "]"
		// get file name and line number
		_, filename := path.Split(f.File)
		filename = "[" + filename + ":" + strconv.Itoa(f.Line) + "]"
		return funcname, filename
	}

	isTerm := isatty.IsTerminal(os.Stdout.Fd())
	format := &log.TextFormatter{
		DisableColors:    !isTerm,
		FullTimestamp:    true,
		CallerPrettyfier: callPrettyfier,
	}
	log.SetFormatter(format)

	l := cfg.Log.Level
	if l == "" {
		log.Infof("Log level not set, sticking to info")
		return
	}

	level, err := log.ParseLevel(l)
	if err != nil {
		log.WithError(err).
			Errorf("invalid log level: %q", l)
	}

	// debug level
	switch level {
	case log.DebugLevel, log.TraceLevel:
		log.SetReportCaller(true) // Only in debug or trace because it takes a performance toll
		log.Infof("Log level %s requested, setting up report caller for further debugging", level)
	}

	if log.GetLevel() != level {
		log.Infof("log level set to %v", level)
		log.SetLevel(level)
	}
}
