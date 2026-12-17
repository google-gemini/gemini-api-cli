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
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type scriptedStream struct {
	mu       sync.Mutex
	sent     []*ClientEventBatch
	recvFn   func(call int) (*ServerEventBatch, error)
	sendFn   func(call int, batch *ClientEventBatch) error
	recvCall int
	sendCall int
	closed   bool
}

func (s *scriptedStream) Send(_ context.Context, batch *ClientEventBatch) error {
	s.mu.Lock()
	s.sendCall++
	call := s.sendCall
	s.sent = append(s.sent, batch)
	fn := s.sendFn
	s.mu.Unlock()
	if fn != nil {
		return fn(call, batch)
	}
	return nil
}

func (s *scriptedStream) Recv(ctx context.Context) (*ServerEventBatch, error) {
	s.mu.Lock()
	s.recvCall++
	call := s.recvCall
	fn := s.recvFn
	s.mu.Unlock()
	if fn != nil {
		return fn(call)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *scriptedStream) CloseSend() error { return nil }

func (s *scriptedStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

type fakeEnvClient struct {
	leaseFn   func(ctx context.Context, req *LeaseInteractionsRequest) (*LeaseInteractionsResult, error)
	connectFn func(ctx context.Context, req *ConnectInteractionRequest) (InteractionStream, error)
}

func (f *fakeEnvClient) LeaseInteractions(ctx context.Context, req *LeaseInteractionsRequest) (*LeaseInteractionsResult, error) {
	return f.leaseFn(ctx, req)
}

func (f *fakeEnvClient) ConnectInteraction(ctx context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
	return f.connectFn(ctx, req)
}

type hookHandlerFunc func(ctx context.Context, req *CallHookRequest) (*CallHookResponse, error)

func (f hookHandlerFunc) CallHook(ctx context.Context, req *CallHookRequest) (*CallHookResponse, error) {
	return f(ctx, req)
}

type recordingObserver struct {
	mu                  sync.Mutex
	leasePolledCounts   []int
	leasePolledErrs     []error
	interactionStarted  []string
	interactionFinished []string
	workerProvisioned   []bool
	handoffStatuses     []string
}

func (o *recordingObserver) LeasePolled(leasedCount int, err error) {
	o.mu.Lock()
	o.leasePolledCounts = append(o.leasePolledCounts, leasedCount)
	o.leasePolledErrs = append(o.leasePolledErrs, err)
	o.mu.Unlock()
}

func (o *recordingObserver) InteractionStarted(interactionID string) {
	o.mu.Lock()
	o.interactionStarted = append(o.interactionStarted, interactionID)
	o.mu.Unlock()
}

func (o *recordingObserver) InteractionFinished(interactionID string, _ error) {
	o.mu.Lock()
	o.interactionFinished = append(o.interactionFinished, interactionID)
	o.mu.Unlock()
}

func (o *recordingObserver) WorkerProvisioned(shared bool, _ error) {
	o.mu.Lock()
	o.workerProvisioned = append(o.workerProvisioned, shared)
	o.mu.Unlock()
}

func (o *recordingObserver) HandoffFinished(status string) {
	o.mu.Lock()
	o.handoffStatuses = append(o.handoffStatuses, status)
	o.mu.Unlock()
}

func TestPullWorkerReconnectReplayHooksYieldAndOversizedResult(t *testing.T) {
	var toolCalls atomic.Int32
	var fnCalls atomic.Int32
	var hookCalls atomic.Int32
	var connectReqs []*ConnectInteractionRequest
	var attempt3Stream, attempt4Stream *scriptedStream
	var mu sync.Mutex

	tools := NewToolDispatcher(ToolDispatcherConfig{
		ShellExec: func(_ context.Context, cmd, _ string, _ time.Duration) (string, string, int, error) {
			if cmd == "huge" {
				return strings.Repeat("Z", MaxToolResultWireBytes+8192), "", 0, nil
			}
			if cmd == "fn_once" {
				fnCalls.Add(1)
				return "fn:" + cmd, "", 0, nil
			}
			toolCalls.Add(1)
			return "ran:" + cmd, "", 0, nil
		},
	})

	var attempt atomic.Int32
	client := &fakeEnvClient{
		connectFn: func(_ context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
			mu.Lock()
			reqCopy := *req
			connectReqs = append(connectReqs, &reqCopy)
			mu.Unlock()

			switch attempt.Add(1) {
			case 1:
				// Attempt 1: transient connect error -> retried because RetryConnectErrors=true.
				return nil, errors.New("transient dial error")
			case 2:
				// Attempt 2: delivers empty payload + FunctionCall("fc_once") + Step.ToolCall("call_1"), Send fails -> rolls back seq while caching both!
				return &scriptedStream{
					sendFn: func(call int, _ *ClientEventBatch) error {
						if call == 1 {
							return errors.New("broken pipe during tool reply")
						}
						return nil
					},
					recvFn: func(call int) (*ServerEventBatch, error) {
						if call == 1 {
							return &ServerEventBatch{
								Events: []*ServerEvent{
									nil,
									{Payload: nil},
									{SeqNum: 1, Payload: &EventPayload{}},
									{SeqNum: 1, Payload: &EventPayload{Step: &Step{}}},
									{SeqNum: 1, Payload: &EventPayload{Step: &Step{ToolCall: &ToolCallStep{ID: "no_fn"}}}},
									{
										SeqNum: 2,
										Payload: &EventPayload{
											FunctionCall: &FunctionCallEvent{
												CallID:    "fi_once",
												Name:      "execute_bash",
												Arguments: map[string]any{"command": "fn_once"},
											},
										},
									},
									{
										SeqNum: 3,
										Payload: &EventPayload{
											Step: &Step{
												ToolCall: &ToolCallStep{
													ID:           "call_1",
													FunctionCall: &FunctionCallStep{Name: "execute_bash", Arguments: map[string]any{"command": "once"}},
												},
											},
										},
									},
								},
							}, nil
						}
						return nil, io.EOF
					},
				}, nil
			case 3:
				// Attempt 3:
				// - Call 1: ack-only event (SeqNum=1, Payload=nil).
				// - Call 2: replays "fi_once" (SeqNum=2) and "call_1" (SeqNum=3) verifying rolled-back client seq 1 & 2.
				// - Call 3: InteractionReconnected{NextInputSeqNum: 10} + CallHookRequest("hk_1") + FunctionCall("fi_big", "huge") + non-terminal Yield{NextInputSeqNum: 1}.
				// - Call 4: ReconnectionRequired.
				s := &scriptedStream{
					recvFn: func(call int) (*ServerEventBatch, error) {
						switch call {
						case 1:
							return &ServerEventBatch{
								Events: []*ServerEvent{
									{SeqNum: 1, Payload: nil},
								},
							}, nil
						case 2:
							return &ServerEventBatch{
								Events: []*ServerEvent{
									{
										SeqNum: 2,
										Payload: &EventPayload{
											FunctionCall: &FunctionCallEvent{
												CallID:    "fi_once",
												Name:      "execute_bash",
												Arguments: map[string]any{"command": "fn_once"},
											},
										},
									},
									{
										SeqNum: 3,
										Payload: &EventPayload{
											Step: &Step{
												ToolCall: &ToolCallStep{
													ID:           "call_1",
													FunctionCall: &FunctionCallStep{Name: "execute_bash", Arguments: map[string]any{"command": "once"}},
												},
											},
										},
									},
								},
							}, nil
						case 3:
							return &ServerEventBatch{
								InteractionReconnected: &InteractionReconnectedEvent{NextInputSeqNum: 10},
								Events: []*ServerEvent{
									{
										SeqNum: 4,
										Payload: &EventPayload{
											CallHookRequest: &CallHookRequest{RequestID: "hk_1", Name: "audit"},
										},
									},
									{
										SeqNum: 5,
										Payload: &EventPayload{
											FunctionCall: &FunctionCallEvent{
												CallID:    "fi_big",
												Name:      "execute_bash",
												Arguments: map[string]any{"command": "huge"},
											},
										},
									},
								},
								Yield: &YieldEvent{NextInputSeqNum: 1},
							}, nil
						case 4:
							return &ServerEventBatch{
								ReconnectionRequired: &ReconnectionRequiredEvent{},
							}, nil
						default:
							return nil, io.EOF
						}
					},
				}
				mu.Lock()
				attempt3Stream = s
				mu.Unlock()
				return s, nil
			default:
				// Attempt 4:
				// - Call 1: waits for at least one in-band heartbeat tick, replays hk_1 with SeqNum=0 (verifying len(outEvents) > 0 sends even when ackUpdated==false), and sends Yield{NextInputSeqNum: 15} (verifying batch.Yield.NextInputSeqNum >= nextSeq disconnects when len(outEvents) > 0).
				s := &scriptedStream{
					recvFn: func(call int) (*ServerEventBatch, error) {
						if call == 1 {
							time.Sleep(25 * time.Millisecond)
							return &ServerEventBatch{
								Events: []*ServerEvent{{
									SeqNum:  0,
									Payload: &EventPayload{CallHookRequest: &CallHookRequest{RequestID: "hk_1", Name: "audit"}},
								}},
								Yield: &YieldEvent{NextInputSeqNum: 15},
							}, nil
						}
						return nil, io.EOF
					},
				}
				mu.Lock()
				attempt4Stream = s
				mu.Unlock()
				return s, nil
			}
		},
	}

	obs := &recordingObserver{}
	worker := NewPullWorker(PullWorkerConfig{
		Client: client,
		Tools:  tools,
		Hooks: hookHandlerFunc(func(_ context.Context, req *CallHookRequest) (*CallHookResponse, error) {
			hookCalls.Add(1)
			return &CallHookResponse{RequestID: req.RequestID, EmptyResult: true}, nil
		}),
		Observer:              obs,
		EnvironmentKey:        "ek_w",
		WorkerID:              "w-1",
		RetryConnectErrors:    true,
		InBandStreamHeartbeat: true,
		HeartbeatInterval:     10 * time.Millisecond,
		Logger:                log.New(io.Discard, "", 0),
	})

	if err := worker.ServeInteraction(t.Context(), LeasedInteraction{
		InteractionID: "  int_replay  ",
		LeaseToken:    "tok_replay",
	}); err != nil {
		t.Fatalf("ServeInteraction() failed: %v", err)
	}

	if got := toolCalls.Load(); got != 1 {
		t.Errorf("side-effecting tool execution count = %d, want 1 (replay cache must prevent duplicate execution)", got)
	}
	if got := fnCalls.Load(); got != 1 {
		t.Errorf("FunctionCall execution count = %d, want 1 (replay cache must prevent duplicate execution)", got)
	}
	if got := hookCalls.Load(); got != 1 {
		t.Errorf("hook execution count = %d, want 1 (replay cache must prevent duplicate hook run)", got)
	}
	obs.mu.Lock()
	startedCopy := append([]string(nil), obs.interactionStarted...)
	obs.mu.Unlock()
	if len(startedCopy) != 1 || startedCopy[0] != "int_replay" {
		t.Errorf("observer.interactionStarted = %v, want [\"int_replay\"]", startedCopy)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(connectReqs) != 4 {
		t.Fatalf("len(connectReqs) = %d, want 4", len(connectReqs))
	}
	if connectReqs[0].InteractionID != "int_replay" || connectReqs[0].HeartbeatInterval != 0 {
		t.Errorf("attempt 1 req = %+v, want trimmed InteractionID and HeartbeatInterval=0 when InBandStreamHeartbeat=true", connectReqs[0])
	}
	// Attempt 3 followed failed Send on attempt 2, so AckOutputSeqNum must have rolled back to 0!
	if connectReqs[2].AckOutputSeqNum != 0 || connectReqs[2].NextOutputSeqNum != 1 {
		t.Errorf("attempt 3 seq after rolled-back Send = (ack=%d, next=%d), want (0, 1)", connectReqs[2].AckOutputSeqNum, connectReqs[2].NextOutputSeqNum)
	}
	// Attempt 4 followed acked seq 5, so AckOutputSeqNum=5, NextOutputSeqNum=6!
	if connectReqs[3].AckOutputSeqNum != 5 || connectReqs[3].NextOutputSeqNum != 6 {
		t.Errorf("attempt 4 seq = (ack=%d, next=%d), want (5, 6)", connectReqs[3].AckOutputSeqNum, connectReqs[3].NextOutputSeqNum)
	}

	// Inspect attempt3Stream sent batches:
	// - Batch 0 (or after any in-band heartbeat): ack-only batch with AckOutputSeqNum=1 and len(Events)==0.
	// - Replay batch: Events[0].SeqNum==1 (FunctionResult IsError=false), Events[1].SeqNum==2.
	// - Reconnected batch: Events[0].SeqNum==10 (CallHookResponse), Events[1].SeqNum==11 (FunctionResult IsError=true for oversized output).
	var sawAckOnly, sawRolledBackSeq, sawReconnectedSeqAndOversized bool
	for _, b := range attempt3Stream.sent {
		if b.AckOutputSeqNum == 1 && len(b.Events) == 0 && b.Disconnect == nil {
			sawAckOnly = true
		}
		if len(b.Events) == 2 && b.Events[0].SeqNum == 1 && b.Events[1].SeqNum == 2 {
			if b.Events[0].Payload != nil && b.Events[0].Payload.FunctionResult != nil && !b.Events[0].Payload.FunctionResult.IsError {
				sawRolledBackSeq = true
			}
		}
		if len(b.Events) == 2 && b.Events[0].SeqNum == 10 && b.Events[1].SeqNum == 11 {
			if b.Events[1].Payload != nil && b.Events[1].Payload.FunctionResult != nil && b.Events[1].Payload.FunctionResult.IsError {
				sawReconnectedSeqAndOversized = true
			}
		}
	}
	if !sawAckOnly || !sawRolledBackSeq || !sawReconnectedSeqAndOversized {
		t.Errorf("attempt3Stream.sent checks: ackOnly=%v rolledBackSeq=%v reconnectedSeqAndOversized=%v", sawAckOnly, sawRolledBackSeq, sawReconnectedSeqAndOversized)
	}

	var sawInBandHeartbeat, sawAttempt4HookReply, sawAttempt4Disconnect bool
	for _, b := range attempt4Stream.sent {
		if len(b.Events) == 0 && b.Disconnect == nil {
			sawInBandHeartbeat = true
		}
		if len(b.Events) == 1 && b.Events[0].Payload != nil && b.Events[0].Payload.CallHookResponse != nil {
			sawAttempt4HookReply = true
		}
		if b.Disconnect != nil {
			sawAttempt4Disconnect = true
		}
	}
	if !sawInBandHeartbeat || !sawAttempt4HookReply || !sawAttempt4Disconnect {
		t.Errorf("attempt4Stream.sent: sawInBandHeartbeat=%v sawAttempt4HookReply=%v sawAttempt4Disconnect=%v, want all true", sawInBandHeartbeat, sawAttempt4HookReply, sawAttempt4Disconnect)
	}
}

func TestPullWorkerValidationServeLeasesAndActiveLeaseRenewal(t *testing.T) {
	// 1. ServeInteraction identifier validation and NewPullWorker defaults.
	wVal := NewPullWorker(PullWorkerConfig{Logger: log.New(io.Discard, "", 0)})
	if !strings.HasPrefix(wVal.workerID, "worker-") || wVal.leaseTTL != DefaultLeaseTTL || wVal.maxConcurrent != 4 || wVal.pollInterval != 2*time.Second {
		t.Errorf("wVal defaults: workerID=%q leaseTTL=%v maxConcurrent=%d pollInterval=%v", wVal.workerID, wVal.leaseTTL, wVal.maxConcurrent, wVal.pollInterval)
	}
	wCustom := NewPullWorker(PullWorkerConfig{
		WorkerID: "custom-w",
		LeaseTTL: 9 * time.Second,
		Logger:   log.New(io.Discard, "", 0),
	})
	if wCustom.workerID != "custom-w" || wCustom.leaseTTL != 9*time.Second {
		t.Errorf("wCustom = (workerID=%q, leaseTTL=%v)", wCustom.workerID, wCustom.leaseTTL)
	}
	for _, bad := range []struct {
		lease   LeasedInteraction
		wantErr string
	}{
		{lease: LeasedInteraction{}, wantErr: "interaction_id is required"},
		{lease: LeasedInteraction{InteractionID: "a..b"}, wantErr: "interaction_id contains invalid characters"},
		{lease: LeasedInteraction{InteractionID: "int_ok", EnvironmentID: "bad/env"}, wantErr: "environment_id contains invalid characters"},
	} {
		if err := wVal.ServeInteraction(t.Context(), bad.lease); err == nil || !strings.Contains(err.Error(), bad.wantErr) {
			t.Errorf("ServeInteraction(%+v) = %v, want %q", bad.lease, err, bad.wantErr)
		}
	}

	// 2. ServeLeases, NoRetries with RetryConnectErrors=true, bounded recv retries, and HeartbeatInterval resolution.
	var connectCalls atomic.Int32
	var lastConnectHB time.Duration
	var nonInBandStream *scriptedStream
	errClient := &fakeEnvClient{
		connectFn: func(_ context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
			connectCalls.Add(1)
			lastConnectHB = req.HeartbeatInterval
			if req.InteractionID == "int_broken" {
				return nil, errors.New("stream broken")
			}
			if req.InteractionID == "int_recv_err" {
				callN := connectCalls.Load()
				return &scriptedStream{
					recvFn: func(int) (*ServerEventBatch, error) {
						if callN == 1 {
							return nil, errors.New("transient recv error 1")
						}
						return nil, errors.New("fatal custom recv error 2")
					},
				}, nil
			}
			var s *scriptedStream
			s = &scriptedStream{
				recvFn: func(call int) (*ServerEventBatch, error) {
					if call == 1 {
						if req.InteractionID == "int_hb_wait" {
							time.Sleep(25 * time.Millisecond)
						}
						if req.InteractionID == "int_yield_empty" {
							// Standalone Yield with NextInputSeqNum=0 (< nextSeq=5) and no outEvents -> must disconnect via len(outEvents)==0!
							return &ServerEventBatch{
								InteractionReconnected: &InteractionReconnectedEvent{NextInputSeqNum: 5},
								Yield:                  &YieldEvent{NextInputSeqNum: 0},
							}, nil
						}
						return &ServerEventBatch{
							InteractionCompleted: &InteractionCompletedEvent{
								Status: &RPCStatus{Code: 13, Message: "model failed"},
							},
						}, nil
					}
					if req.InteractionID == "int_yield_empty" {
						s.mu.Lock()
						disconnected := len(s.sent) > 0 && s.sent[len(s.sent)-1].Disconnect != nil
						s.mu.Unlock()
						if !disconnected {
							return nil, errors.New("standalone Yield did not send Disconnect")
						}
					}
					return nil, io.EOF
				},
			}
			nonInBandStream = s
			return s, nil
		},
	}
	wErr := NewPullWorker(PullWorkerConfig{
		Client:               errClient,
		NoRetries:            true,
		RetryConnectErrors:   true,
		MaxReconnectAttempts: 3,
		Logger:               log.New(io.Discard, "", 0),
	})
	if err := wErr.ServeLeases(t.Context(), []*LeasedInteraction{
		nil,
		{InteractionID: "int_done", LeaseToken: "tok"},
		{InteractionID: "int_yield_empty", LeaseToken: "tok_y"},
		{InteractionID: "int_broken", LeaseToken: "tok2"},
	}); err == nil || !strings.Contains(err.Error(), "stream broken") {
		t.Errorf("ServeLeases(int_done, int_yield_empty, int_broken) = %v, want stream broken error", err)
	}
	if got := connectCalls.Load(); got != 3 {
		t.Errorf("connectCalls = %d, want 3 (NoRetries=true must set maxReconnects=0)", got)
	}
	if lastConnectHB != DefaultHeartbeatInterval {
		t.Errorf("lastConnectHB(no envKey, with LeaseToken) = %v, want %v", lastConnectHB, DefaultHeartbeatInterval)
	}
	// With EnvironmentKey set and HeartbeatInterval=0, reqHB must be 0; with LeaseToken="" and envKey="", reqHB must be 0.
	_ = wErr.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_done", EnvironmentKey: "ek_set", LeaseToken: "tok"})
	if lastConnectHB != 0 {
		t.Errorf("lastConnectHB(with envKey) = %v, want 0", lastConnectHB)
	}
	_ = wErr.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_done"})
	if lastConnectHB != 0 {
		t.Errorf("lastConnectHB(without LeaseToken) = %v, want 0", lastConnectHB)
	}

	// Verify InBandStreamHeartbeat=false with HeartbeatInterval>0 passes HeartbeatInterval in ConnectInteractionRequest and does NOT run consumeStream ticker.
	wStreamHB := NewPullWorker(PullWorkerConfig{
		Client:                errClient,
		InBandStreamHeartbeat: false,
		HeartbeatInterval:     10 * time.Millisecond,
		NoRetries:             true,
		Logger:                log.New(io.Discard, "", 0),
	})
	if err := wStreamHB.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_hb_wait", EnvironmentKey: "ek"}); err != nil {
		t.Fatalf("wStreamHB.ExecuteLease() failed: %v", err)
	}
	if lastConnectHB != 10*time.Millisecond || len(nonInBandStream.sent) != 0 {
		t.Errorf("wStreamHB: lastConnectHB=%v sent=%d, want 10ms and 0 consumeStream sends", lastConnectHB, len(nonInBandStream.sent))
	}

	// Verify RetryConnectErrors=true with MaxReconnectAttempts=1 stops after 2 attempts on recv/connect error and returns the underlying error,
	// while RetryConnectErrors=false or custom NonRetryableCheck stops after 1 attempt.
	connectCalls.Store(0)
	wRecvRetry := NewPullWorker(PullWorkerConfig{
		Client:               errClient,
		RetryConnectErrors:   true,
		MaxReconnectAttempts: 1,
		Logger:               log.New(io.Discard, "", 0),
	})
	if err := wRecvRetry.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_recv_err", EnvironmentKey: "ek"}); err == nil || !strings.Contains(err.Error(), "fatal custom recv error 2") || connectCalls.Load() != 2 {
		t.Errorf("wRecvRetry.ExecuteLease(int_recv_err) = %v, connectCalls=%d, want fatal custom recv error 2 after 2 attempts", err, connectCalls.Load())
	}
	connectCalls.Store(0)
	if err := wRecvRetry.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_broken", EnvironmentKey: "ek"}); err == nil || !strings.Contains(err.Error(), "stream broken") || connectCalls.Load() != 2 {
		t.Errorf("wRecvRetry.ExecuteLease(int_broken) = %v, connectCalls=%d, want stream broken after 2 attempts", err, connectCalls.Load())
	}
	connectCalls.Store(0)
	wRecvNoRetry := NewPullWorker(PullWorkerConfig{
		Client:               errClient,
		RetryConnectErrors:   false,
		MaxReconnectAttempts: 3,
		Logger:               log.New(io.Discard, "", 0),
	})
	if err := wRecvNoRetry.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_recv_err", EnvironmentKey: "ek"}); err == nil || !strings.Contains(err.Error(), "transient recv error 1") || connectCalls.Load() != 1 {
		t.Errorf("wRecvNoRetry.ExecuteLease(int_recv_err) = %v, connectCalls=%d, want transient recv error 1 after 1 attempt", err, connectCalls.Load())
	}
	connectCalls.Store(0)
	if err := wRecvNoRetry.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_broken", EnvironmentKey: "ek"}); err == nil || !strings.Contains(err.Error(), `ConnectInteraction("int_broken") failed: stream broken`) || connectCalls.Load() != 1 {
		t.Errorf("wRecvNoRetry.ExecuteLease(int_broken) = %v, connectCalls=%d, want wrapped ConnectInteraction error after 1 attempt", err, connectCalls.Load())
	}
	connectCalls.Store(0)
	wRecvCustomNonRetry := NewPullWorker(PullWorkerConfig{
		Client:               errClient,
		RetryConnectErrors:   true,
		MaxReconnectAttempts: 3,
		NonRetryableCheck: func(err error) bool {
			return strings.Contains(err.Error(), "fatal custom recv")
		},
		Logger: log.New(io.Discard, "", 0),
	})
	if err := wRecvCustomNonRetry.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_recv_err", EnvironmentKey: "ek"}); err == nil || connectCalls.Load() != 2 {
		t.Errorf("wRecvCustomNonRetry.ExecuteLease() = %v, connectCalls=%d, want error after 2 attempts (attempt 1 retryable, attempt 2 non-retryable)", err, connectCalls.Load())
	}

	// Verify forward progress (advancing ackSeq) resets the reconnect attempt budget when MaxReconnectAttempts > 0,
	// and stalls still fail once consecutive unproductive reconnects exceed MaxReconnectAttempts.
	var progressAttempt atomic.Int64
	progressClient := &fakeEnvClient{
		connectFn: func(_ context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
			n := progressAttempt.Add(1)
			return &scriptedStream{
				recvFn: func(call int) (*ServerEventBatch, error) {
					if call > 1 {
						return nil, io.EOF
					}
					if req.InteractionID == "int_progress_complete" {
						if n <= 5 {
							return &ServerEventBatch{
								Events:               []*ServerEvent{{SeqNum: n}},
								ReconnectionRequired: &ReconnectionRequiredEvent{},
							}, nil
						}
						return &ServerEventBatch{
							Events:               []*ServerEvent{{SeqNum: n}},
							InteractionCompleted: &InteractionCompletedEvent{},
						}, nil
					}
					// For "int_progress_then_stall", advance on attempt 1, then stall (no new SeqNum) on subsequent reconnects.
					if n == 1 {
						return &ServerEventBatch{
							Events:               []*ServerEvent{{SeqNum: 1}},
							ReconnectionRequired: &ReconnectionRequiredEvent{},
						}, nil
					}
					return &ServerEventBatch{
						ReconnectionRequired: &ReconnectionRequiredEvent{},
					}, nil
				},
			}, nil
		},
	}
	wProgress := NewPullWorker(PullWorkerConfig{
		Client:               progressClient,
		MaxReconnectAttempts: 2,
		Logger:               log.New(io.Discard, "", 0),
	})
	if err := wProgress.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_progress_complete", EnvironmentKey: "ek"}); err != nil || progressAttempt.Load() != 6 {
		t.Errorf("wProgress.ExecuteLease(int_progress_complete) = %v, attempts=%d, want nil after 6 productive streams", err, progressAttempt.Load())
	}
	progressAttempt.Store(0)
	if err := wProgress.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_progress_then_stall", EnvironmentKey: "ek"}); err == nil || !strings.Contains(err.Error(), "exceeded max stream reconnect attempts (2)") || progressAttempt.Load() != 4 {
		t.Errorf("wProgress.ExecuteLease(int_progress_then_stall) = %v, attempts=%d, want exceeded max stream reconnect attempts (2) after 1 productive + 3 unproductive streams", err, progressAttempt.Load())
	}
	progressAttempt.Store(0)
	wProgressNoRetries := NewPullWorker(PullWorkerConfig{
		Client:    progressClient,
		NoRetries: true,
		Logger:    log.New(io.Discard, "", 0),
	})
	if err := wProgressNoRetries.ExecuteLease(t.Context(), &LeasedInteraction{InteractionID: "int_progress_complete", EnvironmentKey: "ek"}); err == nil || progressAttempt.Load() != 1 {
		t.Errorf("wProgressNoRetries.ExecuteLease() = %v, attempts=%d, want error after 1 stream when NoRetries=true", err, progressAttempt.Load())
	}

	// 3. TrackActiveLeases=true mode: RegisterEnvironment + active lease renewal + rotated token on reconnect + lost-lease cancellation!
	streamStarted := make(chan struct{})
	streamCanceled := make(chan struct{})
	tokenRotatedCh := make(chan struct{})
	var leasePollCount atomic.Int32
	var sawActiveRenewal atomic.Bool
	var firstPollMaxNew atomic.Int32
	var activeConnectTokens []string
	var activeMu sync.Mutex

	activeClient := &fakeEnvClient{
		leaseFn: func(_ context.Context, req *LeaseInteractionsRequest) (*LeaseInteractionsResult, error) {
			n := leasePollCount.Add(1)
			switch n {
			case 1:
				firstPollMaxNew.Store(req.MaxNewInteractions)
				return &LeaseInteractionsResult{
					Leases: []LeasedInteraction{{
						InteractionID: "int_active_1",
						EnvironmentID: req.EnvironmentID,
						LeaseToken:    "tok_v1",
					}},
					PollBackoff: 15 * time.Millisecond,
				}, nil
			case 2:
				hasDirect := false
				hasActiveToken := false
				for _, al := range req.ActiveLeases {
					if al.InteractionID == "int_direct_notoken" && al.LeaseToken == "" {
						hasDirect = true
					}
					if al.InteractionID == "int_active_1" && al.LeaseToken == "tok_v1" {
						hasActiveToken = true
					}
				}
				if len(req.ActiveLeases) == 2 && hasDirect && hasActiveToken && req.MaxNewInteractions == 0 && req.SendZeroMaxNew {
					sawActiveRenewal.Store(true)
				}
				defer close(tokenRotatedCh)
				return &LeaseInteractionsResult{
					Leases: []LeasedInteraction{{
						InteractionID: "int_active_1",
						EnvironmentID: req.EnvironmentID,
						LeaseToken:    "tok_v2_rotated",
					}},
					PollBackoff: 15 * time.Millisecond,
				}, nil
			default:
				// Omit int_active_1 -> worker must cancel lost session!
				return &LeaseInteractionsResult{PollBackoff: 15 * time.Millisecond}, nil
			}
		},
		connectFn: func(_ context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
			if req.InteractionID == "int_direct_notoken" {
				return &ctxBlockingStream{started: make(chan struct{}), canceled: make(chan struct{})}, nil
			}
			activeMu.Lock()
			activeConnectTokens = append(activeConnectTokens, req.LeaseToken)
			callNum := len(activeConnectTokens)
			activeMu.Unlock()
			if callNum == 1 {
				// First stream waits until poll 2 rotates the token, then triggers ReconnectionRequired so attempt 2 uses rotated token!
				return &scriptedStream{
					recvFn: func(call int) (*ServerEventBatch, error) {
						if call == 1 {
							close(streamStarted)
							<-tokenRotatedCh
							return &ServerEventBatch{ReconnectionRequired: &ReconnectionRequiredEvent{}}, nil
						}
						return nil, io.EOF
					},
				}, nil
			}
			return &ctxBlockingStream{started: make(chan struct{}), canceled: streamCanceled}, nil
		},
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	activeObs := &recordingObserver{}
	wActive := NewPullWorker(PullWorkerConfig{
		Client:              activeClient,
		Observer:            activeObs,
		TrackActiveLeases:   true,
		DirectInteractionID: "int_direct_notoken",
		MaxConcurrent:       2,
		PollInterval:        15 * time.Millisecond,
		LeaseTTL:            45 * time.Millisecond,
		RegisterEnvironment: func(context.Context) (string, string, error) {
			return "env_registered", "ek_registered", nil
		},
		Logger: log.New(io.Discard, "", 0),
	})

	runDone := make(chan error, 1)
	go func() {
		runDone <- wActive.Run(runCtx)
	}()

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active-lease session stream to start")
	}
	select {
	case <-streamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for lost lease to cancel session stream")
	}
	cancelRun()
	if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("wActive.Run() = %v, want nil or context.Canceled", err)
	}
	if wActive.EnvironmentID() != "env_registered" || wActive.EnvironmentKey() != "ek_registered" {
		t.Errorf("registered env = (%q, %q)", wActive.EnvironmentID(), wActive.EnvironmentKey())
	}
	if firstPollMaxNew.Load() != 1 {
		t.Errorf("firstPollMaxNew = %d, want 1", firstPollMaxNew.Load())
	}
	if !sawActiveRenewal.Load() {
		t.Error("sawActiveRenewal = false, want ActiveLeases sent on poll 2")
	}
	activeMu.Lock()
	tokensCopy := append([]string(nil), activeConnectTokens...)
	activeMu.Unlock()
	if len(tokensCopy) < 2 || tokensCopy[0] != "tok_v1" || tokensCopy[1] != "tok_v2_rotated" {
		t.Errorf("activeConnectTokens = %v, want [\"tok_v1\", \"tok_v2_rotated\"]", tokensCopy)
	}
	activeObs.mu.Lock()
	polledCounts := append([]int(nil), activeObs.leasePolledCounts...)
	activeObs.mu.Unlock()
	if len(polledCounts) == 0 || polledCounts[0] != 1 {
		t.Errorf("activeObs.leasePolledCounts = %v, want first poll count 1", polledCounts)
	}

	// Verify RegisterEnvironment is skipped when EnvironmentKey is already configured, and nil RegisterEnvironment with empty EnvironmentKey does not panic.
	var regCalled bool
	wPresetKey := NewPullWorker(PullWorkerConfig{
		Client:              errClient,
		TrackActiveLeases:   true,
		EnvironmentKey:      "ek_already_set",
		DirectInteractionID: "int_done",
		RegisterEnvironment: func(context.Context) (string, string, error) {
			regCalled = true
			return "env_no", "ek_no", nil
		},
		Logger: log.New(io.Discard, "", 0),
	})
	presetCtx, cancelPreset := context.WithCancel(t.Context())
	cancelPreset()
	_ = wPresetKey.Run(presetCtx)
	if regCalled {
		t.Error("RegisterEnvironment was called when EnvironmentKey was already non-empty")
	}

	var directSessionCompleted atomic.Bool
	wNilReg := NewPullWorker(PullWorkerConfig{
		Client: &fakeEnvClient{
			leaseFn: func(context.Context, *LeaseInteractionsRequest) (*LeaseInteractionsResult, error) {
				return nil, &TransportError{StatusCode: http.StatusForbidden, Message: "unexpected lease poll without environment key"}
			},
			connectFn: func(ctx context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if req.InteractionID != "int_done" || req.LeaseToken != "lt_direct_1" {
					return nil, errors.New("unexpected direct connect req")
				}
				return &scriptedStream{
					recvFn: func(call int) (*ServerEventBatch, error) {
						if call == 1 {
							directSessionCompleted.Store(true)
							return &ServerEventBatch{InteractionCompleted: &InteractionCompletedEvent{}}, nil
						}
						return nil, io.EOF
					},
				}, nil
			},
		},
		TrackActiveLeases:   true,
		DirectInteractionID: "int_done",
		DirectLeaseToken:    "lt_direct_1",
		Logger:              log.New(io.Discard, "", 0),
	})
	if err := wNilReg.Run(t.Context()); err != nil {
		t.Errorf("wNilReg.Run(DirectInteractionID without EnvironmentKey) = %v, want nil", err)
	}
	if !directSessionCompleted.Load() {
		t.Error("directSessionCompleted = false, want direct session to complete before Run returns")
	}
}

