// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"bufio"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	zaphttp "zap-proto.io/http"
)

// issuer is Hanzo IAM as a runner sees it: a discovery document and a token endpoint that
// exchanges the owner's runner credential. It records the credential it was shown.
func issuer(t *testing.T, life int64, grants *atomic.Int32, seen *atomic.Value) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "token_endpoint": srv.URL + "/token"})
		case "/token":
			_ = r.ParseForm()
			if _, _, basic := r.BasicAuth(); basic ||
				r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" ||
				r.PostForm.Get("resource") != "hanzo-git" || r.PostForm.Get("scope") != "runner" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			seen.Store(r.PostForm.Get("assertion"))
			n := grants.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-" + strconv.Itoa(int(n)), "expires_in": life})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func credentialFile(t *testing.T, body string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "credential")
	require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
	return file
}

// A RUNNER IS ITS OWNER'S: it exchanges the runner credential the owner holds, sends no
// client secret of any application, and keeps the access token until it is nearly out.
func TestAccountExchangesTheOwnersCredentialAndKeepsTheTokenUntilItIsNearlyOut(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential\n"))

	a, err := AccountFromEnv()
	require.NoError(t, err)
	first, err := a.Token(t.Context())
	require.NoError(t, err)
	again, err := a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-1", first)
	assert.Equal(t, first, again)
	assert.EqualValues(t, 1, grants.Load())
	assert.Equal(t, "owner-credential", seen.Load())
}

func TestAccountAsksAgainWhenTheTokenIsWithinAMinuteOfExpiryAndReadsTheFileAgain(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 30, &grants, &seen)
	file := credentialFile(t, "credential-1")
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", file)

	a, err := AccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "credential-1", seen.Load())

	// the owner has replaced the file; the next exchange sends the new one
	require.NoError(t, os.WriteFile(file, []byte("credential-2"), 0o600))
	second, err := a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-2", second)
	assert.Equal(t, "credential-2", seen.Load())
}

func TestAccountRefusesWhatIsNotItsIssuer(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "token_endpoint": idp.URL + "/token"})
	}))
	t.Cleanup(other.Close)
	t.Setenv("HANZO_IAM_ISSUER", other.URL)
	t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential"))

	a, err := AccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.Error(t, err)
	assert.Zero(t, grants.Load(), "the credential is not sent to an endpoint the issuer did not name")
}

func TestAccountNeedsTheIssuerAndTheCredentialToBeNamed(t *testing.T) {
	t.Setenv("HANZO_IAM_ISSUER", "https://hanzo.id")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	_, err := AccountFromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HANZO_IAM_ASSERTION")

	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("HANZO_IAM_ASSERTION", "/var/run/secrets/hanzo/iam/credential")
	_, err = AccountFromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HANZO_IAM_ISSUER")
}

// THE CONTAINER THAT RUNS THE JOB HOLDS NO CREDENTIAL. It reaches Hanzo Factory through the pod's
// broker, which holds the owner's credential; a runner told of a broker and handed a credential
// as well is a pod built wrong, and is refused rather than quietly holding both.
func TestARunnerThroughABrokerHoldsNoCredential(t *testing.T) {
	t.Setenv("HANZO_RUNNER_BROKER", "http://127.0.0.1:8099/")
	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	tokens, err := TokensFromEnv()
	require.NoError(t, err)
	tok, err := tokens.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "brokered", tok)
	assert.Equal(t, "http://127.0.0.1:8099", BrokerFromEnv())

	for _, name := range []string{"HANZO_IAM_ASSERTION", "HANZO_IAM_ISSUER"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "x")
			_, err := TokensFromEnv()
			require.Error(t, err)
			assert.Contains(t, err.Error(), name)
		})
	}

	// no broker: the runner holds its owner's credential itself, and with none it is no runner
	t.Setenv("HANZO_RUNNER_BROKER", "")
	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	_, err = TokensFromEnv()
	require.Error(t, err)
	assert.Empty(t, BrokerFromEnv())
}

