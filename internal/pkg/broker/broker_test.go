// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package broker

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	factory "hanzo.ai/git/modules/actions/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"zap-proto.io/zip"
)

type token string

func (t token) Token(context.Context) (string, error) { return string(t), nil }

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func startApp(t *testing.T, app *zip.App, scheme string) string {
	t.Helper()
	addr := freeAddr(t)
	h, err := zip.Serve(app, scheme+"://"+addr)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = app.Shutdown()
		_ = h.Wait()
	})
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		return c.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)
	return scheme + "://" + addr
}

func serveBroker(t *testing.T, b *Broker, scheme string) string {
	t.Helper()
	if scheme == "zap+unix" || scheme == "unix" {
		sockDir, err := os.MkdirTemp("/tmp", "gr-brk-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "broker.sock")
		listenURL := scheme + "://" + sockPath
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- b.Listen(ctx, listenURL) }()
		t.Cleanup(func() {
			cancel()
			_ = <-done
		})
		require.Eventually(t, func() bool {
			c, err := net.DialTimeout("unix", sockPath, 50*time.Millisecond)
			if err != nil {
				return false
			}
			return c.Close() == nil
		}, 5*time.Second, 20*time.Millisecond)
		info, err := os.Lstat(sockPath)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSocket)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		_, sibErr := os.Lstat(sockPath + ".http")
		assert.ErrorIs(t, sibErr, os.ErrNotExist, "zero extra sibling socket")
		return listenURL
	}
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Listen(ctx, scheme+"://"+addr) }()
	t.Cleanup(func() {
		cancel()
		_ = <-done
	})
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		return c.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)
	return scheme + "://" + addr
}

func dialZAP(t *testing.T, rawURL string) *zip.Conn {
	t.Helper()
	conn, err := zip.Dial(rawURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func httpStatusOf(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var he *zip.HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

// mockFactory records every typed ZAP call that reached it, asserts every request arrived as binary
// application/zap (zero JSON), and answers like the runner protocol.
type mockFactory struct {
	URL         string
	mu          sync.Mutex
	calls       []recordedCall
	deny        bool
	nonZAPCount atomic.Int32
}

type recordedCall struct {
	op          string
	auth        string
	uuid        string
	registerIn  *factory.RegisterIn
	declareIn   *factory.DeclareIn
	taskIn      *factory.TaskIn
	stateIn     *factory.StateIn
	logIn       *factory.LogIn
	contentType string
}

func newMockFactory(t *testing.T) *mockFactory {
	t.Helper()
	f := &mockFactory{}
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Use(zip.Handler(func(c *zip.Ctx) error {
		if !strings.HasPrefix(c.Path(), zip.CallPath) || c.Header("Content-Type") != zip.CallContentType {
			f.nonZAPCount.Add(1)
			return zip.Errorf(415, "only binary ZAP allowed on Factory wire")
		}
		return c.Next()
	}))
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		cp := *in
		cp.Labels = append([]string(nil), in.Labels...)
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{op: "register", auth: in.Token, uuid: in.UUID, registerIn: &cp, contentType: zip.CallContentType})
		deny := f.deny
		f.mu.Unlock()
		if deny {
			return nil, zip.ErrForbidden("no")
		}
		return &factory.RegisterOut{Runner: factory.Identity{ID: 1, UUID: "handle-1", Name: in.Name, Labels: in.Labels, Ephemeral: in.Ephemeral}}, nil
	})
	app.Post("/v1/runner/declare", func(_ context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
		cp := *in
		cp.Labels = append([]string(nil), in.Labels...)
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{op: "declare", auth: in.Token, uuid: in.UUID, declareIn: &cp, contentType: zip.CallContentType})
		deny := f.deny
		f.mu.Unlock()
		if deny {
			return nil, zip.ErrForbidden("no")
		}
		return &factory.DeclareOut{
			Runner:       factory.Identity{ID: 1, UUID: in.UUID, Version: in.Version, Labels: in.Labels},
			Capabilities: []string{"cancelling"},
		}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		cp := *in
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{op: "task", auth: in.Token, uuid: in.UUID, taskIn: &cp, contentType: zip.CallContentType})
		deny := f.deny
		f.mu.Unlock()
		if deny {
			return nil, zip.ErrForbidden("no")
		}
		return &factory.TaskOut{
			Queue: 7,
			Task: &factory.Task{
				ID:       42,
				Workflow: []byte("on: push"),
				Context:  factory.Context{Repository: "hanzoai/runner", Ref: "refs/heads/main"},
				Secrets:  []factory.Pair{{Name: "GIT_TOKEN", Value: "tok"}},
			},
		}, nil
	})
	app.Post("/v1/runner/state", func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
		cp := *in
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{op: "state", auth: in.Token, uuid: in.UUID, stateIn: &cp, contentType: zip.CallContentType})
		deny := f.deny
		f.mu.Unlock()
		if deny {
			return nil, zip.ErrForbidden("no")
		}
		stored := make([]string, 0, len(in.Outputs))
		for _, o := range in.Outputs {
			stored = append(stored, o.Name)
		}
		return &factory.StateOut{State: in.State, Stored: stored}, nil
	})
	app.Post("/v1/runner/log", func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
		cp := *in
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{op: "log", auth: in.Token, uuid: in.UUID, logIn: &cp, contentType: zip.CallContentType})
		deny := f.deny
		f.mu.Unlock()
		if deny {
			return nil, zip.ErrForbidden("no")
		}
		ack := in.Index + int64(len(in.Lines))
		if len(in.Lines) > 0 && in.Lines[0].Time > 0 {
			ack = in.Lines[0].Time
		}
		return &factory.LogOut{Ack: ack}, nil
	})

	f.URL = startApp(t, app, "http")
	return f
}

