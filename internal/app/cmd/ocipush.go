// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hanzoai/runner/internal/pkg/ocipush"
	"github.com/spf13/cobra"
)

type ociPushArgs struct {
	image      string
	tags       []string
	files      []string
	dirs       []string
	entrypoint []string
	cmd        []string
	envs       []string
	workdir    string
	user       string
	arch       string
	platform   string
	labels     []string
	secrets    []string
	token      string
	caPath     string
	index      bool
	indexFrom  []string
	buildCtx   string
	dockerfile string
	target     string
	contextDir string
	buildArgs  []string
	cacheRef   string
}

func loadOCIPushCmd(ctx context.Context) *cobra.Command {
	var a ociPushArgs
	c := &cobra.Command{
		Use:   "oci-push",
		Short: "Pack files or rootfs directories into a deterministic OCI v2 image and push directly over Pure-PQ TLS 1.3",
		Args:  cobra.MaximumNArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(a.image) == "" {
				return fmt.Errorf("--image is required")
			}
			files := make([]ocipush.FileMapping, 0, len(a.files))
			for _, spec := range a.files {
				fm, err := ocipush.ParseFileMapping(spec)
				if err != nil {
					return err
				}
				files = append(files, fm)
			}
			dirs := make([]ocipush.FileMapping, 0, len(a.dirs))
			for _, spec := range a.dirs {
				dm, err := ocipush.ParseFileMapping(spec)
				if err != nil {
					return err
				}
				dirs = append(dirs, dm)
			}
			if !a.index && len(files) == 0 && len(dirs) == 0 && strings.TrimSpace(a.buildCtx) != "" {
				srcDir := strings.TrimSpace(a.buildCtx)
				if sub := strings.TrimSpace(a.contextDir); sub != "" {
					srcDir = filepath.Join(srcDir, sub)
				}
				if info, err := os.Stat(srcDir); err == nil && info.IsDir() {
					dirs = append(dirs, ocipush.FileMapping{Src: srcDir, Dst: "/app"})
				}
			}
			labels := make(map[string]string, len(a.labels))
			for _, kv := range a.labels {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					return fmt.Errorf("invalid --label %q (expected KEY=VALUE)", kv)
				}
				labels[strings.TrimSpace(k)] = v
			}
			token := strings.TrimSpace(a.token)
			for _, sec := range a.secrets {
				id, src, err := parseSecretSpec(sec)
				if err != nil {
					return err
				}
				if token == "" && (id == "REGISTRY_TOKEN" || id == "OCI_TOKEN" || id == "HANZO_IAM_TOKEN") {
					raw, rerr := os.ReadFile(src)
					if rerr != nil {
						return fmt.Errorf("read secret %s from %s: %w", id, src, rerr)
					}
					token = strings.TrimSpace(string(raw))
				}
			}
			arch := strings.TrimSpace(a.arch)
			if arch == "" {
				arch = strings.TrimSpace(a.platform)
			}
			res, err := ocipush.Push(ctx, ocipush.Options{
				Image:       a.image,
				ExtraTags:   a.tags,
				Files:       files,
				Dirs:        dirs,
				Entrypoint:  a.entrypoint,
				Cmd:         a.cmd,
				Env:         a.envs,
				Workdir:     a.workdir,
				User:        a.user,
				Arch:        arch,
				Labels:      labels,
				BearerToken: token,
				CAPath:      a.caPath,
				Index:       a.index,
				IndexFrom:   a.indexFrom,
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "pushed manifest %s@%s\n", res.Image, res.Digest)
			return nil
		},
	}

	c.Flags().StringVar(&a.image, "image", "", "Target OCI image reference (e.g. oci.hanzo.ai/org/repo:tag)")
	c.Flags().StringArrayVar(&a.tags, "tag", nil, "Additional tag or image reference in the same repository")
	c.Flags().StringArrayVar(&a.files, "file", nil, "Pack file into image layer as <src>:<dst> (repeatable)")
	c.Flags().StringArrayVar(&a.dirs, "dir", nil, "Pack directory tree into image layer as <src>:<dst> (repeatable)")
	c.Flags().StringArrayVar(&a.entrypoint, "entrypoint", nil, "Container entrypoint argument (repeatable)")
	c.Flags().StringArrayVar(&a.cmd, "cmd", nil, "Container default command argument (repeatable)")
	c.Flags().StringArrayVar(&a.envs, "env", nil, "Container environment variable KEY=VALUE (repeatable)")
	c.Flags().StringVar(&a.workdir, "workdir", "", "Container working directory")
	c.Flags().StringVar(&a.user, "user", "", "Container user (e.g. 1000:1000)")
	c.Flags().StringVar(&a.arch, "arch", "", "Target CPU architecture (defaults to runtime GOARCH)")
	c.Flags().StringVar(&a.platform, "platform", "", "Target OCI platform (e.g. linux/amd64 or linux/arm64)")
	c.Flags().StringArrayVar(&a.labels, "label", nil, "OCI image label/annotation KEY=VALUE (repeatable)")
	c.Flags().StringArrayVar(&a.secrets, "secret", nil, "Secret file spec id=<NAME>,src=<PATH> (repeatable)")
	c.Flags().StringVar(&a.token, "token", "", "Explicit registry Bearer/IAM token")
	c.Flags().StringVar(&a.caPath, "ca-cert", ocipush.DefaultPQCAPath, "Custom Pure-PQ TLS CA certificate bundle path")
	c.Flags().BoolVar(&a.index, "index", false, "Assemble and push a multi-arch OCI Image Index from --index-from manifests")
	c.Flags().StringArrayVar(&a.indexFrom, "index-from", nil, "Per-architecture manifest tag or reference to include in --index (repeatable)")
	c.Flags().StringVar(&a.buildCtx, "context", "", "Source directory or repository context")
	c.Flags().StringVar(&a.dockerfile, "dockerfile", "", "Build recipe name within context")
	c.Flags().StringVar(&a.target, "target", "", "Target stage name")
	c.Flags().StringVar(&a.contextDir, "context-dir", "", "Subdirectory within context")
	c.Flags().StringArrayVar(&a.buildArgs, "build-arg", nil, "Build argument KEY=VALUE (repeatable)")
	c.Flags().StringVar(&a.cacheRef, "cache-ref", "", "Registry cache reference")

	return c
}

func parseSecretSpec(spec string) (id, src string, err error) {
	for _, part := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "id":
			id = strings.TrimSpace(v)
		case "src":
			src = strings.TrimSpace(v)
		}
	}
	if id == "" || src == "" {
		return "", "", fmt.Errorf("invalid --secret %q (expected id=<NAME>,src=<PATH>)", spec)
	}
	return id, src, nil
}
