// Copyright 2025 The Cloud Native Events Authors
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

package auth

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"os"

	restapi "github.com/redhat-cne/rest-api/v2"
	log "github.com/sirupsen/logrus"
)

// ClientAuthConfig extends the base AuthConfig with client-specific certificate paths
type ClientAuthConfig struct {
	*restapi.AuthConfig
	// Client-specific certificate paths (different from server paths in base AuthConfig)
	ClientCertPath string `json:"clientCertPath"`
	ClientKeyPath  string `json:"clientKeyPath"`
	TLSServerName  string `json:"tlsServerName"`
}

// AuthConfig is an alias for ClientAuthConfig for backward compatibility
type AuthConfig = ClientAuthConfig

// LoadAuthConfig loads authentication configuration from a JSON file
func LoadAuthConfig(configPath string) (*ClientAuthConfig, error) {
	if configPath == "" {
		log.Info("No authentication config path provided, using default (no auth)")
		return &ClientAuthConfig{
			AuthConfig: &restapi.AuthConfig{},
		}, nil
	}

	// Check if file exists
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("authentication config file not found: %s", configPath)
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read authentication config file %s: %v", configPath, err)
	}

	var config ClientAuthConfig
	if err = json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal authentication config: %v", err)
	}

	// Initialize embedded AuthConfig if it's nil
	if config.AuthConfig == nil {
		config.AuthConfig = &restapi.AuthConfig{}
	}

	log.Infof("Loaded authentication config from %s", configPath)
	return &config, nil
}

// Validate validates the authentication configuration
func (c *ClientAuthConfig) Validate() error {
	if c.EnableMTLS {
		if c.ClientCertPath == "" {
			return fmt.Errorf("client certificate path is required when mTLS is enabled")
		}
		if c.ClientKeyPath == "" {
			return fmt.Errorf("client key path is required when mTLS is enabled")
		}
		if c.CACertPath == "" {
			return fmt.Errorf("CA certificate path is required when mTLS is enabled")
		}

		// Check if certificate files exist
		if _, err := os.Stat(c.ClientCertPath); os.IsNotExist(err) {
			return fmt.Errorf("client certificate file not found: %s", c.ClientCertPath)
		}
		if _, err := os.Stat(c.ClientKeyPath); os.IsNotExist(err) {
			return fmt.Errorf("client key file not found: %s", c.ClientKeyPath)
		}
		if _, err := os.Stat(c.CACertPath); os.IsNotExist(err) {
			return fmt.Errorf("CA certificate file not found: %s", c.CACertPath)
		}
	}

	if c.EnableOAuth {
		if c.ServiceAccountToken == "" {
			return fmt.Errorf("service account token path is required when OAuth is enabled")
		}

		// Check if service account token file exists
		if _, err := os.Stat(c.ServiceAccountToken); os.IsNotExist(err) {
			return fmt.Errorf("service account token file not found: %s", c.ServiceAccountToken)
		}
	}

	return nil
}