func TestPullWorkerPresetsAndDecoupledTrackActiveLeases(t *testing.T) {
	cliCfg := CLIPullWorkerDefaults()
	if cliCfg.MaxConcurrent != 4 || cliCfg.PollInterval != 2*time.Second || cliCfg.CommandTimeout != 2*time.Minute || !cliCfg.InBandStreamHeartbeat || !cliCfg.RetryConnectErrors || cliCfg.TrackActiveLeases {
		t.Errorf("CLIPullWorkerDefaults() = %+v", cliCfg)
	}
	trackedCfg := TrackedPullWorkerDefaults()
	if trackedCfg.MaxConcurrent != 1 || trackedCfg.PollInterval != DefaultPollBackoff || trackedCfg.LeaseTTL != DefaultLeaseTTL || trackedCfg.CommandTimeout != DefaultCommandTimeout || !trackedCfg.TrackActiveLeases || trackedCfg.RetryConnectErrors {
		t.Errorf("TrackedPullWorkerDefaults() = %+v", trackedCfg)
	}

	// Verify runTrackedLoop returns immediately on non-retryable LeaseInteractions errors instead of spinning forever.
	wFatalTracked := NewPullWorker(PullWorkerConfig{
		Client: &fakeEnvClient{
			leaseFn: func(context.Context, *LeaseInteractionsRequest) (*LeaseInteractionsResult, error) {
				return nil, &TransportError{StatusCode: http.StatusForbidden, Message: "forbidden key"}
			},
		},
		TrackActiveLeases: true,
		EnvironmentKey:    "ek_bad",
		PollInterval:      10 * time.Millisecond,
		Logger:            log.New(io.Discard, "", 0),
	})
	if err := wFatalTracked.Run(t.Context()); err == nil || !IsNonRetryableError(err) {
		t.Errorf("wFatalTracked.Run(403) = %v, want non-retryable 403 error", err)
	}

	// Enabling TrackActiveLeases alone must NOT implicitly enable extended FS tools or disable write_to_file overwrite,
	// and omitted CommandTimeout must default to DefaultCommandTimeout rather than leaving bash unbounded.
	rootDir := t.TempDir()
	fs := NewSandboxFS(rootDir, rootDir)
	wDecoupled := NewPullWorker(PullWorkerConfig{
		FS:                fs,
		TrackActiveLeases: true,
		Logger:            log.New(io.Discard, "", 0),
	})
	if wDecoupled.tools.cfg.CommandTimeout != DefaultCommandTimeout {
		t.Errorf("wDecoupled.tools.cfg.CommandTimeout = %v, want %v", wDecoupled.tools.cfg.CommandTimeout, DefaultCommandTimeout)
	}
	if _, isErr := wDecoupled.tools.Dispatch(t.Context(), "mkdir", map[string]any{"path": "sub"}); !isErr {
		t.Error("Dispatch(mkdir) succeeded with TrackActiveLeases=true and default Tools, want unsupported tool error")
	}
	wCustomTimeout := NewPullWorker(PullWorkerConfig{
		FS:             fs,
		CommandTimeout: 7 * time.Second,
		Logger:         log.New(io.Discard, "", 0),
	})
	if wCustomTimeout.tools.cfg.CommandTimeout != 7*time.Second {
		t.Errorf("wCustomTimeout.tools.cfg.CommandTimeout = %v, want 7s", wCustomTimeout.tools.cfg.CommandTimeout)
	}

	// Verify exceedsMaxToolResultWire and exceedsClientBatchWire across exact MaxToolResultWireBytes and MaxGRPCFrameBytes boundaries (CallHookResponse RawWire and ErrorMessage/RequestID), NaN marshal errors, and JSON-escaped overflow payloads.
	if exceedsMaxToolResultWire(nil) {
		t.Error("exceedsMaxToolResultWire(nil) = true, want false")
	}
	if callHookResponseWireBytes(nil) != 0 {
		t.Errorf("callHookResponseWireBytes(nil) = %d, want 0", callHookResponseWireBytes(nil))
	}
	if exceedsMaxToolResultWire(&EventPayload{
		CallHookResponse: &CallHookResponse{RequestID: "r1", RawWire: make([]byte, MaxToolResultWireBytes-2)},
	}) {
		t.Error("exceedsMaxToolResultWire(exact CallHookResponse RawWire+RequestID MaxToolResultWireBytes) = true, want false")
	}
	if !exceedsMaxToolResultWire(&EventPayload{
		CallHookResponse: &CallHookResponse{RequestID: "r1", RawWire: make([]byte, MaxToolResultWireBytes-1)},
	}) {
		t.Error("exceedsMaxToolResultWire(CallHookResponse RawWire+RequestID MaxToolResultWireBytes+1) = false, want true")
	}
	if exceedsMaxToolResultWire(&EventPayload{
		CallHookResponse: &CallHookResponse{RequestID: "r1", ErrorMessage: strings.Repeat("e", MaxToolResultWireBytes-2)},
	}) {
		t.Error("exceedsMaxToolResultWire(exact CallHookResponse ErrorMessage+RequestID MaxToolResultWireBytes) = true, want false")
	}
	if !exceedsMaxToolResultWire(&EventPayload{
		CallHookResponse: &CallHookResponse{RequestID: "r1", ErrorMessage: strings.Repeat("e", MaxToolResultWireBytes-1)},
	}) {
		t.Error("exceedsMaxToolResultWire(CallHookResponse ErrorMessage+RequestID MaxToolResultWireBytes+1) = false, want true")
	}
	if exceedsClientBatchWire(nil) {
		t.Error("exceedsClientBatchWire(nil) = true, want false")
	}
	if exceedsClientBatchWire(&ClientEventBatch{
		Events: []*ClientEvent{
			nil,
			{},
			{Payload: &EventPayload{CallHookResponse: &CallHookResponse{RawWire: make([]byte, MaxGRPCFrameBytes-callHookProtoOverheadBytes)}}},
		},
	}) {
		t.Error("exceedsClientBatchWire(exact CallHookResponse RawWire MaxGRPCFrameBytes) = true, want false")
	}
	if !exceedsClientBatchWire(&ClientEventBatch{
		Events: []*ClientEvent{{Payload: &EventPayload{
			CallHookResponse: &CallHookResponse{RawWire: make([]byte, MaxGRPCFrameBytes-callHookProtoOverheadBytes+1)},
		}}},
	}) {
		t.Error("exceedsClientBatchWire(CallHookResponse RawWire MaxGRPCFrameBytes+1) = false, want true")
	}
	if exceedsClientBatchWire(&ClientEventBatch{
		Events: []*ClientEvent{{Payload: &EventPayload{
			CallHookResponse: &CallHookResponse{RequestID: "r1", ErrorMessage: strings.Repeat("e", MaxGRPCFrameBytes-callHookProtoOverheadBytes-2)},
		}}},
	}) {
		t.Error("exceedsClientBatchWire(exact CallHookResponse ErrorMessage MaxGRPCFrameBytes) = true, want false")
	}
	if !exceedsClientBatchWire(&ClientEventBatch{
		Events: []*ClientEvent{{Payload: &EventPayload{
			CallHookResponse: &CallHookResponse{RequestID: "r1", ErrorMessage: strings.Repeat("e", MaxGRPCFrameBytes-callHookProtoOverheadBytes-1)},
		}}},
	}) {
		t.Error("exceedsClientBatchWire(CallHookResponse ErrorMessage MaxGRPCFrameBytes+1) = false, want true")
	}
	if !exceedsClientBatchWire(&ClientEventBatch{
		Events: []*ClientEvent{
			{Payload: &EventPayload{CallHookResponse: &CallHookResponse{RawWire: make([]byte, MaxGRPCFrameBytes/2)}}},
			{Payload: &EventPayload{CallHookResponse: &CallHookResponse{RawWire: make([]byte, (MaxGRPCFrameBytes/2)-callHookProtoOverheadBytes)}}},
		},
	}) {
		t.Error("exceedsClientBatchWire(2 x CallHookResponse exceeding MaxGRPCFrameBytes with proto overhead) = false, want true")
	}
	mixedFuncBatch := func(rawWireLen int) *ClientEventBatch {
		return &ClientEventBatch{
			Events: []*ClientEvent{
				{Payload: &EventPayload{CallHookResponse: &CallHookResponse{RawWire: make([]byte, rawWireLen)}}},
				{Payload: &EventPayload{FunctionResult: &FunctionResultEvent{CallID: "c_mix", Name: "fn", Result: map[string]any{"v": "ok"}}}},
			},
		}
	}
	mixedFuncRaw, err := MarshalClientEventBatchJSON(mixedFuncBatch(1))
	if err != nil {
		t.Fatalf("MarshalClientEventBatchJSON(mixed function_result) failed: %v", err)
	}
	exactMixedFuncHookBytes := MaxGRPCFrameBytes - len(mixedFuncRaw) - callHookProtoOverheadBytes
	if exceedsClientBatchWire(mixedFuncBatch(exactMixedFuncHookBytes)) {
		t.Error("exceedsClientBatchWire(exact mixed CallHookResponse + FunctionResult MaxGRPCFrameBytes) = true, want false")
	}
	if !exceedsClientBatchWire(mixedFuncBatch(exactMixedFuncHookBytes + 1)) {
		t.Error("exceedsClientBatchWire(mixed CallHookResponse + FunctionResult MaxGRPCFrameBytes+1) = false, want true")
	}
	mixedReconnectRaw, err := MarshalClientEventBatchJSON(&ClientEventBatch{
		ReconnectInteraction: &ReconnectInteractionEvent{InteractionID: "inter_mix"},
	})
	if err != nil {
		t.Fatalf("MarshalClientEventBatchJSON(mixed reconnect) failed: %v", err)
	}
	if !exceedsClientBatchWire(&ClientEventBatch{
		ReconnectInteraction: &ReconnectInteractionEvent{InteractionID: "inter_mix"},
		Events: []*ClientEvent{
			{Payload: &EventPayload{CallHookResponse: &CallHookResponse{RawWire: make([]byte, MaxGRPCFrameBytes-len(mixedReconnectRaw)-callHookProtoOverheadBytes+1)}}},
		},
	}) {
		t.Error("exceedsClientBatchWire(mixed ReconnectInteraction + CallHookResponse MaxGRPCFrameBytes+1) = false, want true")
	}

	jsonProbeBase, err := MarshalClientEventBatchJSON(&ClientEventBatch{
		Events: []*ClientEvent{{Payload: &EventPayload{
			FunctionResult: &FunctionResultEvent{CallID: "c_exact", Name: "fn", Result: map[string]any{"v": ""}},
		}}},
	})
	if err != nil {
		t.Fatalf("MarshalClientEventBatchJSON(probe) failed: %v", err)
	}
	exactJSONPad := MaxToolResultWireBytes - len(jsonProbeBase)
	if exceedsMaxToolResultWire(&EventPayload{
		FunctionResult: &FunctionResultEvent{CallID: "c_exact", Name: "fn", Result: map[string]any{"v": strings.Repeat("a", exactJSONPad)}},
	}) {
		t.Error("exceedsMaxToolResultWire(exact JSON MaxToolResultWireBytes) = true, want false")
	}
	if !exceedsMaxToolResultWire(&EventPayload{
		FunctionResult: &FunctionResultEvent{CallID: "c_exact", Name: "fn", Result: map[string]any{"v": strings.Repeat("a", exactJSONPad+1)}},
	}) {
		t.Error("exceedsMaxToolResultWire(JSON MaxToolResultWireBytes+1) = false, want true")
	}
	if !exceedsMaxToolResultWire(&EventPayload{
		FunctionResult: &FunctionResultEvent{CallID: "c_nan", Name: "execute_bash", Result: map[string]any{"nan": math.NaN()}},
	}) {
		t.Error("exceedsMaxToolResultWire(JSON marshal error via NaN) = false, want true")
	}
	escapedPayload := &EventPayload{
		FunctionResult: &FunctionResultEvent{
			CallID: "c_json_big",
			Name:   "execute_bash",
			Result: map[string]any{"output": strings.Repeat("\x01", (MaxToolResultWireBytes/6)+1024)},
		},
	}
	if !exceedsMaxToolResultWire(escapedPayload) {
		t.Error("exceedsMaxToolResultWire(JSON-escaped payload > MaxToolResultWireBytes) = false, want true")
	}

	// Verify oversized CallHookResponse clamping (both RawWire and returned error without RawWire) in handleServerEvent and multi-event sub-batch splitting in sendClientEventsChunked.
	hookWorker := NewPullWorker(PullWorkerConfig{
		FS: fs,
		Hooks: hookHandlerFunc(func(_ context.Context, req *CallHookRequest) (*CallHookResponse, error) {
			if req.RequestID == "req_big_err" {
				return nil, errors.New(strings.Repeat("E", MaxToolResultWireBytes))
			}
			return &CallHookResponse{
				RequestID: req.RequestID,
				RawWire:   make([]byte, MaxToolResultWireBytes),
			}, nil
		}),
		Logger: log.New(io.Discard, "", 0),
	})
	hookState := &sessionState{
		interactionID: "int_hook_big",
		executedCalls: make(map[string]*EventPayload),
	}
	clampedHook := hookWorker.handleServerEvent(t.Context(), &ServerEvent{
		SeqNum:  1,
		Payload: &EventPayload{CallHookRequest: &CallHookRequest{RequestID: "req_big", Name: "pre_tool"}},
	}, hookState)
	if clampedHook == nil || clampedHook.CallHookResponse == nil || len(clampedHook.CallHookResponse.RawWire) != 0 || !strings.Contains(clampedHook.CallHookResponse.ErrorMessage, "exceeds maximum frame size") {
		t.Errorf("handleServerEvent(oversized CallHookResponse RawWire) = %+v, want clamped ErrorMessage", clampedHook)
	}
	clampedHookErr := hookWorker.handleServerEvent(t.Context(), &ServerEvent{
		SeqNum:  2,
		Payload: &EventPayload{CallHookRequest: &CallHookRequest{RequestID: "req_big_err", Name: "pre_tool"}},
	}, hookState)
	if clampedHookErr == nil || clampedHookErr.CallHookResponse == nil || !strings.Contains(clampedHookErr.CallHookResponse.ErrorMessage, "exceeds maximum frame size") {
		t.Errorf("handleServerEvent(oversized CallHook error without RawWire) = %+v, want clamped ErrorMessage", clampedHookErr)
	}

	halfPayload := strings.Repeat("x", (MaxGRPCFrameBytes/2)+64*1024)
	hookChunkState := &sessionState{nextClientSeq: 22}
	var sentHookBatches []*ClientEventBatch
	if err := sendClientEventsChunked(t.Context(), func(_ context.Context, b *ClientEventBatch) error {
		sentHookBatches = append(sentHookBatches, b)
		return nil
	}, 99, []*ClientEvent{
		{SeqNum: 20, Payload: &EventPayload{CallHookResponse: &CallHookResponse{RequestID: "h1", ErrorMessage: halfPayload}}},
		{SeqNum: 21, Payload: &EventPayload{CallHookResponse: &CallHookResponse{RequestID: "h2", ErrorMessage: halfPayload}}},
	}, 20, hookChunkState); err != nil {
		t.Fatalf("sendClientEventsChunked(2 x oversized CallHookResponse) failed: %v", err)
	}
	if len(sentHookBatches) != 2 {
		t.Errorf("sendClientEventsChunked(2 x CallHookResponse) sent %d batches, want 2", len(sentHookBatches))
	}
	ev1 := &ClientEvent{
		SeqNum:  10,
		Payload: &EventPayload{FunctionResult: &FunctionResultEvent{CallID: "c1", Name: "read_file", Result: map[string]any{"content": halfPayload}}},
	}
	ev2 := &ClientEvent{
		SeqNum:  11,
		Payload: &EventPayload{FunctionResult: &FunctionResultEvent{CallID: "c2", Name: "read_file", Result: map[string]any{"content": halfPayload}}},
	}
	chunkState := &sessionState{nextClientSeq: 12}
	var sentBatches []*ClientEventBatch
	if err := sendClientEventsChunked(t.Context(), func(_ context.Context, b *ClientEventBatch) error {
		sentBatches = append(sentBatches, b)
		return nil
	}, 99, []*ClientEvent{ev1, ev2}, 10, chunkState); err != nil {
		t.Fatalf("sendClientEventsChunked(2 x 2.1MiB) failed: %v", err)
	}
	if len(sentBatches) != 2 || len(sentBatches[0].Events) != 1 || sentBatches[0].Events[0].SeqNum != 10 || len(sentBatches[1].Events) != 1 || sentBatches[1].Events[0].SeqNum != 11 {
		t.Fatalf("sendClientEventsChunked(2 x 2.1MiB) sent %d batches (%+v), want 2 single-event sub-batches", len(sentBatches), sentBatches)
	}

	// Verify partial sub-batch send failure rolls back nextClientSeq only to the first unsent event's SeqNum.
	partialState := &sessionState{nextClientSeq: 12}
	sendCalls := 0
	partialErr := errors.New("second sub-batch send failed")
	if err := sendClientEventsChunked(t.Context(), func(_ context.Context, _ *ClientEventBatch) error {
		sendCalls++
		if sendCalls == 2 {
			return partialErr
		}
		return nil
	}, 99, []*ClientEvent{ev1, ev2}, 10, partialState); !errors.Is(err, partialErr) {
		t.Errorf("sendClientEventsChunked(2nd batch error) = %v, want %v", err, partialErr)
	}
	if partialState.nextClientSeq != 11 {
		t.Errorf("partialState.nextClientSeq after 2nd sub-batch error = %d, want 11", partialState.nextClientSeq)
	}
}

