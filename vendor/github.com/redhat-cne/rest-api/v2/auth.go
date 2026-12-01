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

package restapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// schemeHTTPS is the URL scheme for TLS-protected endpoints.
const schemeHTTPS = "https"

type mutualTLSTransport struct {
	*http.Transport
	leaf *x509.Certificate
}

func (t *mutualTLSTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == schemeHTTPS && usableClientCertificate(t.leaf, time.Now()) {
		return t.Transport.RoundTrip(req)
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, fmt.Errorf("outbound mTLS requires HTTPS and a usable client certificate")
}

func usableClientCertificate(leaf *x509.Certificate, now time.Time) bool {
	if leaf == nil || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return false
	}
	if len(leaf.ExtKeyUsage) == 0 && len(leaf.UnknownExtKeyUsage) == 0 {
		return true
	}
	for _, usage := range leaf.ExtKeyUsage {
		if usage == x509.ExtKeyUsageClientAuth || usage == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}

// initMTLSCACertPool initializes the CA certificate pool for mTLS
func (s *Server) initMTLSCACertPool() error {
	if s.authConfig == nil || !s.authConfig.EnableMTLS || s.authConfig.CACertPath == "" {
		return nil
	}

	caCert, err := os.ReadFile(s.authConfig.CACertPath)
	if err != nil {
		log.Errorf("failed to read CA certificate: %v", err)
		return err
	}

	s.caCertPool = x509.NewCertPool()
	if !s.caCertPool.AppendCertsFromPEM(caCert) {
		log.Error("failed to parse CA certificate")
		return fmt.Errorf("failed to parse CA certificate")
	}

	log.Info("mTLS CA certificate pool initialized")
	return nil
}

// TokenInfo carries the authenticated identity returned by a TokenValidator.
type TokenInfo struct {
	Username  string
	UID       string
	Groups    []string
	Audiences []string
}

// TokenValidator validates an OAuth 2.0 / OIDC bearer token and returns the
// authenticated identity. Implementations are supplied by the embedding
// application (e.g. cloud-event-proxy uses the Kubernetes TokenReview API) so
// that this library remains free of any Kubernetes client dependency.
//
// A validator MUST cryptographically verify the token (signature and, when
// audiences are supplied, audience binding). Returning a non-nil error MUST
// cause the request to be rejected with 401.
type TokenValidator interface {
	ValidateToken(ctx context.Context, token string, audiences []string) (*TokenInfo, error)
}

// SetTokenValidator installs the bearer-token validator used when OAuth is
// enabled. When OAuth is enabled and no validator is installed, all
// non-localhost requests fail closed (401).
func (s *Server) SetTokenValidator(v TokenValidator) {
	s.tokenValidator = v
}

// isLoopbackRemoteAddr reports whether the request originates from the local
// loopback interface (same pod). Such requests never leave the pod's network
// namespace and are treated as a trusted fast-path.
func isLoopbackRemoteAddr(remoteAddr string) bool {
	if remoteAddr == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return host == "localhost"
}

// isLoopbackEndpointURI reports whether an endpoint URI's host is a loopback
// address (localhost, 127.0.0.0/8 or ::1). The ptp plugin self-registers its
// publishers with an in-pod loopback endpointURI; such an endpoint is the
// server's own dummy callback, already covered by the auth loopback fast-path,
// so its reachability need not (and under mTLS cannot) be probed against a
// Service-CA serving cert that only carries the *.svc SANs.
func isLoopbackEndpointURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return host == "localhost"
}

// validateEndpointURI performs SSRF hardening on a caller-supplied callback /
// endpoint URI (subscriber EndpointUri or publisher endpoint). Per O-RAN
// RHT-0003 the host may be localhost, an IP, or an FQDN, so those are allowed;
// link-local, cloud-metadata, multicast and unspecified addresses are rejected.
func validateEndpointURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid EndpointUri %q: %v", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != schemeHTTPS {
		return fmt.Errorf("EndpointUri scheme must be http or https, got %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("EndpointUri host is empty")
	}
	if ip := net.ParseIP(host); ip != nil && isBlockedDialIP(ip) {
		return fmt.Errorf("EndpointUri host %q is not an allowed address", host)
	}
	return nil
}