// CreateTLSConfig configures server trust and, when enabled, the mTLS identity.
func (c *ClientAuthConfig) CreateTLSConfig() (*tls.Config, error) {
	if !c.hasTLSConfig() {
		return nil, nil
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.TLSServerName}
	if c.EnableMTLS {
		cert, err := tls.LoadX509KeyPair(c.ClientCertPath, c.ClientKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	if c.CACertPath != "" {
		caCert, err := os.ReadFile(c.CACertPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read CA certificate: %w", err)
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate")
		}
	}
	// Apply the centrally-managed TLS profile (min version + cipher suites)
	// sourced from the cluster TLSSecurityProfile. It may raise MinVersion above
	// the TLS 1.2 floor. No hostname verification is skipped: FQDN / service-DNS
	// connections must present a valid server certificate signed by the
	// configured CA. In-pod loopback callers use the plaintext localhost
	// fast-path and never reach this path.
	c.ApplyTLSProfile(tlsConfig)

	log.Info("Created TLS client configuration")
	return tlsConfig, nil
}

func (c *ClientAuthConfig) hasTLSConfig() bool {
	return c.EnableMTLS || c.CACertPath != "" || c.TLSServerName != "" ||
		c.TLSMinVersion != "" || len(c.TLSCipherSuites) > 0 || len(c.TLSGroups) > 0
}

// CreateServerTLSConfig builds a TLS configuration for an inbound server, such
// as the event-consumer callback endpoint that receives pushed CloudEvents.
// It presents the server certificate (ServerCertPath/ServerKeyPath) and, when a
// CA is configured, verifies a client certificate presented by the pushing
// producer (mTLS). Client certs are verified when presented but not strictly
// required, so a producer may instead authenticate with an OAuth bearer token
// and an in-pod loopback caller needs no cert. The centrally-managed TLS profile
// (min version + cipher suites from the cluster TLSSecurityProfile) is applied
// on top.
//
// This is the server-role counterpart of CreateTLSConfig: per O-RAN CR-0003
// clause 4.1.1 a callback reachable from a separate POD/VM must be protected by
// an authorization mechanism (clause 3.2 — mTLS and/or OAuth), so the consumer
// callback cannot serve plaintext once authentication is enabled.
func (c *ClientAuthConfig) CreateServerTLSConfig() (*tls.Config, error) {
	if c.ServerCertPath == "" || c.ServerKeyPath == "" {
		return nil, fmt.Errorf("server certificate and key paths are required for a TLS callback server")
	}

	cert, err := tls.LoadX509KeyPair(c.ServerCertPath, c.ServerKeyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load server certificate: %v", err)
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	if c.CACertPath != "" {
		var caCert []byte
		if caCert, err = os.ReadFile(c.CACertPath); err != nil {
			return nil, fmt.Errorf("failed to read CA certificate: %v", err)
		}
		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate")
		}
		tlsConfig.ClientCAs = caCertPool
		// Verify a client certificate when the producer presents one (mTLS) but
		// do not hard-require it at the handshake: a producer may authenticate
		// with an OAuth bearer token instead, and same-pod loopback pushes carry
		// no cert. This mirrors rest-api's server TLS config.
		//
		// SECURITY CONTRACT: because a missing client certificate is tolerated
		// here, the HTTP handler in front of this listener MUST enforce
		// authentication per request - require a verified client certificate
		// when EnableMTLS and validate the bearer token when EnableOAuth (with a
		// same-pod loopback exemption), exactly as rest-api's
		// combinedAuthMiddleware and the example consumer's callbackAuthMiddleware
		// do. Serving traffic straight off this tls.Config without that handler
		// would accept unauthenticated requests.
		tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
	}

	c.ApplyTLSProfile(tlsConfig)

	log.Info("Created TLS configuration for callback server")
	return tlsConfig, nil
}

// GetOAuthToken reads the OAuth token from the service account token file
func (c *ClientAuthConfig) GetOAuthToken() (string, error) {
	if !c.EnableOAuth {
		return "", nil
	}

	token, err := os.ReadFile(c.ServiceAccountToken)
	if err != nil {
		return "", fmt.Errorf("failed to read service account token: %v", err)
	}

	return string(token), nil
}

// IsAuthenticationEnabled returns true if either mTLS or OAuth is enabled
func (c *ClientAuthConfig) IsAuthenticationEnabled() bool {
	return c.EnableMTLS || c.EnableOAuth
}

// GetConfigSummary returns a summary of the authentication configuration
func (c *ClientAuthConfig) GetConfigSummary() string {
	summary := "Authentication Configuration:\n"
	summary += fmt.Sprintf("  mTLS: %t\n", c.EnableMTLS)
	if c.EnableMTLS {
		summary += fmt.Sprintf("    Client Cert: %s\n", c.ClientCertPath)
		summary += fmt.Sprintf("    Client Key: %s\n", c.ClientKeyPath)
		summary += fmt.Sprintf("    CA Cert: %s\n", c.CACertPath)
		summary += fmt.Sprintf("    Use Service CA: %t\n", c.UseServiceCA)
	}
	summary += fmt.Sprintf("  OAuth: %t\n", c.EnableOAuth)
	if c.EnableOAuth {
		summary += fmt.Sprintf("    Service Account: %s\n", c.ServiceAccountName)
		summary += fmt.Sprintf("    Token Path: %s\n", c.ServiceAccountToken)
		summary += fmt.Sprintf("    Use OpenShift OAuth: %t\n", c.UseOpenShiftOAuth)
	}
	return summary
}
