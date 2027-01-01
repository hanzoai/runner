// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package broker holds a runner pod's IAM credential so the container that runs the job
// never does.
//
// A pod is two containers. This one mounts the runner credential of the owner the job is
// billed to and exchanges it at IAM; the other runs the runner and, in host mode, the steps
// of the job beside it, which are whatever the repository says. The runner reaches Hanzo Factory through
// this process over binary ZAP (zip.Call), and this process forwards every call to Hanzo Factory over
// binary ZAP (zip.Call) with its own IAM access token. A step can reach this process too, so it
// admits only what the pod's runner is for:
//
//   - the five typed binary ZAP operations of the runner protocol and nothing else (zero JSON);
//   - one registration, forced ephemeral and for the job this pod was started for, which a
//     caller cannot change;
//   - every other operation only with the handle that registration returned.
//
// What a step could do through it is what its own runner can do: report on its own task.
// It cannot register another runner, so it cannot be handed another job.
//
// A host serves job after job for its owner, so its broker (NewHost) is a separate process under
// a user of its own, with the credential file readable by that user alone (client.HostAccountFromEnv
// refuses any other, at start and at each exchange). The steps of a job run as
// the runner's user: they read no credential, but whatever the runner can ask of this process, they can
// ask too, and no socket or file mode keeps out a process of the same user. So a host's broker holds
// one runner, the host's own, and nothing a step sends can make another:
//
//   - one registration, for the owner the host is for, under the name the host was started with, not
//     ephemeral; any later registration is refused, and the broker's handle is kept in a file of its
//     own user's, so a broker that restarted still holds it and refuses; a host whose file is empty
//     has no runner yet, and forwards its one registration and nothing else, whatever handle a caller
//     presents;
//   - every other operation only with that handle;
//   - the labels the broker was started with, on every registration and declaration.
//
// Hanzo Factory too hands a runner's handle to no one that names it only: registering a name the
// owner's runner already has is a conflict unless the caller presents that runner's handle, and a
// registration through a host's broker presents none, whatever the caller sends.
//
// A step on a host can therefore do what the host's runner does and no more: take the jobs those labels
// select, as the owner's. It cannot register a runner, or relabel the host's, to reach the rest of the
// queue. Jobs that must not share a host with another repository's (a deploy)
// carry labels of a host of their own, and a fork pull request's job is offered to an ephemeral runner
// only, never to a host.
package broker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/custody"
	factory "hanzo.ai/git/modules/actions/runner"

	"github.com/valyala/fasthttp"
	zhttp "zap-proto.io/http"
	"zap-proto.io/zip"
)

// Tokens gives the IAM access token the broker presents, fresh for the moment of the call.
type Tokens interface {
	Token(ctx context.Context) (string, error)
}

// bodyLimit bounds a request: a log batch is the large one, and Hanzo Factory's own ceiling is the same.
const bodyLimit = 16 << 20

const (
	// defaultPQTLSPath is the canonical fleet Pure-PQ mTLS 1.3 bundle directory
	// ({ca.crt,tls.crt,tls.key}).
	defaultPQTLSPath = "/etc/hanzo/pq-zap-tls"
	// defaultPQTLSServerName is the canonical SAN of the fleet PQ-TLS bundle.
	defaultPQTLSServerName = "hanzo-pq-zap.internal"
	// upstreamScheme is the private zip transport scheme used for forwarding to Hanzo Factory.
	upstreamScheme = "broker-factory"
	// brokerUnixScheme is the private zip transport scheme used for serving native binary ZAP on UDS.
	brokerUnixScheme = "broker-unix"
	// DefaultSocketMode is the default Unix Domain Socket permission for HANZO_RUNNER_BROKER_ADDR.
	DefaultSocketMode os.FileMode = 0o600
)

// pqTLSPath is the directory probed for the Pure-PQ mTLS 1.3 bundle; overridden in tests.
var pqTLSPath = defaultPQTLSPath

// upstreamDialMu serializes RegisterTransport + Dial on upstreamScheme so concurrent New/NewHost
// calls cannot race on the package-level transport slot.
var upstreamDialMu sync.Mutex

// brokerUnixListenMu serializes RegisterTransport + Serve on brokerUnixScheme.
var brokerUnixListenMu sync.Mutex

