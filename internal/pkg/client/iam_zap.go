// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/valyala/fasthttp"
	zaphttp "zap-proto.io/http"
)

const (
	defaultIAMZAPPort  = "9999"
	iamZAPDialTimeout  = 5 * time.Second
	iamMaxBodyBytes    = 1 << 20 // 1 MiB cap for IAM discovery/token payloads
	iamZAPReadBufBytes = 16 << 10
)

// defaultIAMZAPAddr is the internal Pure-PQ ZAP endpoint tried first when the
// fleet PQ-TLS bundle exists and HANZO_IAM_ZAP_ADDR is not explicitly set.
// Overridden in tests.
var defaultIAMZAPAddr = "zap://cloud.zt"

func isLegacyClusterHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return strings.HasSuffix(h, ".svc.cluster.local") ||
		strings.HasSuffix(h, ".svc") ||
		strings.Contains(h, ".svc.")
}

// parseIAMZAPAddr validates a Pure-PQ ZAP endpoint using the single canonical
// `zap://` scheme (defaulting port to :9999) and rejects plaintext `zap+plain://`,
// non-canonical schemes (`zap+zt://`, `http://`, etc.), and legacy Kubernetes
// `*.svc.cluster.local` / `*.svc` DNS names.
func parseIAMZAPAddr(raw string) (host, dialAddr string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", fmt.Errorf("HANZO_IAM_ZAP_ADDR %q is not a valid zap:// address", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "zap":
	case "zap+plain":
		return "", "", fmt.Errorf("HANZO_IAM_ZAP_ADDR %q uses plaintext zap+plain://; Pure-PQ zap:// is required", raw)
	case "zap+zt":
		return "", "", fmt.Errorf("HANZO_IAM_ZAP_ADDR %q uses unsupported scheme zap+zt://; use zap://", raw)
	default:
		return "", "", fmt.Errorf("HANZO_IAM_ZAP_ADDR %q uses unsupported scheme %s://; use zap://", raw, scheme)
	}
	h := u.Hostname()
	if h == "" {
		return "", "", fmt.Errorf("HANZO_IAM_ZAP_ADDR %q has an empty host", raw)
	}
	if isLegacyClusterHost(h) {
		return "", "", fmt.Errorf("HANZO_IAM_ZAP_ADDR %q uses forbidden legacy cluster DNS; use native .zt", raw)
	}
	p := u.Port()
	if p == "" {
		p = defaultIAMZAPPort
	}
	return h, net.JoinHostPort(h, p), nil
}

// validateIAMURL validates an IAM issuer or token_endpoint URL.
// Rejects legacy Kubernetes *.svc.cluster.local / *.svc DNS, plaintext zap+plain://,
// non-canonical zap+zt://, and non-loopback plaintext http://.
func validateIAMURL(label, raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%s %q is not an absolute URL", label, raw)
	}
	h := u.Hostname()
	if h == "" {
		return nil, fmt.Errorf("%s %q has an empty host", label, raw)
	}
	if isLegacyClusterHost(h) {
		return nil, fmt.Errorf("%s %q uses forbidden legacy cluster DNS; use native .zt", label, raw)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https", "zap":
		return u, nil
	case "http":
		if !IsLoopbackHost(h) {
			return nil, fmt.Errorf("%s %q uses plaintext http:// for a non-loopback host; https:// or zap:// is required", label, raw)
		}
		return u, nil
	case "zap+plain":
		return nil, fmt.Errorf("%s %q uses plaintext zap+plain://; Pure-PQ zap:// is required", label, raw)
	case "zap+zt":
		return nil, fmt.Errorf("%s %q uses unsupported scheme zap+zt://; use zap://", label, raw)
	default:
		return nil, fmt.Errorf("%s %q uses unsupported scheme %s://", label, raw, scheme)
	}
}

