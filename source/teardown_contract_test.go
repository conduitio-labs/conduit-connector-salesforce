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

package source_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	salesforce "github.com/conduitio-labs/conduit-connector-salesforce"
	eventbusv1 "github.com/conduitio-labs/conduit-connector-salesforce/internal/proto/eventbus/v1"
	"github.com/conduitio-labs/conduit-connector-salesforce/source"
	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-connector-sdk"
	"github.com/hamba/avro"
	"github.com/matryer/is"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// These tests run the source behind the real SDK middleware (NewSource) against
// an in-process fake of the Salesforce OAuth endpoint and Pub/Sub gRPC API. The
// fake can stall at an exact step, so a blocking call that ignores ctx shows
// up as a Teardown that does not return. They need no Salesforce org.

const fakeSchemaJSON = `{"type":"record","name":"Evt","fields":[{"name":"msg","type":"string"}]}`

type fakeSalesforce struct {
	eventbusv1.UnimplementedPubSubServer

	oauth *httptest.Server
	addr  string

	sendEvents  bool // send three events in one response, then stay silent
	hangToken   bool // token endpoint never answers
	hangTopic   bool // GetTopic never answers
	denyTopic   bool // GetTopic says the client cannot subscribe
	subscribed  chan struct{}
	stop        chan struct{}
	openConns   atomic.Int64
	acceptCount atomic.Int64
}

type countingListener struct {
	net.Listener
	f *fakeSalesforce
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.f.openConns.Add(1)
	l.f.acceptCount.Add(1)

	return &countingConn{Conn: c, f: l.f}, nil
}

type countingConn struct {
	net.Conn
	f    *fakeSalesforce
	once sync.Once
}

func (c *countingConn) Close() error {
	c.once.Do(func() { c.f.openConns.Add(-1) })

	return c.Conn.Close()
}

func newFakeSalesforce(t *testing.T, configure func(*fakeSalesforce)) *fakeSalesforce {
	t.Helper()

	f := &fakeSalesforce{subscribed: make(chan struct{}, 8), stop: make(chan struct{})}
	if configure != nil {
		configure(f)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/services/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		if f.hangToken {
			select {
			case <-r.Context().Done():
			case <-f.stop:
			}

			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token": "tok", "instance_url": "https://x", "token_type": "Bearer",
		})
	})
	mux.HandleFunc("/services/oauth2/userinfo", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"user_id": "u", "organization_id": "o"})
	})
	f.oauth = httptest.NewServer(mux)

	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = lis.Addr().String()
	srv := grpc.NewServer()
	eventbusv1.RegisterPubSubServer(srv, f)
	go func() { _ = srv.Serve(countingListener{Listener: lis, f: f}) }()

	t.Cleanup(func() {
		close(f.stop)
		srv.Stop()
		f.oauth.Close()
	})

	return f
}

func (f *fakeSalesforce) GetTopic(ctx context.Context, req *eventbusv1.TopicRequest) (*eventbusv1.TopicInfo, error) {
	if f.hangTopic {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.stop:
			return nil, status.Error(codes.Unavailable, "stopped")
		}
	}

	return &eventbusv1.TopicInfo{
		TopicName:    req.GetTopicName(),
		SchemaId:     "schema-1",
		CanSubscribe: !f.denyTopic,
	}, nil
}

func (f *fakeSalesforce) GetSchema(context.Context, *eventbusv1.SchemaRequest) (*eventbusv1.SchemaInfo, error) {
	return &eventbusv1.SchemaInfo{SchemaId: "schema-1", SchemaJson: fakeSchemaJSON}, nil
}

func (f *fakeSalesforce) Subscribe(stream eventbusv1.PubSub_SubscribeServer) error {
	if _, err := stream.Recv(); err != nil { // the first FetchRequest
		return err
	}
	f.subscribed <- struct{}{}

	if f.sendEvents {
		sch := avro.MustParse(fakeSchemaJSON)
		payload, err := avro.Marshal(sch, map[string]any{"msg": "hello"})
		if err != nil {
			return err
		}
		var evs []*eventbusv1.ConsumerEvent
		for _, id := range []string{"1", "2", "3"} {
			evs = append(evs, &eventbusv1.ConsumerEvent{
				Event:    &eventbusv1.ProducerEvent{Id: "e" + id, SchemaId: "schema-1", Payload: payload},
				ReplayId: []byte("replay-" + id),
			})
		}
		if err := stream.Send(&eventbusv1.FetchResponse{
			Events: evs, LatestReplayId: []byte("replay-3"), PendingNumRequested: 10,
		}); err != nil {
			return err
		}
	}

	select {
	case <-stream.Context().Done():
	case <-f.stop:
	}

	return nil
}

