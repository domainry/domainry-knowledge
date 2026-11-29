package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	monitoringsdk "github.com/domainry/domainry-monitoring-sdk"
)

func TestKnowledgeHTTPHandlerKeepsOperationsOnThePublicListener(t *testing.T) {
	public := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("X-Handler", "public")
		response.WriteHeader(http.StatusOK)
	})
	operations := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("X-Handler", "operations")
		response.WriteHeader(http.StatusAccepted)
	})
	handler := knowledgeHTTPHandler(public, operations, nil)
	for _, test := range []struct {
		path string
		want string
		code int
	}{
		{path: "/", want: "public", code: http.StatusOK},
		{path: "/metrics", want: "operations", code: http.StatusAccepted},
		{path: monitoringsdk.InternalDescriptorPath, want: "operations", code: http.StatusAccepted},
		{path: monitoringsdk.InternalSnapshotPath, want: "operations", code: http.StatusAccepted},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.code || response.Header().Get("X-Handler") != test.want {
			t.Fatalf("path %s routed to %q with status %d", test.path, response.Header().Get("X-Handler"), response.Code)
		}
	}
}
