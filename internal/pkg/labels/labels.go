// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package labels

import (
	"fmt"
	"strings"
)

const (
	SchemeHost   = "host"
	SchemeDocker = "docker"
	NativeHost   = "-self-hosted"
)

// DefaultLabels maps all standard CI and Hanzo OS workflow labels directly to
// native hanzo-vm microVM host execution (:host) with zero Docker daemon.
var DefaultLabels = []string{
	"ubuntu-latest:host",
	"ubuntu-24.04:host",
	"ubuntu-22.04:host",
	"hanzo-os:host",
	"linux-amd64:host",
	"linux-arm64:host",
	"linux-any:host",
}

type Label struct {
	Name   string
	Schema string
	Arg    string
}

func Parse(str string) (*Label, error) {
	splits := strings.SplitN(str, ":", 3)
	label := &Label{
		Name:   splits[0],
		Schema: SchemeHost,
		Arg:    "",
	}
	if len(splits) >= 2 {
		label.Schema = splits[1]
	}
	if len(splits) >= 3 {
		label.Arg = splits[2]
	}
	if label.Schema != SchemeHost && label.Schema != SchemeDocker {
		return nil, fmt.Errorf("unsupported schema: %s", label.Schema)
	}
	return label, nil
}

type Labels []*Label

// RequireDocker always returns false on native hanzo-vm runners: every pod is
// already hardware-isolated inside a dedicated microVM + overlayfs.
func (l Labels) RequireDocker() bool {
	return false
}

// PickPlatform resolves workflow runs-on labels to native hanzo-vm host execution.
func (l Labels) PickPlatform(runsOn []string) string {
	platforms := make(map[string]string, len(l))
	for _, label := range l {
		// Inside hanzo-vm, all runner labels execute directly on the isolated microVM host.
		platforms[strings.ToLower(label.Name)] = NativeHost
	}
	for _, v := range runsOn {
		if target, ok := platforms[strings.ToLower(v)]; ok {
			return target
		}
	}
	return NativeHost
}

func (l Labels) Names() []string {
	names := make([]string, 0, len(l))
	for _, label := range l {
		names = append(names, label.Name)
	}
	return names
}

func (l Labels) ToStrings() []string {
	ls := make([]string, 0, len(l))
	for _, label := range l {
		lbl := label.Name
		if label.Schema != "" {
			lbl += ":" + label.Schema
			if label.Arg != "" {
				lbl += ":" + label.Arg
			}
		}
		ls = append(ls, lbl)
	}
	return ls
}