func (f *mockFactory) seen() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedCall(nil), f.calls...)
}

// ours is a directory only this user can write, which is what a host broker keeps its runner's handle in
// (t.TempDir makes it with the process's umask, so it may be open to the group).
func ours(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

// state is a host broker's file for its runner's handle, in a directory of the test's own.
func state(t *testing.T) string { return filepath.Join(ours(t), "runner") }

// END-TO-END: real client.Factory -> broker -> mock Factory zip.App for ALL 5 ops
// (Register, Declare, Task, State, Log), over both http:// (ZAP op-plane) and zap:// native wire.
func TestEndToEndFactoryClientThroughBrokerAllFiveOps(t *testing.T) {
	for _, scheme := range []string{"http", "zap", "zap+unix", "unix"} {
		t.Run("broker_scheme="+scheme, func(t *testing.T) {
			f := newMockFactory(t)
			b, err := NewHost(f.URL, token("iam-owner-secret"), "hanzoai", "evo-host", []string{"hanzo-gpu", "linux"}, state(t))
			require.NoError(t, err)
			brokerURL := serveBroker(t, b, scheme)
			t.Setenv("HANZO_RUNNER_BROKER", brokerURL)

			ctx := context.Background()

			// 1. Register via client.Factory with Brokered placeholder token; attempt to spoof
			// name/owner/ephemeral/labels — broker must overwrite all of them and strip UUID.
			regCli, err := client.New("https://git.hanzo.ai", "spoofed-uuid", client.Brokered{}, false, 5*time.Second)
			require.NoError(t, err)
			assert.Equal(t, "https://git.hanzo.ai", regCli.Address(), "jobs still see Factory's own address")

			regOut, err := regCli.Register(ctx, &factory.RegisterIn{
				Name:      "attacker-runner",
				Version:   "2.0.0",
				Labels:    []string{"prod-deploy"},
				Ephemeral: true,
				Job:       999,
				Owner:     "victim-org",
			})
			require.NoError(t, err)
			require.Equal(t, "handle-1", regOut.Runner.UUID)

			// 2. Construct authenticated runner client with pinned handle and exercise Declare, Task, State, Log.
			cli, err := client.New("https://git.hanzo.ai", regOut.Runner.UUID, client.Brokered{}, false, 5*time.Second)
			require.NoError(t, err)

			declOut, err := cli.Declare(ctx, &factory.DeclareIn{
				Version: "2.0.0",
				Labels:  []string{"escalated-label"},
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"hanzo-gpu", "linux"}, declOut.Runner.Labels)
			assert.Equal(t, []string{"cancelling"}, declOut.Capabilities)

			taskOut, err := cli.Task(ctx, &factory.TaskIn{Queue: 3})
			require.NoError(t, err)
			require.NotNil(t, taskOut.Task)
			assert.Equal(t, int64(42), taskOut.Task.ID)
			assert.Equal(t, "hanzoai/runner", taskOut.Task.Context.Repository)

			started := time.Now().UnixNano()
			stateOut, err := cli.State(ctx, &factory.StateIn{
				State:   factory.State{ID: 42, Result: factory.Success, Started: started},
				Outputs: []factory.Pair{{Name: "sha", Value: "abc123"}},
			})
			require.NoError(t, err)
			assert.Equal(t, factory.Success, stateOut.State.Result)
			assert.Equal(t, started, stateOut.State.Started)
			assert.Equal(t, []string{"sha"}, stateOut.Stored)

			ts := time.Date(2026, 12, 23, 10, 0, 0, 987654321, time.UTC).UnixNano()
			logOut, err := cli.Log(ctx, &factory.LogIn{
				Task:  42,
				Index: 0,
				Lines: []factory.Line{{Time: ts, Content: "pure-pq zap log line"}},
				Last:  true,
			})
			require.NoError(t, err)
			assert.Equal(t, ts, logOut.Ack)

			// 3. Forged UUID must be rejected at the broker without touching Factory.
			callsBeforeForged := len(f.seen())
			forgedCli, err := client.New("https://git.hanzo.ai", "forged-handle", client.Brokered{}, false, 5*time.Second)
			require.NoError(t, err)
			for _, fn := range []func() error{
				func() error { _, e := forgedCli.Declare(ctx, &factory.DeclareIn{Version: "1"}); return e },
				func() error { _, e := forgedCli.Task(ctx, &factory.TaskIn{}); return e },
				func() error { _, e := forgedCli.State(ctx, &factory.StateIn{}); return e },
				func() error { _, e := forgedCli.Log(ctx, &factory.LogIn{}); return e },
			} {
				err := fn()
				require.Error(t, err)
				assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
			}
			assert.Len(t, f.seen(), callsBeforeForged, "forged UUIDs must never reach Factory")

			// 4. Verify zero JSON ever crossed the wire and every upstream call carried the broker's IAM token.
			assert.Zero(t, f.nonZAPCount.Load(), "zero non-ZAP requests allowed on Factory wire")
			seen := f.seen()
			require.Len(t, seen, 6)
			assert.Equal(t, "register", seen[0].op)
			assert.Equal(t, "Bearer iam-owner-secret", seen[0].auth)
			assert.Empty(t, seen[0].uuid, "register must strip any caller UUID")
			assert.Equal(t, "evo-host", seen[0].registerIn.Name)
			assert.Equal(t, "hanzoai", seen[0].registerIn.Owner)
			assert.Equal(t, []string{"hanzo-gpu", "linux"}, seen[0].registerIn.Labels)
			assert.False(t, seen[0].registerIn.Ephemeral)
			assert.Zero(t, seen[0].registerIn.Job)

			for i, op := range []string{"declare", "task", "state", "state", "log"} {
				c := seen[i+1]
				assert.Equal(t, op, c.op)
				assert.Equal(t, "Bearer iam-owner-secret", c.auth)
				assert.Equal(t, "handle-1", c.uuid)
			}
			assert.Equal(t, []string{"hanzo-gpu", "linux"}, seen[1].declareIn.Labels)
		})
	}
}

// ZERO JSON ON THE BROKER DOOR: REST /v1/runner/* JSON calls and application/json payloads on the
// op-call plane are refused outright.
func TestBrokerRejectsJSONAndNonRunnerPaths(t *testing.T) {
	f := newMockFactory(t)
	b, err := New(f.URL, token("iam-access"), 1)
	require.NoError(t, err)
	brokerURL := serveBroker(t, b, "http")

	hc := &http.Client{Timeout: 5 * time.Second}

	// REST JSON register must be rejected (zero JSON accepted).
	resp, err := hc.Post(brokerURL+"/v1/runner/register", "application/json", strings.NewReader(`{"name":"pod"}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "REST JSON endpoint must be rejected")

	// application/json sent directly to the op-call plane must be rejected with 415.
	resp, err = hc.Post(brokerURL+zip.CallPath+"post_runner_register", "application/json", strings.NewReader(`{"name":"pod"}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode, "JSON content-type on call plane must be rejected")

	// Unknown paths and GETs must be rejected.
	for _, path := range []string{"/v1/user", "/v1/runner/delete", "/v1/runner/../admin", "/", "/v1/runner/", zip.CallPath + "post_runner_delete"} {
		resp, err = hc.Post(brokerURL+path, zip.CallContentType, strings.NewReader(""))
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, path)
	}
	resp, err = hc.Get(brokerURL + zip.CallPath + "post_runner_task")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Empty(t, f.seen(), "nothing reached Factory")
}

// PURE-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65): when /etc/hanzo/pq-zap-tls/{ca.crt,tls.crt,tls.key}
// is present, the broker dials internal https:// Factory over strict Pure-PQ mTLS 1.3 and
// negotiates tls.MLKEM1024 with mutual ML-DSA-65 authentication; external HTTPS Factory URLs
// cleanly fall back to standard TLS 1.3.
func TestBrokerUpstreamPurePQTLS13MLKEM1024(t *testing.T) {
	dir := stageMLDSA65Bundle(t, "127.0.0.1")

	// 1. Verify external HTTPS Factory URL falls back cleanly to standard TLS 1.3.
	extCfg, err := upstreamTLSConfig("git.hanzo.ai", dir)
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS13), extCfg.MinVersion)
	assert.Nil(t, extCfg.RootCAs, "external Factory URL must use system roots")
	assert.Empty(t, extCfg.CurvePreferences, "external Factory URL must not force MLKEM1024-only")

	// 2. Verify internal .zt host uses strict Pure-PQ mTLS 1.3 (MLKEM1024 + client cert + fleet CA).
	intCfg, err := upstreamTLSConfig("git.hanzo.zt", dir)
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS13), intCfg.MinVersion)
	assert.Equal(t, uint16(tls.VersionTLS13), intCfg.MaxVersion)
	assert.Equal(t, []tls.CurveID{tls.MLKEM1024}, intCfg.CurvePreferences)
	assert.Len(t, intCfg.Certificates, 1)
	assert.NotNil(t, intCfg.RootCAs)
	assert.Equal(t, defaultPQTLSServerName, intCfg.ServerName)

	// 3. Real end-to-end Pure-PQ mTLS 1.3 binary ZAP roundtrip through broker -> Pure-PQ Factory.
	srvCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.NoError(t, err)
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	require.NoError(t, err)
	caPool := x509.NewCertPool()
	require.True(t, caPool.AppendCertsFromPEM(caPEM))

	srvTLS := &tls.Config{
		Certificates:           []tls.Certificate{srvCert},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		SessionTicketsDisabled: true,
	}

	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		if in.Token != "Bearer pq-iam-token" {
			return nil, zip.Errorf(401, "bad token")
		}
		return &factory.RegisterOut{Runner: factory.Identity{ID: 9, UUID: "pq-handle-1", Name: in.Name, Ephemeral: in.Ephemeral}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		if in.Token != "Bearer pq-iam-token" || in.UUID != "pq-handle-1" {
			return nil, zip.Errorf(401, "bad cred")
		}
		return &factory.TaskOut{Queue: 99}, nil
	})
	// Build the zip app's fiber handler and serve it over a strict Pure-PQ mTLS 1.3 TLS listener.
	hostHandle, err := zip.Serve(app, "http://"+freeAddr(t))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = app.Shutdown()
		_ = hostHandle.Wait()
	})
	zipHandler := app.Fiber().Handler()

	var negotiatedCurve atomic.Uint32
	var peerCerts atomic.Int32
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tlsLn := tls.NewListener(rawLn, srvTLS)
	srv := &fasthttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			if tc, ok := ctx.Conn().(*tls.Conn); ok {
				st := tc.ConnectionState()
				negotiatedCurve.Store(uint32(st.CurveID))
				peerCerts.Store(int32(len(st.PeerCertificates)))
			}
			zipHandler(ctx)
		},
	}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Shutdown(); _ = tlsLn.Close() })

	origPQPath := pqTLSPath
	pqTLSPath = dir
	t.Cleanup(func() { pqTLSPath = origPQPath })

	b, err := New("https://"+rawLn.Addr().String(), token("pq-iam-token"), 77)
	require.NoError(t, err)
	brokerURL := serveBroker(t, b, "http")

	conn := dialZAP(t, brokerURL)
	ctx := context.Background()
	regOut, err := zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "pq-pod"})
	require.NoError(t, err)
	assert.Equal(t, "pq-handle-1", regOut.Runner.UUID)

	taskOut, err := zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{
		Credential: factory.Credential{UUID: "pq-handle-1", Token: "Bearer ignored"},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(99), taskOut.Queue)
	assert.Equal(t, uint32(tls.MLKEM1024), negotiatedCurve.Load(), "upstream wire must negotiate MLKEM1024")
	assert.GreaterOrEqual(t, peerCerts.Load(), int32(1), "upstream wire must present ML-DSA-65 client cert")
}