// ParseSocketMode parses HANZO_RUNNER_BROKER_MODE as an octal file mode (defaulting to 0600).
func ParseSocketMode(raw string) (os.FileMode, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultSocketMode, nil
	}
	octal := strings.TrimPrefix(strings.TrimPrefix(trimmed, "0o"), "0O")
	parsed, err := strconv.ParseUint(octal, 8, 32)
	if err != nil || parsed == 0 || parsed > 0o777 {
		return 0, fmt.Errorf("HANZO_RUNNER_BROKER_MODE %q is not a valid octal permission (expected e.g. 0600 or 0660)", raw)
	}
	return os.FileMode(parsed), nil
}

// ParseUnixSocketAddr parses `zap+unix:///path/to/broker.sock` or `unix:///path/to/broker.sock`.
func ParseUnixSocketAddr(raw string) (string, bool, error) {
	s := strings.TrimSpace(raw)
	var rest string
	switch {
	case strings.HasPrefix(s, "zap+unix:"):
		rest = strings.TrimPrefix(s, "zap+unix:")
	case strings.HasPrefix(s, "unix:"):
		rest = strings.TrimPrefix(s, "unix:")
	default:
		return "", false, nil
	}
	if !strings.HasPrefix(rest, "//") {
		return "", true, fmt.Errorf("unix broker address %q must use zap+unix:///abs/path.sock or unix:///abs/path.sock", raw)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", true, fmt.Errorf("unix broker address %q must carry an empty host and absolute socket path", raw)
	}
	if u.Path == "" || !filepath.IsAbs(u.Path) {
		return "", true, fmt.Errorf("unix broker address %q must specify an absolute socket path", raw)
	}
	cleaned := filepath.Clean(u.Path)
	if cleaned == "/" || cleaned == "." {
		return "", true, fmt.Errorf("unix broker address %q does not name a socket file", raw)
	}
	return cleaned, true, nil
}

// Broker forwards a pod's or host's binary ZAP runner protocol to Hanzo Factory as the owner whose
// credential it holds.
type Broker struct {
	upstream   *url.URL
	tokens     Tokens
	job        int64    // the one job of a pod; zero for a host
	owner      string   // the owner a host registers for, when it names one
	name       string   // the name a host's runner registers under, whatever a caller sends
	labels     []string // the label names a host's runner has, whatever a caller declares
	conn       *zip.Conn
	app        *zip.App
	socketMode os.FileMode

	state string // where a host's handle is kept; empty for a pod, whose broker dies with it

	mu      sync.Mutex
	uuid    string    // the handle the one registration returned
	refused time.Time // when IAM first answered with 400 since it last granted a token
}

// New returns a broker for Hanzo Factory at upstream, for the one job this pod was started for.
func New(upstream string, tokens Tokens, job int64) (*Broker, error) {
	if job <= 0 {
		return nil, errors.New("the broker is for one job: its id is not set")
	}
	return newBroker(upstream, tokens, job, "", "", nil, "")
}

// NewHost returns a broker for the runner of a host: one that serves the owner's jobs for as long as
// it runs. The registration it makes is the host's own, never ephemeral and never for one job, and it
// is for owner when that is named, under name. The label names are the host's: they are what
// `runs-on:` selects it by, set on every registration and every declaration, so nothing a step sends
// changes them, and neither the name: a step cannot register a runner of a name of its own.
//
// state is the file that keeps the runner's handle. It is made now when it is not there, so a broker
// that cannot keep its handle does not start, and it is read now, so a broker that restarted holds the
// handle it had and registers no second runner. A step runs as the runner's user, so the file and its
// directory must be this user's alone: owned by it, a plain file and a plain directory, with no write
// for group or other. Anything else and the broker does not start.
func NewHost(upstream string, tokens Tokens, owner, name string, labels []string, state string) (*Broker, error) {
	if len(labels) == 0 {
		return nil, errors.New("a host's runner has labels: they are what selects it for a job")
	}
	if name == "" {
		return nil, errors.New("a host's runner has a name: the broker registers no other")
	}
	if state == "" {
		return nil, errors.New("a host's broker keeps its runner's handle in a file: its path is not set")
	}
	b, err := newBroker(upstream, tokens, 0, owner, name, append([]string(nil), labels...), state)
	if err != nil {
		return nil, err
	}
	if err := b.recall(); err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("runner state: %w", err)
	}
	return b, nil
}

