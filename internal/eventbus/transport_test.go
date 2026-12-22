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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/conduitio-labs/conduit-connector-salesforce/config"
	eventbusv1 "github.com/conduitio-labs/conduit-connector-salesforce/internal/proto/eventbus/v1"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startServer serves the Pub/Sub API (every method unimplemented) with or
// without TLS and returns its address.
func startServer(t *testing.T, withTLS bool) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if withTLS {
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{selfSignedCert(t)},
			MinVersion:   tls.VersionTLS12,
		})))
	}
	srv := grpc.NewServer(opts...)
	eventbusv1.RegisterPubSubServer(srv, eventbusv1.UnimplementedPubSubServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	return lis.Addr().String()
}

// connects reports whether a call over a connection built with conf's
// transport gets through the handshake: the server answers Unimplemented.
func connects(t *testing.T, addr string, conf config.Config) bool {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(transportCredentials(conf)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = eventbusv1.NewPubSubClient(conn).GetTopic(ctx, &eventbusv1.TopicRequest{TopicName: "t"})

	return status.Code(err) == codes.Unimplemented
}

func TestTransport_Modes(t *testing.T) {
	tlsAddr := startServer(t, true)
	plainAddr := startServer(t, false)

	tests := []struct {
		name string
		conf config.Config
		mode config.TransportMode
		// whether the call gets through to the (self-signed) TLS server and
		// to the plaintext server
		tlsServer, plainServer bool
	}{
		// Default: verified TLS. The self-signed server is rejected and a
		// plaintext server is never spoken to.
		{"default", config.Config{}, config.TransportTLS, false, false},
		{"tlsSkipVerify", config.Config{TLSSkipVerify: true}, config.TransportTLSSkipVerify, true, false},
		{"insecurePlaintext", config.Config{InsecurePlaintext: true}, config.TransportPlaintext, false, true},
		// Deprecated flag: TLS without verification, never plaintext.
		{"insecureSkipVerify (deprecated)", config.Config{InsecureSkipVerify: true}, config.TransportTLSSkipVerify, true, false}, //nolint:staticcheck // SA1019: the deprecated flag is the subject
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			is.Equal(tc.conf.Transport(), tc.mode)
			is.Equal(connects(t, tlsAddr, tc.conf), tc.tlsServer)
			is.Equal(connects(t, plainAddr, tc.conf), tc.plainServer)
		})
	}
}

func TestConfig_PlaintextConflict(t *testing.T) {
	is := is.New(t)
	c := config.Config{
		ClientID: "i", ClientSecret: "s", OAuthEndpoint: "http://x", PubsubAddress: "h:1",
		InsecurePlaintext: true, TLSSkipVerify: true,
	}
	is.True(c.Validate(context.Background()) != nil)
	c.TLSSkipVerify, c.InsecureSkipVerify = false, true //nolint:staticcheck // SA1019: deprecated flag under test
	is.True(c.Validate(context.Background()) != nil)
	c.InsecureSkipVerify = false //nolint:staticcheck // SA1019: deprecated flag under test
	is.NoErr(c.Validate(context.Background()))
}

func TestConfig_WarnInsecure(t *testing.T) {
	tests := []struct {
		name string
		conf config.Config
		want []string
	}{
		{"default is silent", config.Config{}, nil},
		{"tlsSkipVerify", config.Config{TLSSkipVerify: true}, []string{"tlsSkipVerify", "DISABLED"}},
		{"insecurePlaintext", config.Config{InsecurePlaintext: true}, []string{"insecurePlaintext", "unencrypted"}},
		{"deprecated flag", config.Config{InsecureSkipVerify: true}, //nolint:staticcheck // SA1019: deprecated flag under test
			[]string{"insecureSkipVerify", "deprecated", "tlsSkipVerify"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			var buf bytes.Buffer
			ctx := zerolog.New(&buf).WithContext(context.Background())
			tc.conf.WarnInsecure(ctx)
			is.Equal(buf.Len() == 0, tc.want == nil)
			if tc.want != nil {
				is.True(strings.Contains(buf.String(), `"level":"warn"`)) // loud: a warning, not debug
			}
			for _, w := range tc.want {
				is.True(strings.Contains(buf.String(), w))
			}
		})
	}
}
