package server

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestReleaseDrainWaitsForAcceptedRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain.json")
	entered, finish := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	gate := &releaseDrain{path: path, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(entered)
		<-finish
		_, _ = w.Write([]byte("completed"))
	})}
	server := httptest.NewServer(gate)
	defer server.Close()
	done := make(chan struct{})
	go func() {
		resp, err := http.Get(server.URL + "/responses")
		if err == nil {
			_ = resp.Body.Close()
		}
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request not admitted")
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"owner":"fixture"}`), 0600))
	request, err := http.NewRequest(http.MethodGet, server.URL+"/internal/release-status", nil)
	require.NoError(t, err)
	request.Header.Set("X-Sub2-Release-Owner", "fixture")
	status, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.NewDecoder(status.Body).Decode(&state))
	_ = status.Body.Close()
	require.Equal(t, float64(1), state["active"])
	require.Equal(t, "fixture", state["owner"])
	rejected, err := http.Post(server.URL+"/api/v1/admin/accounts", "application/json", nil)
	require.NoError(t, err)
	_ = rejected.Body.Close()
	require.Equal(t, 503, rejected.StatusCode)
	require.Equal(t, "true", rejected.Header.Get("X-Sub2-Release-Draining"))
	require.Equal(t, int32(1), calls.Load())
	close(finish)
	<-done
	gate.mu.Lock()
	require.Zero(t, gate.active)
	gate.mu.Unlock()
	require.NoError(t, os.Remove(path))
}

func TestReleaseDrainInvalidMarkerFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain.json")
	require.NoError(t, os.WriteFile(path, []byte("partial"), 0600))
	gate := &releaseDrain{path: path, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Fatal("business handler ran") })}
	out := httptest.NewRecorder()
	gate.ServeHTTP(out, httptest.NewRequest("POST", "/responses", nil))
	require.Equal(t, 503, out.Code)
	out = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/internal/release-status", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	gate.ServeHTTP(out, req)
	require.Equal(t, 404, out.Code)
}