type ctxBlockingStream struct {
	started  chan struct{}
	canceled chan struct{}
	once     sync.Once
	cancOnce sync.Once
}

func (s *ctxBlockingStream) Send(context.Context, *ClientEventBatch) error { return nil }

func (s *ctxBlockingStream) Recv(ctx context.Context) (*ServerEventBatch, error) {
	s.once.Do(func() { close(s.started) })
	<-ctx.Done()
	s.cancOnce.Do(func() { close(s.canceled) })
	return nil, ctx.Err()
}

func (s *ctxBlockingStream) CloseSend() error { return nil }
func (s *ctxBlockingStream) Close() error     { return nil }

// chanInteractionStream is an InteractionStream that the test drives through channels. It records
// Send calls that overlap and Send calls made after CloseSend or Close.
type chanInteractionStream struct {
	recvCh  chan *ServerEventBatch // unbuffered: deliver returns once the worker has received the batch
	sentCh  chan *ClientEventBatch
	sendFn  func() error // when set, its error fails Send
	recvErr func() error // when set, gives what Recv returns once recvCh is closed, instead of io.EOF

	connectReq ConnectInteractionRequest // the request that this stream was connected with

	mu         sync.Mutex
	inSend     bool
	concurrent bool
	closed     bool
	sendAfter  bool
}

