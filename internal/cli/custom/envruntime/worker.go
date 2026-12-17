// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package envruntime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxStreamReconnects is the default maximum stream reconnect attempts per leased interaction.
	DefaultMaxStreamReconnects = 3

	// DefaultCommandTimeout is the default timeout for execute_bash tool calls when PullWorker builds a fallback ToolDispatcher.
	DefaultCommandTimeout = 2 * time.Minute

	// MaxToolResultWireBytes bounds a single serialized ClientEvent below MaxGRPCFrameBytes.
	MaxToolResultWireBytes = MaxGRPCFrameBytes - 4096

	// maxConcurrentBatches bounds how many batches of shell commands of one interaction stream
	// run at the same time. Further ones wait for a free slot, and so do the batches behind them.
	maxConcurrentBatches = 16
)

// PullWorkerConfig configures a PullWorker for single-node polling, active-lease renewal, or one-shot serve execution.
type PullWorkerConfig struct {
	Client              EnvironmentClient
	Tools               *ToolDispatcher
	FS                  *SandboxFS
	Shell               *SandboxShell
	Hooks               HookHandler
	Observer            Observer
	EnvironmentID       string
	EnvironmentKey      string
	WorkerID            string
	RegisterEnvironment func(ctx context.Context) (envID, envKey string, err error)
	DirectInteractionID string
	DirectLeaseToken    string
	MaxConcurrent       int
	PollInterval        time.Duration
	LeaseTTL            time.Duration
	HeartbeatInterval   time.Duration
	CommandTimeout      time.Duration
	DisableBash         bool
	Labels              map[string]string
	// TrackActiveLeases renews active_leases on each LeaseInteractions poll cycle and cancels
	// in-flight interaction sessions if the control plane stops returning their lease.
	TrackActiveLeases     bool
	InBandStreamHeartbeat bool
	RetryConnectErrors    bool
	NoRetries             bool
	MaxReconnectAttempts  int
	NonRetryableCheck     func(error) bool
	Logger                *log.Logger
}

// CLIPullWorkerDefaults returns the baseline PullWorkerConfig for CLI sandbox worker commands
// (4 concurrent sessions, 2s poll interval, 2m command timeout, in-band stream heartbeats, and connect retries).
func CLIPullWorkerDefaults() PullWorkerConfig {
	return PullWorkerConfig{
		MaxConcurrent:         4,
		PollInterval:          2 * time.Second,
		HeartbeatInterval:     DefaultHeartbeatInterval,
		CommandTimeout:        DefaultCommandTimeout,
		InBandStreamHeartbeat: true,
		RetryConnectErrors:    true,
	}
}

// TrackedPullWorkerDefaults returns the baseline PullWorkerConfig for standalone container workers
// that renew active_leases on each poll cycle (1 concurrent session, 5s poll backoff, and 2m command timeout).
func TrackedPullWorkerDefaults() PullWorkerConfig {
	return PullWorkerConfig{
		MaxConcurrent:     1,
		PollInterval:      DefaultPollBackoff,
		LeaseTTL:          DefaultLeaseTTL,
		CommandTimeout:    DefaultCommandTimeout,
		TrackActiveLeases: true,
	}
}

type activeWorkerSession struct {
	interactionID string
	leaseToken    string
	cancel        context.CancelFunc
}

// PullWorker leases pending interactions from the control plane and executes tools and hooks over bidirectional streams.
type PullWorker struct {
	cfg               PullWorkerConfig
	client            EnvironmentClient
	tools             *ToolDispatcher
	hooks             HookHandler
	observer          Observer
	workerID          string
	maxConcurrent     int
	pollInterval      time.Duration
	leaseTTL          time.Duration
	heartbeatInterval time.Duration
	maxReconnects     int
	logger            *log.Logger

	mu             sync.Mutex
	environmentID  string
	environmentKey string
	activeSessions map[string]*activeWorkerSession
	slotReleasedCh chan struct{}
}

