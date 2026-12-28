// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package claim handles one Hanzo Factory delivery.
package claim

import (
	"context"
	"fmt"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/metrics"

	factory "hanzo.ai/git/modules/actions/runner"
)

// Run claims once and waits for the assigned task's final report.
// An empty response releases the VM immediately.
func Run(ctx context.Context, cli client.Client, run func(context.Context, *factory.Task) error, grace time.Duration) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("runner panic (%T)", p)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	start := time.Now()
	out, err := cli.Task(ctx, &factory.TaskIn{})
	metrics.PollFetchDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.PollFetchTotal.WithLabelValues(metrics.LabelResultError).Inc()
		metrics.ClientErrors.WithLabelValues(metrics.LabelOpTask).Inc()
		return fmt.Errorf("claim task: %w", err)
	}
	if out == nil || out.Task == nil {
		metrics.PollFetchTotal.WithLabelValues(metrics.LabelResultEmpty).Inc()
		return nil
	}
	metrics.PollFetchTotal.WithLabelValues(metrics.LabelResultTask).Inc()

	// Shutdown interrupts a pending claim immediately. Only active work
	// gets a grace period, starting when shutdown is requested.
	if grace <= 0 {
		return run(ctx, out.Task)
	}
	job, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		limit, release := context.WithTimeout(job, grace)
		defer release()
		<-limit.Done()
		cancel()
	})
	defer stop()
	return run(job, out.Task)
}