func newChanInteractionStream() *chanInteractionStream {
	return &chanInteractionStream{
		recvCh: make(chan *ServerEventBatch),
		sentCh: make(chan *ClientEventBatch, 64),
	}
}

func (s *chanInteractionStream) Send(ctx context.Context, batch *ClientEventBatch) error {
	s.mu.Lock()
	s.concurrent = s.concurrent || s.inSend
	s.sendAfter = s.sendAfter || s.closed
	s.inSend = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inSend = false
		s.mu.Unlock()
	}()

	if s.sendFn != nil {
		if err := s.sendFn(); err != nil {
			return err
		}
	}
	select {
	case s.sentCh <- batch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *chanInteractionStream) Recv(ctx context.Context) (*ServerEventBatch, error) {
	select {
	case b, ok := <-s.recvCh:
		if !ok {
			if s.recvErr != nil {
				return nil, s.recvErr()
			}
			return nil, io.EOF
		}
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *chanInteractionStream) CloseSend() error { return s.Close() }

func (s *chanInteractionStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

// deliver hands batch to the worker, or fails the test if the worker does not receive it.
func (s *chanInteractionStream) deliver(t *testing.T, batch *ServerEventBatch) {
	t.Helper()
	select {
	case s.recvCh <- batch:
	case <-time.After(5 * time.Second):
		t.Fatalf("worker did not receive %+v", batch)
	}
}

// checkSends fails the test if Send calls overlapped or one was made after CloseSend or Close.
func (s *chanInteractionStream) checkSends(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.concurrent || s.sendAfter {
		t.Errorf("stream.Send: overlapping calls = %v, call after close = %v, want neither", s.concurrent, s.sendAfter)
	}
}

// slowShell is a shell whose "slow" command runs until release is closed or its context ends.
type slowShell struct {
	started chan struct{} // closed when "slow" first starts
	release chan struct{}
	runs    atomic.Int32 // times "slow" ran
	others  atomic.Int32 // times another command ran
}

func newSlowShell() *slowShell {
	return &slowShell{started: make(chan struct{}), release: make(chan struct{})}
}

func (s *slowShell) exec(ctx context.Context, cmd, _ string, _ time.Duration) (string, string, int, error) {
	if cmd != "slow" {
		s.others.Add(1)
		return "ran:" + cmd, "", 0, nil
	}
	if s.runs.Add(1) == 1 {
		close(s.started)
	}
	select {
	case <-s.release:
		return "slow_done", "", 0, nil
	case <-ctx.Done():
		return "", "", -1, ctx.Err()
	}
}

// serveOnStreams serves one interaction over streams, one per connection attempt, and returns the
// channel that receives the result of ServeInteraction.
func serveOnStreams(ctx context.Context, cfg PullWorkerConfig, streams ...*chanInteractionStream) <-chan error {
	var attempts atomic.Int32
	cfg.Client = &fakeEnvClient{
		connectFn: func(_ context.Context, req *ConnectInteractionRequest) (InteractionStream, error) {
			s := streams[attempts.Add(1)-1]
			s.connectReq = *req
			return s, nil
		},
	}
	cfg.Logger = log.New(io.Discard, "", 0)
	done := make(chan error, 1)
	go func() {
		done <- NewPullWorker(cfg).ServeInteraction(ctx, LeasedInteraction{InteractionID: "int_concurrent"})
	}()
	return done
}

func callBatch(seq int64, callID, name string, args map[string]any) *ServerEventBatch {
	return &ServerEventBatch{Events: []*ServerEvent{{
		SeqNum:  seq,
		Payload: &EventPayload{FunctionCall: &FunctionCallEvent{CallID: callID, Name: name, Arguments: args}},
	}}}
}

func bashBatch(seq int64, callID, command string) *ServerEventBatch {
	return callBatch(seq, callID, "execute_bash", map[string]any{"command": command})
}

// appendBatch is a write_to_file call that appends line to the file "log".
func appendBatch(seq int64, callID, line string) *ServerEventBatch {
	return callBatch(seq, callID, "write_to_file", map[string]any{"TargetFile": "log", "CodeContent": line, "Append": true})
}

// receive returns the next value of ch, or fails the test if none arrives.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// checkResult fails the test unless got is only the successful result of callID, sent with the
// given client SeqNum and AckOutputSeqNum.
func checkResult(t *testing.T, got *ClientEventBatch, callID string, seq, ack int64) {
	t.Helper()
	if got.Disconnect != nil || len(got.Events) != 1 || got.Events[0].Payload.FunctionResult == nil {
		t.Fatalf("sent batch = %+v, want only the FunctionResult of %q", got, callID)
	}
	if res := got.Events[0].Payload.FunctionResult; res.CallID != callID || res.IsError {
		t.Errorf("sent FunctionResult = %+v, want the successful result of %q", res, callID)
	}
	if got.Events[0].SeqNum != seq || got.AckOutputSeqNum != ack {
		t.Errorf("result of %q: (SeqNum, AckOutputSeqNum) = (%d, %d), want (%d, %d)", callID, got.Events[0].SeqNum, got.AckOutputSeqNum, seq, ack)
	}
}

func TestPullWorkerAnswersBatchesBehindSlowCommand(t *testing.T) {
	rootDir := t.TempDir()
	shell := newSlowShell()
	stream := newChanInteractionStream()
	done := serveOnStreams(t.Context(), PullWorkerConfig{
		Tools:     NewToolDispatcher(ToolDispatcherConfig{FS: NewSandboxFS(rootDir, rootDir), ShellExec: shell.exec}),
		NoRetries: true,
	}, stream)

	// A slow command, in a batch whose Yield is stale because the result is still to come.
	slow := callBatch(1, "call_slow", "run_command", map[string]any{"command": "slow"})
	slow.Yield = &YieldEvent{NextInputSeqNum: 1}
	stream.deliver(t, slow)
	receive(t, shell.started, "the slow command to start")

	// A write and a read are answered while it runs. Neither acknowledges past the running call.
	stream.deliver(t, callBatch(2, "call_write", "write_to_file", map[string]any{
		"TargetFile":  "transcript.jsonl",
		"CodeContent": "{\"step\":1}\n",
		"Append":      true,
	}))
	checkResult(t, receive(t, stream.sentCh, "the write_to_file result"), "call_write", 1, 0)
	stream.deliver(t, callBatch(3, "call_read", "view_file", map[string]any{"path": "transcript.jsonl"}))
	read := receive(t, stream.sentCh, "the view_file result")
	checkResult(t, read, "call_read", 2, 0)
	if res, _ := read.Events[0].Payload.FunctionResult.Result.(map[string]any); res["content"] != "{\"step\":1}\n" {
		t.Errorf("view_file result = %#v, want the content written by write_to_file", read.Events[0].Payload.FunctionResult.Result)
	}

	// The result of the slow command acknowledges all three events.
	close(shell.release)
	checkResult(t, receive(t, stream.sentCh, "the slow command result"), "call_slow", 3, 3)

	close(stream.recvCh)
	if err := receive(t, done, "ServeInteraction to return"); err != nil {
		t.Errorf("ServeInteraction() = %v, want nil", err)
	}
	stream.checkSends(t)
}

func TestPullWorkerNumbersConcurrentRepliesInSendOrder(t *testing.T) {
	stream := newChanInteractionStream()
	done := serveOnStreams(t.Context(), PullWorkerConfig{
		Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: newSlowShell().exec}),
		NoRetries: true,
	}, stream)

	// More batches than run at once, delivered without waiting for their results.
	const batches = 3 * maxConcurrentBatches
	for seq := int64(1); seq <= batches; seq++ {
		stream.deliver(t, bashBatch(seq, "", "fast"))
	}
	var ack int64
	for seq := int64(1); seq <= batches; seq++ {
		got := receive(t, stream.sentCh, "a result")
		if len(got.Events) != 1 || got.Events[0].SeqNum != seq || got.AckOutputSeqNum < ack {
			t.Fatalf("sent batch %d = %+v, want one event with SeqNum %d and an AckOutputSeqNum of at least %d", seq, got, seq, ack)
		}
		ack = got.AckOutputSeqNum
	}
	if ack != batches {
		t.Errorf("last AckOutputSeqNum = %d, want %d", ack, batches)
	}

	close(stream.recvCh)
	if err := receive(t, done, "ServeInteraction to return"); err != nil {
		t.Errorf("ServeInteraction() = %v, want nil", err)
	}
	stream.checkSends(t)
}

