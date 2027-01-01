// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"zap-proto.io/zip"
)

func TestTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&zip.HTTPError{Status: 429}, true},
		{&zip.HTTPError{Status: 500}, true},
		{&zip.HTTPError{Status: 502}, true},
		{&zip.HTTPError{Status: 503}, true},
		{&zip.HTTPError{Status: 504}, true},
		{&zip.HTTPError{Status: 400}, false},
		{&zip.HTTPError{Status: 401}, false},
		{&zip.HTTPError{Status: 403}, false},
		{&zip.HTTPError{Status: 404}, false},
		{&zip.HTTPError{Status: 409}, false},
		{fmt.Errorf("sign in: %w", &Refusal{Code: 504}), true},
		{fmt.Errorf("sign in: %w", &Refusal{Code: 400}), false},
		{fmt.Errorf("discover: %w", &url.Error{Op: "Get", URL: "https://iam.example.com", Err: context.DeadlineExceeded}), true},
		{&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		{io.ErrUnexpectedEOF, true},
		{&url.Error{Op: "Get", URL: "https://iam.example.com", Err: &tls.CertificateVerificationError{Err: errors.New("unknown authority")}}, false},
		{errors.New("iam.example.com is not the issuer it says it is"), false},
	} {
		assert.Equal(t, tc.want, Transient(tc.err), "%v", tc.err)
	}
}

func TestRetryOutlastsAnOutageOfTenMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, Retry(t.Context(), "register", Transient, func() error {
			if time.Since(start) < 10*time.Minute {
				return &zip.HTTPError{Status: 504}
			}
			return nil
		}))
		assert.Less(t, time.Since(start), Window)
	})
}

func TestRetryIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, down := time.Now(), &zip.HTTPError{Status: 502}
		err := Retry(t.Context(), "register", Transient, func() error { return down })
		require.ErrorIs(t, err, down)
		assert.LessOrEqual(t, time.Since(start), Window)
		assert.Greater(t, time.Since(start), Window-2*longest)
	})
}

func TestRetryReturnsARefusalAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, tries := time.Now(), 0
		refused := &zip.HTTPError{Status: 409}
		err := Retry(t.Context(), "register", Transient, func() error { tries++; return refused })
		require.ErrorIs(t, err, refused)
		assert.Equal(t, 1, tries)
		assert.Zero(t, time.Since(start))
	})
}
