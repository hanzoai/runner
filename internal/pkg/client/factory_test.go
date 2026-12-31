// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	factory "hanzo.ai/git/modules/actions/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	zhttp "zap-proto.io/http"
	"zap-proto.io/zip"
)

// TestOpNames pins the five names this client sends against zip's own
// derivation from the route Hanzo Factory registers. The address and the name are
// one registration on Factory's side; this is what keeps them one on ours.
func TestOpNames(t *testing.T) {
	for name, op := range map[string]string{
		"register": "post_runner_register",
		"declare":  "post_runner_declare",
		"task":     "post_runner_task",
		"state":    "post_runner_state",
		"log":      "post_runner_log",
	} {
		assert.Equal(t, op, zip.ID("POST", "/v1/runner/"+name))
	}
}

// factoryDouble serves the five ops the way Hanzo Factory does — typed, on the zip
// app's op plane — so the exchange under test is a real encode, a real socket
// and a real decode rather than a stand-in for one.
func factoryDouble(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return factoryDoubleAt(t, addr)
}

// factoryDoubleAt is factoryDouble serving at addr.
func factoryDoubleAt(t *testing.T, addr string) string {
	t.Helper()

	app := zip.New(zip.Config{})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		if in.Token != "Bearer iam-token" || in.UUID != "" {
			return nil, zip.Errorf(401, "unregistered runner")
		}
		return &factory.RegisterOut{Runner: factory.Identity{
			ID: 3, UUID: "3c921fce", Name: in.Name, Labels: in.Labels,
		}}, nil
	})
	app.Post("/v1/runner/declare", func(_ context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		return &factory.DeclareOut{Runner: factory.Identity{UUID: in.UUID, Version: in.Version, Labels: in.Labels}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		if in.Queue == 41 { // the queue has not moved: no work, and say where it stands
			return &factory.TaskOut{Queue: 41}, nil
		}
		return &factory.TaskOut{Queue: in.Queue, Task: &factory.Task{
			ID:       17,
			Workflow: []byte("on: push"),
			Context:  factory.Context{Repository: "hanzoai/git", Event: []byte(`{"ref":"refs/heads/main"}`)},
			Secrets:  []factory.Pair{{Name: "GIT_TOKEN", Value: "t"}},
			Needs:    []factory.Need{{Job: "build", Result: factory.Success, Outputs: []factory.Pair{{Name: "o", Value: "v"}}}},
		}}, nil
	})
	app.Post("/v1/runner/state", func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		stored := make([]string, 0, len(in.Outputs))
		for _, o := range in.Outputs {
			stored = append(stored, o.Name)
		}
		return &factory.StateOut{State: in.State, Stored: stored}, nil
	})
	app.Post("/v1/runner/log", func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		// Echoed back, so the caller can prove a timestamp survived the wire.
		return &factory.LogOut{Ack: in.Lines[0].Time}, nil
	})

	stopped := make(chan error, 1)
	go func() { stopped <- app.Listen("http://" + addr) }()
	t.Cleanup(func() { _ = app.Shutdown() })

	// Wait for the listener rather than sleeping a guess, and say why if it
	// never arrives instead of only that it did not.
	require.Eventually(t, func() bool {
		select {
		case err := <-stopped:
			require.NoError(t, err, "the Factory test double stopped before it answered")
		default:
		}
		c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		return c.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)

	return "http://" + addr
}

func seen(c factory.Credential) error {
	if c.UUID != "3c921fce" || c.Token != "Bearer iam-token" {
		return zip.Errorf(401, "unregistered runner")
	}
	return nil
}

// account is an owner whose token is whatever it is told.
type account string

func (a account) Token(context.Context) (string, error) { return string(a), nil }

