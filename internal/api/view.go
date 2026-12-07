package api

import (
	"errors"
	"net/http"
	"sort"

	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
)

// The effective view of the templates per caller (#154).
//
// With order auth on, a caller with a valid bearer token reads each template
// as its role profile narrows it (claimtemplate.Effective), with what
// applies to it in profile and mayOrder; the list holds only the templates
// it may order. A token that fails verification is always refused (401),
// never answered with the full view. Without a token the caller reads the
// full templates as before, unless AUTH_LIST_REQUIRES_TOKEN is on: then the
// list is empty and the detail 401. Without order auth nothing changes.

// Profile match values of ProfileView.Match.
const (
	MatchAdmin   = "admin"   // an admin: the full template
	MatchProfile = "profile" // spec.profiles[Index] applies
	MatchNone    = "none"    // no profile names one of the caller's roles
)

// ProfileView says which profile of a template applies to the caller.
type ProfileView struct {
	Match string `json:"match"`
	// Index in spec.profiles and the profile's roles, for MatchProfile.
	Index *int     `json:"index,omitempty"`
	Roles []string `json:"roles,omitempty"`
}

// TemplateView is a template as an authenticated caller sees it: the
// effective schema, the profile that made it and whether the caller may
// order it.
type TemplateView struct {
	claimtemplate.ClaimTemplate
	Profile  *ProfileView `json:"profile,omitempty"`
	MayOrder *bool        `json:"mayOrder,omitempty"`
}

// reader is who reads the templates.
type reader struct {
	// id is nil without order auth or without a token.
	id *auth.Identity
	// orderRole: the identity has one of AUTH_ORDER_ROLES (or none are set).
	orderRole bool
}

// readCaller identifies the caller of a read endpoint. ok is false after
// it wrote the error: a token that fails verification (401), or an
// unreachable identity provider (503). A valid token without one of
// AUTH_ORDER_ROLES still reads, with orderRole false.
func (s *Server) readCaller(w http.ResponseWriter, r *http.Request) (reader, bool) {
	if s.auth == nil {
		return reader{}, true
	}
	if _, ok := auth.BearerToken(r); !ok {
		return reader{}, true
	}
	id, err := s.auth.Authorize(r)
	orderRole := true
	if errors.Is(err, auth.ErrForbidden) {
		orderRole, err = false, nil
	}
	if err != nil {
		s.writeAuthError(w, r, err)
		return reader{}, false
	}
	return reader{id: &id, orderRole: orderRole}, true
}

// tokenRequired: a read without a token gets nothing (AUTH_LIST_REQUIRES_TOKEN).
func (s *Server) tokenRequired(rd reader) bool {
	return rd.id == nil && s.auth != nil && s.auth.Config().ListRequiresToken
}

// profileOf is the profile of tmpl that applies to id, and its view.
func profileOf(tmpl *claimtemplate.ClaimTemplate, cfg auth.Config, id auth.Identity) (*claimtemplate.RoleProfile, ProfileView) {
	if cfg.IsAdmin(id) {
		return nil, ProfileView{Match: MatchAdmin}
	}
	i := tmpl.ProfileIndex(id.Roles)
	if i < 0 {
		return nil, ProfileView{Match: MatchNone}
	}
	pr := &tmpl.Spec.Profiles[i]
	return pr, ProfileView{Match: MatchProfile, Index: &i, Roles: append([]string{}, pr.Roles...)}
}

// mayOrder reports whether the reader may order tmpl, as the order would
// decide: one of AUTH_ORDER_ROLES and the template's orderRoles (or admin),
// and with AUTH_REQUIRE_ROLE_COVERAGE a profile that applies.
func (rd reader) mayOrder(tmpl *claimtemplate.ClaimTemplate, cfg auth.Config) bool {
	return rd.orderRole && mayOrderTemplate(tmpl, cfg, *rd.id)
}

// view is tmpl as the authenticated reader sees it.
func (s *Server) view(tmpl *claimtemplate.ClaimTemplate, rd reader) TemplateView {
	cfg := s.auth.Config()
	pr, pv := profileOf(tmpl, cfg, *rd.id)
	eff := withAllowedOwners(tmpl.Effective(pr), cfg, *rd.id)
	may := rd.mayOrder(tmpl, cfg)
	return TemplateView{ClaimTemplate: *eff, Profile: &pv, MayOrder: &may}
}

// sortedTemplates returns the templates by name.
func (s *Server) sortedTemplates() []*claimtemplate.ClaimTemplate {
	m := s.getTemplateMap()
	out := make([]*claimtemplate.ClaimTemplate, 0, len(m))
	for _, t := range m {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Metadata.Name < out[j].Metadata.Name })
	return out
}