// NewPullWorker constructs a PullWorker from cfg.
func NewPullWorker(cfg PullWorkerConfig) *PullWorker {
	workerID := strings.TrimSpace(cfg.WorkerID)
	if workerID == "" {
		workerID = DefaultRuntimeID("worker")
	}
	maxConcurrent := cfg.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	hbInterval := cfg.HeartbeatInterval
	if hbInterval <= 0 && cfg.InBandStreamHeartbeat {
		hbInterval = DefaultHeartbeatInterval
	}
	tools := cfg.Tools
	if tools == nil {
		tools = NewToolDispatcher(ToolDispatcherConfig{
			FS:             cfg.FS,
			Shell:          cfg.Shell,
			DisableBash:    cfg.DisableBash,
			CommandTimeout: cmp.Or(cfg.CommandTimeout, DefaultCommandTimeout),
		})
	}
	maxReconnects := cfg.MaxReconnectAttempts
	if maxReconnects <= 0 {
		maxReconnects = DefaultMaxStreamReconnects
	}
	if cfg.NoRetries {
		maxReconnects = 0
	}
	obs := cfg.Observer
	if obs == nil {
		obs = NopObserver{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags)
	}

	return &PullWorker{
		cfg:               cfg,
		client:            cfg.Client,
		tools:             tools,
		hooks:             cfg.Hooks,
		observer:          obs,
		workerID:          workerID,
		maxConcurrent:     maxConcurrent,
		pollInterval:      pollInterval,
		leaseTTL:          leaseTTL,
		heartbeatInterval: hbInterval,
		maxReconnects:     maxReconnects,
		logger:            logger,
		environmentID:     strings.TrimSpace(cfg.EnvironmentID),
		environmentKey:    strings.TrimSpace(cfg.EnvironmentKey),
		activeSessions:    make(map[string]*activeWorkerSession),
		slotReleasedCh:    make(chan struct{}, 1),
	}
}

// EnvironmentID returns the worker's current environment identifier.
func (w *PullWorker) EnvironmentID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.environmentID
}

// EnvironmentKey returns the worker's current environment key.
func (w *PullWorker) EnvironmentKey() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.environmentKey
}

func (w *PullWorker) isNonRetryable(err error) bool {
	if IsNonRetryableError(err) {
		return true
	}
	return w.cfg.NonRetryableCheck != nil && w.cfg.NonRetryableCheck(err)
}

// ServeInteraction validates lease identifiers and executes a single pre-leased interaction session.
func (w *PullWorker) ServeInteraction(ctx context.Context, lease LeasedInteraction) error {
	interactionID := strings.TrimSpace(lease.InteractionID)
	if interactionID == "" {
		return &PathError{Kind: PathErrInvalidArgument, Message: "interaction_id is required"}
	}
	if !IsValidIdentifier(interactionID) {
		return &PathError{Kind: PathErrInvalidArgument, Message: "interaction_id contains invalid characters"}
	}
	if envID := strings.TrimSpace(lease.EnvironmentID); envID != "" && !IsValidIdentifier(envID) {
		return &PathError{Kind: PathErrInvalidArgument, Message: "environment_id contains invalid characters"}
	}
	lease.InteractionID = interactionID
	return w.ExecuteLease(ctx, &lease)
}

// ServeLeases executes each pre-leased interaction sequentially, logging attachment and completion.
func (w *PullWorker) ServeLeases(ctx context.Context, leases []*LeasedInteraction) error {
	for _, lease := range leases {
		if lease == nil {
			continue
		}
		w.logger.Printf("[%s] Attached interaction session", lease.InteractionID)
		if err := w.ExecuteLease(ctx, lease); err != nil {
			return err
		}
		w.logger.Printf("[%s] Completed interaction session", lease.InteractionID)
	}
	return nil
}

