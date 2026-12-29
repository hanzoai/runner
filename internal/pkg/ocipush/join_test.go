// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package ocipush

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func joinFixtureTLS(t *testing.T) (string, *tls.Config) {
	t.Helper()
	dir := t.TempDir()
	key, e := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, e)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	raw, e := x509.CreateCertificate(rand.Reader, ca, ca, key.Public(), key)
	require.NoError(t, e)
	root, e := x509.ParseCertificate(raw)
	require.NoError(t, e)
	pool := x509.NewCertPool()
	pool.AddCert(root)
	write := func(file, kind string, data []byte) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600))
	}
	write("ca.crt", "CERTIFICATE", raw)
	issue := func(serial int64, usage x509.ExtKeyUsage) tls.Certificate {
		k, e := mldsa.GenerateKey(mldsa.MLDSA65())
		require.NoError(t, e)
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: []string{inClusterRegistryHost}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		der, e := x509.CreateCertificate(rand.Reader, leaf, root, k.Public(), key)
		require.NoError(t, e)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	}
	client := issue(2, x509.ExtKeyUsageClientAuth)
	pk, e := x509.MarshalPKCS8PrivateKey(client.PrivateKey)
	require.NoError(t, e)
	write("tls.crt", "CERTIFICATE", client.Certificate[0])
	write("tls.key", "PRIVATE KEY", pk)
	return dir, &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.MLKEM1024}, Certificates: []tls.Certificate{issue(3, x509.ExtKeyUsageServerAuth)}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
}

