// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package ocipush

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	MediaTypeLayerGzip     = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaTypeImageConfig   = "application/vnd.oci.image.config.v1+json"
	MediaTypeImageManifest = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeImageIndex    = "application/vnd.oci.image.index.v1+json"

	DefaultPQTLSDir        = "/etc/hanzo/pq-zap-tls"
	DefaultPQCAPath        = "/etc/hanzo/pq-zap-tls/ca.crt"
	defaultPQTLSServerName = "hanzo-pq-zap.internal"
	canonicalRegistryHost  = "oci.hanzo.ai"
	inClusterRegistryHost  = "oci.zt"
)

// FileMapping maps a local source path to an absolute destination path inside the OCI layer.
type FileMapping struct {
	Src string
	Dst string
}

// Options configures a native pure-Go OCI Distribution v2 image or index push.
type Options struct {
	Image           string
	ExtraTags       []string
	Files           []FileMapping
	Dirs            []FileMapping
	Entrypoint      []string
	Cmd             []string
	Env             []string
	Workdir         string
	User            string
	Arch            string
	OS              string
	Labels          map[string]string
	Username        string
	Password        string
	BearerToken     string
	DockerConfigDir string
	CAPath          string
	PQTLSPath       string
	Scheme          string // empty defaults to "https" (or "http" only for loopback tests)
	HTTPClient      *http.Client
	LookupHost      func(ctx context.Context, host string) ([]string, error)

	// Multi-arch index assembly mode.
	Index     bool
	IndexFrom []string
}

// Result reports the pushed canonical manifest or index digest.
type Result struct {
	Image        string
	RegistryBase string
	Repository   string
	Reference    string
	Digest       string
	ConfigDigest string
	Size         int64
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *platformSpec     `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type platformSpec struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
}

type ociImageConfig struct {
	Created      string            `json:"created"`
	Architecture string            `json:"architecture"`
	OS           string            `json:"os"`
	Config       ociRuntimeConfig  `json:"config"`
	RootFS       ociRootFS         `json:"rootfs"`
	History      []ociHistoryEntry `json:"history,omitempty"`
}

type ociRuntimeConfig struct {
	User       string            `json:"User,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Entrypoint []string          `json:"Entrypoint,omitempty"`
	Cmd        []string          `json:"Cmd,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

type ociRootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type ociHistoryEntry struct {
	Created   string `json:"created"`
	CreatedBy string `json:"created_by,omitempty"`
}

type ociManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Config        descriptor        `json:"config"`
	Layers        []descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

type ociIndex struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Manifests     []descriptor      `json:"manifests"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// ParseFileMapping parses "<src>:<dst>" into a validated FileMapping.
func ParseFileMapping(spec string) (FileMapping, error) {
	idx := strings.LastIndex(spec, ":")
	if idx <= 0 || idx == len(spec)-1 {
		return FileMapping{}, fmt.Errorf("file mapping %q must use <src>:<dst>", spec)
	}
	src := strings.TrimSpace(spec[:idx])
	dst := cleanTarPath(spec[idx+1:])
	if src == "" || dst == "" {
		return FileMapping{}, fmt.Errorf("file mapping %q must specify non-empty source and destination", spec)
	}
	return FileMapping{Src: src, Dst: dst}, nil
}

// ParseImageRef splits "<host>/<repo>[:<tag>|@sha256:<hex>]" into registry host, repository, and reference.
func ParseImageRef(ref string) (host, repo, tag string, err error) {
	s := strings.TrimSpace(ref)
	s = strings.TrimPrefix(s, "https://")
	if strings.HasPrefix(s, "http://") {
		return "", "", "", fmt.Errorf("image reference %q must not use plaintext http://", ref)
	}
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash == len(s)-1 {
		return "", "", "", fmt.Errorf("image reference %q must include registry host and repository", ref)
	}
	host = s[:slash]
	rest := s[slash+1:]
	if !strings.Contains(host, ".") && !strings.Contains(host, ":") && host != "localhost" {
		return "", "", "", fmt.Errorf("image reference %q is missing explicit registry host", ref)
	}
	if at := strings.IndexByte(rest, '@'); at > 0 {
		repo = rest[:at]
		tag = rest[at+1:]
	} else if colon := strings.LastIndexByte(rest, ':'); colon > 0 {
		repo = rest[:colon]
		tag = rest[colon+1:]
	} else {
		repo = rest
		tag = "latest"
	}
	if repo == "" || tag == "" {
		return "", "", "", fmt.Errorf("image reference %q has empty repository or tag", ref)
	}
	return host, repo, tag, nil
}

// IsLoopbackHost reports whether host (without port) is loopback.
func IsLoopbackHost(host string) bool {
	h := host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		h = parsed
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NewPQTLSConfig builds a TLS 1.3 client configuration preferring MLKEM1024 and trusting /etc/hanzo/pq-zap-tls/ca.crt when present.
func NewPQTLSConfig(targetHost, caPath, pqDir string) (*tls.Config, error) {
	if caPath == "" {
		caPath = DefaultPQCAPath
	}
	if pqDir == "" {
		pqDir = DefaultPQTLSDir
	}
	hostname := targetHost
	if h, _, err := net.SplitHostPort(targetHost); err == nil {
		hostname = h
	}

	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caPEM, rerr := os.ReadFile(caPath); rerr == nil && len(caPEM) > 0 {
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("parse CA bundle %s: no certificates found", caPath)
		}
	}

	cfg := &tls.Config{
		RootCAs:          pool,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
	}

	if isInternalZTHost(hostname) && pqBundleComplete(pqDir) {
		cert, lerr := tls.LoadX509KeyPair(filepath.Join(pqDir, "tls.crt"), filepath.Join(pqDir, "tls.key"))
		if lerr != nil {
			return nil, fmt.Errorf("load pure-pq client keypair: %w", lerr)
		}
		cfg.Certificates = []tls.Certificate{cert}
		if len(cert.Certificate) > 0 {
			if leaf, perr := x509.ParseCertificate(cert.Certificate[0]); perr == nil {
				if leaf.VerifyHostname(hostname) != nil && slices.Contains(leaf.DNSNames, defaultPQTLSServerName) {
					cfg.ServerName = defaultPQTLSServerName
				}
			}
		}
	}
	return cfg, nil
}

func isInternalZTHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return strings.HasSuffix(h, ".zt") || strings.HasSuffix(h, ".internal")
}

