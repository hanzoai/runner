// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package run

import (
	"context"
	"errors"
	"testing"

	"github.com/hanzoai/runner/internal/pkg/client/mocks"
	"github.com/hanzoai/runner/internal/pkg/config"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	factory "hanzo.ai/git/modules/actions/runner"
)

func TestEphemeralRequiresServerConfirmation(t *testing.T) {
	cli := mocks.NewClient(t)
	r := &Runner{client: cli}
	require.False(t, r.ephemeral.Load())
	for _, tc := range []struct {
		single bool
		err    error
	}{
		{true, nil},
		{false, nil},
		{true, nil},
		{true, errors.New("declare failed")},
	} {
		cli.On("Declare", mock.Anything, mock.Anything).Return(&factory.DeclareOut{
			Runner: factory.Identity{Ephemeral: tc.single},
		}, tc.err).Once()
		_, err := r.Declare(t.Context(), nil)
		require.ErrorIs(t, err, tc.err)
		require.Equal(t, tc.err == nil && tc.single, r.ephemeral.Load())
	}
}

func TestDeclareKeepsCancellationSupport(t *testing.T) {
	cli := mocks.NewClient(t)
	r := &Runner{client: cli}
	cli.On("Declare", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
			require.Contains(t, in.Capabilities, "cancelling")
			// A previous request must not be able to change the next one.
			clear(in.Capabilities)
			return &factory.DeclareOut{}, nil
		}).Twice()
	for range 2 {
		_, err := r.Declare(t.Context(), nil)
		require.NoError(t, err)
	}
}

func TestFinalReportAfterCancellation(t *testing.T) {
	logErr, stateErr := errors.New("log unavailable"), errors.New("state unavailable")
	for _, tt := range []struct {
		name       string
		log, state error
	}{
		{"delivered", nil, nil},
		{"logs failed", logErr, nil},
		{"state failed", nil, stateErr},
		{"both failed", logErr, stateErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := config.LoadDefault("")
			require.NoError(t, err)
			client := mocks.NewClient(t)
			var logCtx context.Context
			logCall := client.On("Log", mock.Anything, mock.Anything).Return(
				func(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error) {
					require.True(t, in.Last)
					require.NoError(t, ctx.Err())
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					logCtx = ctx
					return &factory.LogOut{Ack: in.Index + int64(len(in.Lines))}, tt.log
				}).Once()
			stateCall := client.On("State", mock.Anything, mock.Anything).Return(
				func(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error) {
					require.ErrorIs(t, logCtx.Err(), context.Canceled)
					require.NoError(t, ctx.Err())
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					require.Equal(t, factory.Failure, in.State.Result)
					return &factory.StateOut{}, tt.state
				}).Once()
			mock.InOrder(logCall, stateCall)

			// An invalid workflow fails before any steps start. Only failure to
			// deliver that result should fail the runner itself.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			runner := Runner{cfg: cfg, client: client}
			err = runner.Run(ctx, &factory.Task{ID: 7, Workflow: []byte("jobs: [")})
			if tt.log == nil && tt.state == nil {
				require.NoError(t, err)
			}
			if tt.log != nil {
				require.ErrorIs(t, err, tt.log)
			}
			if tt.state != nil {
				require.ErrorIs(t, err, tt.state)
			}
		})
	}
}