func loadIAMZAPTLSConfig(hostname, pqDir string) (*tls.Config, error) {
	if !pqBundleExists(pqDir) {
		return nil, fmt.Errorf("pure-pq tls bundle not found in %s (ca.crt, tls.crt, tls.key required for zap://)", pqDir)
	}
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
		ServerName:             hostname,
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

// pqZAPRoundTripper executes HTTP requests over Pure-PQ mTLS 1.3 (MLKEM1024 +
// fleet ML-DSA bundle) using length-prefixed zap-proto.io/http framing.
type pqZAPRoundTripper struct {
	dialAddr    string
	tlsConfig   *tls.Config
	dialTimeout time.Duration
}

func newPQZAPRoundTripper(hostname, dialAddr, pqDir string) (*pqZAPRoundTripper, error) {
	cfg, err := loadIAMZAPTLSConfig(hostname, pqDir)
	if err != nil {
		return nil, err
	}
	return &pqZAPRoundTripper{
		dialAddr:    dialAddr,
		tlsConfig:   cfg,
		dialTimeout: iamZAPDialTimeout,
	}, nil
}

func (t *pqZAPRoundTripper) roundTrip(req *http.Request, body []byte) (*http.Response, error) {
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}

	rawConn, err := (&net.Dialer{Timeout: t.dialTimeout, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", t.dialAddr)
	if err != nil {
		return nil, fmt.Errorf("iam zap dial %s: %w", t.dialAddr, err)
	}
	if tcp, ok := rawConn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	tc := tls.Client(rawConn, t.tlsConfig.Clone())
	defer tc.Close()

	hsDeadline := time.Now().Add(t.dialTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(hsDeadline) {
		hsDeadline = d
	}
	_ = tc.SetDeadline(hsDeadline)
	stop := context.AfterFunc(ctx, func() { _ = tc.Close() })
	defer stop()

	if err := tc.HandshakeContext(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("iam zap handshake %s: %w", t.dialAddr, err)
	}
	if d, ok := ctx.Deadline(); ok {
		_ = tc.SetDeadline(d)
	} else {
		_ = tc.SetDeadline(time.Time{})
	}
	st := tc.ConnectionState()
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
		return nil, fmt.Errorf("iam zap %s: pure-pq tls 1.3 mlkem1024 required (version=0x%x curve=%v)", t.dialAddr, st.Version, st.CurveID)
	}

	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	freq.Header.SetMethod(method)
	freq.Header.SetRequestURI(req.URL.RequestURI())

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	if host == "" {
		host = t.dialAddr
	}
	freq.Header.SetHost(host)
	for k, vals := range req.Header {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			freq.Header.Add(k, v)
		}
	}
	if len(body) > 0 {
		freq.SetBody(body)
	}

	wbuf := make([]byte, 4, 512+len(body))
	wbuf, err = zaphttp.AppendRequest(wbuf, freq)
	if err != nil {
		return nil, fmt.Errorf("iam zap encode request: %w", err)
	}
	frameLen := len(wbuf) - 4
	if frameLen <= 0 || uint64(frameLen) > zaphttp.MaxFrameSize {
		return nil, fmt.Errorf("iam zap invalid request frame size %d", frameLen)
	}
	binary.BigEndian.PutUint32(wbuf[:4], uint32(frameLen))
	if _, err := tc.Write(wbuf); err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("iam zap write request: %w", err)
	}

	br := bufio.NewReaderSize(tc, iamZAPReadBufBytes)
	frame, err := readZAPFrame(br)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("iam zap read response: %w", err)
	}
	kind, err := zaphttp.FrameTypeOf(frame)
	if err != nil {
		return nil, fmt.Errorf("iam zap frame type: %w", err)
	}

	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(fresp)

	var respBody []byte
	switch kind {
	case zaphttp.FrameResponse:
		if err := zaphttp.UnmarshalResponse(frame, fresp); err != nil {
			return nil, fmt.Errorf("iam zap decode response: %w", err)
		}
		respBody = bytes.Clone(fresp.Body())
	case zaphttp.FrameResponseHead:
		if err := zaphttp.UnmarshalResponseHead(frame, fresp); err != nil {
			return nil, fmt.Errorf("iam zap decode response head: %w", err)
		}
		for {
			chunkFrame, err := readZAPFrame(br)
			if err != nil {
				if ctx.Err() != nil {
					return nil, context.Cause(ctx)
				}
				return nil, fmt.Errorf("iam zap read stream frame: %w", err)
			}
			ft, err := zaphttp.FrameTypeOf(chunkFrame)
			if err != nil {
				return nil, fmt.Errorf("iam zap stream frame type: %w", err)
			}
			switch ft {
			case zaphttp.FrameData:
				chunk, err := zaphttp.DataChunkOf(chunkFrame)
				if err != nil {
					return nil, fmt.Errorf("iam zap stream data: %w", err)
				}
				if len(respBody)+len(chunk) > iamMaxBodyBytes {
					return nil, errors.New("iam zap response exceeds 1 MiB limit")
				}
				respBody = append(respBody, chunk...)
			case zaphttp.FrameEnd:
				goto doneStream
			default:
				return nil, fmt.Errorf("iam zap unexpected stream frame 0x%x", ft)
			}
		}
	default:
		return nil, fmt.Errorf("iam zap unexpected frame type 0x%x", kind)
	}

