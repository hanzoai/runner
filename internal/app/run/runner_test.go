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
	forge "hanzo.ai/git/modules/actions/runner"
)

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
				func(ctx context.Context, in *forge.LogIn) (*forge.LogOut, error) {
					require.True(t, in.Last)
					require.NoError(t, ctx.Err())
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					logCtx = ctx
					return &forge.LogOut{Ack: in.Index + int64(len(in.Lines))}, tt.log
				}).Once()
			stateCall := client.On("State", mock.Anything, mock.Anything).Return(
				func(ctx context.Context, in *forge.StateIn) (*forge.StateOut, error) {
					require.ErrorIs(t, logCtx.Err(), context.Canceled)
					require.NoError(t, ctx.Err())
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					require.Equal(t, forge.Failure, in.State.Result)
					return &forge.StateOut{}, tt.state
				}).Once()
			mock.InOrder(logCall, stateCall)

			// An invalid workflow fails before any steps start. Only failure to
			// deliver that result should fail the runner itself.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			runner := Runner{cfg: cfg, client: client}
			err = runner.Run(ctx, &forge.Task{ID: 7, Workflow: []byte("jobs: [")})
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
