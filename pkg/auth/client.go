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
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"time"

	restapi "github.com/redhat-cne/rest-api/v2"
	log "github.com/sirupsen/logrus"
)

// AuthenticatedClient wraps an HTTP client with authentication capabilities
type AuthenticatedClient struct {
	client     *http.Client
	authConfig *AuthConfig
}

// rejectInsecureRedirect refuses to follow a redirect to a non-HTTPS target so
// that a credential-bearing request cannot be downgraded to cleartext.
func rejectInsecureRedirect(req *http.Request, via []*http.Request) error {
	// A custom redirect policy replaces net/http's default limit.
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return fmt.Errorf("refusing cross-host authenticated redirect")
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing to follow redirect to non-HTTPS URL %q", req.URL.Redacted())
	}
	return nil
}

// NewAuthenticatedClient creates a new authenticated HTTP client
func NewAuthenticatedClient(authConfig *AuthConfig) (*AuthenticatedClient, error) {
	if authConfig == nil {
		// Return a basic HTTP client if no auth config is provided
		return &AuthenticatedClient{
			client: &http.Client{
				Timeout: 30 * time.Second,
			},
			// Initialize the embedded AuthConfig so the no-auth client is safe
			// to use: Do/IsAuthenticated read promoted fields (EnableOAuth,
			// EnableMTLS) that would nil-panic on an uninitialized embed.
			authConfig: &AuthConfig{AuthConfig: &restapi.AuthConfig{}},
		}, nil
	}

	// Validate the configuration
	if err := authConfig.Validate(); err != nil {
		return nil, fmt.Errorf("invalid authentication configuration: %v", err)
	}

	client := &http.Client{
		Timeout: 30 * time.Second,
	}

	tlsConfig, err := authConfig.CreateTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to create TLS configuration: %w", err)
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig}
	if authConfig.IsAuthenticationEnabled() {
		client.Transport = &authenticatedTransport{Transport: transport, config: authConfig}
	} else if tlsConfig != nil {
		client.Transport = transport
	}
	if authConfig.IsAuthenticationEnabled() || authConfig.TLSServerName != "" {
		client.CheckRedirect = rejectInsecureRedirect
	}
	if authConfig.EnableOAuth {
		if _, tokenErr := readBearerToken(authConfig); tokenErr != nil {
			return nil, tokenErr
		}
	}

	ac := &AuthenticatedClient{
		client:     client,
		authConfig: authConfig,
	}

	log.Info("Created authenticated HTTP client")
	return ac, nil
}

// authenticatedTransport applies credentials to each HTTPS request, including
// requests created by net/http after the redirect policy accepts a redirect.
type authenticatedTransport struct {
	*http.Transport
	config *AuthConfig
}

func (t *authenticatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("refusing authenticated request to non-HTTPS URL %q", req.URL.Redacted())
	}
	if t.config.EnableOAuth {
		token, err := readBearerToken(t.config)
		if err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		req = req.Clone(req.Context())
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return t.Transport.RoundTrip(req)
}

func readBearerToken(config *AuthConfig) (string, error) {
	token, err := config.GetOAuthToken()
	if err != nil {
		return "", fmt.Errorf("failed to read OAuth token: %w", err)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", fmt.Errorf("OAuth token file is empty")
	}
	return token, nil
}

// Do sends a request, adding the legacy JSON content type when absent.
func (ac *AuthenticatedClient) Do(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Content-Type") == "" {
		req = req.Clone(req.Context())
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		req.Header.Set("Content-Type", "application/json")
	}
	return ac.client.Do(req)
}

// Get performs a GET request with authentication
func (ac *AuthenticatedClient) Get(url string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GET request: %v", err)
	}

	return ac.Do(req)
}

// Post performs a POST request with authentication
func (ac *AuthenticatedClient) Post(url string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create POST request: %v", err)
	}

	return ac.Do(req)
}

// Put performs a PUT request with authentication
func (ac *AuthenticatedClient) Put(url string) (*http.Response, error) {
	req, err := http.NewRequest("PUT", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create PUT request: %v", err)
	}

	return ac.Do(req)
}

// Delete performs a DELETE request with authentication
func (ac *AuthenticatedClient) Delete(url string) (*http.Response, error) {
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create DELETE request: %v", err)
	}

	return ac.Do(req)
}

// GetClient returns the underlying HTTP client
func (ac *AuthenticatedClient) GetClient() *http.Client {
	return ac.client
}

// GetAuthConfig returns the authentication configuration
func (ac *AuthenticatedClient) GetAuthConfig() *AuthConfig {
	return ac.authConfig
}

// RefreshOAuthToken verifies the OAuth token is currently readable from the
// service account token file. The transport reloads the token on every request, so callers
// no longer need to invoke this to pick up a rotated token; it is retained to
// let callers proactively surface a missing/unreadable token file.
func (ac *AuthenticatedClient) RefreshOAuthToken() error {
	if !ac.authConfig.EnableOAuth {
		return nil
	}

	if _, err := readBearerToken(ac.authConfig); err != nil {
		return fmt.Errorf("failed to refresh OAuth token: %v", err)
	}

	log.Info("Verified OAuth token is readable")
	return nil
}

// IsAuthenticated returns true if the client is configured with authentication
func (ac *AuthenticatedClient) IsAuthenticated() bool {
	return ac.authConfig.IsAuthenticationEnabled()
}