func newBroker(upstream string, tokens Tokens, job int64, owner, name string, labels []string, state string) (*Broker, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "zap") {
		return nil, fmt.Errorf("Hanzo Factory address %q is not an absolute URL", upstream)
	}
	if u.Scheme == "http" || u.Scheme == "zap" {
		host := u.Hostname()
		if !strings.EqualFold(host, "localhost") {
			if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
				return nil, fmt.Errorf("Hanzo Factory address %q uses plaintext %s:// for a non-loopback host; https:// is required", upstream, u.Scheme)
			}
		}
	}
	if tokens == nil {
		return nil, errors.New("the broker has no credential to present")
	}
	conn, err := dialUpstream(u, pqTLSPath)
	if err != nil {
		return nil, fmt.Errorf("dial Hanzo Factory: %w", err)
	}
	b := &Broker{
		upstream: u,
		tokens:   tokens,
		job:      job,
		owner:    owner,
		name:     name,
		labels:   labels,
		conn:     conn,
		state:    state,
	}
	b.app = b.buildApp()
	return b, nil
}

// App returns the underlying zip.App serving the five binary ZAP runner operations.
func (b *Broker) App() *zip.App { return b.app }

// Close releases the broker's upstream connection pool.
func (b *Broker) Close() error {
	if b.conn != nil {
		return b.conn.Close()
	}
	return nil
}

// SetSocketMode sets the file mode applied when Listen binds a zap+unix:// or unix:// socket.
func (b *Broker) SetSocketMode(mode os.FileMode) { b.socketMode = mode }

type boundUnixZAPServer struct {
	ln       net.Listener
	sockPath string
	srv      *zhttp.Server
}

func (s *boundUnixZAPServer) ListenAndServe() error {
	return s.srv.Serve(s.ln)
}

func (s *boundUnixZAPServer) Close() error {
	err := s.srv.Close()
	_ = os.Remove(s.sockPath)
	return err
}

func BindUnixSocket(sockPath string, mode os.FileMode) (net.Listener, error) {
	if mode == 0 {
		mode = DefaultSocketMode
	}
	parent := filepath.Dir(sockPath)
	if _, err := os.Lstat(parent); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return nil, fmt.Errorf("create broker socket directory %q: %w", parent, err)
		}
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("broker socket path %q already exists and is not a unix socket", sockPath)
		}
		if c, derr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); derr == nil {
			_ = c.Close()
			return nil, fmt.Errorf("broker unix socket %q is already served by a live process", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, fmt.Errorf("remove stale broker unix socket %q: %w", sockPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sockPath, mode); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod broker unix socket %q: %w", sockPath, err)
	}
	return ln, nil
}

// Listen serves the broker's binary ZAP app on addr until ctx is cancelled.
// Supports native Unix Domain Sockets (`zap+unix:///path/to/broker.sock` and
// `unix:///path/to/broker.sock`, zero TCP socket, 0600 permissions by default or
// HANZO_RUNNER_BROKER_MODE), as well as loopback `zap://`, `http://`, or bare `host:port`.
func (b *Broker) Listen(ctx context.Context, addr string) error {
	sockPath, isUnix, err := ParseUnixSocketAddr(addr)
	if err != nil {
		return err
	}
	var h *zip.Host
	if isUnix {
		mode := b.socketMode
		if mode == 0 {
			mode, err = ParseSocketMode(os.Getenv("HANZO_RUNNER_BROKER_MODE"))
			if err != nil {
				return err
			}
		}
		ln, err := BindUnixSocket(sockPath, mode)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(sockPath) }()

		brokerUnixListenMu.Lock()
		zip.RegisterTransport(brokerUnixScheme, zip.Transport{
			Serve: func(_ string, handler fasthttp.RequestHandler) zip.Server {
				return &boundUnixZAPServer{
					ln:       ln,
					sockPath: sockPath,
					srv:      &zhttp.Server{Handler: handler},
				}
			},
		})
		h, err = zip.Serve(b.app, brokerUnixScheme+"://unix")
		brokerUnixListenMu.Unlock()
		if err != nil {
			_ = ln.Close()
			return err
		}
	} else {
		listenAddr := addr
		if !strings.Contains(listenAddr, "://") {
			listenAddr = "http://" + listenAddr
		}
		h, err = zip.Serve(b.app, listenAddr)
		if err != nil {
			return err
		}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = b.app.ShutdownWithContext(shutdownCtx)
		case <-done:
		}
	}()
	err = h.Wait()
	close(done)
	_ = b.Close()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (b *Broker) buildApp() *zip.App {
	app := zip.New(zip.Config{
		AppName:               "runner-broker",
		BodyLimit:             bodyLimit,
		DisableStartupMessage: true,
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
		MCP:                   zip.MCPConfig{Disabled: true},
	})
	// Enforce zero-JSON binary ZAP on the broker door: only POST /.well-known/zip/op/* with
	// Content-Type: application/zap is admitted. Any REST or JSON request is rejected.
	app.Use(zip.Handler(func(c *zip.Ctx) error {
		if c.Method() != fasthttp.MethodPost || !strings.HasPrefix(c.Path(), zip.CallPath) {
			return zip.ErrNotFound("not a runner operation")
		}
		if ct := c.Header("Content-Type"); ct != zip.CallContentType {
			return zip.Errorf(415, "binary ZAP required")
		}
		return c.Next()
	}))
	app.Post("/v1/runner/register", b.register)
	app.Post("/v1/runner/declare", b.declare)
	app.Post("/v1/runner/task", b.task)
	app.Post("/v1/runner/state", b.stateOp)
	app.Post("/v1/runner/log", b.logOp)
	return app
}