func TestFactory(t *testing.T) {
	address := factoryDouble(t)
	ctx := context.Background()

	// Registering presents the owner's bearer and no runner handle yet:
	// the handle is what it is for.
	blank, err := New(address, "", account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, address, blank.Address())

	out, err := blank.Register(ctx, &factory.RegisterIn{Name: "evo", Labels: []string{"self-hosted"}})
	require.NoError(t, err)
	assert.Equal(t, "3c921fce", out.Runner.UUID)

	f, err := New(address, out.Runner.UUID, account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)

	t.Run("the credential is presented without a caller filling it in", func(t *testing.T) {
		got, err := f.Declare(ctx, &factory.DeclareIn{Version: "1.2.3", Labels: []string{"rocm"}})
		require.NoError(t, err)
		assert.Equal(t, "3c921fce", got.Runner.UUID)
		assert.Equal(t, "1.2.3", got.Runner.Version)
	})

	t.Run("a task crosses whole", func(t *testing.T) {
		got, err := f.Task(ctx, &factory.TaskIn{Queue: 42})
		require.NoError(t, err)
		require.NotNil(t, got.Task)
		assert.Equal(t, int64(17), got.Task.ID)
		assert.Equal(t, "hanzoai/git", got.Task.Context.Repository)
		assert.JSONEq(t, `{"ref":"refs/heads/main"}`, string(got.Task.Context.Event))
		assert.Equal(t, []factory.Pair{{Name: "GIT_TOKEN", Value: "t"}}, got.Task.Secrets)
		require.Len(t, got.Task.Needs, 1)
		assert.Equal(t, "build", got.Task.Needs[0].Job)
		assert.Equal(t, factory.Success, got.Task.Needs[0].Result)
		assert.Equal(t, []factory.Pair{{Name: "o", Value: "v"}}, got.Task.Needs[0].Outputs)
	})

	// Factory with nothing queued answers, and a nil Task is how it says so.
	// The wire rebuilds an all-zero struct pointer as nil, so a task must never
	// be recognised by anything but this.
	t.Run("no work is a nil task and not an error", func(t *testing.T) {
		got, err := f.Task(ctx, &factory.TaskIn{Queue: 41})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Nil(t, got.Task)
		assert.Equal(t, int64(41), got.Queue)
	})

	t.Run("state carries outputs and reports what was stored", func(t *testing.T) {
		started := time.Now().UnixNano()
		got, err := f.State(ctx, &factory.StateIn{
			State:   factory.State{ID: 17, Result: factory.Success, Started: started},
			Outputs: []factory.Pair{{Name: "digest", Value: "sha256:1"}},
		})
		require.NoError(t, err)
		assert.Equal(t, factory.Success, got.State.Result)
		assert.Equal(t, started, got.State.Started, "a timestamp must survive the wire exactly")
		assert.Equal(t, []string{"digest"}, got.Stored)
	})

	// Nanoseconds, because the stored log format keeps 100ns ticks: a
	// millisecond timestamp would round every line the log viewer renders.
	t.Run("a log line keeps its nanosecond", func(t *testing.T) {
		at := time.Date(2026, 9, 6, 12, 0, 0, 123456789, time.UTC).UnixNano()
		got, err := f.Log(ctx, &factory.LogIn{Task: 17, Lines: []factory.Line{{Time: at, Content: "hello"}}, Last: true})
		require.NoError(t, err)
		assert.Equal(t, at, got.Ack)
	})

	t.Run("a refusal arrives as the status Hanzo Factory chose", func(t *testing.T) {
		wrong, err := New(address, "3c921fce", account("stale"), false, 5*time.Second)
		require.NoError(t, err)
		_, err = wrong.Task(ctx, &factory.TaskIn{})
		require.Error(t, err)
		var fault *zip.HTTPError
		require.True(t, errors.As(err, &fault))
		assert.Equal(t, 401, fault.Status)
		assert.Equal(t, "unregistered runner", fault.Msg)
	})
}

func TestNewRefusesAnAddressItCannotDial(t *testing.T) {
	for _, address := range []string{"", "git.hanzo.ai", "://nope"} {
		_, err := New(address, "", account("iam-token"), false, time.Second)
		assert.Error(t, err, "address %q", address)
	}
}

// TestOwn pins the copy that take() makes, without depending on when a pool
// happens to hand the same buffer out twice.
//
// It builds the value zap builds — strings that are views onto the message —
// and then writes over the message, which is what the next call does with a
// pooled response. A reply the caller owns is unchanged; one that still points
// at the wire is not.
func TestOwn(t *testing.T) {
	msg := []byte("runner-secretrefs/heads/main")
	view := func(at, n int) string { return unsafe.String(&msg[at], n) }

	out := &factory.TaskOut{Task: &factory.Task{
		Context: factory.Context{Ref: view(13, 15), Event: msg[13:]},
		Secrets: []factory.Pair{{Name: "GIT_TOKEN", Value: view(0, 13)}},
		Needs:   []factory.Need{{Job: view(0, 6), Result: factory.Success}},
	}}
	own(reflect.ValueOf(out).Elem())

	copy(msg, "1.2.31.2.31.2.31.2.31.2.31.2.3")

	assert.Equal(t, "refs/heads/main", out.Task.Context.Ref)
	assert.Equal(t, "refs/heads/main", string(out.Task.Context.Event))
	assert.Equal(t, "runner-secret", out.Task.Secrets[0].Value)
	assert.Equal(t, "runner", out.Task.Needs[0].Job)
}

