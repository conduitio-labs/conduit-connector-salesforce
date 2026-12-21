// Copyright © 2026 Meroxa, Inc.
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

package eventbus

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	eventbusv1 "github.com/conduitio-labs/conduit-connector-salesforce/internal/proto/eventbus/v1"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func consumerEvent(id, replayID string) *eventbusv1.ConsumerEvent {
	return &eventbusv1.ConsumerEvent{
		Event: &eventbusv1.ProducerEvent{
			Id:       id,
			SchemaId: "schema-test",
			Payload:  []byte(id),
		},
		ReplayId: []byte(replayID),
	}
}

// TestSubscriber_Run_ResumesFromLastHandedOutEvent: a response carries events
// r1 and r2 and a LatestReplayId that is past both. Building r2 fails with an
// expired token. The recovered stream must resume after r1 (the last event
// handed out), not after LatestReplayId, or r2 is never delivered.
func TestSubscriber_Run_ResumesFromLastHandedOutEvent(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp := &eventbusv1.FetchResponse{
		Events:              []*eventbusv1.ConsumerEvent{consumerEvent("e1", "r1"), consumerEvent("e2", "r2")},
		LatestReplayId:      []byte("latest-of-response"),
		PendingNumRequested: 10,
	}

	first := newMockPubSub_SubscribeClient(t)
	first.EXPECT().Send(mock.Anything).Return(nil)
	first.EXPECT().Recv().Return(resp, nil).Once()

	resumed := make(chan *eventbusv1.FetchRequest, 1)
	second := newMockPubSub_SubscribeClient(t)
	second.EXPECT().Send(mock.Anything).RunAndReturn(func(req *eventbusv1.FetchRequest) error {
		resumed <- req
		return nil
	})
	second.EXPECT().Recv().RunAndReturn(func() (*eventbusv1.FetchResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	m := newMockClient(t)
	m.EXPECT().Unmarshal(mock.Anything, "schema-test", []byte("e1")).
		Return(opencdc.StructuredData{"k": "v"}, nil)
	m.EXPECT().Unmarshal(mock.Anything, "schema-test", []byte("e2")).
		Return(nil, status.Error(codes.Unauthenticated, "token expired"))
	m.EXPECT().Authorize(mock.Anything).Return(ctx, nil)
	m.EXPECT().Subscribe(mock.Anything).Return(second, nil)

	events := make(chan *EventData, 2)
	s := &Subscriber{
		c:            m,
		sub:          first,
		events:       events,
		topic:        "topic1",
		lastReplayID: []byte("start"),
		replayPreset: eventbusv1.ReplayPreset_EARLIEST,
		logger:       zerolog.Nop(),
	}

	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ctx) }()

	select {
	case req := <-resumed:
		is.Equal(string(req.ReplayId), "r1") // not "latest-of-response"
		is.Equal(req.ReplayPreset, eventbusv1.ReplayPreset_CUSTOM)
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber did not recover and resume")
	}
	is.Equal(string((<-events).ReplayID), "r1")

	cancel()
	select {
	case err := <-runDone:
		t.Logf("Run returned: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func goroutinesIn(substr string) int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, substr) {
			n++
		}
	}

	return n
}

// TestSubscriber_Run_StopsWhileBlockedOnSend: nobody reads the events channel
// (the engine stopped reading), so process is blocked handing an event out.
// Cancelling must unblock it and Run must not return before it has exited,
// otherwise a goroutine is left that panics on a later close of the channel.
func TestSubscriber_Run_StopsWhileBlockedOnSend(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp := &eventbusv1.FetchResponse{
		Events:              []*eventbusv1.ConsumerEvent{consumerEvent("e1", "r1")},
		LatestReplayId:      []byte("r1"),
		PendingNumRequested: 10,
	}

	stream := newMockPubSub_SubscribeClient(t)
	stream.EXPECT().Send(mock.Anything).Return(nil)
	stream.EXPECT().Recv().Return(resp, nil).Once()

	m := newMockClient(t)
	m.EXPECT().Unmarshal(mock.Anything, "schema-test", []byte("e1")).
		Return(opencdc.StructuredData{"k": "v"}, nil)

	events := make(chan *EventData) // never read
	s := &Subscriber{
		c:            m,
		sub:          stream,
		events:       events,
		topic:        "topic1",
		replayPreset: eventbusv1.ReplayPreset_EARLIEST,
		logger:       zerolog.Nop(),
	}

	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ctx) }()

	// Prove process is blocked in the send, or the test passes vacuously.
	deadline := time.Now().Add(5 * time.Second)
	for !processBlockedOnSend() {
		if time.Now().After(deadline) {
			t.Fatal("process is not blocked sending on the events channel")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-runDone:
		is.True(err != nil)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return while process was blocked on the events channel")
	}
	is.Equal(goroutinesIn("(*Subscriber).process"), 0) // nothing left that can send

	// What the iterator used to do once Run returned.
	close(events)
	time.Sleep(50 * time.Millisecond)
}

// processBlockedOnSend reports whether a process goroutine is parked in the
// send to the events channel (a plain send, or a select around it).
func processBlockedOnSend() bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "(*Subscriber).process") && (strings.Contains(g, "chan send") || strings.Contains(g, "[select")) {
			return true
		}
	}

	return false
}