func stageMLDSA65Bundle(t *testing.T, ipSAN string) string {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-pq-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600))

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: defaultPQTLSServerName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{defaultPQTLSServerName, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP(ipSAN)},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	require.NoError(t, err)
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), leafPEM, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600))
	return dir
}

// THE BROKER PUTS ITS OWN CREDENTIAL ON EVERY CALL, and registers once, as an ephemeral runner
// for the pod's job, whatever the caller asked for.
func TestTheBrokerPresentsItsOwnTokenAndRegistersOnceForItsJob(t *testing.T) {
	f := newMockFactory(t)
	b, err := New(f.URL, token("iam-access"), 4242)
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	out, err := zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{
		Credential: factory.Credential{Token: "Bearer from-a-step"},
		Name:       "pod",
		Version:    "1",
		Labels:     []string{"x"},
		Ephemeral:  false,
		Job:        7,
	})
	require.NoError(t, err)
	assert.Equal(t, "handle-1", out.Runner.UUID)
	got := f.seen()
	require.Len(t, got, 1)
	assert.Equal(t, "Bearer iam-access", got[0].auth, "the caller's own credential is not forwarded")
	assert.True(t, got[0].registerIn.Ephemeral, "forced")
	assert.Equal(t, int64(4242), got[0].registerIn.Job, "the pod's job, not the caller's")
	assert.Equal(t, "pod", got[0].registerIn.Name)

	// a second registration is refused here and never reaches Hanzo Factory
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "another"})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	assert.Len(t, f.seen(), 1)

	// every other operation needs the handle the registration returned
	for _, uuid := range []string{"", "handle-2", "HANDLE-1"} {
		_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{
			Credential: factory.Credential{UUID: uuid},
		})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "handle %q", uuid)
	}
	assert.Len(t, f.seen(), 1)

	taskOut, err := zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{
		Credential: factory.Credential{UUID: "handle-1", Token: "Bearer from-a-step"},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(7), taskOut.Queue)
	last := f.seen()[1]
	assert.Equal(t, "task", last.op)
	assert.Equal(t, "Bearer iam-access", last.auth)
	assert.Equal(t, "handle-1", last.uuid)
	assert.Zero(t, f.nonZAPCount.Load())
}

