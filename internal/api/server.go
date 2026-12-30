package api

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	"github.com/stuttgart-things/claim-machinery-api/internal/app"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/dispatch"
	"github.com/stuttgart-things/claim-machinery-api/internal/functions"
	"github.com/stuttgart-things/claim-machinery-api/internal/notify"
	"github.com/stuttgart-things/claim-machinery-api/internal/suggest"
	"github.com/stuttgart-things/claim-machinery-api/internal/version"
)

// Server represents the HTTP API server
type Server struct {
	router        *mux.Router
	http          *http.Server
	mu            sync.RWMutex
	templates     map[string]*claimtemplate.ClaimTemplate
	importSources map[string]string // template name -> import path (file or URL)
	functions     *functions.Registry
	homerun       notify.HomerunConfig
	// auth, when set, guards ordering (API and UI order); nil leaves it open.
	auth *auth.Authenticator
	// dispatch, when set together with auth, enables order as PR (#131).
	dispatch *dispatch.Client
	// suggester, when set, enables suggestions from free text (#146).
	suggester *suggest.Suggester
	// loadedAt is when the current template set was loaded (start or reload).
	loadedAt time.Time
	// profilesPending is true while the configured profiles could not be
	// loaded yet (e.g. network down at start); /ready answers 503 meanwhile.
	profilesPending atomic.Bool
	// missingTemplates are the template entries the profiles name that could
	// not be fetched (entry => last error); /health shows them (#167).
	missingTemplates map[string]string
	// staleTemplates are the template entries served from their last good
	// content because the latest fetch failed (entry => details, #167).
	staleTemplates map[string]app.StaleTemplate
	// withheldTemplates are the templates not served because of deployment
	// profiles (name => why, #180); /health shows them.
	withheldTemplates map[string]app.WithheldTemplate
	// basePath is the prefix the UI answers under behind sthings-portal
	// ("" or e.g. "/claims"), see ParseBasePath and SetBasePath.
	basePath string
	// render turns a template and its merged parameters into YAML. It is
	// app.RenderTemplateFromParams (KCL from OCI); tests replace it.
	render func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error)
	// sendNotification delivers an order's homerun message with the homerun
	// config (notify.SendHomerunMessage). Tests replace it.
	sendNotification func(notify.HomerunMessage)
}

