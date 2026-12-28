// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func init() { waitForBroker = socketReady }

// The broker sets its socket permissions after listen. Subscribe before
// inspecting the path so a bind during startup cannot lose its notification.
func socketReady(ctx context.Context, path string) error {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return err
	}
	events := os.NewFile(uintptr(fd), "broker")
	defer events.Close()
	if _, err := unix.InotifyAddWatch(fd, filepath.Dir(path), unix.IN_ATTRIB|unix.IN_MOVED_TO); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { events.Close() })
	defer stop()
	var buf [4096]byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fi, err := os.Lstat(path)
		if err == nil {
			if fi.Mode()&os.ModeSocket == 0 {
				return fmt.Errorf("%s is not a socket", path)
			}
			// A previous sidecar can leave a socket behind. A fresh inode
			// also appears between bind and listen. Wait for publication.
			c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
			if err == nil {
				return c.Close()
			}
			if !errors.Is(err, unix.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := events.Read(buf[:]); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
}