// A HOST'S BROKER READS A CREDENTIAL THAT IS ITS USER'S ALONE. The steps of a job run as the runner's user, so a
// credential file that user can read is one a step can send anywhere: the broker does not start with one, and a file made
// readable after it started is not sent.
func TestAHostAccountRefusesACredentialOthersCanRead(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 30, &grants, &seen)
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)

	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o602} {
		file := credentialFile(t, "owner-credential")
		require.NoError(t, os.Chmod(file, mode))
		t.Setenv("HANZO_IAM_ASSERTION", file)
		_, err := HostAccountFromEnv()
		require.Error(t, err, "%o", mode)
		assert.Contains(t, err.Error(), "another user", "%o", mode)
	}
	assert.Zero(t, grants.Load())

	for _, mode := range []os.FileMode{0o600, 0o400} {
		file := credentialFile(t, "owner-credential")
		require.NoError(t, os.Chmod(file, mode))
		t.Setenv("HANZO_IAM_ASSERTION", file)
		_, err := HostAccountFromEnv()
		require.NoError(t, err, "%o", mode)
	}

	// the owner's file is its own, so the exchange goes through; made readable afterwards, the next one is refused
	file := credentialFile(t, "credential-1")
	t.Setenv("HANZO_IAM_ASSERTION", file)
	a, err := HostAccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "credential-1", seen.Load())

	require.NoError(t, os.Chmod(file, 0o644))
	a.mu.Lock()
	a.expires = time.Time{} // the access token has lapsed: the next call exchanges the file again
	a.mu.Unlock()
	_, err = a.Token(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another user")
	assert.EqualValues(t, 1, grants.Load(), "a credential others can read is not sent")
}

// A LINK IS NOT THE CREDENTIAL: a step cannot point the broker at a file of its own, or at one it does not own, and a
// file of a user's own that a link leads to is not read through it.
func TestAHostAccountFollowsNoLinkAndReadsNoDirectory(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)

	real := credentialFile(t, "owner-credential")
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(real, link))
	t.Setenv("HANZO_IAM_ASSERTION", link)
	_, err := HostAccountFromEnv()
	require.Error(t, err, "a link to a private file")

	t.Setenv("HANZO_IAM_ASSERTION", t.TempDir())
	_, err = HostAccountFromEnv()
	require.Error(t, err, "a directory")

	t.Setenv("HANZO_IAM_ASSERTION", filepath.Join(t.TempDir(), "gone"))
	_, err = HostAccountFromEnv()
	require.Error(t, err, "no file")

	// swapped for a link after the broker started
	file := credentialFile(t, "credential-1")
	t.Setenv("HANZO_IAM_ASSERTION", file)
	a, err := HostAccountFromEnv()
	require.NoError(t, err)
	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Symlink(real, file))
	_, err = a.Token(t.Context())
	require.Error(t, err)
	assert.Zero(t, grants.Load())
}

// A POD'S BROKER keeps the credential in a mounted secret, whose mode and owner the pod's spec sets: the file
// need not be one user's alone there.
func TestAPodAccountReadsAMountedCredential(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	file := credentialFile(t, "owner-credential")
	require.NoError(t, os.Chmod(file, 0o644))
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", file)

	a, err := AccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "owner-credential", seen.Load())
}