// cfg returns the connector config. batch "0" is the connector's default
// (passthrough); any other value turns on read-ahead batching with a 100ms
// window (an explicit size with delay 0 would wait for a full batch).
func (f *fakeSalesforce) cfg(batch string) config.Config {
	c := config.Config{
		"clientID":           "id",
		"clientSecret":       "secret",
		"oauthEndpoint":      f.oauth.URL,
		"pubsubAddress":      f.addr,
		"insecureSkipVerify": "true", // plaintext gRPC, see grpc.go
		"topicNames":         "/event/Test__e",
		"sdk.batch.size":     batch,
	}
	if batch != "0" {
		c["sdk.batch.delay"] = "100ms"
	}

	return c
}

func newConfiguredSource(t *testing.T, cfg config.Config) sdk.Source {
	t.Helper()
	src := source.NewSource()
	if err := sdk.Util.ParseConfig(context.Background(), cfg, src.Config(), salesforce.Connector.NewSpecification().SourceParams); err != nil {
		t.Fatal(err)
	}

	return src
}

// goroutineIn reports whether a goroutine's stack contains every given text.
func goroutineIn(texts ...string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
next:
	for _, g := range strings.Split(string(buf), "\n\n") {
		for _, s := range texts {
			if !strings.Contains(g, s) {
				continue next
			}
		}

		return true
	}

	return false
}

// read reads from src the way the engine does for the given batch setting:
// Read in passthrough, ReadN when batching is on.
func read(ctx context.Context, src sdk.Source, batch string) ([]opencdc.Record, error) {
	if batch == "0" {
		r, err := src.Read(ctx)
		return []opencdc.Record{r}, err
	}

	return src.ReadN(ctx, 10)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// teardownWithin runs Teardown and fails if it takes longer than d. The real
// timeouts in the connector are 5 s, so d is below that: a Teardown that is
// only released by a timeout is a failure.
func teardownWithin(t *testing.T, src sdk.Source, d time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- src.Teardown(context.Background()) }()
	select {
	case err := <-done:
		t.Logf("Teardown returned after %v (err: %v)", time.Since(start), err)
	case <-time.After(d):
		t.Fatalf("Teardown did not return within %v", d)
	}
}

// TestSource_TeardownContract_OpenBlocked stalls Open at each step that waits
// on Salesforce. Teardown cancels the Open ctx (SDK v0.18), so the blocked call
// must return at once.
func TestSource_TeardownContract_OpenBlocked(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*fakeSalesforce)
		// text of a stack frame proving Open is parked in that step
		inStack string
	}{
		{"oauth token", func(f *fakeSalesforce) { f.hangToken = true }, "(*oauth).obtainToken"},
		{"topic permission check", func(f *fakeSalesforce) { f.hangTopic = true }, "(*client).getTopic"},
	}
	for _, tc := range cases {
		for _, batch := range []string{"0", "10"} {
			t.Run(tc.name+"/batch="+batch, func(t *testing.T) {
				is := is.New(t)
				f := newFakeSalesforce(t, tc.configure)
				src := newConfiguredSource(t, f.cfg(batch))

				openDone := make(chan error, 1)
				go func() { openDone <- src.Open(context.Background(), nil) }()

				// Open must be parked in the target step, or the test
				// would pass without exercising it.
				waitFor(t, "Open blocked in "+tc.inStack, func() bool {
					return goroutineIn("source.(*Source).Open", tc.inStack)
				})

				teardownWithin(t, src, 3*time.Second)

				select {
				case err := <-openDone:
					is.True(err != nil) // a blocked Open must fail, not succeed
				case <-time.After(5 * time.Second):
					t.Fatal("Open did not return after Teardown")
				}
				is.True(src.Open(context.Background(), nil) != nil) // Open after Teardown errors
			})
		}
	}
}

