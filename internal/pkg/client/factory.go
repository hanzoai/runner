// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	factory "hanzo.ai/git/modules/actions/runner"

	log "github.com/sirupsen/logrus"
	"github.com/valyala/fasthttp"
	zhttp "zap-proto.io/http"
	"zap-proto.io/zip"
)

// Factory is a live handle to one Hanzo Factory instance. Every operation is a
// zip.Call addressed by the op's name, so the runner never spells a URL: Factory
// registers POST /v1/runner/<name> and zip derives the name both ends use from it.
type Factory struct {
	address string // as configured, and what a job is told Hanzo Factory is
	uuid    string // the handle Hanzo Factory gave this runner; empty until it registers
	tokens  Tokens // the owner's credential the runner runs with
	conn    *zip.Conn
	patient *zip.Conn // for the calls a job starts by, which wait longer for their answer
}

var _ Client = (*Factory)(nil)

// IsLoopbackHost reports whether host (without port or brackets) is loopback.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateURL checks that address is an https:// URL (or loopback-only http:// / zap:// URL).
func ValidateURL(address string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "zap") {
		return nil, fmt.Errorf("Hanzo Factory address %q is not an absolute URL", address)
	}
	if (u.Scheme == "http" || u.Scheme == "zap") && !IsLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("address %q uses plaintext %s:// for a non-loopback host; use zap+unix:// or https://", address, u.Scheme)
	}
	return u, nil
}

// ParseBrokerUnixSocket parses `zap+unix:///path/to/broker.sock` or `unix:///path/to/broker.sock`
// into a clean absolute socket path. The boolean reports whether raw used a unix scheme.
func ParseBrokerUnixSocket(raw string) (string, bool, error) {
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

// New returns a handle to Hanzo Factory at address. Every call carries the access
// token tokens gives for it, and uuid, the handle Factory gave this runner when it
// registered (empty while registering); wait bounds a call, and insecure accepts a
// certificate this host does not trust.
func New(address, uuid string, tokens Tokens, insecure bool, wait time.Duration) (*Factory, error) {
	if _, err := ValidateURL(address); err != nil {
		return nil, err
	}
	for _, envKey := range []string{"RUNNER_INSTANCE_URL", "RUNNER_URL"} {
		if envURL := strings.TrimSpace(os.Getenv(envKey)); envURL != "" {
			if _, err := ValidateURL(envURL); err != nil {
				return nil, fmt.Errorf("%s: %w", envKey, err)
			}
		}
	}
	// A pod's runner reaches Hanzo Factory through its broker over the same binary ZAP
	// zip.Conn path, and tells its jobs Factory's own address: artifacts and the like
	// are the job's to fetch, with the job's own token.
	via := address
	if b := BrokerFromEnv(); b != "" {
		via = b
	}
	conn, err := dial(via, insecure, wait)
	if err != nil {
		return nil, err
	}
	// A job starts by its registration, declaration, claim and first report, so those
	// wait at least the longest wait between tries for their answer.
	long := wait
	if long > 0 {
		long = max(long, longest)
	}
	patient, err := dial(via, insecure, long)
	if err != nil {
		return nil, err
	}
	return &Factory{address: address, uuid: uuid, tokens: tokens, conn: conn, patient: patient}, nil
}

// credential is what a call presents: the owner's bearer, and which of its runners is
// calling.
func (f *Factory) credential(ctx context.Context) (factory.Credential, error) {
	token, err := f.tokens.Token(ctx)
	if err != nil {
		return factory.Credential{}, err
	}
	return factory.Credential{UUID: f.uuid, Token: "Bearer " + token}, nil
}

func (f *Factory) Address() string { return f.address }

// scheme names the wire a runner reaches Hanzo Factory over: ordinary HTTP/HTTPS or
// native ZAP, with a ceiling on the wait and the operator's answer on certificates.
//
// It is the runner's own scheme rather than "http" and "https" because
// declaring a transport REPLACES the one registered under that name. Taking
// those two names would leave the process able to dial plain HTTP through zip
// and no longer able to serve it — a capability removed at a distance from
// whatever asked for it next.
const (
	scheme                 = "factory"
	defaultPQTLSPath       = "/etc/hanzo/pq-zap-tls"
	defaultPQTLSServerName = "hanzo-pq-zap.internal"
)

var (
	dialMu    sync.Mutex
	pqTLSPath = defaultPQTLSPath
)

// dial resolves the configured address to the wire the runner speaks over it.
//
// The ceiling is not optional: a call is not cancellable once it is on the wire
// — a context deadline fails it before the first byte and never after — so
// an upstream that accepts a connection and then says nothing would hold the poll
// loop for as long as it liked.
func dial(address string, insecure bool, wait time.Duration) (*zip.Conn, error) {
	sockPath, isUnix, err := ParseBrokerUnixSocket(address)
	if err != nil {
		return nil, err
	}
	if isUnix {
		dialMu.Lock()
		defer dialMu.Unlock()

		zip.RegisterTransport(scheme, zip.Transport{Dial: func(_ string) zip.Client {
			zt := zhttp.Dial("unix", sockPath)
			if wait > 0 {
				zt.SetDialTimeout(wait)
				zt.SetReadTimeout(wait)
			}
			return zt
		}})
		return zip.Dial(scheme + "://unix")
	}

	u, err := ValidateURL(address)
	if err != nil {
		return nil, err
	}
	secure := u.Scheme == "https"
	var tlsCfg *tls.Config
	if secure {
		tlsCfg, err = verify(u.Hostname(), insecure, pqTLSPath)
		if err != nil {
			return nil, err
		}
	}

	dialMu.Lock()
	defer dialMu.Unlock()

	zip.RegisterTransport(scheme, zip.Transport{Dial: func(addr string) zip.Client {
		if u.Scheme == "zap" {
			zt := zhttp.Dial("tcp", addr)
			if wait > 0 {
				zt.SetDialTimeout(wait)
				zt.SetReadTimeout(wait)
			}
			return zt
		}
		return &wire{&fasthttp.HostClient{
			Addr:                   port(addr, secure),
			IsTLS:                  secure,
			TLSConfig:              tlsCfg,
			DisablePathNormalizing: true,
			ReadTimeout:            wait,
			WriteTimeout:           wait,
		}}
	}})
	// Host only: the op plane answers at the root of Hanzo Factory, and a dialer
	// cannot use a path.
	return zip.Dial(scheme + "://" + u.Host)
}

// wire is the HTTP client Hanzo Factory (or broker) is reached over. It states the
// request's scheme as the client's own: zip addresses a call by host and path and leaves
// the URI's scheme at fasthttp's default, http, and a HostClient with IsTLS refuses a
// request whose scheme says otherwise ("can't follow redirects to a different protocol")
// before it dials.
type wire struct{ *fasthttp.HostClient }

func (c *wire) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	if c.IsTLS {
		req.URI().SetScheme("https")
	} else {
		req.URI().SetScheme("http")
	}
	return c.HostClient.Do(req, resp)
}