// A declare that never left this host — no name resolved, no connection made —
// is sent again, 2 s later and longer each time; Hanzo Factory never saw it.
func TestADeclareThatNeverLeftIsSentAgain(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close()) // nothing listens: the first declare is refused at dial

	f, err := New("http://"+addr, "3c921fce", account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)
	type result struct {
		out *factory.DeclareOut
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		out, err := f.Declare(context.Background(), &factory.DeclareIn{Version: "1.2.3"})
		done <- result{out, err}
	}()
	time.Sleep(300 * time.Millisecond)
	factoryDoubleAt(t, addr)
	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, "3c921fce", got.out.Runner.UUID)
	assert.GreaterOrEqual(t, time.Since(start), step, "declared without waiting out a refused dial")
}

// A declare Hanzo Factory answered, or one sent whose answer did not come, is not
// sent again: Hanzo Factory may have acted on it.
func TestADeclareThatWasSentIsNotSentAgain(t *testing.T) {
	t.Run("an answer", func(t *testing.T) {
		f, err := New(factoryDouble(t), "3c921fce", account("stale"), false, 5*time.Second)
		require.NoError(t, err)
		start := time.Now()
		_, err = f.Declare(context.Background(), &factory.DeclareIn{Version: "1.2.3"})
		var fault *zip.HTTPError
		require.ErrorAs(t, err, &fault)
		assert.Equal(t, 401, fault.Status)
		assert.Less(t, time.Since(start), step)
	})
	t.Run("no answer after the request was sent", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		var got atomic.Int32
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				got.Add(1)
				go func() { _, _ = io.Copy(io.Discard, c) }() // reads the request, never answers
			}
		}()
		f, err := New("http://"+l.Addr().String(), "3c921fce", account("iam-token"), false, 300*time.Millisecond)
		require.NoError(t, err)
		start := time.Now()
		_, err = f.Declare(context.Background(), &factory.DeclareIn{Version: "1.2.3"})
		require.Error(t, err)
		assert.Less(t, time.Since(start), step, "a declare that was sent waited to be sent again")
		assert.Equal(t, int32(1), got.Load())
	})
}

// unsent is decided by the error's type, never its text.
func TestUnsentIsTheErrorsType(t *testing.T) {
	read := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&net.DNSError{Err: "i/o timeout", Name: "factory.hanzo.ai", IsTimeout: true}, true},
		{&net.OpError{Op: "dial", Net: "tcp4", Err: &net.DNSError{Err: "no such host", Name: "factory.hanzo.ai"}}, true},
		{fmt.Errorf("error when dialing 104.21.3.9:443: %w", &net.OpError{Op: "dial", Net: "tcp4", Err: syscall.EHOSTUNREACH}), true},
		{fmt.Errorf("error when dialing 104.21.3.9:443: %w", fasthttp.ErrDialTimeout), true},
		{fmt.Errorf("error when reading response headers: %w", read), false},
		{&net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}, false},
		{fasthttp.ErrTimeout, false},
		{fasthttp.ErrConnectionClosed, false},
		{errors.New("lookup factory.hanzo.ai: i/o timeout"), false}, // the words, without the type
		{nil, false},
	} {
		assert.Equal(t, c.want, unsent(c.err), "%v", c.err)
	}
}

func factoryDoubleUnix(t *testing.T, sockPath string) {
	t.Helper()
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/v1/runner/register", func(_ context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
		if in.Token != "Bearer brokered" || in.UUID != "" {
			return nil, zip.Errorf(401, "unregistered runner")
		}
		return &factory.RegisterOut{Runner: factory.Identity{
			ID: 3, UUID: "3c921fce", Name: in.Name, Labels: in.Labels,
		}}, nil
	})
	app.Post("/v1/runner/declare", func(_ context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
		if in.UUID != "3c921fce" || in.Token != "Bearer brokered" {
			return nil, zip.Errorf(401, "unregistered runner")
		}
		return &factory.DeclareOut{Runner: factory.Identity{UUID: in.UUID, Version: in.Version, Labels: in.Labels}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
		if in.UUID != "3c921fce" || in.Token != "Bearer brokered" {
			return nil, zip.Errorf(401, "unregistered runner")
		}
		return &factory.TaskOut{Queue: in.Queue, Task: &factory.Task{
			ID:      17,
			Context: factory.Context{Repository: "hanzoai/runner"},
		}}, nil
	})
	app.Post("/v1/runner/state", func(_ context.Context, in *factory.StateIn) (*factory.StateOut, error) {
		return &factory.StateOut{State: in.State, Stored: []string{"digest"}}, nil
	})
	app.Post("/v1/runner/log", func(_ context.Context, in *factory.LogIn) (*factory.LogOut, error) {
		return &factory.LogOut{Ack: in.Lines[0].Time}, nil
	})
	require.NoError(t, app.Build())

	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(sockPath, 0o600))
	srv := &zhttp.Server{Handler: app.Fiber().Handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = os.Remove(sockPath)
	})
}

