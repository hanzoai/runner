// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package client is the runner's half of the protocol Hanzo Factory serves at
// /v1/runner: five operations, each one zip.Call by name, each carrying Factory's
// own input type and decoding Factory's own output type. There is one
// definition of the protocol and nothing to generate.
package client

import (
	"context"

	factory "hanzo.ai/git/modules/actions/runner"
)

// A Client is the five operations, plus where Hanzo Factory is — a job's steps are
// told that, and it is not derivable from anything else they hold.
type Client interface {
	// Register makes the runner of the owner that calls, or finds the one
	// it already made under this name.
	Register(ctx context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error)
	// Declare republishes what this runner can do, and reports what Hanzo Factory
	// understands.
	Declare(ctx context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error)
	// Task asks for work.
	Task(ctx context.Context, in *factory.TaskIn) (*factory.TaskOut, error)
	// State reports a task's progress, and learns whether it was cancelled.
	State(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error)
	// Log appends console output to a task's log.
	Log(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error)

	// Address is where Hanzo Factory is, as a job is told it.
	Address() string
}