// recall reads the handle this host's runner was kept under, and makes the file when there is none.
func (b *Broker) recall() error {
	if err := trusted(filepath.Dir(b.state), true); err != nil {
		return err
	}
	switch err := trusted(b.state, false); {
	case errors.Is(err, os.ErrNotExist):
		return b.keep("")
	case err != nil:
		return err
	}
	raw, err := os.ReadFile(b.state)
	if err != nil {
		return err
	}
	b.uuid = strings.TrimSpace(string(raw))
	if b.uuid != "" && !handle.MatchString(b.uuid) {
		return fmt.Errorf("%s holds no runner handle", b.state)
	}
	return nil
}

// trusted is nil when path is a plain directory (dir) or a plain file owned by this user, which no one
// else can write: a link is not followed, and a mode that lets group or other write is refused.
func trusted(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if dir != info.IsDir() || (!dir && !info.Mode().IsRegular()) {
		return fmt.Errorf("%s is not a plain %s", path, map[bool]string{true: "directory", false: "file"}[dir])
	}
	if !custody.Owned(info) {
		return fmt.Errorf("%s is not owned by the broker's user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s may be written by another user (mode %o)", path, info.Mode().Perm())
	}
	return nil
}

// handle is what Hanzo Factory calls a runner: a UUID.
var handle = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)

// keep writes the handle where a restart finds it: whole or not at all, readable by this user alone.
// The temporary file is made new, and no link is followed to it: whatever lay at its name is removed
// first (the directory is this user's alone), so what is written is what is renamed.
func (b *Broker) keep(uuid string) error {
	tmp := b.state + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|custody.NoFollow, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(uuid + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, b.state)
}

// pin makes uuid the runner this broker forwards for, and keeps it when the broker is a host's.
// The caller holds the lock.
func (b *Broker) pin(uuid string) error {
	b.uuid = uuid
	if b.state == "" {
		return nil
	}
	return b.keep(uuid)
}

func (b *Broker) host() bool { return b.job == 0 }

// authorize verifies that the caller presented this broker's pinned runner handle and mints the
// upstream credential carrying the broker's own fresh IAM Bearer token.
func (b *Broker) authorize(ctx context.Context, presented string) (factory.Credential, error) {
	if presented == "" {
		return factory.Credential{}, zip.ErrForbidden("no runner named")
	}
	b.mu.Lock()
	uuid := b.uuid
	b.mu.Unlock()
	if uuid == "" || presented != uuid {
		return factory.Credential{}, zip.ErrForbidden("not this runner")
	}
	token, err := b.tokens.Token(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		slog.Error("broker: iam token failed", "op", "authorize", "err", err)
		// Nothing was sent to Factory: 503 says so, and 401 that IAM's refusal is final.
		var refused *client.Refusal
		if errors.As(err, &refused) && !(retryToken(err) && b.rolling(err)) {
			return factory.Credential{}, zip.Errorf(401, "iam token: %v", err)
		}
		return factory.Credential{}, zip.Errorf(503, "iam token: %v", err)
	}
	b.refused = time.Time{}
	return factory.Credential{UUID: uuid, Token: "Bearer " + token}, nil
}

// rollover is how long from its first 400 IAM is taken to be replacing its replicas.
const rollover = time.Minute