// port defaults the port a URL usually omits and a dialer never can.
func port(addr string, secure bool) string {
	if strings.LastIndex(addr, ":") > strings.LastIndex(addr, "]") {
		return addr
	}
	if secure {
		return addr + ":443"
	}
	return addr + ":80"
}

func verify(hostname string, insecure bool, pqDir string) (*tls.Config, error) {
	if insecure {
		return &tls.Config{InsecureSkipVerify: true}, nil //nolint:gosec // the operator asked for it
	}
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

// ready makes one of the calls a job starts by, and makes it again through an outage.
// A declaration said twice is the same declaration, and a report Factory already took
// stays as it is. A registration or a claim whose answer was lost may have been taken:
// Factory refuses a second runner for a job, and gives a pod's runner its task again
// only from the release that sends a task again, which is deployed before this runner.
// Without it a lost claim ends the run with an error. lost reports that a try failed in
// a way that may have reached Factory.
func ready[In, Out any](ctx context.Context, f *Factory, op string, in *In, cred *factory.Credential) (out *Out, lost bool, err error) {
	again := Transient
	if _, brokered := f.tokens.(Brokered); brokered && op == "post_runner_register" {
		// A broker sends a registration on once. Only its 503 says it has sent nothing.
		again = func(err error) bool {
			var fault *zip.HTTPError
			return errors.As(err, &fault) && fault.Status == fasthttp.StatusServiceUnavailable
		}
	}
	err = Retry(ctx, op, again, func() error {
		held, err := f.credential(ctx)
		if err != nil {
			return err
		}
		*cred = held
		out, err = take(zip.Call[In, Out](ctx, f.patient, op, in))
		var fault *zip.HTTPError
		if errors.As(err, &fault) && fault.Status != fasthttp.StatusServiceUnavailable && Transient(err) {
			lost = true
		}
		return err
	})
	return out, lost, err
}

func (f *Factory) Register(ctx context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
	out, _, err := ready[factory.RegisterIn, factory.RegisterOut](ctx, f, "post_runner_register", in, &in.Credential)
	return out, err
}

func (f *Factory) Declare(ctx context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
	out, _, err := ready[factory.DeclareIn, factory.DeclareOut](ctx, f, "post_runner_declare", in, &in.Credential)
	return out, err
}

// Task claims work, and hands it out only once Factory has taken its first report.
func (f *Factory) Task(ctx context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
	out, lost, err := ready[factory.TaskIn, factory.TaskOut](ctx, f, "post_runner_task", in, &in.Credential)
	if err != nil {
		return nil, err
	}
	if out == nil || out.Task == nil {
		// The lost answer may have carried the job, so this is not "no work".
		if lost {
			return nil, errors.New("a claim went unanswered and no task came after it")
		}
		return out, nil
	}
	// A Factory that sends a task again does so until a report of it arrives, so the task is
	// given to the caller, and anything of it runs, only once Factory has taken the first one.
	first := &factory.StateIn{State: factory.State{ID: out.Task.ID}}
	held, _, err := ready[factory.StateIn, factory.StateOut](ctx, f, "post_runner_state", first, &first.Credential)
	if err != nil {
		return nil, fmt.Errorf("first report of task %d: %w", out.Task.ID, err)
	}
	if held.State.Result == factory.Pending {
		return out, nil
	}
	// The task ended before it began: none of it runs. Reporting it cancelled settles one
	// that is still cancelling.
	log.Infof("task %d is %s before its first step; not run", out.Task.ID, held.State.Result)
	last := &factory.StateIn{State: factory.State{ID: out.Task.ID, Result: factory.Cancelled, Stopped: time.Now().UnixNano()}}
	if _, _, err := ready[factory.StateIn, factory.StateOut](ctx, f, "post_runner_state", last, &last.Credential); err != nil {
		return nil, fmt.Errorf("report task %d cancelled: %w", out.Task.ID, err)
	}
	return &factory.TaskOut{Queue: out.Queue}, nil
}

// State and Log are sent once: the reporter, which holds what they carry, says when to
// send it again.
func (f *Factory) State(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error) {
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	return take(zip.Call[factory.StateIn, factory.StateOut](ctx, f.conn, "post_runner_state", in))
}

func (f *Factory) Log(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error) {
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	return take(zip.Call[factory.LogIn, factory.LogOut](ctx, f.conn, "post_runner_log", in))
}

// take gives the caller a reply it owns.
//
// ZAP reads text and bytes without copying — zap.Object.Text is an
// unsafe.String over the message — and zip.Call decodes the reply and then
// hands the response object back to fasthttp's pool. Every string a reply
// carries therefore points into memory the next call writes over. Measured on
// this wire: a runner token registered as "runner-secret" read back
// "1.2.3r-secret" one call later, the version string of the call in between
// laid over its first five bytes, and Hanzo Factory answered 401 to a runner that
// was registered.
//
// So a reply is copied here, at the one door replies come through, and nothing
// downstream has to know where its strings came from.
func take[Out any](out *Out, err error) (*Out, error) {
	if out != nil {
		own(reflect.ValueOf(out).Elem())
	}
	var fault *zip.HTTPError
	if errors.As(err, &fault) {
		fault.Code, fault.Msg = strings.Clone(fault.Code), strings.Clone(fault.Msg)
	}
	return out, err
}

// own replaces every string and every []byte reachable from v with a copy.
func own(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		if v.CanSet() && v.Len() > 0 {
			v.SetString(strings.Clone(v.String()))
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			if v.CanSet() {
				v.SetBytes(bytes.Clone(v.Bytes()))
			}
			return
		}
		fallthrough
	case reflect.Array:
		for i := range v.Len() {
			own(v.Index(i))
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			own(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			own(v.Field(i))
		}
	}
}