// Run executes the pull-mode worker loop until ctx is canceled or a fatal non-retryable error occurs.
func (w *PullWorker) Run(ctx context.Context) error {
	if w.cfg.TrackActiveLeases {
		return w.runTrackedLoop(ctx)
	}
	return RunLeasePollLoop(ctx, LeasePollLoopConfig{
		Client:            w.client,
		CallerID:          w.workerID,
		EnvironmentID:     w.EnvironmentID(),
		EnvironmentKey:    w.EnvironmentKey(),
		MaxSlots:          w.maxConcurrent,
		PollInterval:      w.pollInterval,
		NoRetries:         w.cfg.NoRetries,
		NonRetryableCheck: w.isNonRetryable,
		Logger:            w.logger,
		Observer:          w.observer,
		ErrLabel:          "LeaseInteractions error",
		StartMsg:          fmt.Sprintf("Worker %s polling (maxConcurrent=%d)", w.workerID, w.maxConcurrent),
	}, func(ctx context.Context, item *LeasedInteraction) {
		w.logger.Printf("[%s] Claimed interaction lease (env=%s)", item.InteractionID, cmp.Or(item.EnvironmentID, "default"))
		if err := w.ExecuteLease(ctx, item); err != nil && ctx.Err() == nil {
			w.logger.Printf("[%s] session ended with error: %v", item.InteractionID, err)
			return
		}
		if ctx.Err() == nil {
			w.logger.Printf("[%s] Completed interaction session", item.InteractionID)
		}
	})
}

func (w *PullWorker) runTrackedLoop(ctx context.Context) error {
	if w.cfg.RegisterEnvironment != nil && w.EnvironmentKey() == "" {
		envID, envKey, err := w.cfg.RegisterEnvironment(ctx)
		if err != nil {
			return fmt.Errorf("failed to register environment on startup: %w", err)
		}
		w.mu.Lock()
		w.environmentID = envID
		w.environmentKey = envKey
		w.mu.Unlock()
		w.logger.Printf("PullWorker registered environment %q", envID)
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()

	if w.cfg.DirectInteractionID != "" {
		w.startTrackedSession(loopCtx, &wg, LeasedInteraction{
			InteractionID:  w.cfg.DirectInteractionID,
			EnvironmentID:  w.EnvironmentID(),
			LeaseToken:     w.cfg.DirectLeaseToken,
			EnvironmentKey: w.EnvironmentKey(),
		})
		if w.EnvironmentKey() == "" {
			wg.Wait()
			return nil
		}
	}

	backoff := w.pollInterval
	consecutiveErrors := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		nextBackoff, err := w.leaseTrackedOnce(loopCtx, &wg)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if w.isNonRetryable(err) || w.cfg.NoRetries {
				return err
			}
			consecutiveErrors++
			nextBackoff = RetryBackoff(w.pollInterval, consecutiveErrors)
			w.logger.Printf("PullWorker lease cycle failed (retrying in %v): %v", nextBackoff, err)
		} else {
			consecutiveErrors = 0
		}
		if nextBackoff <= 0 {
			nextBackoff = backoff
		}

		select {
		case <-ctx.Done():
			return nil
		case <-w.slotReleasedCh:
		case <-time.After(nextBackoff):
		}
	}
}

func (w *PullWorker) leaseTrackedOnce(ctx context.Context, wg *sync.WaitGroup) (time.Duration, error) {
	w.mu.Lock()
	envID := w.environmentID
	envKey := w.environmentKey
	activeLeases := make([]LeaseEntry, 0, len(w.activeSessions))
	for id, sess := range w.activeSessions {
		activeLeases = append(activeLeases, LeaseEntry{
			InteractionID: id,
			LeaseToken:    sess.leaseToken,
		})
	}
	availSlots := max(w.maxConcurrent-len(w.activeSessions), 0)
	w.mu.Unlock()

	if availSlots == 0 && len(activeLeases) == 0 {
		return w.pollInterval, nil
	}

	leaseRes, err := w.client.LeaseInteractions(ctx, &LeaseInteractionsRequest{
		EnvironmentID:      envID,
		EnvironmentKey:     envKey,
		WorkerID:           w.workerID,
		ActiveLeases:       activeLeases,
		MaxNewInteractions: int32(availSlots),
		SendZeroMaxNew:     availSlots == 0,
		RequestedLeaseTTL:  w.leaseTTL,
		Labels:             w.cfg.Labels,
	})
	if err != nil {
		w.observer.LeasePolled(0, err)
		return 0, err
	}
	w.observer.LeasePolled(len(leaseRes.Leases), nil)

	granted := make(map[string]LeasedInteraction, len(leaseRes.Leases))
	for _, lease := range leaseRes.Leases {
		granted[lease.InteractionID] = lease
	}

	w.mu.Lock()
	for id, sess := range w.activeSessions {
		if updated, ok := granted[id]; ok {
			if updated.LeaseToken != "" {
				sess.leaseToken = updated.LeaseToken
			}
			continue
		}
		if sess.leaseToken != "" {
			w.logger.Printf("PullWorker lease lost for interaction %q; canceling local execution", id)
			sess.cancel()
		}
	}
	w.mu.Unlock()

	if availSlots > 0 {
		for _, lease := range leaseRes.Leases {
			if lease.InteractionID != "" {
				w.startTrackedSession(ctx, wg, lease)
			}
		}
	}
	return leaseRes.PollBackoff, nil
}

