package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth/authtest"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
)

// The effective view per caller (#154).

func ptrInt(i int) *int { return &i }

// profiledTemplates: vm narrows size for developers and fixes the lab;
// a team gets more; platform-only may be ordered by platform only;
// open has no orderRoles and no profiles.
func profiledTemplates() []*claimtemplate.ClaimTemplate {
	vm := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "vm", Title: "VM"},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/vm", Tag: "1.0.0",
			OrderRoles: []string{"backstage-developer", "backstage-team-sre"},
			Parameters: []claimtemplate.Parameter{
				{Name: "name", Type: "string", MaxLength: ptrInt(30)},
				{Name: "size", Type: "string", Default: "small", Enum: []string{"small", "medium", "large"}},
				{Name: "lab", Type: "string", Default: "a", Enum: []string{"a", "b"}},
				{Name: "owner", Type: "string", Identity: claimtemplate.IdentityOwner},
			},
			Profiles: []claimtemplate.RoleProfile{
				{Roles: []string{"backstage-developer"}, Parameters: map[string]claimtemplate.ParameterLimit{
					"size": {Enum: []string{"small", "medium"}},
					"lab":  {Fixed: "a"},
					"name": {MaxLength: ptrInt(20)},
				}},
				{Roles: []string{"backstage-team-sre"}, Parameters: map[string]claimtemplate.ParameterLimit{
					"size": {Enum: []string{"medium", "large"}, Default: "medium"},
				}},
			},
		},
	}
	platform := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "platform-only"},
		Spec: claimtemplate.ClaimTemplateSpec{Source: "oci://example/p", OrderRoles: []string{"backstage-platform"},
			Parameters: []claimtemplate.Parameter{{Name: "x", Type: "string"}}},
	}
	open := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "open"},
		Spec:     claimtemplate.ClaimTemplateSpec{Source: "oci://example/o", Parameters: []claimtemplate.Parameter{{Name: "y", Type: "string"}}},
	}
	return []*claimtemplate.ClaimTemplate{vm, platform, open}
}

func newViewServer(t *testing.T, mod func(*auth.Config)) (*Server, *authtest.Issuer) {
	t.Helper()
	for _, tmpl := range profiledTemplates() {
		require.Empty(t, tmpl.CheckProfiles(), tmpl.Metadata.Name)
	}
	iss := authtest.NewIssuer(t)
	s, err := NewServerWithTemplates(profiledTemplates())
	require.NoError(t, err)
	cfg := auth.Config{Issuer: iss.URL(), Audiences: []string{orderAudience}, CAFile: iss.CAFile, AdminRoles: []string{"backstage-platform"}}
	if mod != nil {
		mod(&cfg)
	}
	a, err := auth.New(cfg)
	require.NoError(t, err)
	s.SetAuth(a)
	return s, iss
}

type listBody struct {
	Items []TemplateView `json:"items"`
}

func listOf(t *testing.T, w *httptest.ResponseRecorder) []TemplateView {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "Authorization", w.Header().Get("Vary"))
	var b listBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &b))
	return b.Items
}

func names(items []TemplateView) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.Metadata.Name)
	}
	return out
}

func detailOf(t *testing.T, w *httptest.ResponseRecorder) TemplateView {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "Authorization", w.Header().Get("Vary"))
	var v TemplateView
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &v))
	return v
}

func paramOf(v TemplateView, name string) claimtemplate.Parameter {
	for _, p := range v.Spec.Parameters {
		if p.Name == name {
			return p
		}
	}
	return claimtemplate.Parameter{}
}

const (
	listPath = "/api/v1/claim-templates"
	vmPath   = "/api/v1/claim-templates/vm"
)

// Without a token and the switch off: everything, as before, sorted, raw
// (with spec.profiles, no profile, no mayOrder).
func TestViewNoTokenSwitchOff(t *testing.T) {
	s, _ := newViewServer(t, nil)
	items := listOf(t, apiGet(s, listPath))
	assert.Equal(t, []string{"open", "platform-only", "vm"}, names(items))
	for _, it := range items {
		assert.Nil(t, it.Profile)
		assert.Nil(t, it.MayOrder)
	}
	v := detailOf(t, apiGet(s, vmPath))
	assert.Len(t, v.Spec.Profiles, 2)
	assert.Nil(t, v.Profile)
	assert.Equal(t, []string{"small", "medium", "large"}, paramOf(v, "size").Enum)

	// the detail without a token is byte for byte the template
	raw, err := json.Marshal(s.getTemplateMap()["vm"])
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), apiGet(s, vmPath).Body.String())
}

