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
	"github.com/stretchr/testify/require"
)

func TestEphemeralBrokerReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "broker.sock")
	done := make(chan error, 1)
	go func() { done <- waitForBroker(ctx, path) }()
	ln, err := broker.BindUnixSocket(path, 0o600)
	require.NoError(t, err)
	defer ln.Close()
	require.NoError(t, <-done)
	require.NoError(t, waitForBroker(ctx, path))
}

func TestEphemeralBrokerRejectsFilesAndStopsWaiting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broker.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, waitForBroker(ctx, path), context.DeadlineExceeded)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.ErrorContains(t, waitForBroker(t.Context(), path), "not a socket")
}

func TestStaleBroker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broker.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	ln.SetUnlinkOnClose(false)
	require.NoError(t, ln.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, waitForBroker(ctx, path), context.DeadlineExceeded)
}
