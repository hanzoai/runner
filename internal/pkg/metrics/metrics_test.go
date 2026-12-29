// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package metrics

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPureGoMetricsExposition(t *testing.T) {
	Init()
	// Static collectors live for the process. Keep lazy gauges local to this
	// invocation and verify cumulative series against their pre-observation values.
	original := Registry
	Registry = &RegistryType{collectors: slices.Clone(original.collectors)}
	t.Cleanup(func() { Registry = original })
	tasks := PollFetchTotal.WithLabelValues(LabelResultTask)
	before := tasks.Value()
	bucket := slices.Index(PollFetchDuration.bounds, 0.05)
	require.NotEqual(t, -1, bucket)
	observed := PollFetchDuration.counts[bucket].Load()

	RunnerInfo.WithLabelValues("v1.0.0", "vm-runner-1").Set(1)
	tasks.Inc()
	PollFetchDuration.Observe(0.042)
	JobsTotal.WithLabelValues(LabelStatusSuccess).Inc()
	RegisterUptimeFunc(time.Now().Add(-10 * time.Second))
	var active int64 = 1
	RegisterRunningJobsFunc(func() int64 { return active })

	var buf bytes.Buffer
	Registry.WriteText(&buf)
	out := strings.Split(strings.TrimSpace(buf.String()), "\n")

	require.NotEmpty(t, buf.String())
	assert.Contains(t, out, `git_runner_info{version="v1.0.0",name="vm-runner-1"} 1`)
	assert.Contains(t, out, `git_runner_capacity 1`)
	assert.Contains(t, out, fmt.Sprintf(`git_runner_poll_fetch_total{result="task"} %.0f`, before+1))
	assert.Contains(t, out, fmt.Sprintf(`git_runner_poll_fetch_duration_seconds_bucket{le="0.05"} %d`, observed+1))
	assert.Contains(t, out, `git_runner_job_running 1`)
	assert.Contains(t, out, `git_runner_job_capacity_utilization_ratio 1`)

	active = 0
	buf.Reset()
	Registry.WriteText(&buf)
	out = strings.Split(strings.TrimSpace(buf.String()), "\n")
	assert.Contains(t, out, `git_runner_job_running 0`)
	assert.Contains(t, out, `git_runner_job_capacity_utilization_ratio 0`)
}
