// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package report

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzoai/runner/internal/pkg/client"
	"github.com/hanzoai/runner/internal/pkg/config"
	"github.com/hanzoai/runner/internal/pkg/metrics"

	log "github.com/sirupsen/logrus"
	factory "hanzo.ai/git/modules/actions/runner"
)

type Reporter struct {
	ctx    context.Context
	cancel context.CancelFunc

	closed  bool
	client  client.Client
	clientM sync.Mutex

	logOffset   int
	logLines    []factory.Line
	logReplacer *strings.Replacer
	oldnew      []string

	// lastLogBufferRows is the last value written to the ReportLogBufferRows
	// gauge; guarded by clientM (the same lock held around each ReportLog call)
	// so the gauge skips no-op Set calls when the buffer size is unchanged.
	lastLogBufferRows int

	state        *factory.State
	cancelled    bool // Confirmed by Factory. A local timeout or shutdown is not a cancellation.
	stateChanged bool
	stateMu      sync.RWMutex
	outputs      sync.Map
	daemon       chan struct{}

	// Unix-nanos of the last successful UpdateTask. Atomic so the heartbeat
	// guard in ReportState reads it without contending stateMu.
	lastReportedAtNanos atomic.Int64

	// Adaptive batching control
	logReportMaxLatency time.Duration
	logBatchSize        int
	stateReportInterval time.Duration
	deliveryTimeout     time.Duration

	// Event notification channels (non-blocking, buffered 1)
	logNotify   chan struct{} // signal: new log rows arrived
	stateNotify chan struct{} // signal: step transition (start/stop)

	debugOutputEnabled  bool
	stopCommandEndToken string
}

func NewReporter(ctx context.Context, cancel context.CancelFunc, client client.Client, task *factory.Task, cfg *config.Config) *Reporter {
	var oldnew []string
	for _, v := range []string{task.Context.Token, task.Context.RuntimeToken} {
		if v != "" {
			oldnew = append(oldnew, v, "***")
		}
	}
	debug := false
	for _, secret := range task.Secrets {
		oldnew = append(oldnew, secret.Value, "***")
		if secret.Name == "ACTIONS_STEP_DEBUG" && secret.Value == "true" {
			debug = true
		}
	}

	rv := &Reporter{
		ctx:                 ctx,
		cancel:              cancel,
		client:              client,
		oldnew:              oldnew,
		logReplacer:         strings.NewReplacer(oldnew...),
		logReportMaxLatency: cfg.Runner.LogReportMaxLatency,
		logBatchSize:        cfg.Runner.LogReportBatchSize,
		stateReportInterval: cfg.Runner.StateReportInterval,
		deliveryTimeout:     cfg.Runner.FetchTimeout,
		logNotify:           make(chan struct{}, 1),
		stateNotify:         make(chan struct{}, 1),
		state:               &factory.State{ID: task.ID},
		daemon:              make(chan struct{}),
	}

	rv.debugOutputEnabled = debug

	return rv
}

// Result returns the final job result. Safe to call after Close() returns.
func (r *Reporter) Result() factory.Result {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.resultLocked()
}

// A cleanup step can report success or failure after Factory stopped the job.
func (r *Reporter) resultLocked() factory.Result {
	if r.cancelled {
		return factory.Cancelled
	}
	return r.state.Result
}

func (r *Reporter) ResetSteps(l int) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	for i := range l {
		r.state.Steps = append(r.state.Steps, factory.Step{ID: int64(i)})
	}
}

func (r *Reporter) Levels() []log.Level {
	return log.AllLevels
}

// isJobStepEntry is used to not report composite step results incorrectly as step result
// returns true if the logentry is on job level
// returns false for composite action step messages
func isJobStepEntry(entry *log.Entry) bool {
	if v, ok := entry.Data["stepID"]; ok {
		if v, ok := v.([]string); ok && len(v) > 1 {
			return false
		}
	}
	return true
}

// notifyLog sends a non-blocking signal that new log rows are available.
func (r *Reporter) notifyLog() {
	select {
	case r.logNotify <- struct{}{}:
	default:
	}
}