// Only the five runner protocol ops pass over binary ZAP.
func TestTheBrokerForwardsTheRunnerProtocolAndNothingElse(t *testing.T) {
	f := newMockFactory(t)
	b, err := New(f.URL, token("iam-access"), 1)
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "pod"})
	require.NoError(t, err)

	cred := factory.Credential{UUID: "handle-1"}
	_, err = zip.Call[factory.DeclareIn, factory.DeclareOut](ctx, conn, "post_runner_declare", &factory.DeclareIn{Credential: cred})
	assert.NoError(t, err)
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: cred})
	assert.NoError(t, err)
	_, err = zip.Call[factory.StateIn, factory.StateOut](ctx, conn, "post_runner_state", &factory.StateIn{Credential: cred})
	assert.NoError(t, err)
	_, err = zip.Call[factory.LogIn, factory.LogOut](ctx, conn, "post_runner_log", &factory.LogIn{Credential: cred})
	assert.NoError(t, err)

	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_delete", &factory.TaskIn{Credential: cred})
	assert.Equal(t, http.StatusNotFound, httpStatusOf(err))
}

// A registration Hanzo Factory refuses does not spend the pod's one: it may try again.
func TestARefusedRegistrationIsNotSpent(t *testing.T) {
	f := newMockFactory(t)
	b, err := New(f.URL, token("iam-access"), 1)
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	f.mu.Lock()
	f.deny = true
	f.mu.Unlock()
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "pod"})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: "handle-1"}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "no handle was given")

	f.mu.Lock()
	f.deny = false
	f.mu.Unlock()
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "pod"})
	assert.NoError(t, err)
}

