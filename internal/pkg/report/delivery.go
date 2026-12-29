// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package report

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	"zap-proto.io/zip"
)

// Final reports share one recovery window. Each gets at least its initial
// attempt with its own transport deadline, even if log sealing used the window.
// No credentials, task claims, step execution or publishing are retried here.
const finalReportWindow = 150 * time.Second

func (r *Reporter) deliverFinal(until time.Time, send func(bool) error) error {
	for backoff := time.Second; ; backoff = min(10*time.Second, backoff*2) {
		err := send(true)
		if err == nil || until.IsZero() || !temporaryReportError(err) {
			return err
		}
		if time.Until(until) < backoff+r.deliveryTimeout {
			return err
		}
		time.Sleep(backoff)
		if time.Until(until) < r.deliveryTimeout {
			return err
		}
	}
}

func temporaryReportError(err error) bool {
	var fault *zip.HTTPError
	if errors.As(err, &fault) {
		switch fault.Status {
		case 502, 503, 504:
			return true
		}
		return false
	}
	var network net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &network) && network.Timeout())
}
