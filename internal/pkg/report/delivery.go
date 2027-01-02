// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package report

import (
	"math/rand/v2"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"

	factory "hanzo.ai/git/modules/actions/runner"
)

// The outcome is tried for as long as any call through an outage. The log seal,
// which goes first, is tried only for sealWindow: Factory fails a task it has heard
// nothing from for ten minutes, and a log call it cannot store says nothing. Each
// gets at least its initial attempt with its own transport deadline.
// No credentials, task claims, step execution or publishing are retried here.
const (
	sealWindow        = 150 * time.Second
	finalReportWindow = client.Window
)

// maxLogBytes bounds the log lines of one request, so that what piled up while
// Hanzo Factory was away still goes out in requests it takes.
const maxLogBytes = 1 << 20

func (r *Reporter) deliverFinal(until time.Time, send func(bool) error) error {
	for wait := time.Second; ; wait = min(20*time.Second, wait*2) {
		err := send(true)
		if err == nil || until.IsZero() || !client.Transient(err) {
			return err
		}
		backoff := wait + rand.N(wait/4+1)
		if time.Until(until) < backoff+r.deliveryTimeout {
			return err
		}
		time.Sleep(backoff)
		if time.Until(until) < r.deliveryTimeout {
			return err
		}
	}
}

// batch is how many of lines, at least one, fit one request.
func batch(lines []factory.Line) int {
	size := 0
	for i := range lines {
		if size += len(lines[i].Content); size > maxLogBytes && i > 0 {
			return i
		}
	}
	return len(lines)
}