// notifyState sends a non-blocking signal that a UX-critical state change occurred (step start/stop, job result).
func (r *Reporter) notifyState() {
	select {
	case r.stateNotify <- struct{}{}:
	default:
	}
}

// unlockAndNotify releases stateMu and sends channel notifications.
// Must be called with stateMu held.
func (r *Reporter) unlockAndNotify(urgentState bool) {
	r.stateMu.Unlock()
	r.notifyLog()
	if urgentState {
		r.notifyState()
	}
}

func (r *Reporter) Fire(entry *log.Entry) error {
	urgentState := false

	r.stateMu.Lock()

	r.stateChanged = true

	if log.IsLevelEnabled(log.TraceLevel) {
		log.WithFields(entry.Data).Trace(entry.Message)
	}

	timestamp := entry.Time.UnixNano()
	if r.state.Started == 0 {
		r.state.Started = timestamp
	}

	stage := entry.Data["stage"]

	if stage != "Main" {
		if v, ok := entry.Data["jobResult"]; ok {
			if jobResult, ok := r.parseResult(v); ok {
				// We need to ensure log upload before this upload
				r.state.Result = jobResult
				r.state.Stopped = timestamp
				for i := range r.state.Steps {
					if r.state.Steps[i].Result != factory.Pending {
						continue
					}
					r.state.Steps[i].Result = factory.Cancelled
					if jobResult == factory.Skipped {
						r.state.Steps[i].Result = factory.Skipped
					}
				}
				urgentState = true
			}
		}
		if !r.duringSteps() {
			if line, ok := r.parseLine(entry); ok {
				r.logLines = append(r.logLines, line)
			}
		}
		r.unlockAndNotify(urgentState)
		return nil
	}

	var step *factory.Step
	if v, ok := entry.Data["stepNumber"]; ok {
		if v, ok := v.(int); ok && len(r.state.Steps) > v {
			step = &r.state.Steps[v]
		}
	}
	if step == nil {
		if !r.duringSteps() {
			if line, ok := r.parseLine(entry); ok {
				r.logLines = append(r.logLines, line)
			}
		}
		r.unlockAndNotify(false)
		return nil
	}

	if step.Started == 0 {
		step.Started = timestamp
		urgentState = true
	}

	// Force reporting log errors as raw output to prevent silent failures
	if entry.Level == log.ErrorLevel {
		entry.Data["raw_output"] = true
	}

	if v, ok := entry.Data["raw_output"]; ok {
		if rawOutput, ok := v.(bool); ok && rawOutput {
			if line, ok := r.parseLine(entry); ok {
				if step.LogLength == 0 {
					step.LogIndex = int64(r.logOffset + len(r.logLines))
				}
				step.LogLength++
				r.logLines = append(r.logLines, line)
			}
		}
	} else if !r.duringSteps() {
		if line, ok := r.parseLine(entry); ok {
			r.logLines = append(r.logLines, line)
		}
	}
	if v, ok := entry.Data["stepResult"]; ok && isJobStepEntry(entry) {
		if stepResult, ok := r.parseResult(v); ok {
			if step.LogLength == 0 {
				step.LogIndex = int64(r.logOffset + len(r.logLines))
			}
			step.Result = stepResult
			step.Stopped = timestamp
			urgentState = true
		}
	}

	r.unlockAndNotify(urgentState)
	return nil
}

func (r *Reporter) RunDaemon() {
	go r.runDaemonLoop()
}