// NewServer creates and initializes a new HTTP server
func NewServer(templatesDir string) (*Server, error) {
	// Load templates on server startup
	templates, err := app.LoadAllTemplates(templatesDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load templates: %w", err)
	}

	// Build template map for quick lookup
	templateMap := make(map[string]*claimtemplate.ClaimTemplate)
	for i, t := range templates {
		templateMap[t.Metadata.Name] = templates[i]
	}

	s := &Server{
		router:    mux.NewRouter(),
		templates: templateMap,
		loadedAt:  time.Now(),
		render:    app.RenderTemplateFromParams,
	}
	s.sendNotification = func(msg notify.HomerunMessage) { notify.SendHomerunMessage(s.homerun, msg) }

	// Register routes
	s.registerRoutes()

	// Apply middleware
	s.applyMiddleware()

	// Setup HTTP server
	s.http = &http.Server{
		Addr:         ":8080",
		Handler:      s.router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	return s, nil
}

// NewServerWithTemplates creates a server from an explicit list of templates.
// This is useful when combining multiple sources (e.g., directory + profile file).
func NewServerWithTemplates(templates []*claimtemplate.ClaimTemplate) (*Server, error) {
	// Build template map for quick lookup
	templateMap := make(map[string]*claimtemplate.ClaimTemplate)
	for i, t := range templates {
		templateMap[t.Metadata.Name] = templates[i]
	}

	s := &Server{
		router:    mux.NewRouter(),
		templates: templateMap,
		loadedAt:  time.Now(),
		render:    app.RenderTemplateFromParams,
	}
	s.sendNotification = func(msg notify.HomerunMessage) { notify.SendHomerunMessage(s.homerun, msg) }

	// Register routes
	s.registerRoutes()

	// Apply middleware
	s.applyMiddleware()

	// Setup HTTP server
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	s.http = &http.Server{
		Addr:         ":" + port,
		Handler:      s.router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	return s, nil
}

// SetBasePath serves the web UI and docs under prefix (already checked by
// ParseBasePath) and rebuilds the routes. Call it before Start.
func (s *Server) SetBasePath(prefix string) {
	s.basePath = prefix
	s.router = mux.NewRouter()
	s.registerRoutes()
	s.applyMiddleware()
	s.http.Handler = s.router
}

// registerRoutes sets up all routes. Without a base path everything answers
// at the root, as before. With one, the portal forwards /<prefix>/... to the
// service unchanged, so the UI, docs and API answer under the prefix; /health
// and the API stay at the root too, for the portal's health check and for
// in-cluster clients such as Backstage.
func (s *Server) registerRoutes() {
	s.registerServiceRoutes(s.router)
	if s.basePath == "" {
		s.registerUIRoutes(s.router)
		return
	}
	prefixed := s.router.PathPrefix(s.basePath).Subrouter()
	s.registerServiceRoutes(prefixed)
	s.registerUIRoutes(prefixed)
	s.router.Handle(s.basePath, http.RedirectHandler(s.basePath+"/", http.StatusMovedPermanently))
}

// registerServiceRoutes registers health, metadata and API endpoints.
func (s *Server) registerServiceRoutes(r *mux.Router) {
	// Health check endpoint
	r.HandleFunc("/health", s.healthCheck).Methods(http.MethodGet)
	// Readiness: 503 until the configured profiles are loaded
	r.HandleFunc("/ready", s.readyCheck).Methods(http.MethodGet)

	// Service metadata
	r.HandleFunc("/", s.rootInfo).Methods(http.MethodGet)
	r.HandleFunc("/version", s.versionInfo).Methods(http.MethodGet)
	r.HandleFunc("/openapi", s.serveOpenAPI).Methods(http.MethodGet)
	r.HandleFunc("/openapi.yaml", s.serveOpenAPI).Methods(http.MethodGet)

	// API endpoints
	r.HandleFunc("/api/v1/whoami", s.whoami).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/claim-templates", s.listTemplates).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/claim-templates/{name}", s.getTemplate).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/claim-templates/{name}/order", s.orderClaim).Methods(http.MethodPost)
	// Suggest an order from free text: 404 unless SUGGEST_LLM_* is set.
	r.HandleFunc("/api/v1/claim-templates/suggest", s.suggestOrder).Methods(http.MethodPost)
	// Order as PR: 404 unless order auth and the dispatch are configured.
	r.HandleFunc("/api/v1/claim-templates/{name}/order-pr", s.orderClaimPR).Methods(http.MethodPost)

	// Optional test-only routes (enable with ENABLE_TEST_ROUTES=1)
	if os.Getenv("ENABLE_TEST_ROUTES") == "1" || os.Getenv("ENABLE_TEST_ROUTES") == "true" {
		r.HandleFunc("/__test/panic", s.panicTest).Methods(http.MethodGet)
	}
}

// registerUIRoutes registers the browser-facing pages: docs and the web UI.
// Their URLs carry the base path, so they only answer under it.
func (s *Server) registerUIRoutes(r *mux.Router) {
	r.HandleFunc("/docs", s.serveDocs).Methods(http.MethodGet)
	r.Handle("/ui", http.RedirectHandler(s.basePath+"/ui/", http.StatusMovedPermanently))
	r.HandleFunc("/ui/", s.uiIndex).Methods(http.MethodGet)
	r.HandleFunc("/ui/templates/{name}", s.uiTemplate).Methods(http.MethodGet)
	r.HandleFunc("/ui/templates/{name}/render", s.uiRender).Methods(http.MethodPost)
	r.HandleFunc("/ui/order-pr/{orderID}", s.uiOrderPRStatus).Methods(http.MethodGet)
	r.PathPrefix("/ui/static/").Handler(http.StripPrefix(s.basePath+"/ui/", http.FileServerFS(uiStatic)))
}

// applyMiddleware applies middleware to all routes
func (s *Server) applyMiddleware() {
	// Middleware werden in Registrierungsreihenfolge ausgeführt.
	// Reihenfolge: errorHandler -> cors -> requestID -> logging
	s.router.Use(errorHandlerMiddleware)
	s.router.Use(corsMiddleware)
	s.router.Use(requestIDMiddleware)
	s.router.Use(loggingMiddleware)
}

// Start starts the HTTP server
func (s *Server) Start() error {
	return s.http.ListenAndServe()
}

// Stop gracefully stops the HTTP server
func (s *Server) Stop(ctx context.Context) error {
	log.Println("[server] graceful shutdown initiated")
	return s.http.Shutdown(ctx)
}

// SetHomerunConfig sets the homerun notification configuration.
func (s *Server) SetHomerunConfig(cfg notify.HomerunConfig) {
	s.homerun = cfg
}

// SetFunctions sets the function registry for dynamic parameter resolution.
func (s *Server) SetFunctions(reg *functions.Registry) {
	s.mu.Lock()
	s.functions = reg
	s.mu.Unlock()
}

// GetFunctions returns the current function registry.
func (s *Server) GetFunctions() *functions.Registry {
	s.mu.RLock()
	r := s.functions
	s.mu.RUnlock()
	return r
}

// UpdateTemplates replaces the in-memory template map with the given templates.
func (s *Server) UpdateTemplates(templates []*claimtemplate.ClaimTemplate) {
	m := make(map[string]*claimtemplate.ClaimTemplate, len(templates))
	for i, t := range templates {
		m[t.Metadata.Name] = templates[i]
	}
	s.mu.Lock()
	s.templates = m
	s.loadedAt = time.Now()
	s.mu.Unlock()
}

// UpdateTemplatesAndFunctions replaces both templates and functions atomically.
func (s *Server) UpdateTemplatesAndFunctions(templates []*claimtemplate.ClaimTemplate, reg *functions.Registry) {
	m := make(map[string]*claimtemplate.ClaimTemplate, len(templates))
	for i, t := range templates {
		m[t.Metadata.Name] = templates[i]
	}
	s.mu.Lock()
	s.templates = m
	s.functions = reg
	s.loadedAt = time.Now()
	s.mu.Unlock()
}

// TemplateNames returns the sorted names of all loaded templates.
func (s *Server) TemplateNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.templates))
	for name := range s.templates {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Template returns the loaded template of that name as stored (not a
// caller's view), or nil.
func (s *Server) Template(name string) *claimtemplate.ClaimTemplate {
	return s.getTemplateMap()[name]
}

// SetImportSources records where each template was imported from (file path or URL).
func (s *Server) SetImportSources(sources map[string]string) {
	s.mu.Lock()
	s.importSources = sources
	s.mu.Unlock()
}

// TemplateSources returns sorted (name, ociSource, importPath, tag) tuples for all loaded templates.
func (s *Server) TemplateSources() [][4]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tuples := make([][4]string, 0, len(s.templates))
	for _, t := range s.templates {
		importPath := s.importSources[t.Metadata.Name]
		tuples = append(tuples, [4]string{t.Metadata.Name, t.Spec.Source, importPath, t.Spec.Tag})
	}
	sort.Slice(tuples, func(i, j int) bool { return tuples[i][0] < tuples[j][0] })
	return tuples
}

// getTemplateMap returns the current template map under a read lock.
func (s *Server) getTemplateMap() map[string]*claimtemplate.ClaimTemplate {
	s.mu.RLock()
	t := s.templates
	s.mu.RUnlock()
	return t
}

// SetProfilesPending marks whether the configured profiles are still missing
// (true) or loaded (false). It drives /ready and the profiles field of /health.
func (s *Server) SetProfilesPending(pending bool) {
	s.profilesPending.Store(pending)
}

// ProfilesPending reports whether the configured profiles are still missing.
func (s *Server) ProfilesPending() bool {
	return s.profilesPending.Load()
}

// SetMissingTemplates records the profile template entries that could not be
// fetched (entry => last error); nil or empty clears them.
func (s *Server) SetMissingTemplates(missing map[string]string) {
	s.mu.Lock()
	s.missingTemplates = missing
	s.mu.Unlock()
}

// SetStaleTemplates records the template entries served from their last
// good content (entry => details); nil or empty clears them.
func (s *Server) SetStaleTemplates(stale map[string]app.StaleTemplate) {
	s.mu.Lock()
	s.staleTemplates = stale
	s.mu.Unlock()
}

// SetWithheldTemplates records the templates not served because of
// deployment profiles (name => why); nil or empty clears them.
func (s *Server) SetWithheldTemplates(w map[string]app.WithheldTemplate) {
	s.mu.Lock()
	s.withheldTemplates = w
	s.mu.Unlock()
}

// WithheldTemplates returns a copy of the templates not served because of
// deployment profiles (#180).
func (s *Server) WithheldTemplates() map[string]app.WithheldTemplate {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.withheldTemplates) == 0 {
		return nil
	}
	out := make(map[string]app.WithheldTemplate, len(s.withheldTemplates))
	for k, v := range s.withheldTemplates {
		out[k] = v
	}
	return out
}

