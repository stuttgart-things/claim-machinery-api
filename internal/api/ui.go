package api

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/version"
)

//go:embed ui/templates/*.html ui/static/*
var uiFiles embed.FS

// uiStatic serves ui/static/ as static/ (htmx, stylesheet).
var uiStatic = func() fs.FS {
	sub, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		panic(err)
	}
	return sub
}()

var uiTemplates = template.Must(template.New("").Funcs(template.FuncMap{
	"join": strings.Join,
}).ParseFS(uiFiles, "ui/templates/*.html"))

// randomValue is the form value of the "Random" option of an enum with
// allowRandom; the server picks one of the enum values for it, like the TUI.
const randomValue = "__random__"

// uiPage is what every UI page gets: the prefix for its URLs and the footer.
type uiPage struct {
	Title string
	Base  string
	// PortalTheme links the portal's design tokens: the request came
	// through sthings-portal (X-Forwarded-Prefix).
	PortalTheme bool
	Version     string
	LoadedAt    string
	Count       int
}

type uiIndexData struct {
	uiPage
	Templates []*claimtemplate.ClaimTemplate
	Tags      []string
}

type uiTemplateData struct {
	uiPage
	Template *claimtemplate.ClaimTemplate
	Fields   []uiField
	Hidden   int
	// OrderPR shows the "Order as PR" button; OrderPRBlocked says why this
	// template cannot be ordered that way.
	OrderPR        bool
	OrderPRBlocked string
	// Conditions is the JSON the form's script evaluates showWhen and
	// enumWhen with (#135); empty when no parameter has conditions.
	Conditions string
	// Auth is on (orders need an identity); Login is the orderer's
	// user ref when the request carries one (token or trusted forwarded
	// user), "" otherwise (#138).
	Auth  bool
	Login string
	// FromLogin names the hidden parameters bound to the login
	// (identity: user); they are not counted in Hidden.
	FromLogin []string
	// Notify: Order sends a homerun notification (ENABLE_HOMERUN). Off,
	// the form says so and drops the Author field, which only names the
	// orderer in that notification.
	Notify bool
}

// uiCondition is one parameter as the form's condition script sees it;
// hidden parameters are included, their defaults may control others.
type uiCondition struct {
	Name     string                         `json:"name"`
	Default  interface{}                    `json:"default,omitempty"`
	Enum     []string                       `json:"enum,omitempty"`
	ShowWhen map[string][]string            `json:"showWhen,omitempty"`
	EnumWhen map[string]map[string][]string `json:"enumWhen,omitempty"`
	Hidden   bool                           `json:"hidden,omitempty"`
}

// uiConditions returns the JSON for the form's condition script, or "" when
// the template has no conditions.
func uiConditions(tmpl *claimtemplate.ClaimTemplate) string {
	has := false
	conds := make([]uiCondition, 0, len(tmpl.Spec.Parameters))
	for _, p := range tmpl.Spec.Parameters {
		has = has || p.HasConditions()
		conds = append(conds, uiCondition{Name: p.Name, Default: p.Default, Enum: p.Enum,
			ShowWhen: p.ShowWhen, EnumWhen: p.EnumWhen, Hidden: p.Hidden})
	}
	if !has {
		return ""
	}
	b, err := json.Marshal(conds)
	if err != nil {
		log.Printf("[ui] conditions of %s: %v", tmpl.Metadata.Name, err)
		return ""
	}
	return string(b)
}

// uiField is one form input, derived from a template parameter.
type uiField struct {
	claimtemplate.Parameter
	// Widget is "select", "multiselect", "boolean" or "text".
	Widget string
	// Value is the default as the form shows it; Selected marks the
	// defaults of a multiselect.
	Value    string
	Selected map[string]bool
	// FromFunction names the profile function that fills an empty field.
	FromFunction string
	// For identity: owner with a known login (#138): Login is the
	// default (empty = the login), Owners the login's groups, OwnerFree
	// whether any other owner may be typed (admins).
	Login     string
	Owners    []string
	OwnerFree bool
}

type uiResultData struct {
	Base     string
	Name     string
	Rendered string
	Error    string
	// ErrorTitle heads the error; empty means "Render failed".
	ErrorTitle string
	// Ordered is false for a preview. Notified tells whether the order
	// went to homerun (notifications can be off).
	Ordered  bool
	Notified bool
	// Title is the template's title (or name), Subject the order's
	// "name" parameter when it has one (#138).
	Title   string
	Subject string
	// RequestedBy / Owner are the identity-bound values the order (or a
	// preview with a login) was rendered with; empty without auth.
	RequestedBy string
	Owner       string
	// Note explains a preview: identity not bound, or what an order would
	// be refused for.
	Note string
	// OrderPR: Order as PR is offered for this template (next step hint).
	OrderPR bool
}