// isBlockedDialIP reports whether an IP is disallowed as an outbound
// destination. Loopback and private (RFC1918 / IPv6 ULA) addresses are
// permitted on purpose: per O-RAN RHT-0003 callbacks may be in-pod (localhost)
// and event consumers routinely run as cluster Pods with private IPs. Only
// link-local, multicast, unspecified and cloud-metadata addresses are blocked.
func isBlockedDialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Cloud instance-metadata endpoints (IPv4 IMDS is already link-local; the
	// IPv6 variant is unique-local so must be listed explicitly).
	if ip.Equal(net.ParseIP("169.254.169.254")) || ip.Equal(net.ParseIP("fd00:ec2::254")) {
		return true
	}
	return false
}

// newSafeDialContext returns a DialContext that resolves the target host and
// rejects the connection if any resolved address is blocked, then dials the
// resolved IP directly. Dialing the already-resolved address (rather than the
// hostname) closes the DNS-rebinding TOCTOU window between validation and
// connection.
func newSafeDialContext(base *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, ipa := range ips {
			if isBlockedDialIP(ipa.IP) {
				return nil, fmt.Errorf("refusing to connect to blocked address %s (resolved from %q)", ipa.IP, host)
			}
		}
		var firstErr error
		for _, ipa := range ips {
			conn, derr := base.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
			if derr == nil {
				return conn, nil
			}
			firstErr = derr
		}
		return nil, firstErr
	}
}