// StaleTemplates returns a copy of the template entries served from their
// last good content.
func (s *Server) StaleTemplates() map[string]app.StaleTemplate {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.staleTemplates) == 0 {
		return nil
	}
	out := make(map[string]app.StaleTemplate, len(s.staleTemplates))
	for k, v := range s.staleTemplates {
		out[k] = v
	}
	return out
}

// MissingTemplates returns a copy of the template entries that could not be
// fetched (entry => last error).
func (s *Server) MissingTemplates() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.missingTemplates) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.missingTemplates))
	for k, v := range s.missingTemplates {
		out[k] = v
	}
	return out
}

// TemplatesWithoutOrderRoles returns the sorted names of the loaded
// templates without spec.orderRoles (#170).
func (s *Server) TemplatesWithoutOrderRoles() []string {
	var out []string
	for _, t := range s.sortedTemplates() {
		if len(t.Spec.OrderRoles) == 0 {
			out = append(out, t.Metadata.Name)
		}
	}
	return out
}

// TemplatesWithDeploymentProfiles returns the sorted names of the loaded
// templates whose spec.profiles come from the deployment's profile file
// instead of the template (#180).
func (s *Server) TemplatesWithDeploymentProfiles() []string {
	var out []string
	for _, t := range s.sortedTemplates() {
		if t.DeploymentProfiles {
			out = append(out, t.Metadata.Name)
		}
	}
	return out
}

