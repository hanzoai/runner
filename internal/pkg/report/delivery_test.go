// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package report

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/config"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	factory "hanzo.ai/git/modules/actions/runner"
	"zap-proto.io/zip"
)

type finalSink struct {
	client.Client
	seal   func(context.Context, *factory.LogIn) (*factory.LogOut, error)
	settle func(context.Context, *factory.StateIn) (*factory.StateOut, error)
}

func (s finalSink) Log(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error) {
	return s.seal(ctx, in)
}

func (s finalSink) State(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error) {
	return s.settle(ctx, in)
}

func stoppedReporter(t *testing.T, sink finalSink) *Reporter {
	t.Helper()
	cfg, err := config.LoadDefault("")
	require.NoError(t, err)
	cfg.Runner.FetchTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := NewReporter(ctx, cancel, sink, &factory.Task{ID: 39}, cfg)
	close(r.daemon)
	r.logOffset = 7
	return r
}

func TestFactoryCancellationDuringStep(t *testing.T) {
	for _, tc := range []struct {
		result string
		before bool
	}{
		{"success", true},  // step finishes while the cancellation reply is in flight
		{"failure", false}, // cleanup reports after the executor is interrupted
	} {
		t.Run(tc.result, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := config.LoadDefault("")
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reply := make(chan struct{})
				var states []factory.Result
				var sealed bool
				sink := finalSink{
					seal: func(call context.Context, in *factory.LogIn) (*factory.LogOut, error) {
						sealed = in.Last && call.Err() == nil
						return &factory.LogOut{Ack: in.Index + int64(len(in.Lines))}, nil
					},
					settle: func(call context.Context, in *factory.StateIn) (*factory.StateOut, error) {
						states = append(states, in.State.Result)
						if len(states) == 1 {
							select {
							case <-reply:
							case <-call.Done():
								return nil, call.Err()
							}
						} else if !sealed || call.Err() != nil {
							return nil, errors.New("expected a live final report after sealing logs")
						}
						return &factory.StateOut{State: factory.State{ID: in.State.ID, Result: factory.Cancelled}}, nil
					},
				}
				r := NewReporter(ctx, cancel, sink, &factory.Task{ID: 39}, cfg)
				r.ResetSteps(1)
				r.RunDaemon()
				fire := func(data log.Fields) {
					require.NoError(t, r.Fire(&log.Entry{Time: time.Now(), Data: data}))
				}
				fire(log.Fields{"stage": "Main", "stepNumber": 0, "raw_output": false})
				synctest.Wait()
				require.Equal(t, []factory.Result{factory.Pending}, states)
				require.NoError(t, ctx.Err())
				if tc.before {
					fire(log.Fields{"jobResult": tc.result})
				}
				close(reply)
				synctest.Wait()
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				if !tc.before {
					fire(log.Fields{"jobResult": tc.result})
				}
				// A queued notification must not send another heartbeat.
				require.NoError(t, r.ReportState(false))
				require.NoError(t, r.CloseEphemeral(""))
				require.Equal(t, []factory.Result{factory.Pending, factory.Cancelled}, states)
				require.Equal(t, factory.Cancelled, r.Result())
			})
		})
	}
}

func TestStateTimeoutIsNotCancellation(t *testing.T) {
	cfg, err := config.LoadDefault("")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := NewReporter(ctx, cancel, finalSink{
		settle: func(context.Context, *factory.StateIn) (*factory.StateOut, error) {
			return nil, context.DeadlineExceeded
		},
	}, &factory.Task{ID: 39}, cfg)
	require.ErrorIs(t, r.ReportState(false), context.DeadlineExceeded)
	require.NoError(t, ctx.Err())
	require.Equal(t, factory.Pending, r.Result())
}

func TestTaskDeadlineReportsFailure(t *testing.T) {
	cfg, err := config.LoadDefault("")
	require.NoError(t, err)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	var result factory.Result
	r := NewReporter(ctx, cancel, finalSink{
		seal: func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
			return &factory.LogOut{Ack: in.Index + int64(len(in.Lines))}, nil
		},
		settle: func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
			result = in.State.Result
			return &factory.StateOut{State: in.State}, nil
		},
	}, &factory.Task{ID: 39}, cfg)
	r.RunDaemon()
	require.NoError(t, r.CloseEphemeral(ctx.Err().Error()))
	require.Equal(t, factory.Failure, result)
	require.Equal(t, factory.Failure, r.Result())
}

func TestFinalDeliveryAcrossWriterOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var first *factory.LogIn
		var state *factory.StateIn
		var logs, states int
		var last context.Context
		check := func(ctx context.Context) {
			if last != nil {
				require.Error(t, last.Err())
			}
			last = ctx
			require.NoError(t, ctx.Err())
			end, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, 5*time.Second, time.Until(end))
		}
		sink := finalSink{
			seal: func(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error) {
				check(ctx)
				logs++
				require.Zero(t, states)
				require.True(t, in.Last)
				require.EqualValues(t, 39, in.Task)
				require.EqualValues(t, 7, in.Index)
				require.Len(t, in.Lines, 1)
				if first == nil {
					first = in
					return nil, io.EOF
				}
				require.Equal(t, first, in)
				if time.Since(start) < 91*time.Second {
					return nil, &zip.HTTPError{Status: 502}
				}
				return &factory.LogOut{Ack: 8}, nil
			},
			settle: func(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error) {
				check(ctx)
				states++
				require.EqualValues(t, 39, in.State.ID)
				require.Equal(t, factory.Failure, in.State.Result)
				if state == nil {
					state = in
					return nil, &zip.HTTPError{Status: 503}
				}
				require.Equal(t, state, in)
				return &factory.StateOut{State: in.State, Stored: []string{"result"}}, nil
			},
		}
		r := stoppedReporter(t, sink)
		r.SetOutputs(map[string]string{"result": "failed"})
		require.NoError(t, r.CloseEphemeral("build ended"))
		require.Greater(t, logs, 2)
		require.Equal(t, 2, states)
		require.Less(t, time.Since(start), finalReportWindow)
		require.Equal(t, 8, r.logOffset)
		require.Empty(t, r.logLines)
	})
}