// rolling reports whether a token IAM did not grant is still worth asking for: a 400 is
// only for rollover, and after it is the refusal it says. The caller holds b.mu.
func (b *Broker) rolling(err error) bool {
	var refused *client.Refusal
	if !errors.As(err, &refused) || refused.Code != 400 {
		return true
	}
	if b.refused.IsZero() {
		b.refused = time.Now()
	}
	return time.Since(b.refused) < rollover
}

// retryToken reports whether IAM may still grant the token it did not: it was not reached in
// time, it answered with a temporary fault, or a replica answered 400. While IAM's replicas are
// replaced one at a time, one that predates a credential refuses it and the next grants it. It
// is only for IAM, before anything is sent on: once a request may have reached Factory, a
// timeout is ambiguous and must never signal a retry.
func retryToken(err error) bool {
	var refused *client.Refusal
	if errors.As(err, &refused) {
		return refused.Code == 400 || client.Transient(err)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && (errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH))
}

// register admits one registration, held under the lock so two cannot race, and pins the pod's
// (ephemeral + job) or host's (non-ephemeral, owner, name, labels) attributes. Any caller-supplied
// handle or credential is stripped. A registration Hanzo Factory refuses is not spent.
func (b *Broker) register(ctx context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.uuid != "" {
		return nil, zip.ErrForbidden("this broker's runner is registered")
	}
	token, err := b.tokens.Token(ctx)
	if err != nil {
		// The job-bound runner already backs off on 503. Here it is safe:
		// we hold the one-registration lock and have not forwarded anything.
		if !b.host() && ctx.Err() == nil && retryToken(err) && b.rolling(err) {
			return nil, zip.Errorf(503, "IAM unavailable before runner registration")
		}
		slog.Error("broker: iam token failed", "op", "register", "err", err)
		return nil, zip.Errorf(502, "iam token: %v", err)
	}
	b.refused = time.Time{}
	var req factory.RegisterIn
	if in != nil {
		req = *in
	}
	// Never forward any caller-supplied handle or token on registration.
	req.Credential = factory.Credential{UUID: "", Token: "Bearer " + token}
	if b.host() {
		req.Ephemeral = false
		req.Job = 0
		req.Labels = append([]string(nil), b.labels...)
		req.Name = b.name
		if b.owner != "" {
			req.Owner = b.owner
		}
	} else {
		req.Ephemeral = true
		req.Job = b.job
	}
	out, err := zip.Call[factory.RegisterIn, factory.RegisterOut](ctx, b.conn, "post_runner_register", &req)
	if err != nil {
		return nil, err
	}
	if out == nil || !handle.MatchString(out.Runner.UUID) {
		return nil, zip.Errorf(502, "register: Hanzo Factory answered no handle")
	}
	if err := b.pin(strings.Clone(out.Runner.UUID)); err != nil {
		return nil, zip.ErrInternal("register: the runner's handle is not kept: " + err.Error())
	}
	return out, nil
}

func (b *Broker) declare(ctx context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
	var presented string
	var req factory.DeclareIn
	if in != nil {
		presented = in.Credential.UUID
		req = *in
	}
	cred, err := b.authorize(ctx, presented)
	if err != nil {
		return nil, err
	}
	req.Credential = cred
	if b.host() {
		req.Labels = append([]string(nil), b.labels...)
	}
	return zip.Call[factory.DeclareIn, factory.DeclareOut](ctx, b.conn, "post_runner_declare", &req)
}

func (b *Broker) task(ctx context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
	var presented string
	var req factory.TaskIn
	if in != nil {
		presented = in.Credential.UUID
		req = *in
	}
	cred, err := b.authorize(ctx, presented)
	if err != nil {
		return nil, err
	}
	req.Credential = cred
	return zip.Call[factory.TaskIn, factory.TaskOut](ctx, b.conn, "post_runner_task", &req)
}

func (b *Broker) stateOp(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error) {
	var presented string
	var req factory.StateIn
	if in != nil {
		presented = in.Credential.UUID
		req = *in
	}
	cred, err := b.authorize(ctx, presented)
	if err != nil {
		return nil, err
	}
	req.Credential = cred
	return zip.Call[factory.StateIn, factory.StateOut](ctx, b.conn, "post_runner_state", &req)
}