func TestTheBrokerNeedsAFactoryAJobAndACredential(t *testing.T) {
	_, err := New("not a url", token("t"), 1)
	require.Error(t, err)
	_, err = New("https://git.example", token("t"), 0)
	require.Error(t, err)
	_, err = New("https://git.example", nil, 1)
	require.Error(t, err)
	_, err = New("file:///etc/passwd", token("t"), 1)
	require.Error(t, err)
	_, err = New("http://git.hanzo.ai", token("t"), 1)
	require.Error(t, err)
	_, err = New("http://10.43.0.5:3000", token("t"), 1)
	require.Error(t, err)
	_, err = New("zap://10.43.0.5:3000", token("t"), 1)
	require.Error(t, err)
}

// A HOST'S BROKER registers the host's runner as it is, for the owner it names and with the labels it was
// started with, and passes that runner's own handle on every other call.
func TestAHostBrokerRegistersTheHostsRunnerAndNothingElse(t *testing.T) {
	f := newMockFactory(t)
	b, err := NewHost(f.URL, token("iam-access"), "acme", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{
		Credential: factory.Credential{Token: "Bearer from-a-step"},
		Name:       "evil",
		Ephemeral:  true,
		Job:        9,
		Owner:      "someone-else",
		Labels:     []string{"deploy"},
	})
	require.NoError(t, err)
	got := f.seen()
	require.Len(t, got, 1)
	assert.Equal(t, "Bearer iam-access", got[0].auth)
	assert.False(t, got[0].registerIn.Ephemeral, "a host's runner serves job after job")
	assert.Zero(t, got[0].registerIn.Job)
	assert.Equal(t, "acme", got[0].registerIn.Owner, "the owner the host is for, not the caller's")
	assert.Equal(t, "host", got[0].registerIn.Name, "the name the host was started with, not the caller's")
	assert.Equal(t, []string{"ubuntu-latest"}, got[0].registerIn.Labels, "the labels the host was started with, not the caller's")

	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{
		Credential: factory.Credential{UUID: "handle-1", Token: "Bearer from-a-step"},
	})
	require.NoError(t, err)
	last := f.seen()[1]
	assert.Equal(t, "Bearer iam-access", last.auth)
	assert.Equal(t, "handle-1", last.uuid)
}