// noRedirectPolicy prevents the endpoint-validation client from following
// redirects, which could otherwise be used to reach a blocked address after the
// initial destination passed validation. The 3xx response itself is returned to
// the caller unfollowed.
func noRedirectPolicy(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// bearerTokenRoundTripper injects a ServiceAccount bearer token into the
// Authorization header of every outbound HTTPS request. It wraps the push
// client's transport so the server can authenticate to OAuth-enforcing callbacks
// (the initial-notification and publisher-endpoint-validation POSTs). The token
// is read from tokenPath per request so that rotated projected ServiceAccount
// tokens are always current without restarting the server. A read failure is
// logged and the request proceeds without the header, letting the callback
// return its own 401 rather than silently dropping the push.
//
// The token is a cluster credential, so it is attached only to https requests:
// a subscriber may register an http:// callback (validateEndpointURI permits it),
// and sending the bearer token over plaintext would leak it on the wire. Plain
// http pushes are forwarded unmodified and the callback can enforce its own auth.
type bearerTokenRoundTripper struct {
	base      http.RoundTripper
	tokenPath string
}

func (t *bearerTokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || req.URL.Scheme != schemeHTTPS {
		return t.base.RoundTrip(req)
	}
	data, err := os.ReadFile(t.tokenPath)
	if err != nil {
		log.Errorf("failed to read ServiceAccount token from %s for outbound push: %v", t.tokenPath, err)
	} else if token := strings.TrimSpace(string(data)); token != "" {
		// Clone the request before mutating headers: the RoundTripper contract
		// forbids modifying the caller's *http.Request.
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return t.base.RoundTrip(req)
}

// tlsVersionFromString maps a TLS version name (as used by the OpenShift
// TLSSecurityProfile / crypto/tls) to its constant. Returns 0 when unknown.
func tlsVersionFromString(v string) uint16 {
	switch strings.TrimSpace(v) {
	case "VersionTLS10":
		return tls.VersionTLS10
	case "VersionTLS11":
		return tls.VersionTLS11
	case "VersionTLS12":
		return tls.VersionTLS12
	case "VersionTLS13":
		return tls.VersionTLS13
	default:
		return 0
	}
}

// cipherSuitesFromNames maps IANA cipher suite names to their crypto/tls IDs.
// Unknown names are ignored. TLS 1.3 cipher suites are not configurable in Go
// and are silently dropped, which is expected.
func cipherSuitesFromNames(names []string) []uint16 {
	if len(names) == 0 {
		return nil
	}
	lookup := make(map[string]uint16)
	for _, cs := range tls.CipherSuites() {
		lookup[cs.Name] = cs.ID
	}
	for _, cs := range tls.InsecureCipherSuites() {
		lookup[cs.Name] = cs.ID
	}
	var out []uint16
	for _, n := range names {
		if id, ok := lookup[strings.TrimSpace(n)]; ok {
			out = append(out, id)
		}
	}
	return out
}

// ApplyTLSProfile applies the centrally-managed TLS profile (min version and
// cipher suites, sourced from the cluster's TLSSecurityProfile via the
// operator) onto a tls.Config. Nothing is hardcoded here: values come from the
// AuthConfig. Only when no min version is supplied at all do we fall back to
// TLS 1.2 to avoid negotiating an insecure protocol by default.
func (c *AuthConfig) ApplyTLSProfile(cfg *tls.Config) {
	if c == nil {
		return
	}
	if mv := tlsVersionFromString(c.TLSMinVersion); mv != 0 {
		cfg.MinVersion = mv
	} else if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	if cs := cipherSuitesFromNames(c.TLSCipherSuites); len(cs) > 0 {
		cfg.CipherSuites = cs
	}
	if len(c.TLSGroups) > 0 {
		groups := map[string]tls.CurveID{
			"X25519": tls.X25519, "X25519MLKEM768": tls.X25519MLKEM768,
			"secp256r1": tls.CurveP256, "secp384r1": tls.CurveP384, "secp521r1": tls.CurveP521,
		}
		// An unsupported-only profile must fail negotiation instead of
		// silently enabling Go's default groups.
		cfg.CurvePreferences = make([]tls.CurveID, 0, len(c.TLSGroups))
		for _, name := range c.TLSGroups {
			if group, ok := groups[name]; ok {
				cfg.CurvePreferences = append(cfg.CurvePreferences, group)
			} else {
				log.Warnf("unsupported TLS group %q", name)
			}
		}
		if len(cfg.CurvePreferences) == 0 {
			cfg.CurvePreferences = []tls.CurveID{0}
		}
	}
}

// combinedAuthMiddleware enforces mTLS and/or OAuth on protected endpoints.
//
// Requests from the local loopback interface (same pod) are treated as a
// trusted fast-path and skip authentication - they never leave the pod. All
// other (FQDN / service-DNS / external) requests must satisfy every enabled
// mechanism: a verified client certificate when mTLS is enabled, and a valid
// bearer token when OAuth is enabled.
func (s *Server) combinedAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Trusted loopback fast-path (same pod, e.g. in-process producer self-call).
		if isLoopbackRemoteAddr(r.RemoteAddr) {
			log.Debugf("allowing loopback connection from %s for %s", r.RemoteAddr, r.URL.Path)
			next.ServeHTTP(w, r)
			return
		}

		// mTLS: the TLS handshake (ClientAuth: VerifyClientCertIfGiven) has
		// already verified any presented certificate chain against the CA pool;
		// here we require that a client certificate was in fact presented.
		if s.authConfig != nil && s.authConfig.EnableMTLS {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				log.Warnf("mTLS required but no client certificate provided for %s", r.URL.Path)
				http.Error(w, "Client certificate required", http.StatusUnauthorized)
				return
			}
			log.Debugf("client certificate present and verified for %s", r.URL.Path)
		}

		// OAuth: require and validate a bearer token.
		if s.authConfig != nil && s.authConfig.EnableOAuth {
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				log.Warnf("OAuth required but no Authorization header provided for %s", r.URL.Path)
				http.Error(w, "Authorization header required", http.StatusUnauthorized)
				return
			}
			scheme, token, _ := strings.Cut(authHeader, " ")
			token = strings.TrimSpace(token)
			if !strings.EqualFold(scheme, "Bearer") || token == "" {
				log.Warnf("invalid Authorization header format for %s", r.URL.Path)
				http.Error(w, "Bearer token required", http.StatusUnauthorized)
				return
			}

			// Fail closed: OAuth is enabled but no validator was installed.
			if s.tokenValidator == nil {
				log.Error("OAuth enabled but no TokenValidator configured; rejecting request")
				http.Error(w, "token validation unavailable", http.StatusUnauthorized)
				return
			}

			info, err := s.tokenValidator.ValidateToken(r.Context(), token, s.authConfig.RequiredAudiences)
			if err != nil {
				log.Warnf("OAuth token validation failed for %s: %v", r.URL.Path, err)
				http.Error(w, "Invalid OAuth token", http.StatusUnauthorized)
				return
			}
			log.Debugf("OAuth token validated for %s (user=%s)", r.URL.Path, info.Username)
		}

		next.ServeHTTP(w, r)
	})
}
