// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/config"
	"github.com/hanzoai/runner/internal/pkg/labels"
	"github.com/hanzoai/runner/internal/pkg/ver"

	"github.com/mattn/go-isatty"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	factory "hanzo.ai/git/modules/actions/runner"
)

// runRegister registers a runner to the server
func runRegister(ctx context.Context, regArgs *registerArgs, configFile *string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		log.SetReportCaller(false)
		isTerm := isatty.IsTerminal(os.Stdout.Fd())
		log.SetFormatter(&log.TextFormatter{
			DisableColors:    !isTerm,
			DisableTimestamp: true,
		})
		log.SetLevel(log.DebugLevel)

		log.Infof("Registering runner, arch=%s, os=%s, version=%s.",
			goruntime.GOARCH, goruntime.GOOS, ver.Version())

		// runner always needs root permission
		if os.Getuid() != 0 {
			// TODO: use a better way to check root permission
			log.Warnf("Runner in user-mode.")
		}

		if regArgs.NoInteractive {
			if err := registerNoInteractive(ctx, *configFile, regArgs); err != nil {
				return err
			}
		} else {
			go func() {
				if err := registerInteractive(ctx, *configFile, regArgs); err != nil {
					log.Fatal(err)
					return
				}
				os.Exit(0)
			}()

			c := make(chan os.Signal, 1)
			signal.Notify(c, os.Interrupt)
			<-c
		}

		return nil
	}
}

// registerArgs represents the arguments for register command
type registerArgs struct {
	NoInteractive bool
	InstanceAddr  string
	RunnerName    string
	Labels        string
	Ephemeral     bool
	Owner         string
}

type registerStage int8

const (
	StageUnknown              registerStage = -1
	StageOverwriteLocalConfig registerStage = iota + 1
	StageInputInstance
	StageInputRunnerName
	StageInputLabels
	StageWaitingForRegistration
	StageExit
)

var defaultLabels = labels.DefaultLabels

type registerInputs struct {
	InstanceAddr string
	RunnerName   string
	Labels       []string
	Ephemeral    bool
	Owner        string
}

func (r *registerInputs) validate() error {
	if r.InstanceAddr == "" {
		return errors.New("instance address is empty")
	}
	if len(r.Labels) > 0 {
		return validateLabels(r.Labels)
	}
	return nil
}

func validateLabels(ls []string) error {
	for _, label := range ls {
		if _, err := labels.Parse(label); err != nil {
			return err
		}
	}
	return nil
}

func (r *registerInputs) stageValue(stage registerStage) string {
	switch stage {
	case StageInputInstance:
		return r.InstanceAddr
	case StageInputRunnerName:
		return r.RunnerName
	case StageInputLabels:
		if len(r.Labels) > 0 {
			return strings.Join(r.Labels, ",")
		}
	}
	return ""
}

func (r *registerInputs) assignToNext(stage registerStage, value string, cfg *config.Config) registerStage {
	// must set instance address.
	// if empty, keep current stage.
	if stage == StageInputInstance {
		if value == "" {
			return stage
		}
	}

	// set hostname for runner name if empty
	if stage == StageInputRunnerName && value == "" {
		value, _ = os.Hostname()
	}

	switch stage {
	case StageOverwriteLocalConfig:
		if value == "Y" || value == "y" {
			return StageInputInstance
		}
		return StageExit
	case StageInputInstance:
		r.InstanceAddr = value
		return StageInputRunnerName
	case StageInputRunnerName:
		r.RunnerName = value
		// if there are some labels configured in config file, skip input labels stage
		if len(cfg.Runner.Labels) > 0 {
			ls := make([]string, 0, len(cfg.Runner.Labels))
			for _, l := range cfg.Runner.Labels {
				_, err := labels.Parse(l)
				if err != nil {
					log.WithError(err).Warnf("ignored invalid label %q", l)
					continue
				}
				ls = append(ls, l)
			}
			if len(ls) == 0 {
				log.Warn("no valid labels configured in config file, runner may not be able to pick up jobs")
			}
			r.Labels = ls
			return StageWaitingForRegistration
		}
		return StageInputLabels
	case StageInputLabels:
		r.Labels = defaultLabels
		if value != "" {
			r.Labels = strings.Split(value, ",")
		}

		if validateLabels(r.Labels) != nil {
			log.Infoln("Invalid labels, please input again, leave blank to use the default labels (for example, ubuntu-latest:host,hanzo-os:host)")
			r.Labels = nil
			return StageInputLabels
		}
		return StageWaitingForRegistration
	}
	return StageUnknown
}