// A STEP ON A HOST reaches the broker as the runner does, and gets no more than the runner has: it cannot register a
// second runner, name any handle but the host's, or relabel the host's to reach the rest of the queue.
func TestAStepOnAHostCannotMakeARunnerOfItsOwn(t *testing.T) {
	f := newMockFactory(t)
	b, err := NewHost(f.URL, token("iam-access"), "acme", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	// the host's own registration
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "host"})
	require.NoError(t, err)
	forged := len(f.seen())

	// a step's: refused, and nothing reaches Hanzo Factory
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "evil", Labels: []string{"hanzo-build-linux-amd64"}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{
		Credential: factory.Credential{UUID: "handle-1"},
		Name:       "host",
	})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "the host's own name does not hand its handle again")

	// a handle that is not the host's is never forwarded
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: "step-made"}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	_, err = zip.Call[factory.StateIn, factory.StateOut](ctx, conn, "post_runner_state", &factory.StateIn{Credential: factory.Credential{UUID: "step-made"}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	assert.Len(t, f.seen(), forged)

	// the host's labels are the host's: a declaration says what the broker was started with
	_, err = zip.Call[factory.DeclareIn, factory.DeclareOut](ctx, conn, "post_runner_declare", &factory.DeclareIn{
		Credential: factory.Credential{UUID: "handle-1"},
		Labels:     []string{"deploy-prod"},
		Version:    "1",
	})
	require.NoError(t, err)
	declared := f.seen()[forged]
	assert.Equal(t, "declare", declared.op)
	assert.Equal(t, []string{"ubuntu-latest"}, declared.declareIn.Labels)
	assert.Equal(t, "1", declared.declareIn.Version)
}

// A HOST'S BROKER WITH NO HANDLE YET has no runner to forward for. Whatever handle a caller presents, nothing but the one
// registration reaches Factory, and a handle Factory would accept is not adopted: only the registration it forwards
// pins one.
func TestAHostBrokerWithNoHandleForwardsOnlyItsRegistration(t *testing.T) {
	f := newMockFactory(t)
	kept := state(t)
	b, err := NewHost(f.URL, token("iam-access"), "acme", "host", []string{"ubuntu-latest"}, kept)
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	for _, h := range []string{"", "guess", "handle-1"} {
		_, err = zip.Call[factory.DeclareIn, factory.DeclareOut](ctx, conn, "post_runner_declare", &factory.DeclareIn{Credential: factory.Credential{UUID: h}})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "declare with "+h)
		_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: h}})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "task with "+h)
		_, err = zip.Call[factory.StateIn, factory.StateOut](ctx, conn, "post_runner_state", &factory.StateIn{Credential: factory.Credential{UUID: h}})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "state with "+h)
		_, err = zip.Call[factory.LogIn, factory.LogOut](ctx, conn, "post_runner_log", &factory.LogIn{Credential: factory.Credential{UUID: h}})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "log with "+h)
	}
	assert.Empty(t, f.seen(), "nothing reached Factory")
	raw, err := os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, "\n", string(raw), "no handle is kept")

	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "evil"})
	assert.NoError(t, err)
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: "step-made"}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err))
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "evil"})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "its runner is made")
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: "handle-1"}})
	assert.NoError(t, err)
}

func TestAHostHasLabels(t *testing.T) {
	_, err := NewHost("https://git.example", token("t"), "acme", "host", nil, state(t))
	require.Error(t, err)
}

// THE PROBE: a step makes a second runner through the host broker and polls as it. Hanzo Factory here hands
// every registration a new handle, so a registration that gets through is a runner the step holds.
func TestAHostStepRegistersNoSecondRunnerAndPollsAsNone(t *testing.T) {
	var mu sync.Mutex
	handles := 0
	var seen []string
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		mu.Lock()
		seen = append(seen, "register uuid="+in.UUID)
		handles++
		n := handles
		mu.Unlock()
		return &factory.RegisterOut{Runner: factory.Identity{UUID: fmt.Sprintf("made-%d", n)}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		mu.Lock()
		seen = append(seen, "task uuid="+in.UUID)
		mu.Unlock()
		return &factory.TaskOut{}, nil
	})
	factoryURL := startApp(t, app, "http")

	b, err := NewHost(factoryURL, token("t"), "hanzoai", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)
	conn := dialZAP(t, serveBroker(t, b, "http"))
	ctx := context.Background()

	// the host's own registration
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "host"})
	require.NoError(t, err)
	// a step's
	_, secondErr := zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{Name: "evil", Labels: []string{"x"}})
	_, polledErr := zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: "made-2"}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(secondErr))
	assert.Equal(t, http.StatusForbidden, httpStatusOf(polledErr))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"register uuid="}, seen, "Hanzo Factory heard of one runner, the host's")
}

// namedFactory answers like Factory's register: a name a runner of the owner already has is handed to no one
// that does not present that runner's handle, and a handle it does not know is no one's.
type namedFactory struct {
	URL     string
	mu      sync.Mutex
	runners map[string]*hosted // by name
	calls   int
}

type hosted struct {
	uuid   string
	labels []string
}

func newNamedFactory(t *testing.T) *namedFactory {
	t.Helper()
	f := &namedFactory{runners: map[string]*hosted{}}
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		if held, ok := f.runners[in.Name]; ok {
			if in.UUID != held.uuid {
				return nil, zip.Errorf(http.StatusConflict, "a runner of this name is registered")
			}
			held.labels = append([]string(nil), in.Labels...)
			return &factory.RegisterOut{Runner: factory.Identity{UUID: held.uuid}}, nil
		}
		held := &hosted{uuid: fmt.Sprintf("runner-%d", len(f.runners)+1), labels: append([]string(nil), in.Labels...)}
		f.runners[in.Name] = held
		return &factory.RegisterOut{Runner: factory.Identity{UUID: held.uuid}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		for _, h := range f.runners {
			if h.uuid == in.UUID {
				return &factory.TaskOut{Queue: 7}, nil
			}
		}
		return nil, zip.Errorf(http.StatusUnauthorized, "unregistered")
	})
	f.URL = startApp(t, app, "http")
	return f
}

