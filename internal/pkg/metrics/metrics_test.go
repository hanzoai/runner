// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package metrics

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPureGoMetricsExposition(t *testing.T) {
	Init()
	RunnerInfo.WithLabelValues("v1.0.0", "vm-runner-1").Set(1)
	PollFetchTotal.WithLabelValues(LabelResultTask).Inc()
	PollFetchDuration.Observe(0.042)
	JobsTotal.WithLabelValues(LabelStatusSuccess).Inc()
	RegisterUptimeFunc(time.Now().Add(-10 * time.Second))
	var active int64 = 1
	RegisterRunningJobsFunc(func() int64 { return active })

	var buf bytes.Buffer
	Registry.WriteText(&buf)
	out := buf.String()

	require.NotEmpty(t, out)
	assert.Contains(t, out, `git_runner_info{version="v1.0.0",name="vm-runner-1"} 1`)
	assert.Contains(t, out, `git_runner_capacity 1`)
	assert.Contains(t, out, `git_runner_poll_fetch_total{result="task"} 1`)
	assert.Contains(t, out, `git_runner_poll_fetch_duration_seconds_bucket{le="0.05"} 1`)
	assert.Contains(t, out, `git_runner_job_running 1`)
	assert.Contains(t, out, `git_runner_job_capacity_utilization_ratio 1`)

	active = 0
	buf.Reset()
	Registry.WriteText(&buf)
	assert.Contains(t, buf.String(), `git_runner_job_running 0`)
	assert.Contains(t, buf.String(), `git_runner_job_capacity_utilization_ratio 0`)
}