func pqBundleComplete(dir string) bool {
	for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// ResolveRegistryBase resolves the target registry endpoint, rewriting oci.hanzo.ai to https://oci.zt when oci.zt resolves in-cluster.
func ResolveRegistryBase(ctx context.Context, host, explicitScheme string, lookup func(context.Context, string) ([]string, error)) (string, string, error) {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	dialHost := host
	if strings.EqualFold(host, canonicalRegistryHost) {
		if addrs, err := lookup(ctx, inClusterRegistryHost); err == nil && len(addrs) > 0 {
			dialHost = inClusterRegistryHost
		}
	}
	scheme := strings.ToLower(strings.TrimSpace(explicitScheme))
	if scheme == "" {
		scheme = "https"
	}
	if scheme != "https" && scheme != "http" {
		return "", "", fmt.Errorf("unsupported registry scheme %q", scheme)
	}
	if scheme == "http" && !IsLoopbackHost(dialHost) {
		return "", "", fmt.Errorf("registry %q refuses plaintext http:// for non-loopback host", dialHost)
	}
	return scheme + "://" + dialHost, dialHost, nil
}

// Push packs files/directories into an OCI v2 image (or assembles an OCI multi-arch index when opts.Index is true) and pushes it to the registry.
func Push(ctx context.Context, opts Options) (*Result, error) {
	if opts.Index {
		return PushIndex(ctx, opts)
	}
	host, repo, ref, err := ParseImageRef(opts.Image)
	if err != nil {
		return nil, err
	}
	if len(opts.Files) == 0 && len(opts.Dirs) == 0 {
		return nil, errors.New("oci-push requires at least one --file or --dir mapping")
	}

	baseURL, dialHost, err := ResolveRegistryBase(ctx, host, opts.Scheme, opts.LookupHost)
	if err != nil {
		return nil, err
	}
	httpClient, err := clientFor(opts, dialHost)
	if err != nil {
		return nil, err
	}
	creds := resolveCredentials(opts, host, dialHost)
	rc := &registryClient{
		baseURL: baseURL,
		client:  httpClient,
		creds:   creds,
		tokens:  map[string]string{},
	}

	layerFile, layerDesc, diffID, err := buildDeterministicLayer(opts.Files, opts.Dirs)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = layerFile.Close()
		_ = os.Remove(layerFile.Name())
	}()

	osName, archName := normalizePlatform(opts.OS, opts.Arch)
	var labels map[string]string
	if len(opts.Labels) > 0 {
		labels = make(map[string]string, len(opts.Labels))
		for k, v := range opts.Labels {
			labels[k] = v
		}
	}
	envList := append([]string(nil), opts.Env...)
	sort.Strings(envList)

	imgCfg := ociImageConfig{
		Created:      "1970-01-01T00:00:00Z",
		Architecture: archName,
		OS:           osName,
		Config: ociRuntimeConfig{
			User:       opts.User,
			Env:        envList,
			Entrypoint: opts.Entrypoint,
			Cmd:        opts.Cmd,
			WorkingDir: opts.Workdir,
			Labels:     labels,
		},
		RootFS: ociRootFS{
			Type:    "layers",
			DiffIDs: []string{diffID},
		},
		History: []ociHistoryEntry{{
			Created:   "1970-01-01T00:00:00Z",
			CreatedBy: "hanzo-oci-push",
		}},
	}
	cfgBytes, err := json.Marshal(imgCfg)
	if err != nil {
		return nil, fmt.Errorf("marshal oci config: %w", err)
	}
	cfgSum := sha256.Sum256(cfgBytes)
	cfgDesc := descriptor{
		MediaType: MediaTypeImageConfig,
		Digest:    "sha256:" + hex.EncodeToString(cfgSum[:]),
		Size:      int64(len(cfgBytes)),
	}

	if err := rc.ensureBlobFile(ctx, repo, layerDesc.Digest, layerDesc.Size, layerFile); err != nil {
		return nil, fmt.Errorf("upload layer blob: %w", err)
	}
	if err := rc.ensureBlobBytes(ctx, repo, cfgDesc.Digest, cfgBytes); err != nil {
		return nil, fmt.Errorf("upload config blob: %w", err)
	}

	manifest := ociManifest{
		SchemaVersion: 2,
		MediaType:     MediaTypeImageManifest,
		Config:        cfgDesc,
		Layers:        []descriptor{layerDesc},
		Annotations:   labels,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("marshal oci manifest: %w", err)
	}
	mSum := sha256.Sum256(manifestBytes)
	manifestDigest := "sha256:" + hex.EncodeToString(mSum[:])

	refs, err := collectTargetRefs(host, repo, ref, opts.ExtraTags)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		if err := rc.putManifest(ctx, repo, r, MediaTypeImageManifest, manifestBytes); err != nil {
			return nil, err
		}
	}

	return &Result{
		Image:        opts.Image,
		RegistryBase: baseURL,
		Repository:   repo,
		Reference:    ref,
		Digest:       manifestDigest,
		ConfigDigest: cfgDesc.Digest,
		Size:         int64(len(manifestBytes)),
	}, nil
}

