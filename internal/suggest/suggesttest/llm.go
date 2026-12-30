// Package suggesttest is a fake OpenAI-compatible endpoint for tests.
package suggesttest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stuttgart-things/claim-machinery-api/internal/suggest"
)

// Request is what the fake endpoint received.
type Request struct {
	Auth, Model, System, User string
}

// LLM answers each call with the next of Answers (the message content).
type LLM struct {
	// Status, when not 0, is answered instead.
	Status int
	Delay  time.Duration
	// FinishReason of every answer; empty is "stop".
	FinishReason string

	url      string
	mu       sync.Mutex
	answers  []string
	requests []Request
}

// New starts the endpoint; answers are given in order.
func New(t *testing.T, answers ...string) *LLM {
	t.Helper()
	l := &LLM{answers: answers}
	srv := httptest.NewServer(l)
	t.Cleanup(srv.Close)
	l.url = srv.URL
	return l
}

func (l *LLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) != 2 {
		http.Error(w, "unexpected request", http.StatusBadRequest)
		return
	}
	l.mu.Lock()
	l.requests = append(l.requests, Request{r.Header.Get("Authorization"), body.Model, body.Messages[0].Content, body.Messages[1].Content})
	answer := ""
	if len(l.answers) > 0 {
		answer, l.answers = l.answers[0], l.answers[1:]
	}
	l.mu.Unlock()
	select {
	case <-time.After(l.Delay):
	case <-r.Context().Done():
		return
	}
	if l.Status != 0 {
		http.Error(w, "secret upstream detail", l.Status)
		return
	}
	reason := l.FinishReason
	if reason == "" {
		reason = "stop"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":   "answered-by",
		"choices": []any{map[string]any{"finish_reason": reason, "message": map[string]string{"role": "assistant", "content": answer}}},
	})
}

// Requests are the calls so far.
func (l *LLM) Requests() []Request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Request{}, l.requests...)
}

// BaseURL is the endpoint's base URL.
func (l *LLM) BaseURL() string { return l.url + "/v1" }

// Suggester uses this endpoint with a key file and the given timeout.
func (l *LLM) Suggester(t *testing.T, timeout time.Duration) *suggest.Suggester {
	t.Helper()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := suggest.New(suggest.Config{BaseURL: l.BaseURL(), APIKeyFile: key, Model: "chat-quality", Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
