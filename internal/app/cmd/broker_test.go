// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzoai/runner/internal/pkg/broker"
	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/config"
	factory "hanzo.ai/git/modules/actions/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"zap-proto.io/zip"
)

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func TestValidateBrokerListenAddrAndZapUnixCustomModeE2E(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "gr-cmd-zap-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	sockPath := filepath.Join(sockDir, "broker.sock")
	listenAddr, mode, err := validateBrokerListenAddr("zap+unix://"+sockPath, "0660")
	require.NoError(t, err)
	assert.Equal(t, "zap+unix://"+sockPath, listenAddr)
	assert.Equal(t, os.FileMode(0o660), mode)

	_, defaultMode, err := validateBrokerListenAddr("unix://"+sockPath, "")
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), defaultMode)

	// Stand up mock upstream Factory speaking binary ZAP on loopback
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		assert.Equal(t, "Bearer owner-iam", in.Token)
		assert.Contains(t, in.Capabilities, "cancelling")
		return &factory.RegisterOut{Runner: factory.Identity{ID: 9, UUID: "uds-uuid-9", Name: in.Name, Ephemeral: true}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		assert.Equal(t, "uds-uuid-9", in.UUID)
		assert.Equal(t, "Bearer owner-iam", in.Token)
		return &factory.TaskOut{Queue: 12}, nil
	})
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	upAddr := upLn.Addr().String()
	require.NoError(t, upLn.Close())
	upHost, err := zip.Serve(app, "http://"+upAddr)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = app.Shutdown()
		_ = upHost.Wait()
	})
	require.Eventually(t, func() bool {
		c, derr := net.DialTimeout("tcp", upAddr, 50*time.Millisecond)
		if derr != nil {
			return false
		}
		return c.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)

	b, err := broker.New("http://"+upAddr, staticToken("owner-iam"), 99)
	require.NoError(t, err)
	b.SetSocketMode(mode)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Listen(ctx, listenAddr) }()
	t.Cleanup(func() {
		cancel()
		_ = <-done
	})
	require.Eventually(t, func() bool {
		c, derr := net.DialTimeout("unix", sockPath, 50*time.Millisecond)
		if derr != nil {
			return false
		}
		return c.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)

	info, err := os.Lstat(sockPath)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSocket)
	assert.Equal(t, os.FileMode(0o660), info.Mode().Perm())

	t.Setenv("HANZO_RUNNER_BROKER", listenAddr)
	t.Setenv("HANZO_RUNNER_JOB", "99")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("RUNNER_REGISTRATION_TOKEN", "")
	cfg := &config.Config{}
	cfg.Runner.File = filepath.Join(sockDir, ".runner")
	cfg.Runner.FetchTimeout = 5 * time.Second
	require.NoError(t, doRegister(ctx, cfg, &registerInputs{
		InstanceAddr: "https://factory.hanzo.ai", RunnerName: "pod", Ephemeral: true,
	}))
	reg, err := config.LoadRegistration(cfg.Runner.File)
	require.NoError(t, err)
	assert.Equal(t, "uds-uuid-9", reg.UUID)

	runCli, err := client.New(reg.Address, reg.UUID, client.Brokered{}, false, 5*time.Second)
	require.NoError(t, err)
	taskOut, err := runCli.Task(context.Background(), &factory.TaskIn{Queue: 12})
	require.NoError(t, err)
	assert.Equal(t, int64(12), taskOut.Queue)
}

func TestValidateBrokerListenAddrRejectsUnsafeAddressesAndModes(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "gr-cmd-bad-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	regular := filepath.Join(sockDir, "not-a-socket")
	require.NoError(t, os.WriteFile(regular, []byte("keep"), 0o600))
	_, err = broker.BindUnixSocket(regular, 0o600)
	require.Error(t, err)
	kept, readErr := os.ReadFile(regular)
	require.NoError(t, readErr)
	assert.Equal(t, "keep", string(kept))

	for _, badAddr := range []string{
		"0.0.0.0:8099",
		"10.43.0.10:8099",
		"http://10.43.0.10:8099",
		"zap://10.43.0.10:8099",
		"https://127.0.0.1:8099",
		"zap+unix://relative/broker.sock",
		"zap+unix:///",
	} {
		_, _, err = validateBrokerListenAddr(badAddr, "")
		assert.Error(t, err, "addr %q", badAddr)
	}

	for _, badMode := range []string{"0", "0999", "1777", "invalid"} {
		_, _, err = validateBrokerListenAddr("zap+unix://"+filepath.Join(sockDir, "m.sock"), badMode)
		assert.Error(t, err, "mode %q", badMode)
	}
}