// PushIndex fetches per-arch manifests in opts.IndexFrom from the same repository and publishes an OCI multi-arch Image Index.
func PushIndex(ctx context.Context, opts Options) (*Result, error) {
	host, repo, ref, err := ParseImageRef(opts.Image)
	if err != nil {
		return nil, err
	}
	if len(opts.IndexFrom) == 0 {
		return nil, errors.New("oci-push --index requires at least one --index-from manifest reference")
	}

	baseURL, dialHost, err := ResolveRegistryBase(ctx, host, opts.Scheme, opts.LookupHost)
	if err != nil {
		return nil, err
	}
	httpClient, err := clientFor(opts, dialHost)
	if err != nil {
		return nil, err
	}
	rc := &registryClient{
		baseURL: baseURL,
		client:  httpClient,
		creds:   resolveCredentials(opts, host, dialHost),
		tokens:  map[string]string{},
	}

	manifests := make([]descriptor, 0, len(opts.IndexFrom))
	for _, src := range opts.IndexFrom {
		srcRepo := repo
		srcRef := strings.TrimSpace(src)
		if strings.Contains(srcRef, "/") {
			_, parsedRepo, parsedRef, perr := ParseImageRef(srcRef)
			if perr != nil {
				return nil, perr
			}
			srcRepo = parsedRepo
			srcRef = parsedRef
		}
		raw, mediaType, err := rc.getManifest(ctx, srcRepo, srcRef)
		if err != nil {
			return nil, fmt.Errorf("fetch member manifest %s: %w", src, err)
		}
		sum := sha256.Sum256(raw)
		desc := descriptor{
			MediaType: mediaType,
			Digest:    "sha256:" + hex.EncodeToString(sum[:]),
			Size:      int64(len(raw)),
		}
		var m ociManifest
		if json.Unmarshal(raw, &m) == nil && m.Config.Digest != "" {
			if cfgRaw, cerr := rc.getBlobBytes(ctx, srcRepo, m.Config.Digest); cerr == nil {
				var cfg ociImageConfig
				if json.Unmarshal(cfgRaw, &cfg) == nil && cfg.Architecture != "" {
					osName := cfg.OS
					if osName == "" {
						osName = "linux"
					}
					desc.Platform = &platformSpec{Architecture: cfg.Architecture, OS: osName}
				}
			}
		}
		manifests = append(manifests, desc)
	}

	idx := ociIndex{
		SchemaVersion: 2,
		MediaType:     MediaTypeImageIndex,
		Manifests:     manifests,
		Annotations:   opts.Labels,
	}
	idxBytes, err := json.Marshal(idx)
	if err != nil {
		return nil, fmt.Errorf("marshal oci index: %w", err)
	}
	sum := sha256.Sum256(idxBytes)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	refs, err := collectTargetRefs(host, repo, ref, opts.ExtraTags)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		if err := rc.putManifest(ctx, repo, r, MediaTypeImageIndex, idxBytes); err != nil {
			return nil, err
		}
	}
	return &Result{
		Image:        opts.Image,
		RegistryBase: baseURL,
		Repository:   repo,
		Reference:    ref,
		Digest:       digest,
		Size:         int64(len(idxBytes)),
	}, nil
}