func (b *Broker) logOp(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error) {
	var presented string
	var req factory.LogIn
	if in != nil {
		presented = in.Credential.UUID
		req = *in
	}
	cred, err := b.authorize(ctx, presented)
	if err != nil {
		return nil, err
	}
	req.Credential = cred
	return zip.Call[factory.LogIn, factory.LogOut](ctx, b.conn, "post_runner_log", &req)
}

// upstreamWire is the fasthttp client used by the broker's upstream zip.Conn.
// Setting the request URI scheme matches client.wire so fasthttp.HostClient with IsTLS
// never rejects a zip.Call request.
type upstreamWire struct {
	*fasthttp.HostClient
}

func (c *upstreamWire) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	if c.IsTLS {
		req.URI().SetScheme("https")
	} else {
		req.URI().SetScheme("http")
	}
	return c.HostClient.Do(req, resp)
}

func dialUpstream(u *url.URL, pqDir string) (*zip.Conn, error) {
	if u.Scheme == "zap" {
		return zip.Dial("zap://" + u.Host)
	}
	secure := u.Scheme == "https"
	var tlsCfg *tls.Config
	if secure {
		var err error
		tlsCfg, err = upstreamTLSConfig(u.Hostname(), pqDir)
		if err != nil {
			return nil, err
		}
	}
	upstreamDialMu.Lock()
	defer upstreamDialMu.Unlock()
	zip.RegisterTransport(upstreamScheme, zip.Transport{Dial: func(addr string) zip.Client {
		return &upstreamWire{HostClient: &fasthttp.HostClient{
			Addr:                   defaultPort(addr, secure),
			DialTimeout:            dialDuringFailover,
			IsTLS:                  secure,
			TLSConfig:              tlsCfg,
			DisablePathNormalizing: true,
			ReadTimeout:            5 * time.Minute,
			WriteTimeout:           5 * time.Minute,
			MaxResponseBodySize:    bodyLimit,
		}}
	}})
	return zip.Dial(upstreamScheme + "://" + u.Host)
}

// upstreamTLSConfig returns a Pure-PQ mTLS 1.3 *tls.Config (TLS 1.3 + MLKEM1024 + client cert +
// fleet CA) when the fleet bundle {ca.crt,tls.crt,tls.key} is present in pqDir and hostname is an
// internal/loopback peer; otherwise it falls back cleanly to standard TLS 1.3 for external HTTPS
// Factory URLs.
func upstreamTLSConfig(hostname, pqDir string) (*tls.Config, error) {
	if pqBundleExists(pqDir) && isInternalHost(hostname) {
		cert, err := tls.LoadX509KeyPair(filepath.Join(pqDir, "tls.crt"), filepath.Join(pqDir, "tls.key"))
		if err != nil {
			return nil, fmt.Errorf("load pure-pq keypair: %w", err)
		}
		caPEM, err := os.ReadFile(filepath.Join(pqDir, "ca.crt"))
		if err != nil {
			return nil, fmt.Errorf("read pure-pq ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("parse pure-pq ca: no certificates found")
		}
		cfg := &tls.Config{
			Certificates:           []tls.Certificate{cert},
			RootCAs:                pool,
			MinVersion:             tls.VersionTLS13,
			MaxVersion:             tls.VersionTLS13,
			CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
			SessionTicketsDisabled: true,
		}
		if len(cert.Certificate) > 0 {
			if leaf, perr := x509.ParseCertificate(cert.Certificate[0]); perr == nil {
				if !certMatchesHost(leaf, hostname) && slices.Contains(leaf.DNSNames, defaultPQTLSServerName) {
					cfg.ServerName = defaultPQTLSServerName
				}
			}
		}
		return cfg, nil
	}
	return &tls.Config{MinVersion: tls.VersionTLS13}, nil
}

func certMatchesHost(leaf *x509.Certificate, hostname string) bool {
	if ip := net.ParseIP(hostname); ip != nil {
		for _, san := range leaf.IPAddresses {
			if san.Equal(ip) {
				return true
			}
		}
		return false
	}
	return leaf.VerifyHostname(hostname) == nil
}

func pqBundleExists(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func isInternalHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == "localhost" || !strings.Contains(h, ".") ||
		strings.HasSuffix(h, ".zt") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".local") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

func defaultPort(addr string, secure bool) string {
	if strings.LastIndex(addr, ":") > strings.LastIndex(addr, "]") {
		return addr
	}
	if secure {
		return addr + ":443"
	}
	return addr + ":80"
}