// TestSource_TeardownContract_ReadBlocked parks the read loop on an empty
// subscription: the stream is open and Salesforce sends nothing.
func TestSource_TeardownContract_ReadBlocked(t *testing.T) {
	for _, batch := range []string{"0", "10"} {
		t.Run("batch="+batch, func(t *testing.T) {
			is := is.New(t)
			f := newFakeSalesforce(t, nil)
			src := newConfiguredSource(t, f.cfg(batch))
			is.NoErr(src.Open(context.Background(), nil))
			<-f.subscribed

			readDone := make(chan error, 1)
			go func() {
				_, err := read(context.Background(), src, batch)
				readDone <- err
			}()
			waitFor(t, "Read blocked in iterator.Next", func() bool {
				return goroutineIn("source.(*iterator).Next", "[select")
			})

			teardownWithin(t, src, 3*time.Second)
			select {
			case err := <-readDone:
				t.Logf("Read returned: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("Read did not return after Teardown")
			}
			is.True(src.Open(context.Background(), nil) != nil)
			waitFor(t, "gRPC connection closed", func() bool { return f.openConns.Load() == 0 })
		})
	}
}

// TestSource_TeardownContract_SubscriberBlockedOnSend: the engine reads one
// record and stops reading; the subscriber is parked handing out the next one.
// Teardown must still return, and must not panic or leave the goroutine behind.
func TestSource_TeardownContract_SubscriberBlockedOnSend(t *testing.T) {
	for _, batch := range []string{"0", "10"} {
		t.Run("batch="+batch, func(t *testing.T) {
			is := is.New(t)
			f := newFakeSalesforce(t, func(f *fakeSalesforce) { f.sendEvents = true })
			src := newConfiguredSource(t, f.cfg(batch))
			is.NoErr(src.Open(context.Background(), nil))

			recs, err := read(context.Background(), src, batch)
			is.NoErr(err)
			is.True(len(recs) >= 1)

			if batch == "0" {
				// Passthrough: nothing reads ahead, so the subscriber is
				// parked handing out the second event. With batching on,
				// the read-ahead drains the channel and the subscriber
				// waits in Recv instead; Teardown must work there too.
				waitFor(t, "subscriber blocked handing out an event", func() bool {
					return goroutineIn("eventbus.(*Subscriber).process", "[select")
				})
			}

			teardownWithin(t, src, 3*time.Second)
			waitFor(t, "subscriber goroutine gone", func() bool {
				return !goroutineIn("eventbus.(*Subscriber).process")
			})
			waitFor(t, "gRPC connection closed", func() bool { return f.openConns.Load() == 0 })
			is.True(src.Open(context.Background(), nil) != nil)
		})
	}
}

// TestSource_OpenFailureClosesConnection: Open creates the gRPC client before
// the subscription can fail. Teardown does not know about it (the iterator was
// never built), so Open itself has to release the connection.
func TestSource_OpenFailureClosesConnection(t *testing.T) {
	is := is.New(t)
	f := newFakeSalesforce(t, func(f *fakeSalesforce) { f.denyTopic = true })
	src := newConfiguredSource(t, f.cfg("0"))

	err := src.Open(context.Background(), nil)
	is.True(err != nil)
	is.True(strings.Contains(err.Error(), "not allowed to subscribe"))
	is.True(f.acceptCount.Load() > 0) // the client did dial

	waitFor(t, "gRPC connection closed after failed Open", func() bool { return f.openConns.Load() == 0 })
	is.NoErr(src.Teardown(context.Background())) // Teardown after a failed Open
}

func TestSource_TeardownContract_NoOpen(t *testing.T) {
	is := is.New(t)
	src := source.NewSource()
	is.NoErr(src.Teardown(context.Background()))
	is.True(src.Open(context.Background(), nil) != nil)
}

// TestSource_BatchDefaultsStayPassthrough pins the effective defaults. SDK
// v0.18 defaults sdk.batch.size to 100, which would silently turn on read-ahead
// batching for a connector that has always been passthrough.
func TestSource_BatchDefaultsStayPassthrough(t *testing.T) {
	is := is.New(t)

	// Before parsing: the pin in NewSource is what makes the generated spec
	// (connector.yaml, README) say 0.
	src := source.NewSource()
	pinned, ok := src.Config().(*source.Config)
	is.True(ok)
	is.True(pinned.BatchSize != nil && *pinned.BatchSize == 0)
	is.True(pinned.BatchDelay != nil && *pinned.BatchDelay == 0)

	// After parsing a config that does not mention batching.
	err := sdk.Util.ParseConfig(context.Background(), config.Config{
		"clientID": "id", "clientSecret": "s", "oauthEndpoint": "http://x", "topicNames": "t",
	}, src.Config(), salesforce.Connector.NewSpecification().SourceParams)
	is.NoErr(err)
	cfg, ok := src.Config().(*source.Config)
	is.True(ok)
	is.True(cfg.BatchSize != nil && cfg.BatchDelay != nil)
	is.Equal(*cfg.BatchSize, 0)
	is.Equal(*cfg.BatchDelay, time.Duration(0))

	// And what the published spec says.
	params := salesforce.Connector.NewSpecification().SourceParams
	is.Equal(params["sdk.batch.size"].Default, "0")
	// The generator renders the zero duration as "0s".
	delay, err := time.ParseDuration(params["sdk.batch.delay"].Default)
	is.NoErr(err)
	is.Equal(delay, time.Duration(0))
}
