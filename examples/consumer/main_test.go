package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/redhat-cne/cloud-event-proxy/pkg/auth"
	restapi "github.com/redhat-cne/rest-api/v2"
)

func TestSecuredCallbackRequiresAuthenticationOnLoopback(t *testing.T) {
	saved := authConfig
	t.Cleanup(func() { authConfig = saved })
	authConfig = &auth.AuthConfig{AuthConfig: &restapi.AuthConfig{EnableMTLS: true}}

	req := httptest.NewRequest(http.MethodPost, "https://localhost/event", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	res := httptest.NewRecorder()
	callbackAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated callback reached the event handler")
	})).ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusUnauthorized)
	}
}
