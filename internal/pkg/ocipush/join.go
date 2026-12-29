// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package ocipush

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// VerifiedJoin is an opt-in Factory join of two immutable single-image manifests.
// The caller must authenticate both build receipts, authorize this one destination
// and provide a bearer scoped to that repository. Digests alone are not attestations.
type VerifiedJoin struct {
	Image                    string
	AMD64Digest, ARM64Digest string
	PQTLSDir                 string
	BearerToken              string
}

var (
	joinTarget = regexp.MustCompile(`^oci\.hanzo\.ai/([a-z0-9]+(?:[._-][a-z0-9]+)*/[a-z0-9]+(?:[._-][a-z0-9]+)*):([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})$`)
	joinDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	joinBearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

func pureChain(chain []*x509.Certificate) bool {
	if len(chain) == 0 {
		return false
	}
	for _, cert := range chain {
		pk, ok := cert.PublicKey.(*mldsa.PublicKey)
		if !ok || pk.Parameters() != mldsa.MLDSA65() || cert.SignatureAlgorithm != x509.MLDSA65 {
			return false
		}
	}
	return true
}

func joinTLS(dir string) (*tls.Config, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("join requires an explicit mounted identity")
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid join trust bundle")
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	intermediates := x509.NewCertPool()
	for _, raw := range pair.Certificate[1:] {
		c, e := x509.ParseCertificate(raw)
		if e != nil {
			return nil, e
		}
		intermediates.AddCert(c)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	chains, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	if err != nil || len(chains) == 0 || !pureChain(chains[0]) {
		return nil, errors.New("invalid ML-DSA-65 client chain")
	}
	return &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, ServerName: inClusterRegistryHost,
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.MLKEM1024}, SessionTicketsDisabled: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.CurveID != tls.MLKEM1024 || len(cs.VerifiedChains) == 0 || !pureChain(cs.VerifiedChains[0]) {
				return errors.New("expected ML-KEM-1024 and a verified ML-DSA-65 server chain")
			}
			return nil
		}}, nil
}

// JoinVerified performs no credential discovery, redirects, auth challenges or
// registry fallback. A PUT timeout is ambiguous and must be reconciled by digest.
func JoinVerified(ctx context.Context, in VerifiedJoin) (*Result, error) {
	return joinVerified(ctx, in, (&net.Dialer{Timeout: 10 * time.Second}).DialContext)
}

type joinDial func(context.Context, string, string) (net.Conn, error)