func TestPullWorkerBoundsConcurrentCommands(t *testing.T) {
	started := make(chan struct{}, maxConcurrentBatches+1)
	release := make(chan struct{})
	stream := newChanInteractionStream()
	done := serveOnStreams(t.Context(), PullWorkerConfig{
		Tools: NewToolDispatcher(ToolDispatcherConfig{
			ShellExec: func(ctx context.Context, _, _ string, _ time.Duration) (string, string, int, error) {
				started <- struct{}{}
				select {
				case <-release:
					return "", "", 0, nil
				case <-ctx.Done():
					return "", "", -1, ctx.Err()
				}
			},
		}),
		NoRetries: true,
	}, stream)

	// One command more than may run at once: the last one waits for a slot.
	for seq := int64(1); seq <= maxConcurrentBatches+1; seq++ {
		stream.deliver(t, bashBatch(seq, "", "blocked"))
	}
	for range maxConcurrentBatches {
		receive(t, started, "a command to start")
	}
	select {
	case <-started:
		t.Fatalf("a command started while %d were running", maxConcurrentBatches)
	case <-time.After(100 * time.Millisecond):
	}
	release <- struct{}{}
	receive(t, started, "the last command to start")

	close(release)
	for range maxConcurrentBatches + 1 {
		receive(t, stream.sentCh, "a result")
	}
	close(stream.recvCh)
	if err := receive(t, done, "ServeInteraction to return"); err != nil {
		t.Errorf("ServeInteraction() = %v, want nil", err)
	}
	stream.checkSends(t)
}