func TestFactoryViaZapUnixSocket(t *testing.T) {
	for _, prefix := range []string{"zap+unix://", "unix://"} {
		t.Run(prefix, func(t *testing.T) {
			sockDir, err := os.MkdirTemp("/tmp", "gr-uds-*")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
			sockPath := filepath.Join(sockDir, "broker.sock")
			factoryDoubleUnix(t, sockPath)

			t.Setenv("HANZO_RUNNER_BROKER", prefix+sockPath)
			ctx := context.Background()

			blank, err := New("https://factory.hanzo.ai", "", Brokered{}, false, 5*time.Second)
			require.NoError(t, err)
			assert.Equal(t, "https://factory.hanzo.ai", blank.Address())

			reg, err := blank.Register(ctx, &factory.RegisterIn{Name: "uds-runner", Labels: []string{"linux-amd64"}})
			require.NoError(t, err)
			assert.Equal(t, "3c921fce", reg.Runner.UUID)

			f, err := New("https://factory.hanzo.ai", reg.Runner.UUID, Brokered{}, false, 5*time.Second)
			require.NoError(t, err)

			decl, err := f.Declare(ctx, &factory.DeclareIn{Version: "9.2.2", Labels: []string{"linux-amd64"}})
			require.NoError(t, err)
			assert.Equal(t, "3c921fce", decl.Runner.UUID)

			got, err := f.Task(ctx, &factory.TaskIn{Queue: 5})
			require.NoError(t, err)
			require.NotNil(t, got.Task)
			assert.Equal(t, int64(17), got.Task.ID)

			st, err := f.State(ctx, &factory.StateIn{State: factory.State{ID: 17, Result: factory.Success}})
			require.NoError(t, err)
			assert.Equal(t, []string{"digest"}, st.Stored)

			at := time.Date(2026, 12, 28, 2, 0, 0, 123456789, time.UTC).UnixNano()
			logged, err := f.Log(ctx, &factory.LogIn{Task: 17, Lines: []factory.Line{{Time: at, Content: "uds"}}, Last: true})
			require.NoError(t, err)
			assert.Equal(t, at, logged.Ack)
		})
	}
}

func TestFactoryViaZapUnixDeclareRetriesMissingSocket(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "gr-uds-retry-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "broker.sock")

	t.Setenv("HANZO_RUNNER_BROKER", "zap+unix://"+sockPath)
	f, err := New("https://factory.hanzo.ai", "3c921fce", Brokered{}, false, 5*time.Second)
	require.NoError(t, err)

	type result struct {
		out *factory.DeclareOut
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		out, err := f.Declare(context.Background(), &factory.DeclareIn{Version: "9.2.2"})
		done <- result{out, err}
	}()
	time.Sleep(300 * time.Millisecond)
	factoryDoubleUnix(t, sockPath)

	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, "3c921fce", got.out.Runner.UUID)
	assert.GreaterOrEqual(t, time.Since(start), step)
}

