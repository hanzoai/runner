// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package claim

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client/mocks"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	factory "hanzo.ai/git/modules/actions/runner"
)

func TestRunOnce(t *testing.T) {
	task := &factory.Task{ID: 42}
	reportErr := errors.New("final report failed")
	for _, tc := range []struct {
		name     string
		out      *factory.TaskOut
		claimErr error
		runErr   error
		runs     int
	}{
		{"assigned", &factory.TaskOut{Task: task}, nil, nil, 1},
		{"empty", &factory.TaskOut{}, nil, nil, 0},
		{"nil", nil, nil, nil, 0},
		{"timeout", nil, context.DeadlineExceeded, nil, 0},
		{"report failed", &factory.TaskOut{Task: task}, nil, reportErr, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := mocks.NewClient(t)
			cli.On("Task", mock.Anything, &factory.TaskIn{}).Return(tc.out, tc.claimErr).Once()
			runs := 0
			err := Run(t.Context(), cli, func(_ context.Context, got *factory.Task) error {
				runs++
				require.Same(t, task, got)
				return tc.runErr
			}, time.Minute)
			if tc.claimErr != nil {
				require.ErrorIs(t, err, tc.claimErr)
			} else {
				require.ErrorIs(t, err, tc.runErr)
			}
			require.Equal(t, tc.runs, runs)
		})
	}
}

func TestCancelClaim(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli := mocks.NewClient(t)
	cli.On("Task", mock.Anything, &factory.TaskIn{}).Return(
		func(request context.Context, _ *factory.TaskIn) (*factory.TaskOut, error) {
			cancel()
			return nil, request.Err()
		},
	).Once()
	require.ErrorIs(t, Run(ctx, cli, nil, time.Minute), context.Canceled)
	// Shutdown before delivery must not issue a second claim.
	require.ErrorIs(t, Run(ctx, cli, nil, time.Minute), context.Canceled)
}

func TestShutdownWaitsForFinalReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cli := mocks.NewClient(t)
		cli.On("Task", mock.Anything, &factory.TaskIn{}).Return(&factory.TaskOut{Task: &factory.Task{}}, nil).Once()
		reported := false
		err := Run(ctx, cli, func(job context.Context, _ *factory.Task) error {
			start := time.Now()
			cancel()
			require.NoError(t, job.Err())
			<-job.Done()
			require.Equal(t, time.Minute, time.Since(start))
			reported = true
			return job.Err()
		}, time.Minute)
		require.ErrorIs(t, err, context.Canceled)
		require.True(t, reported)
	})
}

func TestRunnerPanic(t *testing.T) {
	cli := mocks.NewClient(t)
	cli.On("Task", mock.Anything, &factory.TaskIn{}).Return(&factory.TaskOut{Task: &factory.Task{}}, nil).Once()
	err := Run(t.Context(), cli, func(context.Context, *factory.Task) error {
		panic("task payload")
	}, time.Minute)
	require.ErrorContains(t, err, "runner panic")
	require.NotContains(t, err.Error(), "task payload")
}