func TestFinalDeliveryBudgetAlwaysLeavesAResultAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var logs, states int
		fail := &zip.HTTPError{Status: 504}
		r := stoppedReporter(t, finalSink{
			seal: func(ctx context.Context, _ *factory.LogIn) (*factory.LogOut, error) {
				logs++
				<-ctx.Done()
				return nil, ctx.Err()
			},
			settle: func(ctx context.Context, _ *factory.StateIn) (*factory.StateOut, error) {
				states++
				require.NoError(t, ctx.Err())
				<-ctx.Done()
				return nil, fail
			},
		})
		err := r.CloseEphemeral("outage")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, fail)
		require.Greater(t, logs, 1)
		require.Positive(t, states)
		require.LessOrEqual(t, time.Since(start), finalReportWindow+5*time.Second)
	})
}

func TestFinalDeliveryRefusalsAndReusableRunners(t *testing.T) {
	for _, tc := range []struct {
		name   string
		single bool
		err    error
	}{
		{"unregistered", true, &zip.HTTPError{Status: 401}},
		{"forbidden", true, &zip.HTTPError{Status: 403}},
		{"bad-offset", true, &zip.HTTPError{Status: 409}},
		{"reusable", false, &zip.HTTPError{Status: 502}},
		{"unclassified", true, errors.New("unclassified failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs, states int
				r := stoppedReporter(t, finalSink{
					seal: func(context.Context, *factory.LogIn) (*factory.LogOut, error) {
						logs++
						return nil, tc.err
					},
					settle: func(context.Context, *factory.StateIn) (*factory.StateOut, error) {
						states++
						return nil, tc.err
					},
				})
				finish := r.Close
				if tc.single {
					finish = r.CloseEphemeral
				}
				require.ErrorIs(t, finish("failed"), tc.err)
				require.Equal(t, 1, logs)
				require.Equal(t, 1, states)
			})
		})
	}
}

func TestFinalDeliveryRejectsAckPastEnd(t *testing.T) {
	r := stoppedReporter(t, finalSink{
		seal: func(context.Context, *factory.LogIn) (*factory.LogOut, error) {
			return &factory.LogOut{Ack: 9}, nil
		},
	})
	r.logLines = []factory.Line{{Content: "retained"}}
	require.ErrorContains(t, r.ReportLog(true), "exceeds submitted")
	require.Equal(t, 7, r.logOffset)
	require.Len(t, r.logLines, 1)
}

// A report Factory failed to take is sent again: a job that ran for an hour is not
// lost to one server fault.
func TestFinalDeliveryRepeatsAServerFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var states int
		r := stoppedReporter(t, finalSink{
			seal: func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
				return &factory.LogOut{Ack: in.Index + int64(len(in.Lines))}, nil
			},
			settle: func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
				if states++; states == 1 {
					return nil, &zip.HTTPError{Status: 500}
				}
				return &factory.StateOut{State: in.State}, nil
			},
		})
		require.NoError(t, r.CloseEphemeral("done"))
		require.Equal(t, 2, states)
	})
}

// A log Factory cannot store does not hold the outcome back past the ten minutes
// after which Factory fails a silent task.
func TestFinalDeliveryReportsTheOutcomeWhenTheSealNeverLands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var logs, states int
		var told time.Duration
		fail := &zip.HTTPError{Status: 503}
		r := stoppedReporter(t, finalSink{
			seal: func(context.Context, *factory.LogIn) (*factory.LogOut, error) {
				logs++
				return nil, fail
			},
			settle: func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
				states++
				told = time.Since(start)
				return &factory.StateOut{State: in.State}, nil
			},
		})
		require.ErrorIs(t, r.CloseEphemeral("done"), fail)
		require.Greater(t, logs, 1)
		require.Equal(t, 1, states)
		require.LessOrEqual(t, told, sealWindow)
	})
}

// Lines that piled up go out in requests Factory takes, and only the last one seals.
func TestSealSendsABacklogInParts(t *testing.T) {
	var sizes []int
	var seals []bool
	r := stoppedReporter(t, finalSink{
		seal: func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
			sizes, seals = append(sizes, len(in.Lines)), append(seals, in.Last)
			return &factory.LogOut{Ack: in.Index + int64(len(in.Lines))}, nil
		},
	})
	line := factory.Line{Content: strings.Repeat("x", maxLogBytes/2)}
	r.logLines = []factory.Line{line, line, line}
	require.NoError(t, r.ReportLog(true))
	require.Equal(t, []int{2, 1}, sizes)
	require.Equal(t, []bool{false, true}, seals)
	require.Equal(t, 10, r.logOffset)
	require.Empty(t, r.logLines)
}

func TestSealStopsWhenNothingIsTaken(t *testing.T) {
	r := stoppedReporter(t, finalSink{
		seal: func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
			return &factory.LogOut{Ack: in.Index}, nil
		},
	})
	line := factory.Line{Content: strings.Repeat("x", maxLogBytes)}
	r.logLines = []factory.Line{line, line}
	require.ErrorContains(t, r.ReportLog(true), "not all logs are submitted")
}
