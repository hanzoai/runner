// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterNonInteractiveReturnsLabelValidationError(t *testing.T) {
	err := registerNoInteractive(t.Context(), "", &registerArgs{
		Labels:       "label:invalid",
		InstanceAddr: "http://localhost:3000",
	})
	assert.ErrorContains(t, err, "unsupported schema: invalid")
}

func TestResolveRegisterJob(t *testing.T) {
	t.Run("unset preserves ephemeral flag", func(t *testing.T) {
		t.Setenv("HANZO_RUNNER_JOB", "")
		jobID, ephemeral, err := resolveRegisterJob(false)
		require.NoError(t, err)
		assert.Equal(t, int64(0), jobID)
		assert.False(t, ephemeral)

		jobID, ephemeral, err = resolveRegisterJob(true)
		require.NoError(t, err)
		assert.Equal(t, int64(0), jobID)
		assert.True(t, ephemeral)
	})

	t.Run("valid job id sets job and forces ephemeral", func(t *testing.T) {
		t.Setenv("HANZO_RUNNER_JOB", " 212892 ")
		jobID, ephemeral, err := resolveRegisterJob(false)
		require.NoError(t, err)
		assert.Equal(t, int64(212892), jobID)
		assert.True(t, ephemeral)
	})

	t.Run("invalid job id fails closed", func(t *testing.T) {
		for _, bad := range []string{"0", "-5", "abc"} {
			t.Setenv("HANZO_RUNNER_JOB", bad)
			_, _, err := resolveRegisterJob(true)
			require.Error(t, err)
			assert.ErrorContains(t, err, "HANZO_RUNNER_JOB")
		}
	})
}
