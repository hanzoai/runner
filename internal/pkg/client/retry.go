// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
	"zap-proto.io/zip"
)

// Window is how long a call is tried through an outage.
const Window = 12 * time.Minute

// step is the first wait between tries and longest the most one wait grows to: 2, 4, 8,
// 16, 20, 20, ... s, each with up to a quarter more at random, so that runners that lost
// Hanzo Factory together do not all return to it together.
const (
	step    = 2 * time.Second
	longest = 20 * time.Second
)

// Transient reports whether a call that failed with err may succeed when made again: it
// was not answered, or the answer says the server or the edge before it failed. A refusal
// (any other status) and an answer that makes no sense are final. So is a certificate
// this runner does not trust where err carries it, as signing in does. A Factory call
// reports any transport failure as a 502, so there it is tried again like the rest.
func Transient(err error) bool {
	var fault *zip.HTTPError
	if errors.As(err, &fault) {
		return temporary(fault.Status)
	}
	var refused *Refusal
	if errors.As(err, &refused) {
		return temporary(refused.Code)
	}
	var untrusted *tls.CertificateVerificationError
	if errors.As(err, &untrusted) {
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded)
}

func temporary(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// Retry makes call until it succeeds, again rejects its error, ctx ends, or the next try
// would fall outside Window. It returns the last error of call.
func Retry(ctx context.Context, doing string, again func(error) bool, call func() error) error {
	until := time.Now().Add(Window)
	for wait := step; ; wait = min(2*wait, longest) {
		err := call()
		if err == nil || !again(err) {
			return err
		}
		pause := wait + rand.N(wait/4+1)
		if time.Until(until) < pause {
			return err
		}
		log.WithError(err).Warnf("%s: no answer; again in %s", doing, pause.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}
