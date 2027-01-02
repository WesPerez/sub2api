package server

import (
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
)

// The deployment owner creates/removes this file under the existing release
// locks. There is deliberately no expiry that could reopen admission mid-migration.
type releaseDrain struct {
	mu     sync.Mutex
	active int
	path   string
	next   http.Handler
}

func (d *releaseDrain) marker() string {
	body, err := os.ReadFile(d.path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil || len(body) > 4096 {
		return "unreadable"
	}
	var marker struct {
		Owner string `json:"owner"`
	}
	if json.Unmarshal(body, &marker) != nil || marker.Owner == "" {
		return "invalid"
	}
	return marker.Owner
}

func (d *releaseDrain) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	owner := d.marker()
	if r.Method == http.MethodGet && r.URL.Path == "/internal/release-status" {
		active := d.active
		d.mu.Unlock()
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() || owner == "" || owner == "invalid" || owner == "unreadable" ||
			subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Sub2-Release-Owner")), []byte(owner)) != 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"version": 1, "pid": os.Getpid(), "owner": owner, "active": active})
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		d.mu.Unlock()
		d.next.ServeHTTP(w, r)
		return
	}
	if owner != "" {
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.Header().Set("X-Sub2-Release-Draining", "true")
		w.Header().Set("X-Sub2-Semantic-Started", "false")
		w.Header().Set("X-Sub2-Retry-Safe", "true")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"service_unavailable","code":"gateway_draining","message":"Gateway update is waiting for active requests to finish"}}`))
		return
	}
	d.active++
	d.mu.Unlock()
	defer func() { d.mu.Lock(); d.active--; d.mu.Unlock() }()
	// Do not wrap ResponseWriter: streaming/Hijacker interfaces remain intact.
	d.next.ServeHTTP(w, r)
}

func withReleaseDrain(next http.Handler) http.Handler {
	path := strings.TrimSpace(os.Getenv("SUB2_RELEASE_DRAIN_FILE"))
	if path == "" {
		return next
	}
	return &releaseDrain{path: path, next: next}
}