// names are the runners Hanzo Factory holds, sorted.
func (f *namedFactory) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name := range f.runners {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (f *namedFactory) labelsOf(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.runners[name].labels...)
}

func (f *namedFactory) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func mustHost(t *testing.T, upstream, name, kept string) (*Broker, *zip.Conn) {
	t.Helper()
	b, err := NewHost(upstream, token("iam-access"), "acme", name, []string{"ubuntu-latest"}, kept)
	require.NoError(t, err)
	return b, dialZAP(t, serveBroker(t, b, "http"))
}

// registered is the handle Hanzo Factory answered a registration of name with.
func registered(t *testing.T, conn *zip.Conn, name string) string {
	t.Helper()
	out, err := zip.Call[factory.RegisterIn, factory.RegisterOut](context.Background(), conn, "post_runner_register", &factory.RegisterIn{Name: name})
	require.NoError(t, err)
	return out.Runner.UUID
}

// A HOST'S BROKER THAT RESTARTED STILL HOLDS ITS RUNNER. Two hosts of one owner registered by name; a process left behind
// on the first asks its restarted broker to register the other's name, before the daemon's first call. It is refused
// here and nothing reaches Hanzo Factory: the other host's labels stay as they were, and its handle is not this host's.
func TestAHostBrokerThatRestartedRegistersNoRunnerByName(t *testing.T) {
	f := newNamedFactory(t)
	kept := state(t)
	_, c2 := mustHost(t, f.URL, "runner-2", state(t))
	second := registered(t, c2, "runner-2")
	_, c1 := mustHost(t, f.URL, "runner-1", kept)
	first := registered(t, c1, "runner-1")
	raw, err := os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, first+"\n", string(raw), "the handle is kept")
	info, err := os.Stat(kept)
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0o077, "for the broker's user alone")

	_, restarted := mustHost(t, f.URL, "runner-1", kept)
	calls := f.callCount()
	ctx := context.Background()
	for _, name := range []string{"runner-2", "runner-1", "another"} {
		_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, restarted, "post_runner_register", &factory.RegisterIn{Name: name, Labels: []string{"deploy"}})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), name)
	}
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, restarted, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: second}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "the other host's handle is not this host's")
	assert.Equal(t, calls, f.callCount(), "nothing reached Factory")
	assert.Equal(t, []string{"ubuntu-latest"}, f.labelsOf("runner-2"), "the other host's labels")
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, restarted, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: first}})
	assert.NoError(t, err, "the host's own runner goes on")
}

// A HOST WHOSE FILE IS GONE is no way in. Factory refuses a name that is presented without its runner's handle, and the
// broker presents none: a registration that is forwarded changes nothing and is not spent. A runner Factory knows is not
// adopted, whoever names it, the host's own handle included: the host's runner is made again, after Factory has
// deleted the old one.
func TestAHostBrokerWithNoFileAdoptsNoRunner(t *testing.T) {
	f := newNamedFactory(t)
	_, c2 := mustHost(t, f.URL, "runner-2", state(t))
	second := registered(t, c2, "runner-2")
	kept := state(t)
	_, c1 := mustHost(t, f.URL, "runner-1", kept)
	first := registered(t, c1, "runner-1")
	require.NoError(t, os.Remove(kept))

	_, conn := mustHost(t, f.URL, "runner-1", kept)
	calls := f.callCount()
	ctx := context.Background()
	for _, h := range []string{"guessed", first, second} {
		_, err := zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: h}})
		assert.Equal(t, http.StatusForbidden, httpStatusOf(err), h)
	}
	assert.Equal(t, calls, f.callCount(), "nothing reached Factory")
	raw, err := os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, "\n", string(raw), "no handle is kept")

	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{
		Credential: factory.Credential{UUID: "runner-2-handle"},
		Name:       "runner-2",
		Labels:     []string{"deploy"},
	})
	assert.Equal(t, http.StatusConflict, httpStatusOf(err))
	_, err = zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, conn, "post_runner_register", &factory.RegisterIn{
		Credential: factory.Credential{UUID: second},
		Name:       "runner-2",
		Labels:     []string{"deploy"},
	})
	assert.Equal(t, http.StatusConflict, httpStatusOf(err), "a handle sent with a registration is not forwarded")
	assert.Equal(t, []string{"ubuntu-latest"}, f.labelsOf("runner-2"), "the other host's labels")
	_, err = zip.Call[factory.TaskIn, factory.TaskOut](ctx, conn, "post_runner_task", &factory.TaskIn{Credential: factory.Credential{UUID: first}})
	assert.Equal(t, http.StatusForbidden, httpStatusOf(err), "Factory's runner of the host's name is still no one's here")
}