func (r *Reporter) runDaemonLoop() {
	defer close(r.daemon)
	// Only a silent running task needs a heartbeat. A step update renews it.
	heartbeat := time.NewTimer(r.stateReportInterval)
	defer heartbeat.Stop()
	latency := time.NewTimer(r.logReportMaxLatency)
	latency.Stop()
	defer latency.Stop()
	var flush <-chan time.Time
	flushLogs := func() {
		latency.Stop()
		flush = nil
		_ = r.ReportLog(false)
	}
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.logNotify:
			r.stateMu.RLock()
			n, closed := len(r.logLines), r.closed
			r.stateMu.RUnlock()
			if closed {
				return
			}
			if n >= r.logBatchSize {
				flushLogs()
			} else if n > 0 && flush == nil {
				latency.Reset(r.logReportMaxLatency)
				flush = latency.C
			}
		case <-r.stateNotify:
			flushLogs()
			_ = r.ReportState(false)
			heartbeat.Reset(r.stateReportInterval)
		case <-heartbeat.C:
			_ = r.ReportState(false)
			heartbeat.Reset(r.stateReportInterval)
		case <-flush:
			flushLogs()
		}
	}
}

func (r *Reporter) Logf(format string, a ...any) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()

	r.logf(format, a...)
}

func (r *Reporter) logf(format string, a ...any) {
	if !r.duringSteps() {
		r.logLines = append(r.logLines, factory.Line{
			Time:    time.Now().UnixNano(),
			Content: fmt.Sprintf(format, a...),
		})
		r.notifyLog()
	}
}

func (r *Reporter) SetOutputs(outputs map[string]string) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()

	for k, v := range outputs {
		if len(k) > 255 {
			r.logf("ignore output because the key is too long: %q", k)
			continue
		}
		if l := len(v); l > 1024*1024 {
			log.Println("ignore output because the value is too long:", k, l)
			r.logf("ignore output because the value %q is too long: %d", k, l)
		}
		if _, ok := r.outputs.Load(k); ok {
			continue
		}
		r.outputs.Store(k, v)
	}
}

func (r *Reporter) Close(lastWords string) error {
	return r.closeReport(lastWords, false)
}

// CloseEphemeral is for a runner declared single-use by Factory. The server
// deduplicates sealed log offsets, locks the task and retires its runner on
// terminal commit. A lost response can still lead to an explicit refusal,
// which we report as an error instead of assuming the commit succeeded.
func (r *Reporter) CloseEphemeral(lastWords string) error {
	return r.closeReport(lastWords, true)
}

func (r *Reporter) closeReport(lastWords string, ephemeral bool) error {
	r.stateMu.Lock()
	r.closed = true
	if r.state.Result == factory.Pending {
		if lastWords == "" {
			lastWords = "Early termination"
		}
		for i := range r.state.Steps {
			if r.state.Steps[i].Result == factory.Pending {
				r.state.Steps[i].Result = factory.Cancelled
			}
		}
		r.state.Result = factory.Failure
		r.logLines = append(r.logLines, factory.Line{
			Time:    time.Now().UnixNano(),
			Content: lastWords,
		})
		r.state.Stopped = time.Now().UnixNano()
	} else if lastWords != "" {
		r.logLines = append(r.logLines, factory.Line{
			Time:    time.Now().UnixNano(),
			Content: lastWords,
		})
	}
	r.stateMu.Unlock()

	// Wake up the daemon loop so it detects closed promptly.
	r.notifyLog()

	// Wait for Acknowledge
	select {
	case <-r.daemon:
	case <-time.After(60 * time.Second):
		return errors.New("reporter did not stop within 60s")
	}

	// A terminal state retires the ephemeral runner. Send logs first, then
	// report the outcome even when the last log upload failed.
	var seal, until time.Time
	if ephemeral {
		now := time.Now()
		seal, until = now.Add(sealWindow), now.Add(finalReportWindow)
	}
	logErr := r.deliverFinal(seal, r.ReportLog)
	stateErr := r.deliverFinal(until, r.ReportState)
	return errors.Join(logErr, stateErr)
}

// Each final request gets its own transport deadline even after cancellation.
// A slow log upload must leave a full request window for the job outcome.
func (r *Reporter) deliveryContext(final bool) (context.Context, context.CancelFunc) {
	if !final {
		return r.ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(r.ctx), r.deliveryTimeout)
}

