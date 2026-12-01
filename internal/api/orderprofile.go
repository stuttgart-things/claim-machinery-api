package api

import (
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
)

// Orders are checked against the caller's role profile (#154, step 3).
//
// Every order path -- POST .../order, POST .../order-pr and the web UI's
// order and preview -- resolves the caller once (orderCallerFor) and then
// works on the template as the caller's profile narrows it:
//   - identity rules, parameter checks, the merge of defaults and the render
//     use the effective template (Effective): a value outside the profile
//     is a 400 per field, a fixed or hidden field gets its value;
//   - a non-admin caller may send only the template's parameters; anything
//     else would reach the KCL module as a -D option and bypass the
//     profile. Only a configured order service (AUTH_SERVICE_CALLERS) may
//     add the parameters it sets on every order (claimtemplate.ServiceParams)
//     to a template that does not declare them;
//   - a non-admin caller's values are converted to their declared type
//     first (claimtemplate.Coerce) and checked as converted -- the value
//     the module gets, so no other type sidesteps a pattern or length; a
//     value of a field the profile fixes or hides is ignored and replaced;
//   - the notification lists the order as the full template describes it.
//
// Admins (AUTH_ADMIN_ROLES) get the full template. Without order auth, or
// without a caller (a preview without login), nothing changes.

// orderCaller is the template an order is checked and rendered against.
type orderCaller struct {
	// base is the full template, eff the caller's effective one (base
	// itself without a caller).
	base, eff *claimtemplate.ClaimTemplate
	// profile is the profile that applies, for the 400 body; nil without
	// a caller.
	profile *ProfileView
	check   claimtemplate.CallerCheck
}

// orderCallerFor resolves the caller id (nil: none) for an order of tmpl.
func (s *Server) orderCallerFor(tmpl *claimtemplate.ClaimTemplate, id *auth.Identity) orderCaller {
	oc := orderCaller{base: tmpl, eff: tmpl}
	if s.auth == nil || id == nil {
		return oc
	}
	cfg := s.auth.Config()
	pr, pv := profileOf(tmpl, cfg, *id)
	oc.eff = tmpl.Effective(pr)
	oc.profile = &pv
	oc.check = claimtemplate.CallerCheck{Base: tmpl}
	if !cfg.IsAdmin(*id) {
		oc.check.RejectUnknown = true
		oc.check.StrictTypes = true
		if cfg.IsServiceCaller(*id) {
			// an order service (AUTH_SERVICE_CALLERS) sets these itself
			oc.check.Allow = claimtemplate.ServiceParams
		}
	}
	return oc
}

// checkParams checks the caller's parameters (see CheckCaller).
func (oc orderCaller) checkParams(input map[string]interface{}) (map[string]interface{}, error) {
	return claimtemplate.CheckCaller(oc.eff, input, oc.check)
}

// errorResponse is orderErrorResponse with the caller's profile on a 400
// for invalid parameters.
func (oc orderCaller) errorResponse(err error, fallback int) (int, ParamErrorResponse) {
	status, body := orderErrorResponse(err, fallback)
	if len(body.Fields) > 0 {
		body.Profile = oc.profile
	}
	return status, body
}