func TestEndpointFallsBackToV1IAMDiscovery(t *testing.T) {
	t.Run("matching issuer succeeds", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				http.NotFound(w, r)
			case "/v1/iam/.well-known/openid-configuration":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":         srv.URL,
					"token_endpoint": srv.URL + "/v1/iam/oauth/token",
				})
			case "/v1/iam/oauth/token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "tok-fallback",
					"expires_in":   3600,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		file := credentialFile(t, "owner-credential")
		t.Setenv("HANZO_IAM_ISSUER", srv.URL)
		t.Setenv("HANZO_IAM_ASSERTION", file)

		a, err := AccountFromEnv()
		require.NoError(t, err)
		tok, err := a.Token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "tok-fallback", tok)
	})

	t.Run("mismatched issuer fails closed", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				http.NotFound(w, r)
			case "/v1/iam/.well-known/openid-configuration":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":         "https://evil.example",
					"token_endpoint": srv.URL + "/v1/iam/oauth/token",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		file := credentialFile(t, "owner-credential")
		t.Setenv("HANZO_IAM_ISSUER", srv.URL)
		t.Setenv("HANZO_IAM_ASSERTION", file)

		a, err := AccountFromEnv()
		require.NoError(t, err)
		_, err = a.Token(t.Context())
		require.ErrorContains(t, err, "is not the issuer it says it is")
	})
}

func TestAccountInlineJWTDirectNativeIAMAndEnvScrub(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)

	jwtVal := "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJydW5uZXItMSJ9.c2lnbmF0dXJl"
	t.Setenv("HANZO_RUNNER_BROKER", "")
	t.Setenv("RUNNER_REGISTRATION_TOKEN", "")
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", jwtVal)

	tokens, err := TokensFromEnv()
	require.NoError(t, err)
	assert.Empty(t, os.Getenv("HANZO_IAM_ASSERTION"), "inline assertion must be scrubbed from process env immediately")

	tok, err := tokens.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-1", tok)
	assert.EqualValues(t, 1, grants.Load())
	assert.Equal(t, jwtVal, seen.Load().(string))
}

func TestAccountRetryOnTimeoutAndServerFault(t *testing.T) {
	t.Run("recovers after transient discovery timeouts", func(t *testing.T) {
		var discoverAttempts atomic.Int32
		var tokenAttempts atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				http.NotFound(w, r)
			case "/v1/iam/.well-known/openid-configuration":
				if discoverAttempts.Add(1) <= 2 {
					select {
					case <-r.Context().Done():
					case <-time.After(300 * time.Millisecond):
					}
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":         srv.URL,
					"token_endpoint": srv.URL + "/v1/iam/oauth/token",
				})
			case "/v1/iam/oauth/token":
				_ = r.ParseForm()
				if r.PostForm.Get("assertion") != "owner-credential" {
					http.Error(w, "missing assertion", http.StatusBadRequest)
					return
				}
				if tokenAttempts.Add(1) == 1 {
					http.Error(w, "transient spike", http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "recovered-token",
					"expires_in":   600,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("HANZO_IAM_ZAP_ADDR", "")
		t.Setenv("HANZO_IAM_ISSUER", srv.URL)
		t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential"))

		a, err := AccountFromEnv()
		require.NoError(t, err)
		assert.Equal(t, iamAttemptTimeout, a.http.Timeout)
		a.http.Timeout = 60 * time.Millisecond
		a.retryDelay = 10 * time.Millisecond

		tok, err := a.Token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "recovered-token", tok)
		assert.EqualValues(t, 3, discoverAttempts.Load(), "discovery should succeed on 3rd attempt after 2 timeouts")
		assert.EqualValues(t, 2, tokenAttempts.Load(), "token exchange should replay POST body and recover after 503")
	})

	t.Run("definitive 4xx refusal is not retried", func(t *testing.T) {
		var calls atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":         srv.URL,
					"token_endpoint": srv.URL + "/token",
				})
			case "/token":
				calls.Add(1)
				http.Error(w, "denied", http.StatusUnauthorized)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("HANZO_IAM_ZAP_ADDR", "")
		t.Setenv("HANZO_IAM_ISSUER", srv.URL)
		t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential"))

		a, err := AccountFromEnv()
		require.NoError(t, err)
		a.retryDelay = 10 * time.Millisecond

		_, err = a.Token(t.Context())
		require.Error(t, err)
		assert.EqualValues(t, 1, calls.Load())
	})
}