func initInputs(regArgs *registerArgs) *registerInputs {
	inst := strings.TrimSpace(regArgs.InstanceAddr)
	if inst == "" {
		inst = resolveInstanceURLFromEnv()
	}
	name := strings.TrimSpace(regArgs.RunnerName)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("RUNNER_NAME"))
	}
	owner := strings.TrimSpace(regArgs.Owner)
	if owner == "" {
		owner = strings.TrimSpace(os.Getenv("RUNNER_OWNER"))
	}
	ephemeral := regArgs.Ephemeral || isTruthyEnv("RUNNER_EPHEMERAL")
	inputs := &registerInputs{
		InstanceAddr: inst,
		RunnerName:   name,
		Ephemeral:    ephemeral,
		Owner:        owner,
	}
	rawLabels := strings.TrimSpace(regArgs.Labels)
	if rawLabels == "" {
		rawLabels = strings.TrimSpace(os.Getenv("RUNNER_LABELS"))
	}
	if rawLabels != "" {
		inputs.Labels = strings.Split(rawLabels, ",")
	}
	return inputs
}

func registerInteractive(ctx context.Context, configFile string, regArgs *registerArgs) error {
	var (
		reader = bufio.NewReader(os.Stdin)
		stage  = StageInputInstance
	)

	cfg, err := config.LoadDefault(configFile)
	if err != nil {
		return fmt.Errorf("failed to load config: %v", err)
	}
	if f, err := os.Stat(cfg.Runner.File); err == nil && !f.IsDir() {
		stage = StageOverwriteLocalConfig
	}
	inputs := initInputs(regArgs)

	for {
		cmdString := inputs.stageValue(stage)
		if cmdString == "" {
			printStageHelp(stage)
			var err error
			cmdString, err = reader.ReadString('\n')
			if err != nil {
				return err
			}
		}
		stage = inputs.assignToNext(stage, strings.TrimSpace(cmdString), cfg)

		if stage == StageWaitingForRegistration {
			log.Infof("Registering runner, name=%s, instance=%s, labels=%v.", inputs.RunnerName, inputs.InstanceAddr, inputs.Labels)
			if err := doRegister(ctx, cfg, inputs); err != nil {
				return fmt.Errorf("Failed to register runner: %w", err)
			}
			log.Infof("Runner registered successfully.")
			return nil
		}

		if stage == StageExit {
			return nil
		}

		if stage <= StageUnknown {
			log.Errorf("Invalid input, please re-run act command.")
			return nil
		}
	}
}

func printStageHelp(stage registerStage) {
	switch stage {
	case StageOverwriteLocalConfig:
		log.Infoln("Runner is already registered, overwrite local config? [y/N]")
	case StageInputInstance:
		log.Infoln("Enter the Hanzo Git instance URL (for example, https://git.hanzo.ai/):")
	case StageInputRunnerName:
		hostname, _ := os.Hostname()
		log.Infof("Enter the runner name (if set empty, use hostname: %s):\n", hostname)
	case StageInputLabels:
		log.Infoln("Enter the runner labels, leave blank to use the default labels (comma-separated, for example, ubuntu-latest:host,hanzo-os:host):")
	case StageWaitingForRegistration:
		log.Infoln("Waiting for registration...")
	}
}