func (s *Server) page(r *http.Request, title string) uiPage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return uiPage{
		PortalTheme: r.Header.Get("X-Forwarded-Prefix") != "",
		Title:       title,
		Base:        s.basePath,
		Version:     version.Version,
		LoadedAt:    s.loadedAt.Format(time.RFC3339),
		Count:       len(s.templates),
	}
}

func (s *Server) renderUI(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := uiTemplates.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("[ui] rendering %s: %v", name, err)
	}
}

// uiIndex lists the templates, filterable by text and tag in the browser.
func (s *Server) uiIndex(w http.ResponseWriter, r *http.Request) {
	data := uiIndexData{uiPage: s.page(r, "Templates")}
	tags := map[string]bool{}
	for _, t := range s.getTemplateMap() {
		data.Templates = append(data.Templates, t)
		for _, tag := range t.Metadata.Tags {
			tags[tag] = true
		}
	}
	sort.Slice(data.Templates, func(i, j int) bool {
		return data.Templates[i].Metadata.Name < data.Templates[j].Metadata.Name
	})
	for tag := range tags {
		data.Tags = append(data.Tags, tag)
	}
	sort.Strings(data.Tags)
	s.renderUI(w, "index.html", data)
}

// uiTemplate shows the order form of one template, generated from its
// parameters. Hidden parameters keep their defaults and are not shown;
// fixed ones (a role profile's fixed, #179) are shown read-only.
func (s *Server) uiTemplate(w http.ResponseWriter, r *http.Request) {
	tmpl, ok := s.getTemplateMap()[mux.Vars(r)["name"]]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := uiTemplateData{uiPage: s.page(r, tmpl.Metadata.Name), Template: tmpl, OrderPR: s.orderPREnabled(), Notify: s.homerun.Enabled}
	if data.OrderPR {
		data.OrderPRBlocked = orderPRBlocked(tmpl)
	}
	data.Conditions = uiConditions(tmpl)
	var cfg auth.Config
	var id *auth.Identity
	if s.auth != nil {
		data.Auth = true
		cfg = s.auth.Config()
		id = s.uiIdentity(r)
		if id != nil {
			data.Login, _ = id.UserRef()
			// The form a logged-in caller gets is its effective template
			// (#154): the profile's enums, fixed fields read-only, hidden
			// fields hidden.
			tmpl = s.orderCallerFor(tmpl, id).eff
			data.Template = tmpl
			data.Conditions = uiConditions(tmpl)
		}
	}
	for _, p := range tmpl.Spec.Parameters {
		if data.Auth && p.Identity == claimtemplate.IdentityUser {
			data.FromLogin = append(data.FromLogin, label(p))
			continue
		}
		if p.Hidden {
			data.Hidden++
			continue
		}
		f := newUIField(p)
		if p.Fixed {
			f.Widget = "fixed"
		}
		if data.Login != "" && p.Identity == claimtemplate.IdentityOwner && f.Widget == "text" {
			f.Widget = "owner"
			f.Login = data.Login
			f.Owners = cfg.Groups(*id)
			f.OwnerFree = cfg.IsAdmin(*id)
		}
		data.Fields = append(data.Fields, f)
	}
	s.renderUI(w, "template.html", data)
}

// uiIdentity is the orderer of a UI request -- a bearer token, or the user
// sthings-portal forwards when trusted -- or nil (no auth, nobody, or the
// issuer is unreachable). For showing the form and a preview only; an
// order checks again (#138).
func (s *Server) uiIdentity(r *http.Request) *auth.Identity {
	if s.auth == nil {
		return nil
	}
	id, err := s.auth.AuthorizeUI(r)
	if err != nil {
		return nil
	}
	return &id
}

// identityValues returns the values of the template's identity-bound
// parameters in params: the first identity: user and identity: owner one.
func identityValues(tmpl *claimtemplate.ClaimTemplate, params map[string]interface{}) (user, owner string) {
	for _, p := range tmpl.Spec.Parameters {
		v, _ := params[p.Name].(string)
		switch {
		case p.Identity == claimtemplate.IdentityUser && user == "":
			user = v
		case p.Identity == claimtemplate.IdentityOwner && owner == "":
			owner = v
		}
	}
	return user, owner
}