func TestPullWorkerKeepsFileCallsInArrivalOrder(t *testing.T) {
	rootDir := t.TempDir()
	stream := newChanInteractionStream()
	done := serveOnStreams(t.Context(), PullWorkerConfig{
		Tools:     NewToolDispatcher(ToolDispatcherConfig{FS: NewSandboxFS(rootDir, rootDir)}),
		NoRetries: true,
	}, stream)

	// Appends to one file, delivered without waiting for their results.
	const appends = 3 * maxConcurrentBatches
	var want strings.Builder
	for seq := int64(1); seq <= appends; seq++ {
		line := strings.Repeat("x", int(seq)) + "\n"
		want.WriteString(line)
		stream.deliver(t, appendBatch(seq, "", line))
	}
	for seq := int64(1); seq <= appends; seq++ {
		checkResult(t, receive(t, stream.sentCh, "a write_to_file result"), "", seq, seq)
	}
	stream.deliver(t, callBatch(appends+1, "c_read", "view_file", map[string]any{"path": "log"}))
	read := receive(t, stream.sentCh, "the view_file result")
	checkResult(t, read, "c_read", appends+1, appends+1)
	if res, _ := read.Events[0].Payload.FunctionResult.Result.(map[string]any); res["content"] != want.String() {
		t.Errorf("file content = %q, want the lines in the order of their calls", res["content"])
	}

	close(stream.recvCh)
	if err := receive(t, done, "ServeInteraction to return"); err != nil {
		t.Errorf("ServeInteraction() = %v, want nil", err)
	}
	stream.checkSends(t)
}