func collectTargetRefs(host, repo, primary string, extras []string) ([]string, error) {
	seen := map[string]bool{primary: true}
	refs := []string{primary}
	for _, extra := range extras {
		e := strings.TrimSpace(extra)
		if e == "" {
			continue
		}
		if strings.Contains(e, "/") {
			eh, er, et, err := ParseImageRef(e)
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(eh, host) || er != repo {
				return nil, fmt.Errorf("extra tag %q targets %s/%s instead of %s/%s", e, eh, er, host, repo)
			}
			e = et
		}
		if !seen[e] {
			seen[e] = true
			refs = append(refs, e)
		}
	}
	return refs, nil
}

func normalizePlatform(osVal, archVal string) (string, string) {
	osName := strings.TrimSpace(osVal)
	archName := strings.TrimSpace(archVal)
	if strings.Contains(archName, "/") {
		parts := strings.SplitN(archName, "/", 2)
		if osName == "" {
			osName = parts[0]
		}
		archName = parts[1]
	}
	if osName == "" {
		osName = "linux"
	}
	if archName == "" {
		archName = runtime.GOARCH
	}
	return osName, archName
}

func clientFor(opts Options, dialHost string) (*http.Client, error) {
	if opts.HTTPClient != nil {
		return opts.HTTPClient, nil
	}
	tlsCfg, err := NewPQTLSConfig(dialHost, opts.CAPath, opts.PQTLSPath)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   5 * time.Minute,
	}, nil
}