// hasIdentityParams reports whether a parameter of tmpl is bound to the
// orderer.
func hasIdentityParams(tmpl *claimtemplate.ClaimTemplate) bool {
	for _, p := range tmpl.Spec.Parameters {
		if p.Identity != "" {
			return true
		}
	}
	return false
}

func newUIField(p claimtemplate.Parameter) uiField {
	f := uiField{Parameter: p, Widget: "text", Selected: map[string]bool{}}
	if p.ValueFrom != nil {
		f.FromFunction = p.ValueFrom.Function
	}
	switch {
	case p.Multiselect && len(p.Enum) > 0:
		f.Widget = "multiselect"
		if items, ok := p.Default.([]interface{}); ok {
			for _, it := range items {
				f.Selected[fmt.Sprint(it)] = true
			}
		}
		return f
	case len(p.Enum) > 0:
		f.Widget = "select"
	case p.Type == "boolean":
		f.Widget = "boolean"
	}
	switch d := p.Default.(type) {
	case nil:
	case []interface{}:
		parts := make([]string, len(d))
		for i, v := range d {
			parts[i] = fmt.Sprint(v)
		}
		f.Value = strings.Join(parts, ",")
	default:
		f.Value = fmt.Sprint(d)
	}
	return f
}

// uiRender renders the template with the submitted form through the same
// path as POST /api/v1/claim-templates/{name}/order. The form's "order"
// button orders (homerun notification included); "preview", and anything
// else, only renders. It answers with an HTML fragment for htmx, the error
// included, so the form stays as it is.
func (s *Server) uiRender(w http.ResponseWriter, r *http.Request) {
	tmpl, ok := s.getTemplateMap()[mux.Vars(r)["name"]]
	if !ok {
		http.NotFound(w, r)
		return
	}
	result := uiResultData{Base: s.basePath, Name: tmpl.Metadata.Name, Title: tmpl.Metadata.Name, OrderPR: s.orderPREnabled() && orderPRBlocked(tmpl) == ""}
	if tmpl.Metadata.Title != "" {
		result.Title = tmpl.Metadata.Title
	}
	if err := r.ParseForm(); err != nil {
		result.Error = "invalid form: " + err.Error()
		s.renderUI(w, "result.html", result)
		return
	}
	if r.PostForm.Get("_action") == "order-pr" {
		s.uiOrderPR(w, r, tmpl)
		return
	}
	result.Ordered = r.PostForm.Get("_action") == "order"
	author := strings.TrimSpace(r.PostForm.Get("_author"))
	var id *auth.Identity
	if result.Ordered && s.auth != nil {
		// Ordering needs an identity: a bearer token, or the user
		// sthings-portal forwards (AUTH_TRUST_FORWARDED_USER). The preview
		// stays open.
		login, err := s.auth.AuthorizeUI(r)
		if err != nil {
			status := authStatus(err)
			log.Printf("[auth] ui order %s refused (%d): %v", tmpl.Metadata.Name, status, err)
			result.ErrorTitle = "Order not allowed"
			result.Error = publicAuthError(err)
			// htmx swaps only 2xx answers: it gets the error fragment with
			// 200, any other client the real status.
			if r.Header.Get("HX-Request") != "true" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(status)
			}
			s.renderUI(w, "result.html", result)
			return
		}
		id = &login
		author = orderAuthor(author, id)
		logOrder(tmpl.Metadata.Name, id, author)
	}
	// The caller: the orderer, or for a preview the login if there is one.
	// Its profile narrows the form's parameters and the check (#154).
	caller := id
	if caller == nil && !result.Ordered && s.auth != nil {
		caller = s.uiIdentity(r)
	}
	oc := s.orderCallerFor(tmpl, caller)
	params, err := formParams(oc.eff, oc.base, r.PostForm)
	if err == nil && result.Ordered {
		var refused *orderRefused
		if params, refused = s.bindIdentity(oc, params, id); refused != nil {
			result.ErrorTitle = "Order not allowed"
			result.Error = refused.msg
			if r.Header.Get("HX-Request") != "true" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(refused.status)
			}
			s.renderUI(w, "result.html", result)
			return
		}
	}
	// A preview with a login binds the identity like the order would, so
	// it shows what will be ordered; one the order would refuse stays an
	// unbound preview with the reason (#138).
	if err == nil && !result.Ordered && s.auth != nil && hasIdentityParams(tmpl) {
		if caller == nil {
			result.Note = "Owner and requested-by are set from your login when you order."
		} else if bound, refused := s.bindIdentity(oc, params, caller); refused != nil {
			result.Note = "An order would be refused: " + refused.msg
		} else {
			params = bound
		}
	}
	// Without identity parameters the preview binds nothing, but an
	// uncovered caller (AUTH_REQUIRE_ROLE_COVERAGE) is still told.
	if err == nil && !result.Ordered && caller != nil && s.auth != nil && !hasIdentityParams(tmpl) {
		if cfg := s.auth.Config(); cfg.MayOrder(*caller, oc.base.Spec.OrderRoles) && !mayOrderTemplate(oc.base, cfg, *caller) {
			result.Note = "An order would be refused: " + msgNoRoleProfile
		}
	}
	if err == nil {
		result.RequestedBy, result.Owner = identityValues(tmpl, params)
		if n, ok := params["name"].(string); ok {
			result.Subject = n
		}
		result.Rendered, _, err = s.order(oc, params, author, result.Ordered)
	}
	result.Notified = result.Ordered && err == nil && s.homerun.Enabled
	if err != nil {
		result.Error = err.Error()
	}
	s.renderUI(w, "result.html", result)
}