// Without a token and the switch on: an empty list, the detail 401.
func TestViewNoTokenSwitchOn(t *testing.T) {
	s, _ := newViewServer(t, func(c *auth.Config) { c.ListRequiresToken = true })
	assert.Empty(t, listOf(t, apiGet(s, listPath)))
	w := apiGet(s, vmPath)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.NotEmpty(t, w.Header().Get("WWW-Authenticate"))
	assert.Equal(t, "bearer token required", decodeError(t, w))
}

// An invalid token: 401 on list and detail, whatever the switch (decided
// in #154: whoever sends a token never silently gets the full view).
func TestViewInvalidToken(t *testing.T) {
	for _, on := range []bool{false, true} {
		s, iss := newViewServer(t, func(c *auth.Config) { c.ListRequiresToken = on })
		expired := iss.Claims(orderAudience)
		expired["exp"] = 1
		for _, tok := range []string{"Bearer nope", "Bearer " + iss.Sign(t, expired), "Bearer " + iss.Sign(t, iss.Claims("other-audience"))} {
			for _, path := range []string{listPath, vmPath} {
				w := apiGet(s, path, "Authorization", tok)
				assert.Equal(t, http.StatusUnauthorized, w.Code, "switch %v %s", on, path)
				assert.Contains(t, w.Header().Get("WWW-Authenticate"), `error="invalid_token"`)
			}
		}
	}
}

func TestViewIssuerUnavailable(t *testing.T) {
	s, iss := newViewServer(t, nil)
	tok := token(t, iss, "backstage-developer")
	iss.Server.Close()
	assert.Equal(t, http.StatusServiceUnavailable, apiGet(s, listPath, "Authorization", tok).Code)
	assert.Equal(t, http.StatusServiceUnavailable, apiGet(s, vmPath, "Authorization", tok).Code)
}

// A developer: the list holds what it may order, each narrowed; the same
// with the switch on.
func TestViewDeveloper(t *testing.T) {
	for _, on := range []bool{false, true} {
		s, iss := newViewServer(t, func(c *auth.Config) { c.ListRequiresToken = on })
		tok := token(t, iss, "backstage-developer")
		items := listOf(t, apiGet(s, listPath, "Authorization", tok))
		require.Equal(t, []string{"open", "vm"}, names(items), "switch %v", on)

		vm := items[1]
		require.NotNil(t, vm.Profile)
		assert.Equal(t, MatchProfile, vm.Profile.Match)
		assert.Equal(t, 0, *vm.Profile.Index)
		assert.Equal(t, []string{"backstage-developer"}, vm.Profile.Roles)
		assert.True(t, *vm.MayOrder)
		assert.Nil(t, vm.Spec.Profiles)
		assert.Equal(t, []string{"small", "medium"}, paramOf(vm, "size").Enum)
		lab := paramOf(vm, "lab")
		assert.True(t, lab.Fixed)
		assert.False(t, lab.Hidden, "profile fixed is not hidden (#179)")
		assert.Equal(t, "a", lab.Default)
		assert.Equal(t, 20, *paramOf(vm, "name").MaxLength)
		// the owners it may order for (#147) still come with the view
		assert.Equal(t, []string{"user:default/patrick", "group:default/guests"}, paramOf(vm, "owner").AllowedOwners)

		open := items[0]
		assert.Equal(t, MatchNone, open.Profile.Match)
		assert.Nil(t, open.Profile.Index)

		// the detail is the same view
		assert.Equal(t, vm, detailOf(t, apiGet(s, vmPath, "Authorization", tok)))
		// a template it may not order: readable, mayOrder false
		p := detailOf(t, apiGet(s, "/api/v1/claim-templates/platform-only", "Authorization", tok))
		assert.False(t, *p.MayOrder)
		assert.Equal(t, MatchNone, p.Profile.Match)
	}
	// the stored template is not changed
	s, iss := newViewServer(t, nil)
	_ = apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-developer"))
	assert.Len(t, s.getTemplateMap()["vm"].Spec.Profiles, 2)
	assert.False(t, s.getTemplateMap()["vm"].Spec.Parameters[2].Hidden)
}