func TestPullWorkerAnswersMixedBatchOnReceiveLoop(t *testing.T) {
	rootDir := t.TempDir()
	shell := newSlowShell()
	stream := newChanInteractionStream()
	done := serveOnStreams(t.Context(), PullWorkerConfig{
		Tools:     NewToolDispatcher(ToolDispatcherConfig{FS: NewSandboxFS(rootDir, rootDir), ShellExec: shell.exec}),
		NoRetries: true,
	}, stream)

	// A command and a file write in one batch.
	mixed := bashBatch(1, "c_slow", "slow")
	mixed.Events = append(mixed.Events, appendBatch(2, "c_first", "first\n").Events...)
	stream.deliver(t, mixed)
	receive(t, shell.started, "the slow command to start")

	// The batch stays on the receive loop: the next write is not received before it is answered.
	select {
	case stream.recvCh <- appendBatch(3, "c_second", "second\n"):
		t.Fatal("the next batch was received while the mixed batch was being answered")
	case <-time.After(100 * time.Millisecond):
	}
	close(shell.release)
	if got := receive(t, stream.sentCh, "the results of the mixed batch"); len(got.Events) != 2 || got.AckOutputSeqNum != 2 {
		t.Fatalf("sent batch = %+v, want the two results of the mixed batch with AckOutputSeqNum 2", got)
	}

	close(stream.recvCh)
	if err := receive(t, done, "ServeInteraction to return"); err != nil {
		t.Errorf("ServeInteraction() = %v, want nil", err)
	}
	stream.checkSends(t)
}

