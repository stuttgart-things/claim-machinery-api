package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/stuttgart-things/claim-machinery-api/internal/app"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	notifypkg "github.com/stuttgart-things/claim-machinery-api/internal/notify"
	"github.com/stuttgart-things/claim-machinery-api/internal/render"
)

// OrderRequest represents a claim order request
type OrderRequest struct {
	Parameters map[string]interface{} `json:"parameters"`
	Author     string                 `json:"author,omitempty"`
}

// OrderResponse represents a rendered claim response
type OrderResponse struct {
	APIVersion string                 `json:"apiVersion"`
	Kind       string                 `json:"kind"`
	Metadata   map[string]interface{} `json:"metadata"`
	Rendered   string                 `json:"rendered"`
	// Parameters are the values the template was rendered with: the
	// caller's, plus what the caller's profile and the template filled in
	// (defaults, fixed and hidden values, function results). A client that
	// describes the order afterwards (machinery-order-service's usage text)
	// reads them instead of guessing the defaults; they are in Rendered
	// anyway. Secrets (spec.secrets) are never among them.
	Parameters map[string]interface{} `json:"parameters,omitempty"`
}

// ClaimTemplateListResponse wraps templates for list endpoint. Items are
// claimtemplate.ClaimTemplate without a token, TemplateView with one (#154).
type ClaimTemplateListResponse struct {
	APIVersion string        `json:"apiVersion"`
	Kind       string        `json:"kind"`
	Items      []interface{} `json:"items"`
}

