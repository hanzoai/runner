// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package labels

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := []struct {
		args    string
		want    *Label
		wantErr bool
	}{
		{
			args: "ubuntu:docker://node:18",
			want: &Label{
				Name:   "ubuntu",
				Schema: "docker",
				Arg:    "//node:18",
			},
			wantErr: false,
		},
		{
			args: "ubuntu:host",
			want: &Label{
				Name:   "ubuntu",
				Schema: "host",
				Arg:    "",
			},
			wantErr: false,
		},
		{
			args: "ubuntu",
			want: &Label{
				Name:   "ubuntu",
				Schema: "host",
				Arg:    "",
			},
			wantErr: false,
		},
		{
			args:    "ubuntu:vm:ubuntu-18.04",
			want:    nil,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.args, func(t *testing.T) {
			got, err := Parse(tt.args)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDefaultLabelsNativeHostMapping(t *testing.T) {
	var ls Labels
	for _, raw := range DefaultLabels {
		l, err := Parse(raw)
		require.NoError(t, err, raw)
		require.Equal(t, SchemeHost, l.Schema, raw)
		ls = append(ls, l)
	}
	require.False(t, ls.RequireDocker())

	for _, platform := range []string{
		"ubuntu-latest",
		"ubuntu-24.04",
		"ubuntu-22.04",
		"hanzo-os",
		"linux-amd64",
		"linux-arm64",
		"linux-any",
		"custom-unlisted-label",
	} {
		require.Equal(t, NativeHost, ls.PickPlatform([]string{platform}), platform)
	}
}
