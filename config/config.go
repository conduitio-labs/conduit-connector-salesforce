// Copyright © 2024 Meroxa, Inc.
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

package config

import (
	"context"
	"fmt"
	"net"
	"net/url"

	sdk "github.com/conduitio/conduit-connector-sdk"
)

type Config struct {
	// ClientID is the client id from the salesforce app
	ClientID string `json:"clientID" validate:"required"`

	// ClientSecret is the client secret from the salesforce app
	ClientSecret string `json:"clientSecret" validate:"required"`

	// OAuthEndpoint is the OAuthEndpoint from the salesforce app
	OAuthEndpoint string `json:"oauthEndpoint" validate:"required"`

	// gRPC Pubsub Salesforce API address
	PubsubAddress string `json:"pubsubAddress" default:"api.pubsub.salesforce.com:7443"`

	// Deprecated: use `tlsSkipVerify` (or `insecurePlaintext`). It is treated as
	// `tlsSkipVerify`: TLS stays on and the server certificate is not verified.
	// Before v0.5.5 it switched TLS off entirely (plaintext gRPC).
	InsecureSkipVerify bool `json:"insecureSkipVerify" default:"false"`

	// TLSSkipVerify keeps TLS on but does not verify the server certificate.
	// The connection is encrypted but not authenticated: use it only for
	// testing against a server with a self-signed certificate.
	TLSSkipVerify bool `json:"tlsSkipVerify" default:"false"`

	// InsecurePlaintext turns TLS off: the OAuth access token and every record
	// cross the network unencrypted. Use it only against a local test server,
	// never against Salesforce.
	InsecurePlaintext bool `json:"insecurePlaintext" default:"false"`

	// Number of retries allowed per read before the connector errors out
	RetryCount uint `json:"retryCount" default:"10"`
}

// TransportMode is how the gRPC connection to the Pub/Sub API is secured.
type TransportMode int

const (
	// TransportTLS is TLS with the server certificate verified. The default.
	TransportTLS TransportMode = iota
	// TransportTLSSkipVerify is TLS without certificate verification.
	TransportTLSSkipVerify
	// TransportPlaintext is no TLS at all.
	TransportPlaintext
)

// Transport returns the transport mode. Plaintext is returned only when
// InsecurePlaintext is set; the deprecated InsecureSkipVerify never selects it.
func (c *Config) Transport() TransportMode {
	switch {
	case c.InsecurePlaintext:
		return TransportPlaintext
	case c.TLSSkipVerify || c.InsecureSkipVerify:
		return TransportTLSSkipVerify
	default:
		return TransportTLS
	}
}

// WarnInsecure logs a warning for every opt-in that weakens the connection.
func (c *Config) WarnInsecure(ctx context.Context) {
	logger := sdk.Logger(ctx)
	if c.InsecureSkipVerify {
		logger.Warn().Str("config_path", "insecureSkipVerify").
			Msg("insecureSkipVerify is deprecated and now means tlsSkipVerify: TLS stays on but the server certificate is NOT verified (it used to switch TLS off). Use tlsSkipVerify, or insecurePlaintext for a plaintext test server")
	}
	switch c.Transport() {
	case TransportTLSSkipVerify:
		logger.Warn().Str("config_path", "tlsSkipVerify").
			Msg("TLS certificate verification is DISABLED: the connection is encrypted but the server is not authenticated, a man in the middle can read the OAuth token and records")
	case TransportPlaintext:
		logger.Warn().Str("config_path", "insecurePlaintext").
			Msg("TLS is DISABLED: the OAuth access token and all records are sent unencrypted")
	case TransportTLS:
	}
}

func (c *Config) Validate(ctx context.Context) error {
	if c.InsecurePlaintext && (c.TLSSkipVerify || c.InsecureSkipVerify) {
		return fmt.Errorf("insecurePlaintext cannot be combined with tlsSkipVerify or insecureSkipVerify: pick one")
	}
	c.WarnInsecure(ctx)

	if _, err := url.Parse(c.OAuthEndpoint); err != nil {
		return fmt.Errorf("failed to parse oauth endpoint url: %w", err)
	}

	if c.PubsubAddress == "" {
		return fmt.Errorf("invalid pubsub address %q", c.PubsubAddress)
	}

	if _, _, err := net.SplitHostPort(c.PubsubAddress); err != nil {
		return fmt.Errorf("failed to parse pubsub address: %w", err)
	}

	return nil
}