type tarItem struct {
	dst      string
	src      string
	isDir    bool
	linkDest string
	mode     int64
}

func cleanTarPath(p string) string {
	cleaned := path.Clean("/" + strings.TrimSpace(filepath.ToSlash(p)))
	return strings.TrimPrefix(cleaned, "/")
}

func buildDeterministicLayer(files, dirs []FileMapping) (*os.File, descriptor, string, error) {
	itemsByDst := map[string]tarItem{}
	addParents := func(dst string) {
		dir := path.Dir(dst)
		for dir != "." && dir != "" && dir != "/" {
			if _, exists := itemsByDst[dir]; !exists {
				itemsByDst[dir] = tarItem{dst: dir, isDir: true, mode: 0o755}
			}
			dir = path.Dir(dir)
		}
	}

	for _, fm := range files {
		info, err := os.Lstat(fm.Src)
		if err != nil {
			return nil, descriptor{}, "", fmt.Errorf("stat %s: %w", fm.Src, err)
		}
		if info.IsDir() {
			return nil, descriptor{}, "", fmt.Errorf("--file source %s is a directory (use --dir)", fm.Src)
		}
		dst := cleanTarPath(fm.Dst)
		if dst == "" {
			return nil, descriptor{}, "", fmt.Errorf("invalid destination path %q", fm.Dst)
		}
		addParents(dst)
		it, err := itemFromInfo(fm.Src, dst, info)
		if err != nil {
			return nil, descriptor{}, "", err
		}
		itemsByDst[dst] = it
	}

	for _, dm := range dirs {
		rootInfo, err := os.Stat(dm.Src)
		if err != nil {
			return nil, descriptor{}, "", fmt.Errorf("stat dir %s: %w", dm.Src, err)
		}
		if !rootInfo.IsDir() {
			return nil, descriptor{}, "", fmt.Errorf("--dir source %s is not a directory", dm.Src)
		}
		baseDst := cleanTarPath(dm.Dst)
		if baseDst != "" {
			addParents(baseDst)
			itemsByDst[baseDst] = tarItem{dst: baseDst, isDir: true, mode: 0o755}
		}
		err = filepath.WalkDir(dm.Src, func(curr string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(dm.Src, curr)
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			dst := cleanTarPath(path.Join(baseDst, filepath.ToSlash(rel)))
			if dst == "" {
				return nil
			}
			addParents(dst)
			info, err := d.Info()
			if err != nil {
				return err
			}
			it, err := itemFromInfo(curr, dst, info)
			if err != nil {
				return err
			}
			itemsByDst[dst] = it
			return nil
		})
		if err != nil {
			return nil, descriptor{}, "", err
		}
	}

	keys := make([]string, 0, len(itemsByDst))
	for k := range itemsByDst {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tmpFile, err := os.CreateTemp("", "hanzo-oci-layer-*.tar.gz")
	if err != nil {
		return nil, descriptor{}, "", fmt.Errorf("create temp layer: %w", err)
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = tmpFile.Close()
			_ = os.Remove(tmpFile.Name())
		}
	}()

	gzHash := sha256.New()
	var gzSize countWriter
	gzOut := io.MultiWriter(tmpFile, gzHash, &gzSize)
	gzw, err := gzip.NewWriterLevel(gzOut, gzip.BestSpeed)
	if err != nil {
		return nil, descriptor{}, "", err
	}
	gzw.Header.ModTime = time.Unix(0, 0).UTC()
	gzw.Header.OS = 3 // Unix

	uncompressedHash := sha256.New()
	tw := tar.NewWriter(io.MultiWriter(gzw, uncompressedHash))
	epoch := time.Unix(0, 0).UTC()
	copyBuf := make([]byte, 32*1024)

	for _, k := range keys {
		it := itemsByDst[k]
		hdr := &tar.Header{
			Format:  tar.FormatPAX,
			Name:    it.dst,
			Mode:    it.mode,
			Uid:     0,
			Gid:     0,
			ModTime: epoch,
		}
		switch {
		case it.isDir:
			hdr.Typeflag = tar.TypeDir
			if !strings.HasSuffix(hdr.Name, "/") {
				hdr.Name += "/"
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, descriptor{}, "", err
			}
		case it.linkDest != "":
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = it.linkDest
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, descriptor{}, "", err
			}
		default:
			f, err := os.Open(it.src)
			if err != nil {
				return nil, descriptor{}, "", err
			}
			st, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return nil, descriptor{}, "", err
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Size = st.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				_ = f.Close()
				return nil, descriptor{}, "", err
			}
			if _, err := io.CopyBuffer(tw, io.LimitReader(f, st.Size()), copyBuf); err != nil {
				_ = f.Close()
				return nil, descriptor{}, "", err
			}
			_ = f.Close()
		}
	}

	if err := tw.Close(); err != nil {
		return nil, descriptor{}, "", err
	}
	if err := gzw.Close(); err != nil {
		return nil, descriptor{}, "", err
	}

	cleanupOnErr = false
	desc := descriptor{
		MediaType: MediaTypeLayerGzip,
		Digest:    "sha256:" + hex.EncodeToString(gzHash.Sum(nil)),
		Size:      int64(gzSize),
	}
	diffID := "sha256:" + hex.EncodeToString(uncompressedHash.Sum(nil))
	return tmpFile, desc, diffID, nil
}