doneStream:
	code := fresp.StatusCode()
	if code == 0 {
		code = http.StatusOK
	}
	hdr := make(http.Header)
	for k, v := range fresp.Header.All() {
		hdr.Add(textproto.CanonicalMIMEHeaderKey(string(k)), string(v))
	}
	var bodyReader io.ReadCloser = http.NoBody
	if len(respBody) > 0 {
		bodyReader = io.NopCloser(bytes.NewReader(respBody))
	}
	return &http.Response{
		StatusCode:    code,
		Status:        fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Proto:         "ZAP-HTTP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        hdr,
		Body:          bodyReader,
		ContentLength: int64(len(respBody)),
		Request:       req,
		TLS:           &st,
	}, nil
}

func readZAPFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 {
		return nil, errors.New("zero-length zap frame")
	}
	if n > zaphttp.MaxFrameSize {
		return nil, fmt.Errorf("zap frame size %d exceeds max %d", n, zaphttp.MaxFrameSize)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// iamRoundTripper prefers Pure-PQ ZAP (`zap://`) when configured or auto-detected
// via the fleet PQ-TLS bundle, falling back to HTTPS only when ZAP was auto-selected
// (never when HANZO_IAM_ZAP_ADDR or a zap:// issuer was explicitly configured).
type iamRoundTripper struct {
	zap      *pqZAPRoundTripper
	fallback http.RoundTripper
}

func (rt *iamRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.zap == nil {
		return rt.fallback.RoundTrip(req)
	}
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		var err error
		body, err = io.ReadAll(io.LimitReader(req.Body, iamMaxBodyBytes+1))
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(body) > iamMaxBodyBytes {
			return nil, errors.New("iam request body exceeds 1 MiB limit")
		}
	}
	resp, err := rt.zap.roundTrip(req, body)
	if err == nil {
		return resp, nil
	}
	if rt.fallback == nil || req.Context().Err() != nil {
		return nil, err
	}
	fbReq := req.Clone(req.Context())
	if len(body) > 0 {
		fbReq.Body = io.NopCloser(bytes.NewReader(body))
		fbReq.ContentLength = int64(len(body))
	}
	return rt.fallback.RoundTrip(fbReq)
}

func newIAMHTTPClient(issuerURL *url.URL, rawZAPAddr, pqDir string) (*http.Client, error) {
	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	if strings.EqualFold(issuerURL.Scheme, "https") && isInternalHost(issuerURL.Hostname()) && pqBundleExists(pqDir) {
		tlsCfg, err := verify(issuerURL.Hostname(), false, pqDir)
		if err != nil {
			return nil, err
		}
		baseTransport.TLSClientConfig = tlsCfg
	}

	// Explicit HANZO_IAM_ZAP_ADDR: strict Pure-PQ ZAP only (fail-closed, no HTTPS fallback).
	if strings.TrimSpace(rawZAPAddr) != "" {
		host, dialAddr, err := parseIAMZAPAddr(rawZAPAddr)
		if err != nil {
			return nil, err
		}
		zapRT, err := newPQZAPRoundTripper(host, dialAddr, pqDir)
		if err != nil {
			return nil, err
		}
		return &http.Client{
			Timeout:   iamAttemptTimeout,
			Transport: &iamRoundTripper{zap: zapRT},
		}, nil
	}

	// Direct zap:// issuer: strict Pure-PQ ZAP only (fail-closed, no HTTPS fallback).
	if strings.EqualFold(issuerURL.Scheme, "zap") {
		host, dialAddr, err := parseIAMZAPAddr(issuerURL.String())
		if err != nil {
			return nil, err
		}
		zapRT, err := newPQZAPRoundTripper(host, dialAddr, pqDir)
		if err != nil {
			return nil, err
		}
		return &http.Client{
			Timeout:   iamAttemptTimeout,
			Transport: &iamRoundTripper{zap: zapRT},
		}, nil
	}

	// Auto Pure-PQ ZAP: when fleet PQ-TLS certs are present and the issuer is a
	// non-loopback https:// endpoint (e.g. https://hanzo.ai inside hanzo-ci pods),
	// try internal zap://cloud.zt (:9999) first to avoid public HTTPS hairpinning,
	// falling back to HTTPS only if ZAP cannot reach cloud.zt.
	if strings.EqualFold(issuerURL.Scheme, "https") && !IsLoopbackHost(issuerURL.Hostname()) && pqBundleExists(pqDir) {
		if host, dialAddr, err := parseIAMZAPAddr(defaultIAMZAPAddr); err == nil {
			if zapRT, zerr := newPQZAPRoundTripper(host, dialAddr, pqDir); zerr == nil {
				return &http.Client{
					Timeout: iamAttemptTimeout,
					Transport: &iamRoundTripper{
						zap:      zapRT,
						fallback: baseTransport,
					},
				}, nil
			}
		}
	}

	return &http.Client{
		Timeout:   iamAttemptTimeout,
		Transport: baseTransport,
	}, nil
}