// ReportLog sends the buffered lines: one request's worth while the job runs,
// all of them when last seals the log.
func (r *Reporter) ReportLog(last bool) error {
	r.clientM.Lock()
	defer r.clientM.Unlock()

	for {
		more, err := r.sendLog(last)
		if err != nil || !more {
			return err
		}
		if !last {
			r.notifyLog()
			return nil
		}
	}
}

// sendLog sends one request of lines and reports whether lines are left that did
// not fit it. The caller holds clientM.
func (r *Reporter) sendLog(last bool) (bool, error) {
	r.stateMu.RLock()
	lines := r.logLines
	r.stateMu.RUnlock()

	if !last && len(lines) == 0 {
		return false, nil
	}
	n := batch(lines)
	more := n < len(lines)
	lines = lines[:n]

	start := time.Now()
	ctx, cancel := r.deliveryContext(last)
	defer cancel()
	out, err := r.client.Log(ctx, &factory.LogIn{
		Task:  r.state.ID,
		Index: int64(r.logOffset),
		Lines: lines,
		Last:  last && !more,
	})
	metrics.ReportLogDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.ReportLogTotal.WithLabelValues(metrics.LabelResultError).Inc()
		metrics.ClientErrors.WithLabelValues(metrics.LabelOpLog).Inc()
		return false, err
	}
	metrics.ReportLogTotal.WithLabelValues(metrics.LabelResultSuccess).Inc()

	if out.Ack < int64(r.logOffset) {
		return false, errors.New("submitted logs are lost")
	}
	if out.Ack > int64(r.logOffset)+int64(len(lines)) {
		return false, errors.New("log acknowledgement exceeds submitted lines")
	}
	ack := int(out.Ack)

	r.stateMu.Lock()
	r.logLines = r.logLines[ack-r.logOffset:]
	submitted := r.logOffset + len(lines)
	r.logOffset = ack
	remaining := len(r.logLines)
	r.stateMu.Unlock()
	if remaining != r.lastLogBufferRows {
		metrics.ReportLogBufferRows.Set(float64(remaining))
		r.lastLogBufferRows = remaining
	}

	// A request that sealed the log must have been taken whole, and one of several
	// must have been taken in part, or sealing would never end.
	if last && ack < submitted && (!more || ack == submitted-len(lines)) {
		return false, errors.New("not all logs are submitted")
	}

	return more, nil
}

// ReportState only reports the job result if reportResult is true
// RunDaemon never reports results even if result is set
func (r *Reporter) ReportState(reportResult bool) error {
	r.clientM.Lock()
	defer r.clientM.Unlock()

	// The outputs still to send, gathered once. A key whose value is no longer a
	// string is one Hanzo Factory has already stored.
	var outputs []factory.Pair
	r.outputs.Range(func(k, v any) bool {
		if val, ok := v.(string); ok {
			outputs = append(outputs, factory.Pair{Name: k.(string), Value: val})
		}
		return true
	})

	// Consume stateChanged atomically with the snapshot; restored on error
	// below so a concurrent Fire() during UpdateTask isn't silently lost.
	// Heartbeat at stateReportInterval even when nothing changed, so the server
	// doesn't time out long-running silent jobs as orphaned (#826).
	last := r.lastReportedAtNanos.Load()
	withinHeartbeatInterval := last != 0 && time.Since(time.Unix(0, last)) < r.stateReportInterval
	r.stateMu.Lock()
	if !reportResult && (r.cancelled || (!r.stateChanged && len(outputs) == 0 && withinHeartbeatInterval)) {
		r.stateMu.Unlock()
		return nil
	}
	// A copy, so the steps this report describes cannot change under it while the
	// call is in flight. Step holds no references, so cloning the slice is deep.
	state := *r.state
	state.Result = factory.Pending
	if reportResult {
		state.Result = r.resultLocked()
	}
	state.Steps = slices.Clone(r.state.Steps)
	r.stateChanged = false
	r.stateMu.Unlock()

	start := time.Now()
	ctx, cancel := r.deliveryContext(reportResult)
	defer cancel()
	out, err := r.client.State(ctx, &factory.StateIn{
		State:   state,
		Outputs: outputs,
	})
	metrics.ReportStateDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.ReportStateTotal.WithLabelValues(metrics.LabelResultError).Inc()
		metrics.ClientErrors.WithLabelValues(metrics.LabelOpState).Inc()
		r.stateMu.Lock()
		r.stateChanged = true
		r.stateMu.Unlock()
		return err
	}
	metrics.ReportStateTotal.WithLabelValues(metrics.LabelResultSuccess).Inc()
	r.lastReportedAtNanos.Store(time.Now().UnixNano())

	for _, k := range out.Stored {
		r.outputs.Store(k, struct{}{})
	}

	if out.State.Result == factory.Cancelled {
		r.stateMu.Lock()
		r.cancelled = true
		r.stateMu.Unlock()
		r.cancel()
	}

	var noSent []string
	r.outputs.Range(func(k, v any) bool {
		if _, ok := v.(string); ok {
			noSent = append(noSent, k.(string))
		}
		return true
	})
	if len(noSent) > 0 {
		return fmt.Errorf("there are still outputs that have not been sent: %v", noSent)
	}

	return nil
}

