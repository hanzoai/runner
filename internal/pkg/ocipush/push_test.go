// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package ocipush

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeRegistry struct {
	mu          sync.Mutex
	blobs       map[string][]byte
	manifests   map[string][]byte
	contentType map[string]string
	uploadSeq   atomic.Int64
	uploads     map[string]string
	uploadPosts atomic.Int64
	tokenHits   atomic.Int64
	wantToken   string
}

func newFakeRegistry(wantToken string) *fakeRegistry {
	return &fakeRegistry{
		blobs:       map[string][]byte{},
		manifests:   map[string][]byte{},
		contentType: map[string]string{},
		uploads:     map[string]string{},
		wantToken:   wantToken,
	}
}

func (f *fakeRegistry) handler(baseURL func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			f.tokenHits.Add(1)
			auth := r.Header.Get("Authorization")
			if auth != "Bearer iam-secret" && !strings.HasPrefix(auth, "Basic ") {
				http.Error(w, "missing credentials", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"token": f.wantToken})
			return
		}

		if r.Header.Get("Authorization") != "Bearer "+f.wantToken {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="oci.hanzo.ai",scope="repository:hanzoai/demo:pull,push"`, baseURL()))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		p := strings.TrimPrefix(r.URL.Path, "/v2/")
		switch {
		case strings.Contains(p, "/blobs/uploads/"):
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/blobs/uploads/") {
				f.uploadPosts.Add(1)
				repo := strings.TrimSuffix(p, "/blobs/uploads/")
				id := fmt.Sprintf("up-%d", f.uploadSeq.Add(1))
				f.mu.Lock()
				f.uploads[id] = repo
				f.mu.Unlock()
				w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%s", repo, id))
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if r.Method == http.MethodPut {
				digest := r.URL.Query().Get("digest")
				data, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				sum := sha256.Sum256(data)
				got := "sha256:" + hex.EncodeToString(sum[:])
				if got != digest {
					http.Error(w, fmt.Sprintf("digest mismatch got %s want %s", got, digest), http.StatusBadRequest)
					return
				}
				f.mu.Lock()
				f.blobs[digest] = data
				f.mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				return
			}
		case strings.Contains(p, "/blobs/"):
			idx := strings.LastIndex(p, "/blobs/")
			digest := p[idx+len("/blobs/"):]
			f.mu.Lock()
			data, ok := f.blobs[digest]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
		case strings.Contains(p, "/manifests/"):
			idx := strings.LastIndex(p, "/manifests/")
			repo := p[:idx]
			ref := p[idx+len("/manifests/"):]
			key := repo + "@" + ref
			if r.Method == http.MethodPut {
				data, _ := io.ReadAll(r.Body)
				sum := sha256.Sum256(data)
				digest := "sha256:" + hex.EncodeToString(sum[:])
				ct := r.Header.Get("Content-Type")
				f.mu.Lock()
				f.manifests[key] = data
				f.manifests[repo+"@"+digest] = data
				f.contentType[key] = ct
				f.contentType[repo+"@"+digest] = ct
				f.mu.Unlock()
				w.Header().Set("Docker-Content-Digest", digest)
				w.WriteHeader(http.StatusCreated)
				return
			}
			if r.Method == http.MethodGet {
				f.mu.Lock()
				data, ok := f.manifests[key]
				ct := f.contentType[key]
				f.mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", ct)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
}

func writeCustomTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost", "oci.zt"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	caFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))

	keyBytes, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}),
	)
	require.NoError(t, err)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, caFile
}

func TestPushEndToEndPurePQTLSAndDedup(t *testing.T) {
	reg := newFakeRegistry("exchanged-jwt")
	var srv *httptest.Server
	srv, caPath := writeCustomTLSServer(t, reg.handler(func() string { return srv.URL }))

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "app")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\necho ok\n"), 0o755))
	staticDir := filepath.Join(tmp, "static")
	require.NoError(t, os.MkdirAll(filepath.Join(staticDir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "sub", "index.html"), []byte("<h1>hanzo</h1>"), 0o644))

	opts := Options{
		Image:       u.Host + "/hanzoai/demo:1.0.0",
		ExtraTags:   []string{"latest"},
		Files:       []FileMapping{{Src: binPath, Dst: "/usr/local/bin/app"}},
		Dirs:        []FileMapping{{Src: staticDir, Dst: "/srv/www"}},
		Entrypoint:  []string{"/usr/local/bin/app"},
		Env:         []string{"MODE=prod", "PORT=8080"},
		Workdir:     "/srv/www",
		User:        "1000:1000",
		Arch:        "amd64",
		Labels:      map[string]string{"org.opencontainers.image.version": "1.0.0"},
		BearerToken: "iam-secret",
		CAPath:      caPath,
		PQTLSPath:   filepath.Join(tmp, "no-client-bundle"),
	}

	res1, err := Push(context.Background(), opts)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(res1.Digest, "sha256:"))
	assert.Equal(t, int64(2), reg.uploadPosts.Load(), "first push uploads layer + config blobs")
	assert.GreaterOrEqual(t, reg.tokenHits.Load(), int64(1))

	// Push identical content to a new tag: deterministic layer + config digests must deduplicate via HEAD (0 new uploads).
	opts.Image = u.Host + "/hanzoai/demo:1.0.1"
	opts.ExtraTags = nil
	res2, err := Push(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, res1.Digest, res2.Digest, "reproducible tar+gzip + config must produce identical manifest digest")
	assert.Equal(t, int64(2), reg.uploadPosts.Load(), "second push must deduplicate both blobs via HEAD")

	// Multi-arch index push over the pushed tags.
	idxRes, err := Push(context.Background(), Options{
		Image:       u.Host + "/hanzoai/demo:multi",
		Index:       true,
		IndexFrom:   []string{"1.0.0", u.Host + "/hanzoai/demo:1.0.1"},
		BearerToken: "iam-secret",
		CAPath:      caPath,
		PQTLSPath:   filepath.Join(tmp, "no-client-bundle"),
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(idxRes.Digest, "sha256:"))
}

func TestResolveRegistryBaseRewritesOCIHanzoAIToOCIZT(t *testing.T) {
	base, host, err := ResolveRegistryBase(context.Background(), "oci.hanzo.ai", "", func(_ context.Context, name string) ([]string, error) {
		if name == "oci.zt" {
			return []string{"10.43.10.20"}, nil
		}
		return nil, fmt.Errorf("not found: %s", name)
	})
	require.NoError(t, err)
	assert.Equal(t, "https://oci.zt", base)
	assert.Equal(t, "oci.zt", host)

	// Falls back to https://oci.hanzo.ai outside the cluster when oci.zt does not resolve.
	baseOut, hostOut, err := ResolveRegistryBase(context.Background(), "oci.hanzo.ai", "", func(_ context.Context, _ string) ([]string, error) {
		return nil, errors.New("nxdomain")
	})
	require.NoError(t, err)
	assert.Equal(t, "https://oci.hanzo.ai", baseOut)
	assert.Equal(t, "oci.hanzo.ai", hostOut)

	// Non-loopback plaintext http:// is rejected.
	_, _, err = ResolveRegistryBase(context.Background(), "oci.hanzo.ai", "http", func(_ context.Context, _ string) ([]string, error) {
		return nil, errors.New("nxdomain")
	})
	require.Error(t, err)
}

func TestNewPQTLSConfigPrefersMLKEM1024(t *testing.T) {
	cfg, err := NewPQTLSConfig("oci.zt", "/nonexistent/ca.crt", "/nonexistent/dir")
	require.NoError(t, err)
	require.Equal(t, uint16(tls.VersionTLS13), cfg.MinVersion)
	require.NotEmpty(t, cfg.CurvePreferences)
	assert.Equal(t, tls.MLKEM1024, cfg.CurvePreferences[0])
}