// formParams turns the submitted form into order parameters with the TUI's
// rules: values stay strings (the KCL schemas expect strings), a multiselect
// is a list, an empty field is left out so the default or the profile
// function fills it, and "Random" picks one of the allowed values. Hidden
// and fixed parameters are never taken from the form (the order fills the
// fixed value), nor are parameters whose
// showWhen does not match (#135); enum checks use the values enumWhen
// allows.
//
// tmpl is the caller's effective template (#154): its hidden fields are not
// taken and "Random" picks from its values. The values are checked against
// base, the full template; the profile check of the order follows, so a
// value the profile refuses gets the same message as through the API.
func formParams(tmpl, base *claimtemplate.ClaimTemplate, form map[string][]string) (map[string]interface{}, error) {
	// What the form says, for the conditions; hidden and fixed parameters
	// keep their defaults (ActiveParams fills them in).
	input := map[string]interface{}{}
	for _, p := range tmpl.Spec.Parameters {
		if p.Hidden || p.Fixed {
			continue
		}
		values := form[p.Name]
		switch {
		case p.Multiselect && len(p.Enum) > 0:
			if len(values) > 0 {
				input[p.Name] = values
			}
		case len(values) > 0 && values[0] != randomValue:
			input[p.Name] = strings.TrimSpace(values[0])
		}
	}
	active, effective := claimtemplate.ActiveParams(tmpl, input)

	params := map[string]interface{}{}
	var problems []string
	for _, p := range tmpl.Spec.Parameters {
		if p.Hidden || p.Fixed || !active[p.Name] {
			continue
		}
		allowed := p.AllowedValues(effective)
		values := form[p.Name]
		if p.Multiselect && len(p.Enum) > 0 {
			var picked []string
			for _, v := range values {
				if contains(p.Enum, v) {
					picked = append(picked, v)
				}
			}
			if len(picked) > 0 {
				params[p.Name] = picked
				if msg := claimtemplate.CheckValue(baseParam(base, p), picked, effective); msg != "" {
					problems = append(problems, label(p)+" "+msg)
				}
			}
			continue
		}
		v := ""
		if len(values) > 0 {
			v = strings.TrimSpace(values[0])
		}
		if v == "" {
			if p.Required && p.Default == nil && p.ValueFrom == nil {
				problems = append(problems, fmt.Sprintf("%s is required", label(p)))
			}
			continue
		}
		if v == randomValue && p.AllowRandom && len(allowed) > 0 {
			v = allowed[rand.IntN(len(allowed))]
		}
		var value interface{} = v
		if p.Type == "array" {
			// a list field that is not a multiselect is shown as a
			// comma-separated text (uiTemplate); it goes out as a list
			value = splitList(v)
		}
		if msg := claimtemplate.CheckValue(baseParam(base, p), value, effective); msg != "" {
			problems = append(problems, label(p)+" "+msg)
			continue
		}
		params[p.Name] = value
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return params, nil
}

func label(p claimtemplate.Parameter) string {
	if p.Title != "" {
		return p.Title
	}
	return p.Name
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// baseParam is p as the full template base declares it (p itself when base
// does not have it).
func baseParam(base *claimtemplate.ClaimTemplate, p claimtemplate.Parameter) claimtemplate.Parameter {
	if bp, ok := base.Param(p.Name); ok {
		return bp
	}
	return p
}

// splitList is a comma-separated form value as a list, without empty items.
func splitList(v string) []string {
	var out []string
	for _, it := range strings.Split(v, ",") {
		if it = strings.TrimSpace(it); it != "" {
			out = append(out, it)
		}
	}
	return out
}