// listTemplates returns the claim templates, by name: all of them without a
// token (none with AUTH_LIST_REQUIRES_TOKEN), with a token those the caller
// may order, each as its profile narrows it (#154).
func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Authorization")
	rd, ok := s.readCaller(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")

	response := ClaimTemplateListResponse{
		APIVersion: "api.claim-machinery.io/v1alpha1",
		Kind:       "ClaimTemplateList",
		Items:      make([]interface{}, 0),
	}
	switch {
	case s.tokenRequired(rd):
		// AUTH_LIST_REQUIRES_TOKEN: nothing without a token
	case rd.id == nil:
		for _, tmpl := range s.sortedTemplates() {
			response.Items = append(response.Items, tmpl)
		}
	default:
		cfg := s.auth.Config()
		for _, tmpl := range s.sortedTemplates() {
			if rd.mayOrder(tmpl, cfg) {
				response.Items = append(response.Items, s.view(tmpl, rd))
			}
		}
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}

// getTemplate returns a specific claim template by name: as it is without
// a token (401 with AUTH_LIST_REQUIRES_TOKEN), with a token as the
// caller's profile narrows it, with profile and mayOrder (#154), and the
// owners it may order for (#147).
func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Authorization")
	rd, ok := s.readCaller(w, r)
	if !ok {
		return
	}
	if s.tokenRequired(rd) {
		s.writeAuthError(w, r, auth.ErrNoToken)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	// Extract template name from URL
	vars := mux.Vars(r)
	name := vars["name"]

	// Look up template
	tmpl, exists := s.getTemplateMap()[name]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "template not found",
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	if rd.id == nil {
		_ = json.NewEncoder(w).Encode(tmpl)
		return
	}
	_ = json.NewEncoder(w).Encode(s.view(tmpl, rd))
}

// orderClaim renders a claim template with provided parameters
func (s *Server) orderClaim(w http.ResponseWriter, r *http.Request) {
	// With order auth on, the bearer token is checked before anything else.
	id, ok := s.authorizeAPIOrder(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")

	// Extract template name from URL
	vars := mux.Vars(r)
	name := vars["name"]

	// Look up template
	tmpl, exists := s.getTemplateMap()[name]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "template not found",
		})
		return
	}

	// ?notify=false renders without the homerun notification (#144): a
	// render-only call (claims render --stdout / --dry-run) orders nothing.
	// Absent, the default, notifies as before.
	notify := true
	if v := r.URL.Query().Get("notify"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "notify: want true or false",
			})
			return
		}
		notify = b
	}

	// Parse request body
	var req OrderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "invalid request body",
		})
		return
	}

	author := orderAuthor(req.Author, id)
	oc := s.orderCallerFor(tmpl, id)
	params, refused := s.bindIdentity(oc, req.Parameters, id)
	if refused != nil {
		w.WriteHeader(refused.status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": refused.msg})
		return
	}
	if notify {
		logOrder(name, id, author)
	} else {
		log.Printf("[order] %s: render only (notify=false), no notification", name)
	}
	rendered, effective, err := s.order(oc, params, author, notify)
	if err != nil {
		// 400 for invalid parameters (with the fields) and failed module
		// asserts (only their message), 500 for anything else (#135).
		status, body := oc.errorResponse(err, http.StatusInternalServerError)
		writeParamError(w, status, body)
		return
	}

	// Return success response
	response := OrderResponse{
		APIVersion: "api.claim-machinery.io/v1alpha1",
		Kind:       "OrderResponse",
		Metadata: map[string]interface{}{
			"name":      name + "-order-" + time.Now().Format("20060102150405"),
			"timestamp": time.Now().Format(time.RFC3339),
		},
		Rendered:   rendered,
		Parameters: effective,
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}

// order renders a template with the user's parameters and, when notify is
// set, sends the homerun notification. It returns the render and the
// parameters it was rendered with (the effective ones, see OrderResponse). The API's order endpoint and the web
// UI both go through it; the UI's preview renders without notifying. oc is
// the caller (orderCallerFor): the parameters are checked and merged against
// its effective template (#154).
func (s *Server) order(oc orderCaller, userInput map[string]interface{}, author string, notify bool) (string, map[string]interface{}, error) {
	tmpl := oc.base
	// Debug: log received parameters
	debugParams("Received from request", userInput)

	// Check the template's rules before KCL (#135): drop values of
	// parameters whose showWhen does not match, check required, enum
	// (narrowed by enumWhen), pattern and length. The result is a copy, so
	// valueFrom arg references (e.g. {{.networkKey}}) resolve against it.
	userParams, err := oc.checkParams(userInput)
	if err != nil {
		return "", nil, err
	}

	// Build parameter values (merge request params with defaults + function calls)
	// The effective template's defaults: a profile's default or fixed value.
	params := app.BuildParameterValuesWithFunctionsAndUserParams(oc.eff, s.GetFunctions(), userParams)

	// Debug: log merged parameters
	debugParams("After merge", params)

	// Render template directly with pre-built params (skip BuildParameterValues rebuild)
	rendered, err := s.render(tmpl, params)
	if err != nil {
		var aerr *render.AssertError
		if errors.As(err, &aerr) {
			// A rule of the module failed: the caller gets only its message.
			log.Printf("[order] %s: module assert failed: %s\n%s", tmpl.Metadata.Name, aerr.Message, aerr.Stderr)
			return "", nil, aerr
		}
		return "", nil, err
	}
	// spec.xr is what clients take for the template's kind: a render that
	// is something else is the template's fault, never handed out.
	if err := tmpl.CheckRenderedXR(rendered); err != nil {
		log.Printf("[order] %s: %v", tmpl.Metadata.Name, err)
		return "", nil, err
	}
	if !notify {
		return rendered, params, nil
	}

	// Send homerun notification asynchronously
	go func() {
		msg := notifypkg.BuildOrderMessage(
			tmpl.Metadata.Name,
			tmpl.Metadata.Title,
			tmpl.Spec.Type,
			tmpl.Metadata.Tags,
			tmpl.Spec.Source,
			tmpl.Spec.Tag,
			claimtemplate.Summary(tmpl, params),
			author,
		)
		s.sendNotification(msg)
	}()

	return rendered, params, nil
}