func TestPullWorkerWithRunningCall(t *testing.T) {
	t.Run("context_cancel_stops_the_call", func(t *testing.T) {
		shell := newSlowShell()
		stream := newChanInteractionStream()
		ctx, cancel := context.WithCancel(t.Context())
		done := serveOnStreams(ctx, PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			NoRetries: true,
		}, stream)

		stream.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		cancel()
		if err := receive(t, done, "ServeInteraction to return"); !errors.Is(err, context.Canceled) {
			t.Errorf("ServeInteraction() = %v, want context.Canceled", err)
		}
		stream.checkSends(t)
	})

	t.Run("failed_send_is_returned", func(t *testing.T) {
		shell := newSlowShell()
		stream := newChanInteractionStream()
		sendErr := errors.New("stream send broken")
		stream.sendFn = func() error { return sendErr }
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			NoRetries: true,
		}, stream)

		stream.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		stream.deliver(t, bashBatch(2, "c_fast", "fast"))
		close(shell.release)
		if err := receive(t, done, "ServeInteraction to return"); !errors.Is(err, sendErr) {
			t.Errorf("ServeInteraction() = %v, want %v", err, sendErr)
		}
		stream.checkSends(t)
	})

	t.Run("failed_send_does_not_rerun_the_call_after_reconnect", func(t *testing.T) {
		shell := newSlowShell()
		broken, next := newChanInteractionStream(), newChanInteractionStream()
		sendFailed := make(chan struct{})
		var sends atomic.Int32
		broken.sendFn = func() error {
			if sends.Add(1) == 1 {
				close(sendFailed)
			}
			return errors.New("transient send failure")
		}
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:                NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			RetryConnectErrors:   true,
			MaxReconnectAttempts: 2,
		}, broken, next)

		// The result of c_fast fails to send while c_slow is still running.
		broken.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		broken.deliver(t, bashBatch(2, "c_fast", "fast"))
		receive(t, sendFailed, "the c_fast result to fail to send")
		close(shell.release)

		// The server replays the calls that were not acknowledged. Their results come from the
		// replay cache.
		next.deliver(t, bashBatch(1, "c_slow", "slow"))
		checkResult(t, receive(t, next.sentCh, "the replayed c_slow result"), "c_slow", 1, 1)
		next.deliver(t, bashBatch(2, "c_fast", "fast"))
		checkResult(t, receive(t, next.sentCh, "the replayed c_fast result"), "c_fast", 2, 2)
		next.deliver(t, &ServerEventBatch{InteractionCompleted: &InteractionCompletedEvent{}})
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		if got := shell.runs.Load(); got != 1 {
			t.Errorf("slow command ran %d times, want 1", got)
		}
		if got := sends.Load(); got != 1 {
			t.Errorf("Send calls on the failed stream = %d, want 1", got)
		}
	})

	t.Run("result_already_sent_is_sent_again_after_reconnect", func(t *testing.T) {
		shell := newSlowShell()
		broken, next := newChanInteractionStream(), newChanInteractionStream()
		var lost atomic.Bool
		broken.sendFn = func() error {
			if lost.Load() {
				return errors.New("connection lost")
			}
			return nil
		}
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:                NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			RetryConnectErrors:   true,
			MaxReconnectAttempts: 2,
		}, broken, next)

		// The result of c_fast is sent while c_slow runs, so it does not acknowledge the call.
		broken.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		broken.deliver(t, bashBatch(2, "c_fast", "fast"))
		checkResult(t, receive(t, broken.sentCh, "the c_fast result"), "c_fast", 1, 0)
		lost.Store(true)
		close(shell.release)

		// The worker reconnects with nothing acknowledged, and the server replays both calls.
		// Neither command runs again; the result of c_fast is sent a second time.
		next.deliver(t, bashBatch(1, "c_slow", "slow"))
		checkResult(t, receive(t, next.sentCh, "the replayed c_slow result"), "c_slow", 2, 1)
		next.deliver(t, bashBatch(2, "c_fast", "fast"))
		checkResult(t, receive(t, next.sentCh, "the c_fast result again"), "c_fast", 3, 2)
		next.deliver(t, &ServerEventBatch{InteractionCompleted: &InteractionCompletedEvent{}})
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		if req := next.connectReq; req.AckOutputSeqNum != 0 || req.NextOutputSeqNum != 1 {
			t.Errorf("reconnect request: (AckOutputSeqNum, NextOutputSeqNum) = (%d, %d), want (0, 1)", req.AckOutputSeqNum, req.NextOutputSeqNum)
		}
		if slow, fast := shell.runs.Load(), shell.others.Load(); slow != 1 || fast != 1 {
			t.Errorf("commands ran (slow, fast) = (%d, %d) times, want (1, 1)", slow, fast)
		}
	})

	t.Run("receive_error_is_returned_over_a_later_send_error", func(t *testing.T) {
		shell := newSlowShell()
		stream := newChanInteractionStream()
		recvErr := errors.New("stream receive broken")
		recvFailed := make(chan struct{})
		stream.recvErr = func() error {
			close(recvFailed)
			return recvErr
		}
		// The result of the command fails to send, after the receive has failed.
		stream.sendFn = func() error {
			<-recvFailed
			return errors.New("stream send broken")
		}
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			NoRetries: true,
		}, stream)

		stream.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		close(shell.release)
		close(stream.recvCh)
		if err := receive(t, done, "ServeInteraction to return"); !errors.Is(err, recvErr) {
			t.Errorf("ServeInteraction() = %v, want %v", err, recvErr)
		}
		stream.checkSends(t)
	})

	t.Run("reconnection_required_reconnects_after_a_failed_send", func(t *testing.T) {
		shell := newSlowShell()
		closed, next := newChanInteractionStream(), newChanInteractionStream()
		closed.sendFn = func() error { return errors.New("stream closed by the server") }
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:                NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			MaxReconnectAttempts: 2,
		}, closed, next)

		// The server asks for a new stream while c_slow runs, and its result then fails to send.
		closed.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		closed.deliver(t, &ServerEventBatch{ReconnectionRequired: &ReconnectionRequiredEvent{}})
		close(shell.release)

		// The worker reconnects, although it does not retry errors, and answers from the replay cache.
		next.deliver(t, bashBatch(1, "c_slow", "slow"))
		checkResult(t, receive(t, next.sentCh, "the replayed c_slow result"), "c_slow", 1, 1)
		next.deliver(t, &ServerEventBatch{InteractionCompleted: &InteractionCompletedEvent{}})
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		if got := shell.runs.Load(); got != 1 {
			t.Errorf("slow command ran %d times, want 1", got)
		}
	})

	t.Run("interaction_completed_waits_for_the_call", func(t *testing.T) {
		shell := newSlowShell()
		stream := newChanInteractionStream()
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			NoRetries: true,
		}, stream)

		stream.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		stream.deliver(t, &ServerEventBatch{InteractionCompleted: &InteractionCompletedEvent{}})
		close(shell.release)

		checkResult(t, receive(t, stream.sentCh, "the c_slow result"), "c_slow", 1, 1)
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		stream.checkSends(t)
	})

	t.Run("end_of_stream_waits_for_the_call", func(t *testing.T) {
		shell := newSlowShell()
		stream := newChanInteractionStream()
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			NoRetries: true,
		}, stream)

		stream.deliver(t, bashBatch(1, "c_slow", "slow"))
		receive(t, shell.started, "the slow command to start")
		close(stream.recvCh)
		select {
		case err := <-done:
			t.Fatalf("ServeInteraction() = %v while the call was still running", err)
		case <-time.After(100 * time.Millisecond):
		}
		close(shell.release)

		checkResult(t, receive(t, stream.sentCh, "the c_slow result"), "c_slow", 1, 1)
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		stream.checkSends(t)
	})
}

func TestPullWorkerYield(t *testing.T) {
	t.Run("while_a_call_runs_does_not_disconnect", func(t *testing.T) {
		shell := newSlowShell()
		stream := newChanInteractionStream()
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: shell.exec}),
			NoRetries: true,
		}, stream)

		// A Yield arrives while c1 runs. The empty batch after it is received only once the
		// worker has handled the Yield.
		stream.deliver(t, bashBatch(1, "c1", "slow"))
		receive(t, shell.started, "the slow command to start")
		stream.deliver(t, &ServerEventBatch{Yield: &YieldEvent{NextInputSeqNum: 1}})
		stream.deliver(t, &ServerEventBatch{})
		close(shell.release)
		checkResult(t, receive(t, stream.sentCh, "the c1 result"), "c1", 1, 1)

		// The stream is still open for the next call.
		stream.deliver(t, bashBatch(2, "c2", "fast"))
		checkResult(t, receive(t, stream.sentCh, "the c2 result"), "c2", 2, 2)

		// With no call running, a Yield disconnects.
		stream.deliver(t, &ServerEventBatch{Yield: &YieldEvent{NextInputSeqNum: 3}})
		if got := receive(t, stream.sentCh, "the Disconnect"); got.Disconnect == nil {
			t.Errorf("sent batch = %+v, want a Disconnect", got)
		}
		close(stream.recvCh)
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		stream.checkSends(t)
	})

	t.Run("that_counts_the_reply_disconnects_after_it", func(t *testing.T) {
		stream := newChanInteractionStream()
		done := serveOnStreams(t.Context(), PullWorkerConfig{
			Tools:     NewToolDispatcher(ToolDispatcherConfig{ShellExec: newSlowShell().exec}),
			NoRetries: true,
		}, stream)

		// NextInputSeqNum 2 says that the server already has the reply to c1, as in a replay.
		batch := bashBatch(1, "c1", "fast")
		batch.Yield = &YieldEvent{NextInputSeqNum: 2}
		stream.deliver(t, batch)
		checkResult(t, receive(t, stream.sentCh, "the c1 result"), "c1", 1, 1)
		if got := receive(t, stream.sentCh, "the Disconnect"); got.Disconnect == nil {
			t.Errorf("sent batch = %+v, want a Disconnect", got)
		}
		close(stream.recvCh)
		if err := receive(t, done, "ServeInteraction to return"); err != nil {
			t.Errorf("ServeInteraction() = %v, want nil", err)
		}
		stream.checkSends(t)
	})
}
