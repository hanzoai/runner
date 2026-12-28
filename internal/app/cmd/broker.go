// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/hanzoai/runner/internal/pkg/broker"
	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/labels"

	"github.com/spf13/cobra"
)

// defaultBrokerAddr is where the runner of the pod finds the broker: the pod's own loopback.
const defaultBrokerAddr = "127.0.0.1:8099"

type brokerArgs struct {
	Host bool
}

// runBroker serves the binary ZAP runner protocol to the runner beside it, as the owner the jobs
// are billed to. It is the only process that holds the owner's runner credential, so the
// runner, and the steps that run as it, hold none. The environment names Hanzo Factory
// (RUNNER_INSTANCE_URL or RUNNER_URL) and the credential (HANZO_IAM_ISSUER and
// HANZO_IAM_ASSERTION, the file it is in). A pod's broker is for the one job the pod was
// started for (HANZO_RUNNER_JOB); a host's (--host) is for the owner named in RUNNER_OWNER, under
// the name of RUNNER_NAME (the host's name when unset), with the labels of RUNNER_LABELS, and runs as a user of its own, the only one that can read the
// credential file and the only one that can write HANZO_RUNNER_BROKER_STATE, the file that keeps its
// runner's handle across a restart.
// validateBrokerListenAddr checks HANZO_RUNNER_BROKER_ADDR and HANZO_RUNNER_BROKER_MODE,
// allowing either a Unix Domain Socket (`zap+unix:///path/to/broker.sock` or
// `unix:///path/to/broker.sock`) or a loopback TCP address.
func validateBrokerListenAddr(addr, rawMode string) (string, os.FileMode, error) {
	if strings.TrimSpace(addr) == "" {
		addr = defaultBrokerAddr
	}
	if _, isUnix, err := broker.ParseUnixSocketAddr(addr); err != nil {
		return "", 0, fmt.Errorf("HANZO_RUNNER_BROKER_ADDR: %w", err)
	} else if isUnix {
		mode, err := broker.ParseSocketMode(rawMode)
		if err != nil {
			return "", 0, err
		}
		return addr, mode, nil
	}
	hostPort := addr
	if idx := strings.Index(hostPort, "://"); idx >= 0 {
		scheme := hostPort[:idx]
		if scheme != "http" && scheme != "zap" {
			return "", 0, fmt.Errorf("HANZO_RUNNER_BROKER_ADDR %q has unsupported scheme %q", addr, scheme)
		}
		hostPort = hostPort[idx+3:]
	}
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return "", 0, fmt.Errorf("HANZO_RUNNER_BROKER_ADDR %q is not a zap+unix:// socket or loopback address: only the pod's own runner may reach the broker", addr)
	}
	return addr, 0, nil
}

func resolveInstanceURLFromEnv() string {
	if u := strings.TrimSpace(os.Getenv("RUNNER_INSTANCE_URL")); u != "" {
		return u
	}
	return strings.TrimSpace(os.Getenv("RUNNER_URL"))
}

func isTruthyEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func runBroker(ctx context.Context, args *brokerArgs) func(*cobra.Command, []string) error {
	return func(*cobra.Command, []string) error {
		instanceURL := resolveInstanceURLFromEnv()
		if _, err := client.ValidateForgeURL(instanceURL); err != nil {
			return fmt.Errorf("RUNNER_INSTANCE_URL: %w", err)
		}
		listenAddr, sockMode, err := validateBrokerListenAddr(os.Getenv("HANZO_RUNNER_BROKER_ADDR"), os.Getenv("HANZO_RUNNER_BROKER_MODE"))
		if err != nil {
			return err
		}
		// A host's steps run as the runner's user, so the credential file is the broker's user's alone.
		accountFromEnv := client.AccountFromEnv
		if args.Host {
			accountFromEnv = client.HostAccountFromEnv
		}
		account, err := accountFromEnv()
		if err != nil {
			return err
		}
		var b *broker.Broker
		if args.Host {
			var names []string
			for _, v := range strings.Split(os.Getenv("RUNNER_LABELS"), ",") {
				if v = strings.TrimSpace(v); v == "" {
					continue
				}
				l, perr := labels.Parse(v)
				if perr != nil {
					return fmt.Errorf("RUNNER_LABELS %q: %w", v, perr)
				}
				names = append(names, l.Name)
			}
			// The runner's name is the one the runner itself registers under: RUNNER_NAME, else the host's.
			name := strings.TrimSpace(os.Getenv("RUNNER_NAME"))
			if name == "" {
				if name, err = os.Hostname(); err != nil {
					return fmt.Errorf("RUNNER_NAME is not set and the host has no name: %w", err)
				}
			}
			b, err = broker.NewHost(instanceURL, account, strings.TrimSpace(os.Getenv("RUNNER_OWNER")), name, names, os.Getenv("HANZO_RUNNER_BROKER_STATE"))
		} else {
			var job int64
			job, err = strconv.ParseInt(os.Getenv("HANZO_RUNNER_JOB"), 10, 64)
			if err != nil || job <= 0 {
				return errors.New("HANZO_RUNNER_JOB is not the id of the job this pod was started for")
			}
			b, err = broker.New(instanceURL, account, job)
		}
		if err != nil {
			return fmt.Errorf("broker: %w", err)
		}
		if sockMode != 0 {
			b.SetSocketMode(sockMode)
		}
		return b.Listen(ctx, listenAddr)
	}
}
