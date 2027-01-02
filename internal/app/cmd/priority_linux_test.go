// Copyright 2027 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// A program that yielded runs its jobs at the lowest priority. It is a process of
// its own here, in a group of its own, so the tests keep theirs.
func TestYieldedJobsRunAtTheLowestPriority(t *testing.T) {
	if os.Getenv("YIELD") == "1" {
		if err := yield(); err != nil {
			t.Fatal(err)
		}
		// From several goroutines: each thread of the runtime starts one.
		out := make(chan string, 8)
		for range cap(out) {
			go func() {
				b, err := exec.Command("sh", "-c", "sleep 0.1; cut -d' ' -f19 /proc/self/stat").CombinedOutput()
				if err != nil {
					b = append(b, err.Error()...)
				}
				out <- strings.TrimSpace(string(b))
			}()
		}
		for range cap(out) {
			if nice := <-out; nice != "19" {
				t.Fatalf("a job runs at %q, want 19", nice)
			}
		}
		return
	}
	c := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	c.Env = append(os.Environ(), "YIELD=1")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
