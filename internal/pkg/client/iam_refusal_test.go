// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

type refusedIAM struct{}

func (refusedIAM) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 403, Status: "403 Forbidden", Body: refusedIAM{}}, nil
}
func (refusedIAM) Read([]byte) (int, error) { return 0, context.DeadlineExceeded }
func (refusedIAM) Close() error             { return nil }

func TestDefinitiveIAMRefusalSurvivesBodyTimeout(t *testing.T) {
	a := &Account{http: &http.Client{Transport: refusedIAM{}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://iam.invalid/token", nil)
	require.NoError(t, err)
	require.EqualError(t, a.do(req, nil), "403 Forbidden")
}