func joinVerified(ctx context.Context, in VerifiedJoin, dial joinDial) (*Result, error) {
	m := joinTarget.FindStringSubmatch(in.Image)
	if m == nil || len(m[1]) > 255 || !joinBearer.MatchString(in.BearerToken) || !joinDigest.MatchString(in.AMD64Digest) || !joinDigest.MatchString(in.ARM64Digest) || in.AMD64Digest == in.ARM64Digest {
		return nil, errors.New("invalid Factory join destination, authorization or membership")
	}
	cfg, err := joinTLS(in.PQTLSDir)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{DisableCompression: true, DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != inClusterRegistryHost+":443" {
			return nil, errors.New("unexpected registry destination")
		}
		raw, e := dial(ctx, network, addr)
		if e != nil {
			return nil, e
		}
		conn := tls.Client(raw, cfg)
		handshake, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if e = conn.HandshakeContext(handshake); e != nil {
			raw.Close()
			return nil, e
		}
		// The server must actually request the configured identity before any HTTP bytes.
		if len(conn.ConnectionState().LocalCertificate) == 0 {
			raw.Close()
			return nil, errors.New("registry did not request mTLS")
		}
		return conn, nil
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	const base = "https://" + inClusterRegistryHost
	prefix := base + "/v2/" + m[1] + "/"
	request := func(path, media string, payload []byte) (*http.Response, error) {
		method := http.MethodGet
		var body io.Reader
		if payload != nil {
			method = http.MethodPut
			body = bytes.NewReader(payload)
		}
		req, e := http.NewRequestWithContext(ctx, method, prefix+path, body)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Authorization", "Bearer "+in.BearerToken)
		if payload != nil {
			req.Header.Set("Content-Type", media)
		} else {
			req.Header.Set("Accept", media)
		}
		return client.Do(req)
	}
	get := func(path, digest, media string) ([]byte, error) {
		resp, e := request(path+digest, media, nil)
		if e != nil {
			return nil, e
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("join read HTTP %d", resp.StatusCode)
		}
		mt, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
		if mt != media && !(path == "blobs/" && mt == "application/octet-stream") {
			return nil, errors.New("unexpected join media type")
		}
		const limit = 8 << 20
		b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if e != nil || len(b) > limit || contentDigest(b) != digest {
			return nil, errors.New("join digest or size mismatch")
		}
		return b, nil
	}
	idx := ociIndex{SchemaVersion: 2, MediaType: MediaTypeImageIndex}
	for _, input := range []struct{ arch, digest string }{{"amd64", in.AMD64Digest}, {"arm64", in.ARM64Digest}} {
		member, e := verifiedMember(input.arch, input.digest, get)
		if e != nil {
			return nil, fmt.Errorf("%s: %w", input.arch, e)
		}
		idx.Manifests = append(idx.Manifests, member)
	}
	data, err := json.Marshal(idx)
	if err != nil {
		return nil, err
	}
	digest := contentDigest(data)
	resp, err := request("manifests/"+m[2], MediaTypeImageIndex, data)
	if err != nil {
		return nil, fmt.Errorf("join publish unconfirmed, reconcile %s: %w", digest, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Docker-Content-Digest") != digest {
		return nil, fmt.Errorf("join publish unconfirmed (HTTP %d), reconcile %s", resp.StatusCode, digest)
	}
	return &Result{Image: in.Image, RegistryBase: base, Repository: m[1], Reference: m[2], Digest: digest, Size: int64(len(data))}, nil
}

func contentDigest(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func verifiedMember(arch, digest string, get func(string, string, string) ([]byte, error)) (descriptor, error) {
	raw, err := get("manifests/", digest, MediaTypeImageManifest)
	if err != nil {
		return descriptor{}, err
	}
	var manifest struct {
		ociManifest
		ArtifactType string          `json:"artifactType"`
		Subject      json.RawMessage `json:"subject"`
	}
	if jsonv2.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 2 || manifest.MediaType != MediaTypeImageManifest || manifest.ArtifactType != "" || manifest.Subject != nil || manifest.Layers == nil {
		return descriptor{}, errors.New("not an OCI image manifest")
	}
	cd := manifest.Config
	if cd.MediaType != MediaTypeImageConfig || cd.Size <= 0 || cd.Size > 8<<20 || !joinDigest.MatchString(cd.Digest) {
		return descriptor{}, errors.New("invalid OCI config descriptor")
	}
	for _, l := range manifest.Layers {
		switch l.MediaType {
		case MediaTypeLayerGzip, "application/vnd.oci.image.layer.v1.tar", "application/vnd.oci.image.layer.v1.tar+zstd":
		default:
			return descriptor{}, errors.New("invalid layer type")
		}
		if !joinDigest.MatchString(l.Digest) || l.Size <= 0 {
			return descriptor{}, errors.New("invalid layer descriptor")
		}
	}
	config, err := get("blobs/", cd.Digest, MediaTypeImageConfig)
	if err != nil {
		return descriptor{}, err
	}
	var cfg struct {
		ociImageConfig
		Variant string `json:"variant"`
	}
	if int64(len(config)) != cd.Size || jsonv2.Unmarshal(config, &cfg) != nil {
		return descriptor{}, errors.New("invalid OCI configuration")
	}
	variantOK := cfg.Variant == "" || (arch == "arm64" && cfg.Variant == "v8") || (arch == "amd64" && cfg.Variant == "v1")
	if cfg.OS != "linux" || cfg.Architecture != arch || !variantOK {
		return descriptor{}, errors.New("unexpected platform")
	}
	if cfg.RootFS.Type != "layers" || cfg.RootFS.DiffIDs == nil || len(cfg.RootFS.DiffIDs) != len(manifest.Layers) {
		return descriptor{}, errors.New("unexpected OCI config or platform")
	}
	for _, d := range cfg.RootFS.DiffIDs {
		if !joinDigest.MatchString(d) {
			return descriptor{}, errors.New("invalid OCI diff ID")
		}
	}
	return descriptor{MediaType: MediaTypeImageManifest, Digest: digest, Size: int64(len(raw)), Platform: &platformSpec{OS: "linux", Architecture: arch}}, nil
}