func (w *PullWorker) startTrackedSession(parentCtx context.Context, wg *sync.WaitGroup, lease LeasedInteraction) {
	w.mu.Lock()
	if _, exists := w.activeSessions[lease.InteractionID]; exists || len(w.activeSessions) >= w.maxConcurrent {
		w.mu.Unlock()
		return
	}
	sessCtx, cancel := context.WithCancel(parentCtx)
	w.activeSessions[lease.InteractionID] = &activeWorkerSession{
		interactionID: lease.InteractionID,
		leaseToken:    lease.LeaseToken,
		cancel:        cancel,
	}
	w.mu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			cancel()
			w.mu.Lock()
			delete(w.activeSessions, lease.InteractionID)
			w.mu.Unlock()
			select {
			case w.slotReleasedCh <- struct{}{}:
			default:
			}
		}()
		cp := lease
		if err := w.ExecuteLease(sessCtx, &cp); err != nil && sessCtx.Err() == nil {
			w.logger.Printf("PullWorker session for interaction %q ended with error: %v", lease.InteractionID, err)
		}
	}()
}

type sessionState struct {
	interactionID string
	mu            sync.Mutex
	lastAckSeq    int64
	nextClientSeq int64
	executedCalls map[string]*EventPayload
}

func (s *sessionState) ackSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAckSeq
}

// ExecuteLease attaches to lease's bidirectional interaction stream, handling reconnects, tools, hooks, and Yield.
func (w *PullWorker) ExecuteLease(ctx context.Context, lease *LeasedInteraction) (retErr error) {
	if lease == nil {
		return &PathError{Kind: PathErrInvalidArgument, Message: "lease is required"}
	}
	w.observer.InteractionStarted(lease.InteractionID)
	defer func() {
		w.observer.InteractionFinished(lease.InteractionID, retErr)
	}()

	state := &sessionState{
		interactionID: lease.InteractionID,
		nextClientSeq: 1,
		executedCalls: make(map[string]*EventPayload),
	}

	envKey := cmp.Or(lease.EnvironmentKey, w.EnvironmentKey())
	envID := cmp.Or(lease.EnvironmentID, w.EnvironmentID())
	var reqHB time.Duration
	if !w.cfg.InBandStreamHeartbeat {
		reqHB = cmp.Or(lease.HeartbeatInterval, w.heartbeatInterval)
		if reqHB <= 0 && envKey == "" && lease.LeaseToken != "" {
			reqHB = DefaultHeartbeatInterval
		}
	}

	for attempt := 0; attempt <= w.maxReconnects; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		leaseToken := lease.LeaseToken
		w.mu.Lock()
		if sess, ok := w.activeSessions[lease.InteractionID]; ok && sess.leaseToken != "" {
			leaseToken = sess.leaseToken
		}
		w.mu.Unlock()

		ack := state.ackSeq()
		stream, err := w.client.ConnectInteraction(ctx, &ConnectInteractionRequest{
			InteractionID:     lease.InteractionID,
			EnvironmentID:     envID,
			EnvironmentKey:    envKey,
			LeaseToken:        leaseToken,
			WorkerID:          w.workerID,
			ClientID:          DefaultEnvironmentClientID,
			NextOutputSeqNum:  ack + 1,
			AckOutputSeqNum:   ack,
			HeartbeatInterval: reqHB,
		})
		if err != nil {
			if !w.cfg.RetryConnectErrors || w.isNonRetryable(err) || attempt >= w.maxReconnects {
				if !w.cfg.RetryConnectErrors {
					return fmt.Errorf("ConnectInteraction(%q) failed: %w", lease.InteractionID, err)
				}
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(RetryBackoff(200*time.Millisecond, attempt+1)):
				continue
			}
		}

		reconnect, runErr := w.consumeStream(ctx, stream, state)
		_ = stream.Close()
		if w.maxReconnects > 0 && state.ackSeq() > ack {
			attempt = -1
		}
		if runErr != nil {
			if !w.cfg.RetryConnectErrors || w.isNonRetryable(runErr) || attempt >= w.maxReconnects {
				return runErr
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(RetryBackoff(200*time.Millisecond, max(attempt+1, 1))):
				continue
			}
		}
		if !reconnect {
			return nil
		}
	}
	return fmt.Errorf("exceeded max stream reconnect attempts (%d) for interaction %q", w.maxReconnects, lease.InteractionID)
}