// A profile enum on the owner narrows the offered owners (#147 + #154).
func TestViewOwnerEnum(t *testing.T) {
	s, iss := newViewServer(t, nil)
	next := profiledTemplates()
	next[0].Spec.Profiles[0].Parameters["owner"] = claimtemplate.ParameterLimit{Enum: []string{"group:default/guests", "group:default/other"}}
	require.Empty(t, next[0].CheckProfiles())
	s.UpdateTemplates(next)
	v := detailOf(t, apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-developer")))
	assert.Equal(t, []string{"group:default/guests"}, paramOf(v, "owner").AllowedOwners)
	assert.False(t, paramOf(v, "owner").AnyOwner)
	// an admin: no profile, all owners
	v = detailOf(t, apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-platform")))
	assert.True(t, paramOf(v, "owner").AnyOwner)
}

// The first matching profile wins; the team profile sets its own default.
func TestViewTeam(t *testing.T) {
	s, iss := newViewServer(t, nil)
	v := detailOf(t, apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-team-sre")))
	assert.Equal(t, 1, *v.Profile.Index)
	assert.Equal(t, []string{"medium", "large"}, paramOf(v, "size").Enum)
	assert.Equal(t, "medium", paramOf(v, "size").Default)

	v = detailOf(t, apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-team-sre", "backstage-developer")))
	assert.Equal(t, 0, *v.Profile.Index)
}

// An admin: everything, full templates, match admin.
func TestViewAdmin(t *testing.T) {
	s, iss := newViewServer(t, nil)
	tok := token(t, iss, "backstage-platform", "backstage-developer")
	items := listOf(t, apiGet(s, listPath, "Authorization", tok))
	assert.Equal(t, []string{"open", "platform-only", "vm"}, names(items))
	vm := items[2]
	assert.Equal(t, MatchAdmin, vm.Profile.Match)
	assert.True(t, *vm.MayOrder)
	assert.Equal(t, []string{"small", "medium", "large"}, paramOf(vm, "size").Enum)
	assert.False(t, paramOf(vm, "lab").Hidden)
	assert.Nil(t, vm.Spec.Profiles)
}

// A valid token without one of AUTH_ORDER_ROLES: an empty list, the detail
// readable with mayOrder false.
func TestViewWithoutOrderRole(t *testing.T) {
	s, iss := newViewServer(t, func(c *auth.Config) { c.OrderRoles = []string{"backstage-developer", "backstage-platform"} })
	tok := token(t, iss, "backstage-team-sre")
	assert.Empty(t, listOf(t, apiGet(s, listPath, "Authorization", tok)))
	v := detailOf(t, apiGet(s, vmPath, "Authorization", tok))
	assert.False(t, *v.MayOrder)
	assert.Equal(t, MatchProfile, v.Profile.Match)
}

// A reload replaces the templates: the next read sees the new profile.
func TestViewAfterReload(t *testing.T) {
	s, iss := newViewServer(t, nil)
	tok := token(t, iss, "backstage-developer")
	assert.Equal(t, []string{"small", "medium"}, paramOf(detailOf(t, apiGet(s, vmPath, "Authorization", tok)), "size").Enum)

	next := profiledTemplates()
	next[0].Spec.Profiles[0].Parameters["size"] = claimtemplate.ParameterLimit{Enum: []string{"small"}}
	s.UpdateTemplates(next)
	assert.Equal(t, []string{"small"}, paramOf(detailOf(t, apiGet(s, vmPath, "Authorization", tok)), "size").Enum)
}

// Without order auth nothing changes, whatever the switch would say.
func TestViewAuthOff(t *testing.T) {
	s, err := NewServerWithTemplates(profiledTemplates())
	require.NoError(t, err)
	items := listOf(t, apiGet(s, listPath, "Authorization", "Bearer anything"))
	assert.Len(t, items, 3)
	v := detailOf(t, apiGet(s, vmPath, "Authorization", "Bearer anything"))
	assert.Nil(t, v.Profile)
	assert.Len(t, v.Spec.Profiles, 2)
}

func TestWhoamiTemplates(t *testing.T) {
	s, iss := newViewServer(t, nil)
	get := func(roles ...string) WhoamiResponse {
		w := apiGet(s, "/api/v1/whoami", "Authorization", token(t, iss, roles...))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "Authorization", w.Header().Get("Vary"))
		var got WhoamiResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}
	dev := get("backstage-developer")
	require.Len(t, dev.Templates, 2)
	assert.Equal(t, WhoamiTemplate{Name: "open", Profile: ProfileView{Match: MatchNone}}, dev.Templates[0])
	assert.Equal(t, "vm", dev.Templates[1].Name)
	assert.Equal(t, "VM", dev.Templates[1].Title)
	assert.Equal(t, MatchProfile, dev.Templates[1].Profile.Match)
	assert.Equal(t, 0, *dev.Templates[1].Profile.Index)

	admin := get("backstage-platform")
	require.Len(t, admin.Templates, 3)
	for _, tm := range admin.Templates {
		assert.Equal(t, MatchAdmin, tm.Profile.Match, tm.Name)
	}

	// without an order role: no templates, an empty list (not null)
	s2, iss2 := newViewServer(t, func(c *auth.Config) { c.OrderRoles = []string{"backstage-developer"} })
	w := apiGet(s2, "/api/v1/whoami", "Authorization", token(t, iss2, "backstage-team-sre"))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"templates":[]`)
}

// A profile pattern reaches the caller as profilePattern next to the
// template's own pattern (#208): the LabUL catch-all profile narrows the
// namespace name to dev-<name>, and a client that shows only pattern tells
// the caller the name is free.
func TestViewProfilePattern(t *testing.T) {
	ns := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "ns"},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/ns", OrderRoles: []string{"backstage-developer"},
			Parameters: []claimtemplate.Parameter{
				{Name: "name", Type: "string", Pattern: "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"},
				{Name: "label", Type: "string"},
			},
			Profiles: []claimtemplate.RoleProfile{{Roles: []string{"*"}, Parameters: map[string]claimtemplate.ParameterLimit{
				"name":  {Pattern: "^dev-[a-z0-9-]{0,45}[a-z0-9]$"},
				"label": {Pattern: "^team-"},
			}}},
		},
	}
	require.Empty(t, ns.CheckProfiles())
	iss := authtest.NewIssuer(t)
	s, err := NewServerWithTemplates([]*claimtemplate.ClaimTemplate{ns})
	require.NoError(t, err)
	a, err := auth.New(auth.Config{Issuer: iss.URL(), Audiences: []string{orderAudience}, CAFile: iss.CAFile, AdminRoles: []string{"backstage-platform"}})
	require.NoError(t, err)
	s.SetAuth(a)

	w := apiGet(s, "/api/v1/claim-templates/ns", "Authorization", token(t, iss, "backstage-developer"))
	v := detailOf(t, w)
	name := paramOf(v, "name")
	assert.Equal(t, "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$", name.Pattern)
	assert.Equal(t, "^dev-[a-z0-9-]{0,45}[a-z0-9]$", name.ProfilePattern)
	assert.Contains(t, w.Body.String(), `"profilePattern":"^dev-[a-z0-9-]{0,45}[a-z0-9]$"`)
	// without a pattern of its own the profile's is the pattern
	label := paramOf(v, "label")
	assert.Equal(t, "^team-", label.Pattern)
	assert.Empty(t, label.ProfilePattern)

	// in the list too
	items := listOf(t, apiGet(s, listPath, "Authorization", token(t, iss, "backstage-developer")))
	require.Len(t, items, 1)
	assert.Equal(t, name, paramOf(items[0], "name"))

	// admins get the full template: no profile pattern
	admin := detailOf(t, apiGet(s, "/api/v1/claim-templates/ns", "Authorization", token(t, iss, "backstage-platform")))
	assert.Empty(t, paramOf(admin, "name").ProfilePattern)
}