// A HOST WHOSE FILE IS EMPTY OR GONE registers only the host's own name. A step that gets in before the daemon's first
// call asks for a runner of a name of its own and is given the host's name instead: Hanzo Factory refuses it while the host's
// runner exists, and no handle is adopted for it.
func TestAHostBrokerWithNoFileRegistersOnlyTheHostsName(t *testing.T) {
	f := newNamedFactory(t)
	kept := state(t)
	_, c1 := mustHost(t, f.URL, "runner-1", kept)
	_ = registered(t, c1, "runner-1")
	require.NoError(t, os.Remove(kept))

	_, conn := mustHost(t, f.URL, "runner-1", kept)
	_, err := zip.Call[factory.RegisterIn, factory.RegisterOut](context.Background(), conn, "post_runner_register", &factory.RegisterIn{Name: "step-made"})
	assert.Equal(t, http.StatusConflict, httpStatusOf(err), "the host's name is held: nothing is made")
	assert.NotContains(t, f.names(), "step-made")

	// no runner of the host's name yet: the registration is the host's, under the host's name, whatever it asked for
	fresh := newNamedFactory(t)
	empty := state(t)
	_, freshConn := mustHost(t, fresh.URL, "runner-1", empty)
	made := registered(t, freshConn, "step-made")
	assert.Equal(t, []string{"runner-1"}, fresh.names())
	assert.Equal(t, "runner-1", made)
}

// A STATE FILE AND ITS DIRECTORY ARE THE BROKER'S ALONE: owned by its user, plain, and written by no one else. A step runs
// as the runner's user, so a file or directory it can write is a handle it can change.
func TestAHostBrokerTrustsOnlyAStateThatIsItsOwn(t *testing.T) {
	f := newNamedFactory(t)
	start := func(kept string) error {
		b, err := NewHost(f.URL, token("t"), "acme", "host", []string{"linux"}, kept)
		if b != nil {
			_ = b.Close()
		}
		return err
	}

	open := t.TempDir()
	require.NoError(t, os.Chmod(open, 0o777))
	require.Error(t, start(filepath.Join(open, "runner")), "a directory anyone can write")
	group := t.TempDir()
	require.NoError(t, os.Chmod(group, 0o770))
	require.Error(t, start(filepath.Join(group, "runner")), "a directory the group can write")

	dir := ours(t)
	kept := filepath.Join(dir, "runner")
	require.NoError(t, os.WriteFile(kept, []byte("runner-9\n"), 0o600))
	require.NoError(t, os.Chmod(kept, 0o666))
	require.Error(t, start(kept), "a file anyone can write")
	require.NoError(t, os.Chmod(kept, 0o620))
	require.Error(t, start(kept), "a file the group can write")
	require.NoError(t, os.Chmod(kept, 0o600))
	require.NoError(t, start(kept))

	linkdir := ours(t)
	link := filepath.Join(linkdir, "runner")
	require.NoError(t, os.Symlink(kept, link))
	require.Error(t, start(link), "a link is not the file")
	linked := filepath.Join(ours(t), "to")
	require.NoError(t, os.Symlink(dir, linked))
	require.Error(t, start(filepath.Join(linked, "runner")), "a link is not the directory")
}

// A LINK WHERE THE TEMPORARY FILE GOES is not written through. The handle is kept by writing a new file beside the state
// file and renaming it, and whatever lay at that name, a link to a file of another's included, is removed, not followed.
func TestAHostBrokerKeepsItsHandleThroughNoLink(t *testing.T) {
	f := newNamedFactory(t)
	dir := ours(t)
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("secret"), 0o600))
	kept := filepath.Join(dir, "runner")
	require.NoError(t, os.Symlink(victim, kept+".tmp"))

	b, err := NewHost(f.URL, token("t"), "acme", "host", []string{"linux"}, kept)
	require.NoError(t, err)
	raw, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(raw), "the link's target is untouched")

	conn := dialZAP(t, serveBroker(t, b, "http"))
	assert.Equal(t, "runner-1", registered(t, conn, "host"))
	raw, err = os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, "runner-1\n", string(raw))
	_, err = os.Lstat(kept + ".tmp")
	assert.ErrorIs(t, err, os.ErrNotExist, "no temporary file is left")
	raw, err = os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(raw))
}

// A HOST BROKER THAT CANNOT KEEP ITS HANDLE DOES NOT START.
func TestAHostBrokerNeedsAFileToKeepItsHandleIn(t *testing.T) {
	_, err := NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, "")
	require.Error(t, err)
	_, err = NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, filepath.Join(t.TempDir(), "no", "such", "runner"))
	require.Error(t, err)
	junk := state(t)
	require.NoError(t, os.WriteFile(junk, []byte("not a handle\nat all"), 0o600))
	_, err = NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, junk)
	require.Error(t, err)
	empty := state(t)
	b, err := NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, empty)
	require.NoError(t, err)
	_ = b.Close()
	_, err = os.Stat(empty)
	require.NoError(t, err, "made at start, so a directory it cannot be kept in is found then")
}