// classify reports whether handleServerEvent answers ev (a function call, a tool call step, or a
// hook request when hooks are configured) and whether that call is a shell command.
func (w *PullWorker) classify(ev *ServerEvent) (call, command bool) {
	p := ev.Payload
	switch {
	case p == nil:
		return false, false
	case p.FunctionCall != nil:
		return true, isShellTool(p.FunctionCall.Name)
	case p.Step != nil && p.Step.ToolCall != nil && p.Step.ToolCall.FunctionCall != nil:
		return true, isShellTool(p.Step.ToolCall.FunctionCall.Name)
	}
	return p.CallHookRequest != nil && w.hooks != nil, false
}

func (w *PullWorker) consumeStream(ctx context.Context, stream InteractionStream, state *sessionState) (reconnect bool, err error) {
	var sendMu sync.Mutex
	sendBatch := func(sendCtx context.Context, batch *ClientEventBatch) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(sendCtx, batch)
	}
	closeSend := func() error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.CloseSend()
	}

	stopHeartbeat := func() {}
	if w.cfg.InBandStreamHeartbeat {
		hbCtx, cancelHB := context.WithCancel(ctx)
		hbDone := make(chan struct{})
		go func() {
			defer close(hbDone)
			ticker := time.NewTicker(w.heartbeatInterval)
			defer ticker.Stop()
			for {
				select {
				case <-hbCtx.Done():
					return
				case <-ticker.C:
					_ = sendBatch(hbCtx, &ClientEventBatch{AckOutputSeqNum: state.ackSeq()})
				}
			}
		}()
		stopHeartbeat = func() {
			cancelHB()
			<-hbDone
		}
		defer stopHeartbeat()
	}

	// A batch whose calls are all shell commands is answered on its own goroutine, so that a long
	// command does not hold up the batches behind it. Every other batch is answered on this loop,
	// so that file calls and hooks keep the order in which they arrive; they do not wait for a
	// command that is still running. A command runs on ctx and runs to completion whatever happens
	// to the stream: when the server replays its call after a reconnect, it is answered from the
	// replay cache instead of running twice.
	var (
		wg       sync.WaitGroup
		slots    = make(chan struct{}, maxConcurrentBatches)
		recvSeq  = state.ackSeq() // highest ServerEvent.SeqNum received; guarded by state.mu
		inFlight []int64          // recvSeq before each batch not yet answered, oldest first; guarded by state.mu
		sendErr  error            // first failed send of an answer, which ends the stream; guarded by sendMu
	)
	recvCtx, stopRecv := context.WithCancel(ctx)
	defer func() {
		wg.Wait()
		stopRecv()
		// A send that failed is reported, so that a stream does not end well with a result
		// undelivered. The loop's own reason comes first: a reconnect that the server asked for,
		// or an error of Recv other than the cancellation that the failed send caused.
		if sendErr != nil && !reconnect && (err == nil || errors.Is(err, context.Canceled) && ctx.Err() == nil) {
			err = sendErr
		}
	}()

	// answer runs the calls of batch and sends their results. Client sequence numbers are assigned
	// and sent under sendMu, so that they increase on the wire. The acknowledgement stops before
	// the oldest batch not yet answered: the server would not replay a call that it covered.
	answer := func(batch *ServerEventBatch, floor int64) error {
		var payloads []*EventPayload
		for _, ev := range batch.Events {
			if ev == nil {
				continue
			}
			if respPayload := w.handleServerEvent(ctx, ev, state); respPayload != nil {
				payloads = append(payloads, respPayload)
			}
		}

		sendMu.Lock()
		defer sendMu.Unlock()
		if sendErr != nil {
			return sendErr
		}
		state.mu.Lock()
		// Batches without numbered events share a floor; removing either one is the same.
		i := slices.Index(inFlight, floor)
		inFlight = slices.Delete(inFlight, i, i+1)
		pendingAck := recvSeq
		if len(inFlight) > 0 {
			pendingAck = inFlight[0]
		}
		ackUpdated := pendingAck > state.lastAckSeq
		startClientSeq := state.nextClientSeq
		var outEvents []*ClientEvent
		for _, respPayload := range payloads {
			outEvents = append(outEvents, &ClientEvent{
				SeqNum:          state.nextClientSeq,
				TimestampMicros: time.Now().UnixMicro(),
				Payload:         respPayload,
			})
			state.nextClientSeq++
		}
		state.mu.Unlock()

		if len(outEvents) == 0 && !ackUpdated {
			return nil
		}
		if err := sendClientEventsChunked(ctx, stream.Send, pendingAck, outEvents, startClientSeq, state); err != nil {
			sendErr = err
			stopRecv()
			return err
		}
		state.mu.Lock()
		state.lastAckSeq = pendingAck
		state.mu.Unlock()
		return nil
	}

	for {
		batch, err := stream.Recv(recvCtx)
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		if batch.InteractionReconnected != nil {
			// The handshake renumbers client events. It normally comes first; if batches are
			// running, their replies keep the numbers that precede it.
			wg.Wait()
			state.mu.Lock()
			if batch.InteractionReconnected.NextInputSeqNum > state.nextClientSeq {
				state.nextClientSeq = batch.InteractionReconnected.NextInputSeqNum
			}
			state.mu.Unlock()
		}

		state.mu.Lock()
		nextSeq := state.nextClientSeq
		idle := len(inFlight) == 0
		floor := recvSeq
		var calls int64
		commands := true // whether every call of the batch is a shell command
		for _, ev := range batch.Events {
			if ev == nil {
				continue
			}
			recvSeq = max(recvSeq, ev.SeqNum)
			if call, command := w.classify(ev); call {
				calls++
				commands = commands && command
			}
		}
		inFlight = append(inFlight, floor)
		state.mu.Unlock()

		// A Yield ends the stream when this worker has nothing left to send: no batch is still
		// running, and the batch has no calls or NextInputSeqNum already counts their replies (a
		// replay). Otherwise replies are still to come: the server acts on them and yields again.
		disconnect := batch.Yield != nil && idle && (calls == 0 || batch.Yield.NextInputSeqNum >= nextSeq+calls)
		// A batch that ends the stream is answered here, after the batches still running.
		last := batch.InteractionCompleted != nil || batch.ReconnectionRequired != nil || disconnect
		if calls > 0 && commands && !last {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				_ = answer(batch, floor)
			})
			continue
		}
		if last {
			wg.Wait()
		}
		// A server that asks for a new stream may already have closed this one: a result that
		// cannot be sent is then answered from the replay cache after the reconnect.
		if err := answer(batch, floor); err != nil && batch.ReconnectionRequired == nil {
			return false, err
		}

		if batch.InteractionCompleted != nil {
			stopHeartbeat()
			_ = closeSend()
			return false, nil
		}
		if batch.ReconnectionRequired != nil {
			return true, nil
		}
		if disconnect {
			stopHeartbeat()
			_ = sendBatch(ctx, &ClientEventBatch{
				AckOutputSeqNum: state.ackSeq(),
				Disconnect:      &DisconnectEvent{},
			})
			_ = closeSend()
			drainCtx, cancelDrain := context.WithTimeout(ctx, 2*time.Second)
			defer cancelDrain()
			_, _ = stream.Recv(drainCtx)
			return false, nil
		}
	}
}