func (r *Reporter) duringSteps() bool {
	if steps := r.state.Steps; len(steps) == 0 {
		return false
	} else if first := steps[0]; first.Result == factory.Pending && first.LogLength == 0 {
		return false
	} else if last := steps[len(steps)-1]; last.Result != factory.Pending {
		return false
	}
	return true
}

var stringToResult = map[string]factory.Result{
	"success":   factory.Success,
	"failure":   factory.Failure,
	"skipped":   factory.Skipped,
	"cancelled": factory.Cancelled,
}

func (r *Reporter) parseResult(result any) (factory.Result, bool) {
	str := ""
	if v, ok := result.(string); ok { // for jobResult
		str = v
	} else if v, ok := result.(fmt.Stringer); ok { // for stepResult
		str = v.String()
	}

	ret, ok := stringToResult[str]
	return ret, ok
}

var cmdRegex = regexp.MustCompile(`^::([^ :]+)( .*)?::(.*)$`)

func (r *Reporter) handleCommand(originalContent, command, value string) *string {
	if r.stopCommandEndToken != "" && command != r.stopCommandEndToken {
		return &originalContent
	}

	switch command {
	case "add-mask":
		r.addMask(value)
		return nil
	case "debug":
		if r.debugOutputEnabled {
			return &value
		}
		return nil

	case "notice":
		// Not implemented yet, so just return the original content.
		return &originalContent
	case "warning":
		// Not implemented yet, so just return the original content.
		return &originalContent
	case "error":
		// Not implemented yet, so just return the original content.
		return &originalContent
	case "group":
		// Returning the original content, because I think the frontend
		// will use it when rendering the output.
		return &originalContent
	case "endgroup":
		// Ditto
		return &originalContent
	case "stop-commands":
		r.stopCommandEndToken = value
		return nil
	case r.stopCommandEndToken:
		r.stopCommandEndToken = ""
		return nil
	}
	return &originalContent
}

// parseLine renders one log entry as a line to send. It reports false for an
// entry that carried a workflow command and no output of its own: there is
// nothing to show, and a zero Line would print a blank line.
func (r *Reporter) parseLine(entry *log.Entry) (factory.Line, bool) {
	content := strings.TrimRightFunc(entry.Message, func(r rune) bool { return r == '\r' || r == '\n' })

	matches := cmdRegex.FindStringSubmatch(content)
	if matches != nil {
		if output := r.handleCommand(content, matches[1], matches[3]); output != nil {
			content = *output
		} else {
			return factory.Line{}, false
		}
	}

	content = r.logReplacer.Replace(content)

	return factory.Line{
		Time:    entry.Time.UnixNano(),
		Content: strings.ToValidUTF8(content, "?"),
	}, true
}

func (r *Reporter) addMask(msg string) {
	r.oldnew = append(r.oldnew, msg, "***")
	r.logReplacer = strings.NewReplacer(r.oldnew...)
}
