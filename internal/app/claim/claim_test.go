// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package claim

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/client/mocks"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	factory "hanzo.ai/git/modules/actions/runner"
	"zap-proto.io/fiber/v3/middleware/adaptor"
	"zap-proto.io/zip"
)

type token string

func (t token) Token(context.Context) (string, error) { return string(t), nil }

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

// factoryEdge serves a task claim and its reports over a real client. gone is how many of
// the first requests the edge gives up on, and report answers each state report.
func factoryEdge(t *testing.T, gone int32, report func() error) (client.Client, *atomic.Int32) {
	t.Helper()
	return factoryServes(t, gone, &factory.Task{ID: 42}, func(in *factory.StateIn) (*factory.StateOut, error) {
		if err := report(); err != nil {
			return nil, err
		}
		return &factory.StateOut{State: in.State}, nil
	})
}

// factoryServes is factoryEdge with the task a claim hands out and each report's answer.
func factoryServes(t *testing.T, gone int32, task *factory.Task, state func(*factory.StateIn) (*factory.StateOut, error)) (client.Client, *atomic.Int32) {
	t.Helper()
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/task", func(context.Context, *factory.TaskIn) (*factory.TaskOut, error) {
		return &factory.TaskOut{Task: task}, nil
	})
	app.Post("/v1/runner/state", func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
		return state(in)
	})
	require.NoError(t, app.Build())
	ops := adaptor.FiberApp(app.Fiber())
	asks := new(atomic.Int32)
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asks.Add(1) <= gone {
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
			return
		}
		ops.ServeHTTP(w, r)
	}))
	t.Cleanup(edge.Close)
	cli, err := client.New(edge.URL, "handle", token("iam-token"), false, 5*time.Second)
	require.NoError(t, err)
	return cli, asks
}

func TestEndedTaskRunsNothing(t *testing.T) {
	for _, held := range []factory.Result{factory.Cancelled, factory.Success} {
		t.Run(string(held), func(t *testing.T) {
			sent := make(chan factory.Result, 2)
			cli, _ := factoryServes(t, 0, &factory.Task{ID: 42}, func(in *factory.StateIn) (*factory.StateOut, error) {
				sent <- in.State.Result
				return &factory.StateOut{State: factory.State{ID: in.State.ID, Result: held}}, nil
			})
			require.NoError(t, Run(t.Context(), cli, func(context.Context, *factory.Task) error {
				t.Error("an ended task ran")
				return nil
			}, time.Minute))
			require.Len(t, sent, 2)
			require.Equal(t, factory.Pending, <-sent)
			require.Equal(t, factory.Cancelled, <-sent)
		})
	}
}

func TestEmptyAfterALostClaimFails(t *testing.T) {
	cli, asks := factoryServes(t, 1, nil, func(*factory.StateIn) (*factory.StateOut, error) {
		return nil, zip.ErrInternal("no task was handed out")
	})
	err := Run(t.Context(), cli, func(context.Context, *factory.Task) error {
		t.Error("nothing was claimed")
		return nil
	}, time.Minute)
	require.ErrorContains(t, err, "went unanswered")
	require.Equal(t, int32(2), asks.Load())
}

func TestClaimRepeatsAfter504(t *testing.T) {
	cli, asks := factoryEdge(t, 1, func() error { return nil })
	runs := 0
	require.NoError(t, Run(t.Context(), cli, func(_ context.Context, got *factory.Task) error {
		runs++
		require.Equal(t, int64(42), got.ID)
		return nil
	}, time.Minute))
	require.Equal(t, 1, runs)
	require.Equal(t, int32(3), asks.Load(), "a lost claim, the claim and the first report")
}

func TestNothingRunsBeforeTheReportIsTaken(t *testing.T) {
	arrived, taken := make(chan struct{}), make(chan struct{})
	cli, _ := factoryEdge(t, 0, func() error {
		close(arrived)
		<-taken
		return nil
	})
	var ran atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), cli, func(context.Context, *factory.Task) error {
			ran.Store(true)
			return nil
		}, time.Minute)
	}()
	<-arrived
	require.Never(t, ran.Load, 200*time.Millisecond, 10*time.Millisecond)
	close(taken)
	require.NoError(t, <-done)
	require.True(t, ran.Load())
}

func TestRefusedReportRunsNothing(t *testing.T) {
	cli, asks := factoryEdge(t, 0, func() error { return zip.ErrForbidden("not this runner's task") })
	err := Run(t.Context(), cli, func(context.Context, *factory.Task) error {
		t.Error("a task ran without its report")
		return nil
	}, time.Minute)
	require.ErrorContains(t, err, "first report of task 42")
	require.Equal(t, int32(2), asks.Load())
}