func itemFromInfo(src, dst string, info fs.FileInfo) (tarItem, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return tarItem{}, err
		}
		return tarItem{dst: dst, src: src, linkDest: filepath.ToSlash(target), mode: 0o777}, nil
	}
	if info.IsDir() {
		return tarItem{dst: dst, isDir: true, mode: 0o755}, nil
	}
	mode := int64(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	return tarItem{dst: dst, src: src, mode: mode}, nil
}

type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

type credentials struct {
	username string
	password string
	bearer   string
}

func resolveCredentials(opts Options, host, dialHost string) credentials {
	if opts.BearerToken != "" {
		return credentials{bearer: strings.TrimSpace(opts.BearerToken)}
	}
	if opts.Username != "" || opts.Password != "" {
		return credentials{username: opts.Username, password: opts.Password}
	}
	for _, envKey := range []string{"OCI_TOKEN", "REGISTRY_TOKEN", "HANZO_IAM_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return credentials{bearer: v}
		}
	}
	if u := strings.TrimSpace(os.Getenv("OCI_USERNAME")); u != "" {
		return credentials{username: u, password: os.Getenv("OCI_PASSWORD")}
	}
	cfgDir := opts.DockerConfigDir
	if cfgDir == "" {
		cfgDir = strings.TrimSpace(os.Getenv("DOCKER_CONFIG"))
	}
	if cfgDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgDir = filepath.Join(home, ".docker")
		}
	}
	if cfgDir != "" {
		if c, ok := readDockerConfig(filepath.Join(cfgDir, "config.json"), host, dialHost); ok {
			return c
		}
	}
	return credentials{}
}

func readDockerConfig(cfgPath string, hosts ...string) (credentials, bool) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return credentials{}, false
	}
	var parsed struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			IdentityToken string `json:"identitytoken"`
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return credentials{}, false
	}
	for _, h := range hosts {
		if h == "" {
			continue
		}
		for _, candidate := range []string{h, "https://" + h, "https://" + h + "/v2/"} {
			entry, ok := parsed.Auths[candidate]
			if !ok {
				continue
			}
			if entry.RegistryToken != "" {
				return credentials{bearer: entry.RegistryToken}, true
			}
			if entry.IdentityToken != "" {
				return credentials{bearer: entry.IdentityToken}, true
			}
			if entry.Username != "" || entry.Password != "" {
				return credentials{username: entry.Username, password: entry.Password}, true
			}
			if entry.Auth != "" {
				if dec, err := base64.StdEncoding.DecodeString(entry.Auth); err == nil {
					user, pass, found := strings.Cut(string(dec), ":")
					if found {
						if user == "<token>" || user == "oauth2accesstoken" {
							return credentials{bearer: pass}, true
						}
						return credentials{username: user, password: pass}, true
					}
				}
			}
		}
	}
	return credentials{}, false
}