func TestJoinVerified(t *testing.T) {
	dir, cfg := joinFixtureTLS(t)
	const prefix = "/v2/hanzoai/git/"
	for _, tc := range []string{"ok", "redirect", "challenge", "no-mtls", "hybrid-only", "server-mismatch", "manifest-corrupt", "config-corrupt", "config-size", "wrong-platform", "wrong-variant", "wrong-os", "wrong-media", "wrong-ack", "duplicate-field"} {
		t.Run(tc, func(t *testing.T) {
			conf := cfg.Clone()
			switch tc {
			case "no-mtls":
				conf.ClientAuth = tls.NoClientCert
			case "hybrid-only":
				conf.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
			case "server-mismatch":
				_, conf = joinFixtureTLS(t)
			}
			objects := map[string][]byte{}
			marshal := func(x any) []byte { b, e := json.Marshal(x); require.NoError(t, e); return b }
			member := func(arch string) string {
				platform := map[string]any{"os": "linux", "architecture": arch, "rootfs": ociRootFS{Type: "layers", DiffIDs: []string{contentDigest([]byte(arch))}}}
				if arch == "arm64" {
					switch tc {
					case "wrong-platform":
						platform["architecture"] = "amd64"
					case "wrong-variant":
						platform["variant"] = "v9"
					case "wrong-os":
						platform["os"] = "windows"
					}
				}
				blob := marshal(platform)
				if tc == "duplicate-field" && arch == "arm64" {
					blob = append([]byte(`{"os":"windows",`), blob[1:]...)
				}
				cd := descriptor{MediaType: MediaTypeImageConfig, Digest: contentDigest(blob), Size: int64(len(blob))}
				if arch == "arm64" {
					switch tc {
					case "config-corrupt":
						blob[0] = 'x'
					case "config-size":
						cd.Size++
					case "wrong-media":
						cd.MediaType = MediaTypeImageIndex
					}
				}
				objects[prefix+"blobs/"+cd.Digest] = blob
				raw := marshal(ociManifest{SchemaVersion: 2, MediaType: MediaTypeImageManifest, Config: cd, Layers: []descriptor{{MediaType: MediaTypeLayerGzip, Size: 9, Digest: contentDigest([]byte("layer"))}}})
				d := contentDigest(raw)
				if tc == "manifest-corrupt" && arch == "arm64" {
					raw = append(raw, ' ')
				}
				objects[prefix+"manifests/"+d] = raw
				return d
			}
			in := VerifiedJoin{Image: "oci.hanzo.ai/hanzoai/git:test", AMD64Digest: member("amd64"), ARM64Digest: member("arm64"), PQTLSDir: dir, BearerToken: "synthetic"}
			var calls, writes atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, inClusterRegistryHost, r.Host)
				assert.Equal(t, "Bearer synthetic", r.Header.Get("Authorization"))
				assert.Equal(t, tls.MLKEM1024, r.TLS.CurveID)
				assert.NotEmpty(t, r.TLS.VerifiedChains)
				switch tc {
				case "redirect":
					http.Redirect(w, r, "/redirect", 307)
					return
				case "challenge":
					w.Header().Set("WWW-Authenticate", `Bearer realm="https://oci.zt/realm"`)
					w.WriteHeader(401)
					return
				}
				if r.Method == "GET" {
					data, found := objects[r.URL.Path]
					if !assert.True(t, found) {
						w.WriteHeader(404)
						return
					}
					if strings.Contains(r.URL.Path, "/blobs/") {
						w.Header().Set("Content-Type", "application/octet-stream")
					} else {
						w.Header().Set("Content-Type", MediaTypeImageManifest)
					}
					w.Write(data)
					return
				}
				writes.Add(1)
				assert.Equal(t, "PUT", r.Method)
				assert.Equal(t, prefix+"manifests/test", r.URL.Path)
				assert.Equal(t, MediaTypeImageIndex, r.Header.Get("Content-Type"))
				data, e := io.ReadAll(r.Body)
				assert.NoError(t, e)
				var idx ociIndex
				assert.NoError(t, json.Unmarshal(data, &idx))
				if assert.Len(t, idx.Manifests, 2) {
					for i, d := range []string{in.AMD64Digest, in.ARM64Digest} {
						assert.Equal(t, d, idx.Manifests[i].Digest)
						assert.Equal(t, &platformSpec{OS: "linux", Architecture: []string{"amd64", "arm64"}[i]}, idx.Manifests[i].Platform)
					}
				}
				if tc != "wrong-ack" {
					w.Header().Set("Docker-Content-Digest", contentDigest(data))
				}
				w.WriteHeader(201)
			}))
			srv.TLS = conf
			srv.StartTLS()
			defer srv.Close()
			result, e := joinVerified(t.Context(), in, func(ctx context.Context, n, a string) (net.Conn, error) {
				assert.Equal(t, "oci.zt:443", a)
				return (&net.Dialer{}).DialContext(ctx, n, srv.Listener.Addr().String())
			})
			if tc == "ok" {
				require.NoError(t, e)
				require.True(t, joinDigest.MatchString(result.Digest))
			} else {
				require.Error(t, e)
				require.Nil(t, result)
			}
			switch tc {
			case "ok", "wrong-ack":
				require.EqualValues(t, 1, writes.Load())
			default:
				require.Zero(t, writes.Load())
			}
			switch tc {
			case "redirect", "challenge":
				require.EqualValues(t, 1, calls.Load())
			case "no-mtls", "hybrid-only", "server-mismatch":
				require.Zero(t, calls.Load())
			}
		})
	}
}

func TestJoinRejectsBeforeDial(t *testing.T) {
	dir, _ := joinFixtureTLS(t)
	valid := VerifiedJoin{Image: "oci.hanzo.ai/hanzoai/git:test", AMD64Digest: contentDigest([]byte("amd64")), ARM64Digest: contentDigest([]byte("arm64")), PQTLSDir: dir, BearerToken: "synthetic"}
	for _, mutate := range []func(*VerifiedJoin){
		func(j *VerifiedJoin) { j.Image = "other.example/hanzoai/git:test" },
		func(j *VerifiedJoin) { j.Image = "oci.hanzo.ai/../git:test" },
		func(j *VerifiedJoin) { j.AMD64Digest = "oci.hanzo.ai/other/git@" + j.AMD64Digest },
		func(j *VerifiedJoin) { j.ARM64Digest = j.AMD64Digest },
		func(j *VerifiedJoin) { j.ARM64Digest = "" },
		func(j *VerifiedJoin) { j.ARM64Digest = "latest" },
		func(j *VerifiedJoin) { j.BearerToken = "" },
		func(j *VerifiedJoin) { j.PQTLSDir = t.TempDir() },
	} {
		in := valid
		mutate(&in)
		_, err := joinVerified(t.Context(), in, func(context.Context, string, string) (net.Conn, error) { panic("invalid request dialed") })
		require.Error(t, err)
	}
}