func registerNoInteractive(ctx context.Context, configFile string, regArgs *registerArgs) error {
	cfg, err := config.LoadDefault(configFile)
	if err != nil {
		return err
	}
	inputs := initInputs(regArgs)
	// specify labels in config file.
	if len(cfg.Runner.Labels) > 0 {
		if regArgs.Labels != "" {
			log.Warn("Labels from command will be ignored, use labels defined in config file.")
		}
		inputs.Labels = cfg.Runner.Labels
	}
	if len(inputs.Labels) == 0 {
		inputs.Labels = defaultLabels
	}

	if inputs.RunnerName == "" {
		inputs.RunnerName, _ = os.Hostname()
		log.Infof("Runner name is empty, use hostname '%s'.", inputs.RunnerName)
	}
	if err := inputs.validate(); err != nil {
		log.WithError(err).Errorf("Invalid input, please re-run act command.")
		return err
	}
	if err := doRegister(ctx, cfg, inputs); err != nil {
		return fmt.Errorf("Failed to register runner: %w", err)
	}
	log.Infof("Runner registered successfully.")
	return nil
}

// Linux VMs can start the runner before its broker has bound the shared socket.
var waitForBroker func(context.Context, string) error

func doRegister(ctx context.Context, cfg *config.Config, inputs *registerInputs) error {
	// The runner is its owner's, with the runner credential IAM issued to that owner:
	// Hanzo Factory keeps no secret of its own for it, and this file holds none.
	account, err := client.TokensFromEnv()
	if err != nil {
		return err
	}
	if inputs.Ephemeral && waitForBroker != nil {
		path, local, err := client.ParseBrokerUnixSocket(client.BrokerFromEnv())
		if err != nil {
			return err
		}
		if local {
			ready, cancel := context.WithTimeout(ctx, cfg.Runner.FetchTimeout)
			defer cancel()
			if err := waitForBroker(ready, path); err != nil {
				return fmt.Errorf("runner broker readiness: %w", err)
			}
		}
	}
	// A runner that registers again under its name is the same runner only when it presents the
	// handle Hanzo Factory gave it: the name alone is not one.
	var uuid string
	if held, err := config.LoadRegistration(cfg.Runner.File); err == nil && held.Name == inputs.RunnerName {
		uuid = held.UUID
	}
	cli, err := client.New(inputs.InstanceAddr, uuid, account, cfg.Runner.Insecure, cfg.Runner.FetchTimeout)
	if err != nil {
		return err
	}

	reg := &config.Registration{
		Name:      inputs.RunnerName,
		Address:   inputs.InstanceAddr,
		Labels:    inputs.Labels,
		Ephemeral: inputs.Ephemeral,
	}

	ls := make([]string, len(reg.Labels))
	for i, v := range reg.Labels {
		l, _ := labels.Parse(v)
		ls[i] = l.Name
	}
	jobID, ephemeral, err := resolveRegisterJob(reg.Ephemeral)
	if err != nil {
		return err
	}
	reg.Ephemeral = ephemeral

	// register new runner.
	// Registering is also the reachability check: nothing else has to prove
	// Hanzo Factory is there first.
	out, err := cli.Register(ctx, &factory.RegisterIn{
		Name:         reg.Name,
		Version:      ver.Version(),
		Labels:       ls,
		Ephemeral:    ephemeral,
		Capabilities: ver.Capabilities(),
		Job:          jobID,
		Owner:        inputs.Owner,
	})
	if err != nil {
		log.WithError(err).Error("poller: cannot register new runner")
		return err
	}

	reg.ID = out.Runner.ID
	reg.UUID = out.Runner.UUID
	reg.Name = out.Runner.Name

	if ephemeral != out.Runner.Ephemeral {
		// TODO we cannot remove the configuration via runner api, if we return an error here we just fill the database
		log.Error("poller: cannot register new runner as ephemeral upgrade Hanzo Git to gain security, run-once will be used automatically")
	}

	if err := config.SaveRegistration(cfg.Runner.File, reg); err != nil {
		return fmt.Errorf("failed to save runner config: %w", err)
	}
	return nil
}

func resolveRegisterJob(flagEphemeral bool) (int64, bool, error) {
	raw := strings.TrimSpace(os.Getenv("HANZO_RUNNER_JOB"))
	if raw == "" {
		return 0, flagEphemeral, nil
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed <= 0 {
		return 0, false, fmt.Errorf("HANZO_RUNNER_JOB %q is not a valid job id", raw)
	}
	return parsed, true, nil
}