func TestAccountRejectsLegacyClusterDNSAndPlaintextZAP(t *testing.T) {
	cred := credentialFile(t, "owner-credential")

	for _, tc := range []struct {
		raw      string
		wantHost string
		wantDial string
	}{
		{raw: "zap://cloud.zt", wantHost: "cloud.zt", wantDial: "cloud.zt:9999"},
		{raw: "zap://cloud.zt:9653", wantHost: "cloud.zt", wantDial: "cloud.zt:9653"},
		{raw: "zap://[::1]", wantHost: "::1", wantDial: "[::1]:9999"},
		{raw: "zap://api.svc-test.zt", wantHost: "api.svc-test.zt", wantDial: "api.svc-test.zt:9999"},
	} {
		host, dialAddr, err := parseIAMZAPAddr(tc.raw)
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.wantHost, host, tc.raw)
		assert.Equal(t, tc.wantDial, dialAddr, tc.raw)
	}

	// Both the namespace-qualified name and the full DNS name are forbidden.
	service := func(name string) string { return strings.Join([]string{name, "hanzo", "svc"}, ".") }
	full := func(name string) string { return service(name) + ".cluster.local" }
	for _, badZAP := range []string{
		"zap+plain://cloud.zt",
		"zap+plain://127.0.0.1:9999",
		"zap+zt://cloud.zt",
		"zap://" + full("iam"),
		"zap://" + net.JoinHostPort(full("cloud"), defaultIAMZAPPort),
		"zap://" + net.JoinHostPort(service("cloud"), defaultIAMZAPPort),
		"zap://" + strings.ToUpper(service("iam")) + ".custom.",
		"http://cloud.zt:9999",
		"https://cloud.zt:9999",
	} {
		t.Run("zap_addr/"+badZAP, func(t *testing.T) {
			t.Setenv("HANZO_IAM_ISSUER", "https://hanzo.ai")
			t.Setenv("HANZO_IAM_ASSERTION", cred)
			t.Setenv("HANZO_IAM_ZAP_ADDR", badZAP)
			_, err := AccountFromEnv()
			require.Error(t, err, "must reject %q", badZAP)
		})
	}

	for _, badIssuer := range []string{
		"https://" + full("iam"),
		"https://" + service("cloud"),
		"https://" + strings.ToUpper(service("cloud")) + ".",
		"zap+plain://cloud.zt",
		"zap+zt://cloud.zt",
		"http://hanzo.ai",
	} {
		t.Run("issuer/"+badIssuer, func(t *testing.T) {
			t.Setenv("HANZO_IAM_ZAP_ADDR", "")
			t.Setenv("HANZO_IAM_ISSUER", badIssuer)
			t.Setenv("HANZO_IAM_ASSERTION", cred)
			_, err := AccountFromEnv()
			require.Error(t, err, "must reject %q", badIssuer)
		})
	}

	t.Run("explicit zap addr fails closed without pq tls bundle", func(t *testing.T) {
		prev := pqTLSPath
		pqTLSPath = filepath.Join(t.TempDir(), "missing-pq-tls")
		t.Cleanup(func() { pqTLSPath = prev })

		t.Setenv("HANZO_IAM_ISSUER", "https://hanzo.ai")
		t.Setenv("HANZO_IAM_ASSERTION", cred)
		t.Setenv("HANZO_IAM_ZAP_ADDR", "zap://cloud.zt")
		_, err := AccountFromEnv()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pure-pq tls bundle")
	})
}

func stageIAMMLDSA65Bundle(t *testing.T, ipSAN string) string {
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
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))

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
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return dir
}