// LogTemplatesWithDeploymentProfiles logs the templates whose role profiles
// come from the profile file (#180), at start and after every reload.
func (s *Server) LogTemplatesWithDeploymentProfiles() {
	if names := s.TemplatesWithDeploymentProfiles(); len(names) > 0 {
		log.Printf("[profiles] templates with deployment profiles (replacing spec.profiles): %s", strings.Join(names, ", "))
	}
}

// withoutOrderRolesMode is who may order a template without orderRoles,
// for logs and /health: "admin" or "any"; "" while order auth is off.
func (s *Server) withoutOrderRolesMode() string {
	if s.auth == nil {
		return ""
	}
	if s.auth.Config().WithoutOrderRolesAdminOnly() {
		return auth.WithoutOrderRolesAdmin
	}
	return auth.WithoutOrderRolesAny
}

// LogTemplatesWithoutOrderRoles logs the templates without orderRoles and
// who may order them (#170), at start and after every reload. Nothing while
// order auth is off or every template declares orderRoles.
func (s *Server) LogTemplatesWithoutOrderRoles() {
	mode := s.withoutOrderRolesMode()
	names := s.TemplatesWithoutOrderRoles()
	if mode == "" || len(names) == 0 {
		return
	}
	who := "any valid token"
	if mode == auth.WithoutOrderRolesAdmin {
		who = "admins only"
	}
	log.Printf("[auth] templates without orderRoles (%s, %s=%s): %s", who, auth.EnvTemplatesWithoutOrderRoles, mode, strings.Join(names, ", "))
}

func (s *Server) profilesState() string {
	if s.ProfilesPending() {
		return "pending"
	}
	return "loaded"
}

// healthCheck returns server health status. It is the liveness check and stays
// 200 while profiles are pending, so a network blip at start does not turn into
// a restart loop; readiness is /ready.
func (s *Server) healthCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	body := map[string]interface{}{"status": "healthy", "profiles": s.profilesState(), "timestamp": time.Now().Format(time.RFC3339)}
	// templates refused for a profile that widens them (#154): still
	// healthy (the others serve), but visible
	if inv := claimtemplate.Invalid(); len(inv) > 0 {
		body["invalidTemplates"] = inv
	}
	// templates a profile names that could not be fetched (#167): the
	// reload keeps trying; /ready does not depend on them
	if miss := s.MissingTemplates(); len(miss) > 0 {
		body["missingTemplates"] = miss
	}
	// templates whose latest fetch failed but that loaded before: still in
	// the catalog, served from their last good content (#167)
	if stale := s.StaleTemplates(); len(stale) > 0 {
		body["staleTemplates"] = stale
	}
	// templates whose role profiles come from the deployment's profile
	// file and replace their spec.profiles (#180); one whose deployment
	// profiles are invalid is not served and is under missingTemplates
	if names := s.TemplatesWithDeploymentProfiles(); len(names) > 0 {
		body["templatesWithDeploymentProfiles"] = names
	}
	// templates not served because of deployment profiles (#180): refused
	// by name, or held while an entry's template name is unknown
	if w := s.WithheldTemplates(); len(w) > 0 {
		body["withheldTemplates"] = w
	}
	// templates without orderRoles and who may order them (#170), so the
	// effect of AUTH_TEMPLATES_WITHOUT_ORDER_ROLES can be checked before and
	// after switching; the mode is shown even when every template declares
	// orderRoles
	if mode := s.withoutOrderRolesMode(); mode != "" {
		names := s.TemplatesWithoutOrderRoles()
		if names == nil {
			names = []string{}
		}
		body["templatesWithoutOrderRoles"] = map[string]interface{}{"mode": mode, "templates": names}
	}
	// orderRoles no role profile covers, per template, and what such a role
	// gets (AUTH_REQUIRE_ROLE_COVERAGE): fail-open = the full template,
	// fail-closed = refused. Shown while order auth is on, with
	// "templates": {} once every role is covered; still healthy either way
	if mode := s.roleCoverageMode(); mode != "" {
		body["uncoveredOrderRoles"] = map[string]interface{}{"mode": mode, "templates": s.UncoveredOrderRoles()}
	}
	_ = json.NewEncoder(w).Encode(body)
}