func TestNewRejectsNonLoopbackPlaintextAndInvalidUnixBroker(t *testing.T) {
	for _, badBroker := range []string{
		"http://10.43.0.10:8099",
		"http://broker.hanzo.zt:8099",
		"http://0.0.0.0:8099",
		"zap://10.43.0.10:8099",
		"zap+unix://relative/broker.sock",
		"zap+unix:///",
		"zap+unix:/tmp/missing-slashes.sock",
		"unix://localhost/tmp/broker.sock",
	} {
		t.Setenv("HANZO_RUNNER_BROKER", badBroker)
		t.Setenv("RUNNER_INSTANCE_URL", "")
		t.Setenv("RUNNER_URL", "")
		_, err := New("https://factory.hanzo.ai", "", Brokered{}, false, time.Second)
		assert.Error(t, err, "broker %q", badBroker)
	}

	for _, badInstance := range []string{
		"http://factory.hanzo.ai",
		"http://git.hanzo.zt:3000",
		"http://10.43.0.5:3000",
		"http://0.0.0.0:3000",
	} {
		t.Setenv("HANZO_RUNNER_BROKER", "")
		t.Setenv("RUNNER_INSTANCE_URL", "")
		t.Setenv("RUNNER_URL", "")
		_, err := New(badInstance, "", account("iam-token"), false, time.Second)
		assert.Error(t, err, "direct instance %q", badInstance)

		t.Setenv("HANZO_RUNNER_BROKER", "http://127.0.0.1:8099")
		_, err = New(badInstance, "", Brokered{}, false, time.Second)
		assert.Error(t, err, "brokered instance %q", badInstance)

		t.Setenv("RUNNER_INSTANCE_URL", badInstance)
		_, err = New("https://factory.hanzo.ai", "", Brokered{}, false, time.Second)
		assert.Error(t, err, "RUNNER_INSTANCE_URL %q", badInstance)
	}
}

// While no Factory is behind the edge it answers 503 to every call; the runner sends each
// again and none of them ends it.
func TestACallTheEdgeCouldNotHandOverIsSentAgain(t *testing.T) {
	up, err := url.Parse(factoryDouble(t))
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(up)
	var mu sync.Mutex
	seen := map[string]int{}
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path]++
		first := seen[r.URL.Path] == 1
		mu.Unlock()
		if first {
			http.Error(w, "no available server", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(edge.Close)
	f, err := New(edge.URL, "3c921fce", account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)
	var wg sync.WaitGroup
	wg.Go(func() {
		fresh, err := New(edge.URL, "", account("iam-token"), false, 5*time.Second)
		if !assert.NoError(t, err) {
			return
		}
		_, err = fresh.Register(t.Context(), &factory.RegisterIn{Name: "r", Ephemeral: true})
		assert.NoError(t, err)
	})
	wg.Go(func() {
		_, err := f.Declare(t.Context(), &factory.DeclareIn{Version: "1.2.3"})
		assert.NoError(t, err)
	})
	wg.Go(func() {
		_, err := f.Task(t.Context(), &factory.TaskIn{})
		assert.NoError(t, err)
	})
	wg.Wait()
	assert.Len(t, seen, 4) // the claim is followed by the task's first report
	for path, n := range seen {
		assert.Equal(t, 2, n, path)
	}
}

// A claim whose answer was lost is sent again: the edge gave up on it, or the connection
// dropped once the request had arrived.
func TestAClaimWithALostAnswerIsSentAgain(t *testing.T) {
	up, err := url.Parse(factoryDouble(t))
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(up)
	for name, lose := range map[string]func(http.ResponseWriter){
		"502": func(w http.ResponseWriter) { http.Error(w, "bad gateway", http.StatusBadGateway) },
		"504": func(w http.ResponseWriter) { http.Error(w, "gateway timeout", http.StatusGatewayTimeout) },
		"connection lost": func(w http.ResponseWriter) {
			c, _, err := w.(http.Hijacker).Hijack()
			if assert.NoError(t, err) {
				_ = c.Close()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var asks atomic.Int32
			edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if asks.Add(1) == 1 {
					lose(w)
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(edge.Close)
			f, err := New(edge.URL, "3c921fce", account("iam-token"), false, 5*time.Second)
			require.NoError(t, err)
			out, err := f.Task(t.Context(), &factory.TaskIn{})
			require.NoError(t, err)
			require.NotNil(t, out.Task)
			assert.Equal(t, int64(17), out.Task.ID)
			assert.GreaterOrEqual(t, asks.Load(), int32(2))
		})
	}
}

// Only the claim is repeated on a 504: a declare or a registration is returned at once.
func TestOnlyTheClaimIsRepeatedAfterA504(t *testing.T) {
	var asks atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asks.Add(1)
		http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
	}))
	t.Cleanup(edge.Close)
	f, err := New(edge.URL, "3c921fce", account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)

	_, err = f.Declare(t.Context(), &factory.DeclareIn{Version: "1.2.3"})
	require.Error(t, err)
	_, err = f.Register(t.Context(), &factory.RegisterIn{Name: "r"})
	require.Error(t, err)
	assert.Equal(t, int32(2), asks.Load())
}