func startMockPQZAPIAMServer(t *testing.T, pqDir, expectedIssuer, expectedToken string) (string, *atomic.Uint32, *atomic.Int32) {
	t.Helper()
	srvCert, err := tls.LoadX509KeyPair(filepath.Join(pqDir, "tls.crt"), filepath.Join(pqDir, "tls.key"))
	require.NoError(t, err)
	caPEM, err := os.ReadFile(filepath.Join(pqDir, "ca.crt"))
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
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tlsLn := tls.NewListener(rawLn, srvTLS)
	t.Cleanup(func() { _ = tlsLn.Close() })

	var curve atomic.Uint32
	var handled atomic.Int32
	go func() {
		for {
			c, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tc, ok := conn.(*tls.Conn)
				if !ok {
					return
				}
				if err := tc.Handshake(); err != nil {
					return
				}
				curve.Store(uint32(tc.ConnectionState().CurveID))

				br := bufio.NewReader(tc)
				frame, err := readZAPFrame(br)
				if err != nil {
					return
				}
				var req fasthttp.Request
				if err := zaphttp.UnmarshalRequest(frame, &req); err != nil {
					return
				}
				handled.Add(1)

				var resp fasthttp.Response
				path := string(req.URI().Path())
				host := string(req.Header.Host())
				switch {
				case path == "/v1/iam/.well-known/openid-configuration" && strings.EqualFold(host, "hanzo.ai"):
					resp.SetStatusCode(fasthttp.StatusOK)
					resp.Header.SetContentType("application/json")
					resp.SetBodyString(`{"issuer":"` + expectedIssuer + `","token_endpoint":"` + expectedIssuer + `/v1/iam/oauth/token"}`)
				case path == "/v1/iam/oauth/token" && string(req.Header.Method()) == fasthttp.MethodPost && strings.EqualFold(host, "hanzo.ai"):
					resp.SetStatusCode(fasthttp.StatusOK)
					resp.Header.SetContentType("application/json")
					resp.SetBodyString(`{"access_token":"` + expectedToken + `","expires_in":600}`)
				default:
					resp.SetStatusCode(fasthttp.StatusNotFound)
				}
				rawResp, err := zaphttp.MarshalResponse(&resp)
				if err != nil {
					return
				}
				var hdr [4]byte
				binary.BigEndian.PutUint32(hdr[:], uint32(len(rawResp)))
				_, _ = tc.Write(hdr[:])
				_, _ = tc.Write(rawResp)
			}(c)
		}
	}()
	return rawLn.Addr().String(), &curve, &handled
}

func TestAccountPurePQZAPDiscoveryAndTokenExchange(t *testing.T) {
	pqDir := stageIAMMLDSA65Bundle(t, "127.0.0.1")
	prevPQ := pqTLSPath
	pqTLSPath = pqDir
	t.Cleanup(func() { pqTLSPath = prevPQ })

	addr, curve, handled := startMockPQZAPIAMServer(t, pqDir, "https://hanzo.ai", "pq-zap-token")

	t.Run("explicit HANZO_IAM_ZAP_ADDR", func(t *testing.T) {
		t.Setenv("HANZO_IAM_ISSUER", "https://hanzo.ai")
		t.Setenv("HANZO_IAM_ZAP_ADDR", "zap://"+addr)
		t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential"))

		a, err := AccountFromEnv()
		require.NoError(t, err)
		tok, err := a.Token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "pq-zap-token", tok)
		assert.Equal(t, uint32(tls.MLKEM1024), curve.Load())
		assert.GreaterOrEqual(t, handled.Load(), int32(3))
	})

	t.Run("auto Pure-PQ ZAP when pq tls bundle exists", func(t *testing.T) {
		prevDefault := defaultIAMZAPAddr
		defaultIAMZAPAddr = "zap://" + addr
		t.Cleanup(func() { defaultIAMZAPAddr = prevDefault })

		t.Setenv("HANZO_IAM_ISSUER", "https://hanzo.ai")
		t.Setenv("HANZO_IAM_ZAP_ADDR", "")
		t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential"))

		a, err := AccountFromEnv()
		require.NoError(t, err)
		tok, err := a.Token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "pq-zap-token", tok)
		assert.Equal(t, uint32(tls.MLKEM1024), curve.Load())
	})
}
