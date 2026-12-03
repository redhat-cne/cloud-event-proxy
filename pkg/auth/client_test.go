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

//go:build unittests
// +build unittests

package auth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	restapi "github.com/redhat-cne/rest-api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRejectInsecureRedirect(t *testing.T) {
	httpsReq, _ := http.NewRequest("GET", "https://example.com/x", nil)
	assert.NoError(t, rejectInsecureRedirect(httpsReq, nil))
	via := make([]*http.Request, 9)
	via[0] = httpsReq
	assert.NoError(t, rejectInsecureRedirect(httpsReq, via))
	assert.Error(t, rejectInsecureRedirect(httpsReq, make([]*http.Request, 10)))
	otherHost, _ := http.NewRequest("GET", "https://other.example/x", nil)
	assert.Error(t, rejectInsecureRedirect(otherHost, via))

	httpReq, _ := http.NewRequest("GET", "http://example.com/x", nil)
	assert.Error(t, rejectInsecureRedirect(httpReq, nil))
}

func TestNewAuthenticatedClient_NilConfig(t *testing.T) {
	ac, err := NewAuthenticatedClient(nil)
	require.NoError(t, err)
	require.NotNil(t, ac)
	assert.False(t, ac.IsAuthenticated())
	assert.NotNil(t, ac.GetClient())
	assert.NotNil(t, ac.GetAuthConfig())
}

func TestNewAuthenticatedClient_InvalidConfig(t *testing.T) {
	// mTLS enabled but no cert paths => Validate fails.
	cfg := &AuthConfig{AuthConfig: &restapi.AuthConfig{EnableMTLS: true}}
	_, err := NewAuthenticatedClient(cfg)
	assert.Error(t, err)
}

func TestNewAuthenticatedClient_MTLS(t *testing.T) {
	cert, key, ca := writeTestCerts(t)
	cfg := &AuthConfig{
		AuthConfig:     &restapi.AuthConfig{EnableMTLS: true, CACertPath: ca},
		ClientCertPath: cert,
		ClientKeyPath:  key,
	}
	ac, err := NewAuthenticatedClient(cfg)
	require.NoError(t, err)
	assert.True(t, ac.IsAuthenticated())
	tr, ok := ac.GetClient().Transport.(*authenticatedTransport)
	require.True(t, ok)
	assert.NotNil(t, tr.TLSClientConfig)
}

func TestNewAuthenticatedClient_OAuth(t *testing.T) {
	tok := writeFile(t, "token", "  the-token\n")
	cfg := &AuthConfig{AuthConfig: &restapi.AuthConfig{EnableOAuth: true, ServiceAccountToken: tok}}
	ac, err := NewAuthenticatedClient(cfg)
	require.NoError(t, err)
	assert.True(t, ac.IsAuthenticated())
	assert.NotNil(t, ac.GetClient().CheckRedirect)
}

func TestNewAuthenticatedClient_OAuthMissingToken(t *testing.T) {
	cfg := &AuthConfig{AuthConfig: &restapi.AuthConfig{EnableOAuth: true, ServiceAccountToken: "/nope/token"}}
	_, err := NewAuthenticatedClient(cfg)
	assert.Error(t, err)
}

func TestDo_OAuthRejectsCleartext(t *testing.T) {
	tok := writeFile(t, "token", "the-token")
	cfg := &AuthConfig{AuthConfig: &restapi.AuthConfig{EnableOAuth: true, ServiceAccountToken: tok}}
	ac, err := NewAuthenticatedClient(cfg)
	require.NoError(t, err)

	req, _ := http.NewRequest("GET", "http://insecure.example.com/x", nil)
	response, requestErr := ac.Do(req)
	if response != nil {
		response.Body.Close()
	}
	assert.Error(t, requestErr, "bearer token must not be sent over cleartext http")
}

func TestDo_OAuthSetsBearerOverHTTPS(t *testing.T) {
	var gotAuth, gotCT string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	tok := writeFile(t, "token", "  the-token\n")
	cfg := &AuthConfig{AuthConfig: &restapi.AuthConfig{EnableOAuth: true, ServiceAccountToken: tok}}
	ac, err := NewAuthenticatedClient(cfg)
	require.NoError(t, err)
	// Trust the test server's TLS cert (same-package access to the unexported client).
	ac.client.Transport.(*authenticatedTransport).Transport = ts.Client().Transport.(*http.Transport)

	resp, err := ac.Get(ts.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, "Bearer the-token", gotAuth)
	assert.Equal(t, "application/json", gotCT, "default content-type must be set")
}

func TestAuthenticatedTransportReloadsTokenOnRedirect(t *testing.T) {
	tokenPath := writeFile(t, "token", "original-token")
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			assert.Equal(t, "Bearer original-token", r.Header.Get("Authorization"))
			if err := os.WriteFile(tokenPath, []byte("rotated-token"), 0600); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			http.Redirect(w, r, "/events", http.StatusTemporaryRedirect)
			return
		}
		assert.Equal(t, "Bearer rotated-token", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ac, err := NewAuthenticatedClient(&AuthConfig{AuthConfig: &restapi.AuthConfig{
		EnableOAuth: true, ServiceAccountToken: tokenPath,
	}})
	require.NoError(t, err)
	client := ac.GetClient()
	client.Transport.(*authenticatedTransport).Transport = ts.Client().Transport.(*http.Transport)
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/start", nil)
	require.NoError(t, err)
	response, err := client.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	assert.Empty(t, req.Header.Get("Authorization"))
}

func TestHTTPMethods_NoAuth(t *testing.T) {
	var seen []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	ac, err := NewAuthenticatedClient(nil)
	require.NoError(t, err)

	for _, call := range []func() (*http.Response, error){
		func() (*http.Response, error) { return ac.Get(ts.URL) },
		func() (*http.Response, error) { return ac.Post(ts.URL, []byte(`{}`)) },
		func() (*http.Response, error) { return ac.Put(ts.URL) },
		func() (*http.Response, error) { return ac.Delete(ts.URL) },
	} {
		resp, err := call()
		require.NoError(t, err)
		resp.Body.Close()
	}
	assert.Equal(t, []string{"GET", "POST", "PUT", "DELETE"}, seen)
}

func TestRefreshOAuthToken(t *testing.T) {
	// Disabled => no error.
	acOff, err := NewAuthenticatedClient(nil)
	require.NoError(t, err)
	assert.NoError(t, acOff.RefreshOAuthToken())

	// Enabled with readable token => no error.
	tok := writeFile(t, "token", "the-token")
	cfg := &AuthConfig{AuthConfig: &restapi.AuthConfig{EnableOAuth: true, ServiceAccountToken: tok}}
	ac, err := NewAuthenticatedClient(cfg)
	require.NoError(t, err)
	assert.NoError(t, ac.RefreshOAuthToken())
}
