package api

import (
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
)

// Role coverage (AUTH_REQUIRE_ROLE_COVERAGE).
//
// A non-admin caller to whom no role profile of a template applies (no
// profile names one of its roles, no "*" profile) gets the full template
// (ProfileView.Match "none"): it fails open. The profiles are the ones the
// template is served with: the deployment profiles from the profile file
// when its entry has some (they replace spec.profiles), else the template's
// own spec.profiles.
//
// With AUTH_REQUIRE_ROLE_COVERAGE on, such a caller may not order the
// template: the list leaves it out, the detail says mayOrder: false, an
// order (API, order as PR, UI) answers 403 "forbidden: no role profile for
// this template" and whoami does not list it -- the places that decide on
// orderRoles, all through mayOrderTemplate. Reading the detail is not an
// order: like for a template the caller may not order, it stays readable.
// Admins (AUTH_ADMIN_ROLES) are always covered. Order services
// (AUTH_SERVICE_CALLERS) are callers like any other: their profile, and so
// their coverage, follows the roles of their own token, not of the owner
// they order for.
//
// Independent of the switch, /health lists per template the roles in its
// orderRoles that are uncovered (uncoveredOrderRoles), so a probe can see
// which roles get the full template (switch off) or are refused (switch on).

// msgNoRoleProfile is what an uncovered caller's order is told (403).
const msgNoRoleProfile = "forbidden: no role profile for this template"

// Values of the mode of /health's uncoveredOrderRoles.
const (
	CoverageFailOpen   = "fail-open"   // an uncovered role gets the full template
	CoverageFailClosed = "fail-closed" // an uncovered role may not order
)

// covered reports whether a role profile of tmpl applies to id, or id is an
// admin. tmpl must be the served template (with its spec.profiles), not an
// effective one.
func covered(tmpl *claimtemplate.ClaimTemplate, cfg auth.Config, id auth.Identity) bool {
	return cfg.IsAdmin(id) || tmpl.ProfileIndex(id.Roles) >= 0
}

// mayOrderTemplate reports whether id may order tmpl: its orderRoles (see
// auth.Config.MayOrder) and, with RequireRoleCoverage, a profile that
// applies to it. List, detail, order and whoami all decide here.
func mayOrderTemplate(tmpl *claimtemplate.ClaimTemplate, cfg auth.Config, id auth.Identity) bool {
	if !cfg.MayOrder(id, tmpl.Spec.OrderRoles) {
		return false
	}
	return !cfg.RequireRoleCoverage || covered(tmpl, cfg, id)
}

// uncoveredRoles returns the roles of tmpl's orderRoles that are no admin
// role and that no profile of tmpl names (and no "*" profile covers). A
// template without orderRoles that every caller may order counts as the
// role "*" unless a "*" profile covers it.
func uncoveredRoles(tmpl *claimtemplate.ClaimTemplate, cfg auth.Config) []string {
	roles := tmpl.Spec.OrderRoles
	if len(roles) == 0 {
		if cfg.WithoutOrderRolesAdminOnly() {
			return nil
		}
		roles = []string{claimtemplate.AnyRole}
	}
	var out []string
	for _, r := range roles {
		if slices.Contains(cfg.AdminRoles, r) || tmpl.ProfileIndex([]string{r}) >= 0 || slices.Contains(out, r) {
			continue
		}
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// UncoveredOrderRoles returns, per loaded template, the roles of its
// orderRoles no profile covers (see uncoveredRoles); nil while order auth
// is off.
func (s *Server) UncoveredOrderRoles() map[string][]string {
	if s.auth == nil {
		return nil
	}
	cfg := s.auth.Config()
	out := map[string][]string{}
	for _, t := range s.sortedTemplates() {
		if roles := uncoveredRoles(t, cfg); len(roles) > 0 {
			out[t.Metadata.Name] = roles
		}
	}
	return out
}

// roleCoverageMode is the mode for logs and /health; "" while order auth is
// off.
func (s *Server) roleCoverageMode() string {
	if s.auth == nil {
		return ""
	}
	if s.auth.Config().RequireRoleCoverage {
		return CoverageFailClosed
	}
	return CoverageFailOpen
}

// LogUncoveredOrderRoles logs the templates with uncovered orderRoles and
// what such a role gets, at start and after every reload. Nothing while
// order auth is off or every role is covered.
func (s *Server) LogUncoveredOrderRoles() {
	mode := s.roleCoverageMode()
	unc := s.UncoveredOrderRoles()
	if mode == "" || len(unc) == 0 {
		return
	}
	what := "get the full template"
	if mode == CoverageFailClosed {
		what = "may not order"
	}
	names := make([]string, 0, len(unc))
	for n := range unc {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s [%s]", n, strings.Join(unc[n], ", ")))
	}
	log.Printf("[auth] orderRoles without a role profile (%s, %s=%t): %s", what, auth.EnvRequireRoleCoverage, mode == CoverageFailClosed, strings.Join(parts, "; "))
}