func (w *PullWorker) handleServerEvent(ctx context.Context, ev *ServerEvent, state *sessionState) *EventPayload {
	if ev.Payload == nil {
		return nil
	}

	if fc := ev.Payload.FunctionCall; fc != nil {
		callKey := "fn:" + cmp.Or(fc.CallID, fmt.Sprintf("seq-%d", ev.SeqNum))
		if cached := w.loadCachedCall(state, callKey); cached != nil {
			return cached
		}
		w.logger.Printf("[%s] Executing function %s", state.interactionID, fc.Name)
		resMap, isErr := w.tools.Dispatch(ctx, fc.Name, fc.Arguments)
		out := &EventPayload{
			FunctionResult: &FunctionResultEvent{
				CallID:  fc.CallID,
				Name:    fc.Name,
				IsError: isErr,
				Result:  resMap,
			},
		}
		if exceedsMaxToolResultWire(out) {
			out = &EventPayload{
				FunctionResult: &FunctionResultEvent{
					CallID:  fc.CallID,
					Name:    fc.Name,
					IsError: true,
					Result: map[string]any{
						"error": fmt.Sprintf("tool %q result exceeds maximum frame size (%d bytes); narrow the query or specify start_line and end_line", fc.Name, MaxGRPCFrameBytes),
					},
				},
			}
		}
		w.storeCachedCall(state, callKey, out)
		return out
	}

	if ev.Payload.Step != nil && ev.Payload.Step.ToolCall != nil && ev.Payload.Step.ToolCall.FunctionCall != nil {
		tc := ev.Payload.Step.ToolCall
		fnCall := tc.FunctionCall
		callKey := "step:" + cmp.Or(tc.ID, fmt.Sprintf("seq-%d", ev.SeqNum))
		if cached := w.loadCachedCall(state, callKey); cached != nil {
			return cached
		}
		w.logger.Printf("[%s] Executing tool %s", state.interactionID, fnCall.Name)
		resMap, isErr := w.tools.Dispatch(ctx, fnCall.Name, fnCall.Arguments)
		out := &EventPayload{
			Step: &Step{
				ToolResult: &ToolResultStep{
					CallID: tc.ID,
					FunctionResult: &FunctionResultStep{
						Name:    fnCall.Name,
						IsError: isErr,
						Result:  resMap,
					},
				},
			},
		}
		if exceedsMaxToolResultWire(out) {
			out = &EventPayload{
				Step: &Step{
					ToolResult: &ToolResultStep{
						CallID: tc.ID,
						FunctionResult: &FunctionResultStep{
							Name:    fnCall.Name,
							IsError: true,
							Result: map[string]any{
								"error": fmt.Sprintf("tool %q result exceeds maximum frame size (%d bytes); narrow the query or specify start_line and end_line", fnCall.Name, MaxGRPCFrameBytes),
							},
						},
					},
				},
			}
		}
		w.storeCachedCall(state, callKey, out)
		return out
	}

	if hr := ev.Payload.CallHookRequest; hr != nil && w.hooks != nil {
		callKey := "hook:" + cmp.Or(hr.RequestID, fmt.Sprintf("seq-%d", ev.SeqNum))
		if cached := w.loadCachedCall(state, callKey); cached != nil {
			return cached
		}
		resp, err := w.hooks.CallHook(ctx, hr)
		if err != nil {
			resp = &CallHookResponse{
				RequestID:    hr.RequestID,
				ErrorMessage: err.Error(),
			}
		} else if resp == nil {
			resp = &CallHookResponse{
				RequestID:   hr.RequestID,
				EmptyResult: true,
			}
		}
		out := &EventPayload{CallHookResponse: resp}
		if exceedsMaxToolResultWire(out) {
			out = &EventPayload{
				CallHookResponse: &CallHookResponse{
					RequestID:    hr.RequestID,
					ErrorMessage: fmt.Sprintf("hook %q response exceeds maximum frame size (%d bytes)", hr.Name, MaxGRPCFrameBytes),
				},
			}
		}
		w.storeCachedCall(state, callKey, out)
		return out
	}

	return nil
}