// readyCheck answers 200 once the configured profiles are loaded and 503 while
// they are still pending.
func (s *Server) readyCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	status, state := http.StatusOK, "ready"
	if s.ProfilesPending() {
		status, state = http.StatusServiceUnavailable, "not-ready"
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"status":"%s","profiles":"%s","timestamp":"%s"}`, state, s.profilesState(), time.Now().Format(time.RFC3339))
}

// rootInfo returns a minimal service index with useful links. A browser
// (Accept: text/html) is sent to the web UI instead.
func (s *Server) rootInfo(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, s.basePath+"/ui/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{
			"service": "claim-machinery-api",
			"version": "%s",
			"endpoints": [
				"/health",
				"/ready",
				"/version",
				"/api/v1/claim-templates",
				"/api/v1/claim-templates/{name}",
				"/api/v1/claim-templates/{name}/order",
				"/api/v1/claim-templates/suggest",
				"/api/v1/whoami",
				"/openapi.yaml",
				"/docs",
				"/ui/"
			]
		}`, version.Version)
}

// versionInfo returns build-time version metadata
func (s *Server) versionInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{
		"version": "%s",
		"commit": "%s",
		"buildDate": "%s"
	}`, version.Version, version.Commit, version.BuildDate)
}

// serveOpenAPI serves the OpenAPI specification from docs/openapi.yaml if present
func (s *Server) serveOpenAPI(w http.ResponseWriter, r *http.Request) {
	path := filepath.Clean(filepath.Join("docs", "openapi.yaml"))
	if _, err := os.Stat(path); err == nil {
		w.Header().Set("Content-Type", "application/yaml")
		http.ServeFile(w, r, path)
		return
	}
	// Fallback: minimal inline doc
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "openapi: 3.0.3\ninfo:\n  title: Claim Machinery API\n  version: 0.0.0\npaths:\n  /health:\n    get:\n      summary: Health check\n      responses:\n        '200':\n          description: OK\n  /ready:\n    get:\n      summary: Readiness (503 while profiles are pending)\n      responses:\n        '200':\n          description: Ready\n        '503':\n          description: Profiles not loaded yet\n  /api/v1/claim-templates:\n    get:\n      summary: List claim templates\n      responses:\n        '200':\n          description: OK\n  /api/v1/claim-templates/{name}:\n    get:\n      summary: Get template\n      parameters:\n        - in: path\n          name: name\n          required: true\n          schema:\n            type: string\n      responses:\n        '200':\n          description: OK\n  /api/v1/claim-templates/{name}/order:\n    post:\n      summary: Render template\n      parameters:\n        - in: path\n          name: name\n          required: true\n          schema:\n            type: string\n      requestBody:\n        content:\n          application/json:\n            schema:\n              type: object\n      responses:\n        '200':\n          description: OK\n")
}

// serveDocs serves a simple Redoc viewer for the OpenAPI spec
func (s *Server) serveDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html>
	<head>
		<meta charset="utf-8"/>
		<title>Claim Machinery API Docs</title>
		<script src="https://cdn.jsdelivr.net/npm/redoc@next/bundles/redoc.standalone.js"></script>
	</head>
	<body>
		<redoc spec-url="%s/openapi.yaml"></redoc>
	</body>
</html>`, html.EscapeString(s.basePath))
}

// panicTest intentionally panics to test error handler and logging
func (s *Server) panicTest(w http.ResponseWriter, r *http.Request) {
	msg := r.URL.Query().Get("msg")
	if msg == "" {
		msg = "test panic"
	}
	panic(msg)
}
