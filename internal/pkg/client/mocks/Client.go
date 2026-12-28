// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package mocks holds a client.Client double for tests. Every operation has the
// same shape — a context and one input, a pointer and an error — so answer does
// the work once and each method is one line on top of it.
package mocks

import (
	"context"

	"github.com/stretchr/testify/mock"
	factory "hanzo.ai/git/modules/actions/runner"
)

type Client struct {
	mock.Mock
}

type testing interface {
	mock.TestingT
	Cleanup(func())
}

// NewClient returns a Client that asserts its expectations when t finishes.
func NewClient(t testing) *Client {
	m := &Client{}
	m.Mock.Test(t)
	t.Cleanup(func() { m.AssertExpectations(t) })
	return m
}

func (m *Client) Address() string { return m.MethodCalled("Address").Get(0).(string) }

// answer dispatches one operation. A test registers either the reply itself or a
// function to compute it, which is what lets a test answer differently per call.
func answer[In, Out any](m *Client, opName string, ctx context.Context, in *In) (*Out, error) {
	ret := m.MethodCalled(opName, ctx, in)
	if fn, ok := ret.Get(0).(func(context.Context, *In) (*Out, error)); ok {
		return fn(ctx, in)
	}
	out, _ := ret.Get(0).(*Out)
	return out, ret.Error(1)
}

func (m *Client) Register(ctx context.Context, in *factory.RegisterIn) (*factory.RegisterOut, error) {
	return answer[factory.RegisterIn, factory.RegisterOut](m, "Register", ctx, in)
}

func (m *Client) Declare(ctx context.Context, in *factory.DeclareIn) (*factory.DeclareOut, error) {
	return answer[factory.DeclareIn, factory.DeclareOut](m, "Declare", ctx, in)
}

func (m *Client) Task(ctx context.Context, in *factory.TaskIn) (*factory.TaskOut, error) {
	return answer[factory.TaskIn, factory.TaskOut](m, "Task", ctx, in)
}

func (m *Client) State(ctx context.Context, in *factory.StateIn) (*factory.StateOut, error) {
	return answer[factory.StateIn, factory.StateOut](m, "State", ctx, in)
}

func (m *Client) Log(ctx context.Context, in *factory.LogIn) (*factory.LogOut, error) {
	return answer[factory.LogIn, factory.LogOut](m, "Log", ctx, in)
}