func sendClientEventsChunked(
	ctx context.Context,
	sendBatch func(context.Context, *ClientEventBatch) error,
	pendingAck int64,
	outEvents []*ClientEvent,
	startClientSeq int64,
	state *sessionState,
) error {
	if len(outEvents) <= 1 || !exceedsClientBatchWire(&ClientEventBatch{
		AckOutputSeqNum: pendingAck,
		Events:          outEvents,
	}) {
		if err := sendBatch(ctx, &ClientEventBatch{
			AckOutputSeqNum: pendingAck,
			Events:          outEvents,
		}); err != nil {
			state.mu.Lock()
			state.nextClientSeq = startClientSeq
			state.mu.Unlock()
			return err
		}
		return nil
	}
	for i := 0; i < len(outEvents); {
		end := i + 1
		for end < len(outEvents) && !exceedsClientBatchWire(&ClientEventBatch{
			AckOutputSeqNum: pendingAck,
			Events:          outEvents[i : end+1],
		}) {
			end++
		}
		if err := sendBatch(ctx, &ClientEventBatch{
			AckOutputSeqNum: pendingAck,
			Events:          outEvents[i:end],
		}); err != nil {
			state.mu.Lock()
			state.nextClientSeq = outEvents[i].SeqNum
			state.mu.Unlock()
			return err
		}
		i = end
	}
	return nil
}

