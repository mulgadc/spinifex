// Package activationstub is an in-memory activation API for tests. It answers
// the contract the gateway calls: /start, /code, /state and /status.
package activationstub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Code is the one code the stub accepts.
const Code = "424242"

// Cluster is what the stub holds for one cluster id.
type Cluster struct {
	Email  string
	State  string
	Starts int
}

// Stub is an httptest server with the activation API.
type Stub struct {
	*httptest.Server

	mu       sync.Mutex
	clusters map[string]*Cluster
	// Latest and ChangelogURL are the /status answer.
	Latest       string
	ChangelogURL string
	// Before, when set, runs before each request is answered, so a test can
	// change gateway state while a call is in flight. Set it before any call.
	Before func(path string)
	calls  map[string]int
}

// New starts a stub that is closed when the test ends.
func New(t *testing.T) *Stub {
	t.Helper()
	s := &Stub{clusters: map[string]*Cluster{}, calls: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /start", s.start)
	mux.HandleFunc("POST /code", s.code)
	mux.HandleFunc("GET /state", s.state)
	mux.HandleFunc("GET /status", s.status)
	s.Server = httptest.NewServer(s.count(mux))
	t.Cleanup(s.Close)
	return s
}

func (s *Stub) count(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.calls[r.URL.Path]++
		before := s.Before
		s.mu.Unlock()
		if before != nil {
			before(r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

// Calls returns how many requests reached path.
func (s *Stub) Calls(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[path]
}

// Cluster returns a copy of the stub's view of id, or nil.
func (s *Stub) Cluster(id string) *Cluster {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clusters[id]
	if !ok {
		return nil
	}
	cp := *c
	return &cp
}

// Activate marks id activated, as the confirm link does.
func (s *Stub) Activate(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clusters[id]
	if !ok {
		c = &Cluster{}
		s.clusters[id] = c
	}
	c.State = "activated"
}

func (s *Stub) start(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClusterID string `json:"cluster_id"`
		Email     string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ClusterID == "" || body.Email == "" {
		write(w, http.StatusBadRequest, map[string]string{"error": "cluster_id and email are required"})
		return
	}
	s.mu.Lock()
	c, ok := s.clusters[body.ClusterID]
	if !ok {
		c = &Cluster{State: "pending"}
		s.clusters[body.ClusterID] = c
	}
	c.Email = body.Email
	c.Starts++
	s.mu.Unlock()
	write(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Stub) code(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClusterID string `json:"cluster_id"`
		Code      string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clusters[body.ClusterID]
	if !ok || body.Code != Code {
		write(w, http.StatusBadRequest, map[string]string{"error": "That code is not correct or has expired."})
		return
	}
	c.State = "activated"
	write(w, http.StatusOK, map[string]string{"state": "activated"})
}

func (s *Stub) state(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := "unknown"
	if c, ok := s.clusters[r.URL.Query().Get("cluster_id")]; ok {
		state = c.State
	}
	write(w, http.StatusOK, map[string]string{"state": state})
}

func (s *Stub) status(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	write(w, http.StatusOK, map[string]string{"latest": s.Latest, "changelog_url": s.ChangelogURL})
}

func write(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