type registryClient struct {
	baseURL string
	client  *http.Client
	creds   credentials
	tokens  map[string]string
}

func (r *registryClient) do(ctx context.Context, repo, method, targetURL, contentType string, body []byte, bodyFile *os.File, bodySize int64, accept string) (*http.Response, error) {
	makeReq := func() (*http.Request, error) {
		var reader io.Reader
		if bodyFile != nil {
			reader = io.NewSectionReader(bodyFile, 0, bodySize)
		} else if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, reader)
		if err != nil {
			return nil, err
		}
		if bodyFile != nil {
			req.ContentLength = bodySize
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(io.NewSectionReader(bodyFile, 0, bodySize)), nil
			}
		} else if body != nil {
			req.ContentLength = int64(len(body))
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok := r.tokens[repo]; tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		} else if r.creds.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+r.creds.bearer)
		} else if r.creds.username != "" || r.creds.password != "" {
			req.SetBasicAuth(r.creds.username, r.creds.password)
		}
		return req, nil
	}

	req, err := makeReq()
	if err != nil {
		return nil, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	chal := resp.Header.Get("WWW-Authenticate")
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if err := r.authenticate(ctx, repo, chal); err != nil {
		return nil, err
	}
	req2, err := makeReq()
	if err != nil {
		return nil, err
	}
	return r.client.Do(req2)
}

func (r *registryClient) authenticate(ctx context.Context, repo, challenge string) error {
	chal := strings.TrimSpace(challenge)
	if chal == "" {
		return errors.New("registry returned 401 Unauthorized without WWW-Authenticate header")
	}
	lower := strings.ToLower(chal)
	if strings.HasPrefix(lower, "basic") {
		if r.creds.username == "" && r.creds.password == "" && r.creds.bearer == "" {
			return errors.New("registry requires Basic authentication but no credentials were provided")
		}
		if r.creds.username == "" && r.creds.bearer != "" {
			r.creds.username = "token"
			r.creds.password = r.creds.bearer
			r.creds.bearer = ""
		}
		return nil
	}
	if !strings.HasPrefix(lower, "bearer ") {
		return fmt.Errorf("unsupported WWW-Authenticate scheme in %q", chal)
	}
	params := parseAuthParams(chal[len("Bearer "):])
	realm := params["realm"]
	if realm == "" {
		return errors.New("WWW-Authenticate Bearer challenge missing realm")
	}
	u, err := url.Parse(realm)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid Bearer realm URL %q", realm)
	}
	if u.Scheme == "http" && !IsLoopbackHost(u.Host) {
		return fmt.Errorf("token realm %q uses plaintext http:// for non-loopback host", realm)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("unsupported token realm scheme %q", u.Scheme)
	}
	q := u.Query()
	if svc := params["service"]; svc != "" && q.Get("service") == "" {
		q.Set("service", svc)
	}
	scope := params["scope"]
	if scope == "" && repo != "" {
		scope = "repository:" + repo + ":pull,push"
	}
	if scope != "" && q.Get("scope") == "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	if r.creds.username != "" || r.creds.password != "" {
		req.SetBasicAuth(r.creds.username, r.creds.password)
	} else if r.creds.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.creds.bearer)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("token exchange failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("token exchange returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var tokResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}
	tok := tokResp.Token
	if tok == "" {
		tok = tokResp.AccessToken
	}
	if tok == "" {
		return errors.New("token exchange returned empty token")
	}
	r.tokens[repo] = tok
	return nil
}

func parseAuthParams(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		s = strings.TrimLeft(s, " ,")
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(s[:eq]))
		s = s[eq+1:]
		if len(s) > 0 && s[0] == '"' {
			s = s[1:]
			var val strings.Builder
			for i := 0; i < len(s); i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					val.WriteByte(s[i])
					continue
				}
				if s[i] == '"' {
					s = s[i+1:]
					break
				}
				val.WriteByte(s[i])
			}
			out[key] = val.String()
		} else {
			comma := strings.IndexByte(s, ',')
			if comma < 0 {
				out[key] = strings.TrimSpace(s)
				break
			}
			out[key] = strings.TrimSpace(s[:comma])
			s = s[comma+1:]
		}
	}
	return out
}