func callHookResponseWireBytes(resp *CallHookResponse) int {
	if resp == nil {
		return 0
	}
	if len(resp.RawWire) > 0 {
		return len(resp.RawWire) + len(resp.RequestID)
	}
	return len(resp.RequestID) + len(resp.ErrorMessage)
}

const callHookProtoOverheadBytes = 64

func exceedsClientBatchWire(batch *ClientEventBatch) bool {
	if batch == nil {
		return false
	}
	var hookBytes int
	hasNonHook := batch.ReconnectInteraction != nil || batch.Disconnect != nil
	for _, ev := range batch.Events {
		if ev == nil || ev.Payload == nil {
			continue
		}
		if ev.Payload.CallHookResponse != nil {
			hookBytes += callHookResponseWireBytes(ev.Payload.CallHookResponse) + callHookProtoOverheadBytes
			if hookBytes > MaxGRPCFrameBytes {
				return true
			}
		} else {
			hasNonHook = true
		}
	}
	if !hasNonHook {
		return hookBytes > MaxGRPCFrameBytes
	}
	rawJSON, err := MarshalClientEventBatchJSON(batch)
	return err != nil || hookBytes+len(rawJSON) > MaxGRPCFrameBytes
}

func (w *PullWorker) loadCachedCall(state *sessionState, key string) *EventPayload {
	state.mu.Lock()
	defer state.mu.Unlock()
	if cached, ok := state.executedCalls[key]; ok {
		return cached.Clone()
	}
	return nil
}

func (w *PullWorker) storeCachedCall(state *sessionState, key string, payload *EventPayload) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.executedCalls[key] = payload.Clone()
}

func exceedsMaxToolResultWire(payload *EventPayload) bool {
	if payload == nil {
		return false
	}
	if payload.CallHookResponse != nil {
		return callHookResponseWireBytes(payload.CallHookResponse) > MaxToolResultWireBytes
	}
	rawJSON, err := MarshalClientEventBatchJSON(&ClientEventBatch{
		Events: []*ClientEvent{{Payload: payload}},
	})
	return err != nil || len(rawJSON) > MaxToolResultWireBytes
}
