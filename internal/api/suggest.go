package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/suggest"
)

// Suggest (#146): POST /api/v1/claim-templates/suggest turns a described
// intent into a template and parameter values. Off (404) unless
// SUGGEST_LLM_* is set. Needs the same login as an order; the candidates are
// the templates the caller may order, as its profile narrows them.

const (
	maxSuggestBody = 16 << 10
	// maxIntent bounds the intent in characters.
	maxIntent = 2000
	// suggestGrace is what the connection gets on top of the suggester's
	// timeout, to write the answer.
	suggestGrace = 5 * time.Second
)

// SuggestRequest is the body of a suggest call; Template is optional.
type SuggestRequest struct {
	Intent   string `json:"intent"`
	Template string `json:"template,omitempty"`
}

// SuggestResponse is a suggested order; nothing was rendered or ordered.
type SuggestResponse struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	suggest.Suggestion
}

// SetSuggester turns on the suggest endpoint; nil, the default, leaves it off.
func (s *Server) SetSuggester(sg *suggest.Suggester) {
	s.suggester = sg
}

func (s *Server) suggestOrder(w http.ResponseWriter, r *http.Request) {
	if s.suggester == nil {
		writeJSONError(w, http.StatusNotFound, "suggestions are not enabled")
		return
	}
	id, ok := s.authorizeAPIOrder(w, r)
	if !ok {
		return
	}

	var req SuggestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSuggestBody)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Intent = strings.TrimSpace(req.Intent)
	if req.Intent == "" {
		writeJSONError(w, http.StatusBadRequest, "intent is required")
		return
	}
	if n := utf8.RuneCountInString(req.Intent); n > maxIntent {
		writeJSONError(w, http.StatusBadRequest, "intent is too long (at most 2000 characters)")
		return
	}

	mayOrder := func(t *claimtemplate.ClaimTemplate) bool {
		return id == nil || mayOrderTemplate(t, s.auth.Config(), *id)
	}
	var candidates []*claimtemplate.ClaimTemplate
	if req.Template != "" {
		tmpl := s.Template(req.Template)
		if tmpl == nil {
			writeJSONError(w, http.StatusNotFound, "template not found")
			return
		}
		if !mayOrder(tmpl) {
			writeJSONError(w, http.StatusForbidden, "forbidden: missing role for this template")
			return
		}
		candidates = append(candidates, s.orderCallerFor(tmpl, id).eff)
	} else {
		for _, tmpl := range s.sortedTemplates() {
			if mayOrder(tmpl) {
				candidates = append(candidates, s.orderCallerFor(tmpl, id).eff)
			}
		}
		if len(candidates) == 0 {
			writeJSONError(w, http.StatusForbidden, "forbidden: no template you may order")
			return
		}
	}

	// A model may take longer than the server's write timeout (15s).
	deadline := time.Now().Add(s.suggester.Config().Timeout + suggestGrace)
	if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		log.Printf("[suggest] cannot extend the connection deadline: %v", err)
	}

	debugf("suggest intent: %q", req.Intent)
	start := time.Now()
	res, err := s.suggester.Suggest(r.Context(), req.Intent, candidates)
	took := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("[suggest] failed after %s: %v", took, err)
		status := http.StatusBadGateway
		msg := suggest.ErrUnavailable.Error()
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			status, msg = http.StatusGatewayTimeout, "the language model took too long"
		case errors.Is(err, suggest.ErrBusy):
			status, msg = http.StatusServiceUnavailable, suggest.ErrBusy.Error()
		case errors.Is(err, suggest.ErrBadAnswer):
			msg = suggest.ErrBadAnswer.Error()
		}
		writeJSONError(w, status, msg)
		return
	}
	// Counts only: intent and values may contain names.
	log.Printf("[suggest] template=%q parameters=%d missing=%d model=%q candidates=%d in %s",
		res.Template, len(res.Parameters), len(res.Missing), res.Model, len(candidates), took)
	debugParams("Suggested", res.Parameters)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(SuggestResponse{
		APIVersion: "api.claim-machinery.io/v1alpha1",
		Kind:       "OrderSuggestion",
		Suggestion: *res,
	})
}