func (r *registryClient) blobExists(ctx context.Context, repo, digest string) (bool, error) {
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", r.baseURL, repo, digest)
	resp, err := r.do(ctx, repo, http.MethodHead, u, "", nil, nil, 0, "")
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("HEAD blob %s: status %d", digest, resp.StatusCode)
	}
}

func (r *registryClient) startUpload(ctx context.Context, repo string) (string, error) {
	startURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", r.baseURL, repo)
	resp, err := r.do(ctx, repo, http.MethodPost, startURL, "", nil, nil, 0, "")
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("POST blob upload: status %d (%s)", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	if loc == "" {
		return "", errors.New("POST blob upload missing Location header")
	}
	base, err := url.Parse(r.baseURL)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("parse upload Location %q: %w", loc, err)
	}
	resolved := base.ResolveReference(rel)
	if resolved.Scheme == "http" && !IsLoopbackHost(resolved.Host) {
		return "", fmt.Errorf("upload Location %q downgraded to plaintext http://", resolved.String())
	}
	q := resolved.Query()
	q.Set("digest", "__DIGEST__")
	resolved.RawQuery = q.Encode()
	return resolved.String(), nil
}

func (r *registryClient) ensureBlobFile(ctx context.Context, repo, digest string, size int64, f *os.File) error {
	exists, err := r.blobExists(ctx, repo, digest)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	putTemplate, err := r.startUpload(ctx, repo)
	if err != nil {
		return err
	}
	putURL := strings.Replace(putTemplate, url.QueryEscape("__DIGEST__"), url.QueryEscape(digest), 1)
	putURL = strings.Replace(putURL, "__DIGEST__", url.QueryEscape(digest), 1)
	resp, err := r.do(ctx, repo, http.MethodPut, putURL, "application/octet-stream", nil, f, size, "")
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("PUT blob %s: status %d (%s)", digest, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *registryClient) ensureBlobBytes(ctx context.Context, repo, digest string, data []byte) error {
	exists, err := r.blobExists(ctx, repo, digest)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	putTemplate, err := r.startUpload(ctx, repo)
	if err != nil {
		return err
	}
	putURL := strings.Replace(putTemplate, url.QueryEscape("__DIGEST__"), url.QueryEscape(digest), 1)
	putURL = strings.Replace(putURL, "__DIGEST__", url.QueryEscape(digest), 1)
	resp, err := r.do(ctx, repo, http.MethodPut, putURL, "application/octet-stream", data, nil, 0, "")
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("PUT blob %s: status %d (%s)", digest, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *registryClient) putManifest(ctx context.Context, repo, ref, mediaType string, manifest []byte) error {
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", r.baseURL, repo, ref)
	resp, err := r.do(ctx, repo, http.MethodPut, u, mediaType, manifest, nil, 0, "")
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PUT manifest %s:%s: status %d (%s)", repo, ref, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *registryClient) getManifest(ctx context.Context, repo, ref string) ([]byte, string, error) {
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", r.baseURL, repo, ref)
	accept := strings.Join([]string{MediaTypeImageManifest, MediaTypeImageIndex}, ", ")
	resp, err := r.do(ctx, repo, http.MethodGet, u, "", nil, nil, 0, accept)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("GET manifest %s:%s: status %d (%s)", repo, ref, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	mt := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mt == "" {
		mt = MediaTypeImageManifest
	}
	return raw, mt, nil
}

func (r *registryClient) getBlobBytes(ctx context.Context, repo, digest string) ([]byte, error) {
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", r.baseURL, repo, digest)
	resp, err := r.do(ctx, repo, http.MethodGet, u, "", nil, nil, 0, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET blob %s: status %d", digest, resp.StatusCode)
	}
	return raw, nil
}
