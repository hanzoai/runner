// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	factory "hanzo.ai/git/modules/actions/runner"
	"zap-proto.io/zip"
)

type coldToken struct {
	calls atomic.Int32
	err   error
}

func (c *coldToken) Token(context.Context) (string, error) {
	if c.calls.Add(1) == 1 {
		return "", c.err
	}
	return "fixture", nil
}

func TestPreEnrollmentOnlyTransientIAMCanRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		job      int64
		canceled bool
		want     int
	}{
		{"timeout", fmt.Errorf("discover: %w", context.DeadlineExceeded), 9, false, 503},
		{"dial", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, 9, false, 503},
		{"replica that predates the credential", fmt.Errorf("sign in: %w", &client.Refusal{Code: 400, Status: "400 Bad Request"}), 9, false, 503},
		{"gateway", fmt.Errorf("discover: %w", &client.Refusal{Code: 504, Status: "504 Gateway Timeout"}), 9, false, 503},
		{"server fault", &client.Refusal{Code: 500, Status: "500 Internal Server Error"}, 9, false, 503},
		{"throttled", &client.Refusal{Code: 429, Status: "429 Too Many Requests"}, 9, false, 503},
		{"refusal", &client.Refusal{Code: 403, Status: "403 Forbidden"}, 9, false, 502},
		{"host refusal", &client.Refusal{Code: 400, Status: "400 Bad Request"}, 0, false, 502},
		{"invalid", errors.New("wrong issuer"), 9, false, 502},
		{"timeout text", errors.New("context deadline exceeded"), 9, false, 502},
		{"host", context.DeadlineExceeded, 0, false, 502},
		{"canceled", context.DeadlineExceeded, 9, true, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			b := &Broker{job: tc.job, tokens: &coldToken{err: tc.err}}
			_, err := b.register(ctx, &factory.RegisterIn{Name: "pod"})
			require.Equal(t, tc.want, httpStatusOf(err))
			require.Empty(t, b.uuid)
		})
	}
}

type noToken struct{ err error }

func (n noToken) Token(context.Context) (string, error) { return "", n.err }

func TestAnIAMRefusalIsPassedOnAfterTheRollover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &Broker{job: 9, tokens: noToken{&client.Refusal{Code: 400, Status: "400 Bad Request"}}}
		for _, want := range []int{503, 503, 502} {
			_, err := b.register(t.Context(), &factory.RegisterIn{Name: "pod"})
			require.Equal(t, want, httpStatusOf(err))
			if want == 502 {
				require.ErrorContains(t, err, "400 Bad Request")
			}
			time.Sleep(rollover / 2)
		}
	})
}

// After registration a token IAM did not grant sends nothing on: 503 asks again, and
// a refusal that is not temporary is final.
func TestAFailedTokenAfterRegistrationSaysWhetherToAskAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"unreached", context.DeadlineExceeded, 503},
		{"server fault", &client.Refusal{Code: 500, Status: "500 Internal Server Error"}, 503},
		{"rollover", &client.Refusal{Code: 400, Status: "400 Bad Request"}, 503},
		{"refusal", &client.Refusal{Code: 403, Status: "403 Forbidden"}, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &Broker{job: 9, uuid: "handle-1", tokens: noToken{tc.err}}
			_, err := b.authorize(t.Context(), "handle-1")
			require.Equal(t, tc.want, httpStatusOf(err))
		})
	}
}

// Run both hops over private Unix sockets. The first IAM deadline has
// to traverse the binary protocol and reach Factory's existing bounded retry.
func TestPreEnrollmentTimeoutRegistersOnce(t *testing.T) {
	var calls atomic.Int32
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		calls.Add(1)
		if !in.Ephemeral || in.Job != 9 || in.Token != "Bearer fixture" || in.UUID != "" {
			return nil, zip.ErrForbidden("identity changed")
		}
		return &factory.RegisterOut{Runner: factory.Identity{UUID: "single-handle", Ephemeral: true, ID: 1, Name: in.Name}}, nil
	})
	upstream := serveBroker(t, &Broker{app: app}, "zap+unix")
	tok := &coldToken{err: fmt.Errorf("token: %w", &url.Error{Op: "Post", URL: "https://iam.invalid", Err: context.DeadlineExceeded})}
	b := &Broker{job: 9, tokens: tok, conn: dialZAP(t, strings.TrimPrefix(upstream, "zap+unix://"))}
	cl := registrationClient(t, b)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	got, err := cl.Register(ctx, &factory.RegisterIn{Name: "pod"})
	require.NoError(t, err)
	require.Equal(t, "single-handle", got.Runner.UUID)
	_, err = cl.Register(ctx, &factory.RegisterIn{Name: "pod"})
	require.Equal(t, 403, httpStatusOf(err))
	require.EqualValues(t, 2, tok.calls.Load())
	require.EqualValues(t, 1, calls.Load())
}

func registrationClient(t *testing.T, b *Broker) *client.Factory {
	t.Helper()
	b.app = b.buildApp()
	t.Setenv("HANZO_RUNNER_BROKER", serveBroker(t, b, "zap+unix"))
	cli, err := client.New("https://factory.invalid", "", client.Brokered{}, false, 3*time.Second)
	require.NoError(t, err)
	return cli
}

type lostReply struct{ calls atomic.Int32 }

func (r *lostReply) Do(_ *fasthttp.Request, _ *fasthttp.Response) error {
	r.calls.Add(1)
	return context.DeadlineExceeded
}

func TestRegistrationTimeoutAfterSubmissionIsNeverRetried(t *testing.T) {
	reply := &lostReply{}
	zip.RegisterTransport("lost-registration", zip.Transport{Dial: func(string) zip.Client { return reply }})
	b := &Broker{job: 9, tokens: token("fixture"), conn: dialZAP(t, "lost-registration://fixture")}
	c := registrationClient(t, b)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := c.Register(ctx, &factory.RegisterIn{Name: "pod"})
	require.Error(t, err)
	require.NotEqual(t, 503, httpStatusOf(err))
	require.EqualValues(t, 1, reply.calls.Load())
}
