package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth/authtest"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/notify"
)

// coverageTemplates (AUTH_REQUIRE_ROLE_COVERAGE):
//   - app: orderRoles developer, team-a, team-b, platform-admin; profiles
//     name developer and team-a: team-b is uncovered, platform-admin is an
//     admin role;
//   - wild: orderRoles developer, team-b; a "*" profile covers every role;
//   - deployed: orderRoles team-b; its profile comes from the profile file
//     (DeploymentProfiles) and names team-b;
//   - open: no orderRoles, no profiles: any caller is uncovered ("*").
func coverageTemplates() []*claimtemplate.ClaimTemplate {
	params := func() []claimtemplate.Parameter {
		return []claimtemplate.Parameter{{Name: "size", Type: "string", Default: "small", Enum: []string{"small", "medium", "large"}}}
	}
	small := map[string]claimtemplate.ParameterLimit{"size": {Enum: []string{"small"}}}
	app := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "app"},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/app", OrderRoles: []string{"developer", "team-a", "team-b", "platform-admin"},
			Parameters: params(),
			Profiles: []claimtemplate.RoleProfile{
				{Roles: []string{"developer"}, Parameters: small},
				{Roles: []string{"team-a"}, Parameters: map[string]claimtemplate.ParameterLimit{"size": {Enum: []string{"small", "medium"}}}},
			},
		},
	}
	wild := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "wild"},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/wild", OrderRoles: []string{"developer", "team-b"},
			Parameters: params(),
			Profiles:   []claimtemplate.RoleProfile{{Roles: []string{claimtemplate.AnyRole}, Parameters: small}},
		},
	}
	deployed := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "deployed"},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/deployed", OrderRoles: []string{"team-b"},
			Parameters: params(),
			Profiles:   []claimtemplate.RoleProfile{{Roles: []string{"team-b"}, Parameters: small}},
		},
		DeploymentProfiles: true,
	}
	open := &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "open"},
		Spec:     claimtemplate.ClaimTemplateSpec{Source: "oci://example/open", Parameters: params()},
	}
	return []*claimtemplate.ClaimTemplate{app, wild, deployed, open}
}

func newCoverageServer(t *testing.T, mod func(*auth.Config)) (*Server, *authtest.Issuer, *bool) {
	t.Helper()
	for _, tmpl := range coverageTemplates() {
		require.Empty(t, tmpl.CheckProfiles(), tmpl.Metadata.Name)
	}
	iss := authtest.NewIssuer(t)
	s, err := NewServerWithTemplates(coverageTemplates())
	require.NoError(t, err)
	cfg := auth.Config{Issuer: iss.URL(), Audiences: []string{orderAudience}, CAFile: iss.CAFile, AdminRoles: []string{"platform-admin"}}
	if mod != nil {
		mod(&cfg)
	}
	a, err := auth.New(cfg)
	require.NoError(t, err)
	s.SetAuth(a)
	rendered := false
	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		rendered = true
		return "kind: X\n", nil
	}
	s.sendNotification = func(notify.HomerunMessage) {}
	return s, iss, &rendered
}

func whoamiNames(t *testing.T, s *Server, tok string) []string {
	t.Helper()
	w := apiGet(s, "/api/v1/whoami", "Authorization", tok)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got WhoamiResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	out := []string{}
	for _, tm := range got.Templates {
		out = append(out, tm.Name)
	}
	return out
}

// Per caller: list, detail, order and whoami give the same answer. Switch
// off, an uncovered role gets the full template as before; switch on, it may
// not order. Covered roles, admins and "*" profiles are not affected.
func TestRoleCoverage(t *testing.T) {
	const appOrder = "/api/v1/claim-templates/app/order?notify=false"
	body := `{"parameters":{"size":"large"}}`
	for _, tc := range []struct {
		name    string
		require bool
		// roles of the caller
		roles []string
		// templates the caller lists / whoami shows
		listed []string
		// app: mayOrder and the order's status for size=large
		appMay   bool
		appOrder int
		appMatch string
	}{
		{name: "uncovered/off", roles: []string{"team-b"}, listed: []string{"app", "deployed", "open", "wild"}, appMay: true, appOrder: http.StatusOK, appMatch: MatchNone},
		{name: "uncovered/on", require: true, roles: []string{"team-b"}, listed: []string{"deployed", "wild"}, appMay: false, appOrder: http.StatusForbidden, appMatch: MatchNone},
		{name: "covered/off", roles: []string{"developer"}, listed: []string{"app", "open", "wild"}, appMay: true, appOrder: http.StatusBadRequest, appMatch: MatchProfile},
		{name: "covered/on", require: true, roles: []string{"developer"}, listed: []string{"app", "wild"}, appMay: true, appOrder: http.StatusBadRequest, appMatch: MatchProfile},
		// an uncovered orderRole next to a role a profile names: that
		// profile applies, the caller never gets the full template
		{name: "mixed/on", require: true, roles: []string{"team-b", "team-a"}, listed: []string{"app", "deployed", "wild"}, appMay: true, appOrder: http.StatusBadRequest, appMatch: MatchProfile},
		{name: "admin/on", require: true, roles: []string{"platform-admin"}, listed: []string{"app", "deployed", "open", "wild"}, appMay: true, appOrder: http.StatusOK, appMatch: MatchAdmin},
		{name: "admin/off", roles: []string{"platform-admin"}, listed: []string{"app", "deployed", "open", "wild"}, appMay: true, appOrder: http.StatusOK, appMatch: MatchAdmin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, iss, rendered := newCoverageServer(t, func(c *auth.Config) { c.RequireRoleCoverage = tc.require })
			tok := token(t, iss, tc.roles...)

			assert.Equal(t, tc.listed, names(listOf(t, apiGet(s, listPath, "Authorization", tok))))
			assert.Equal(t, tc.listed, whoamiNames(t, s, tok))

			v := detailOf(t, apiGet(s, "/api/v1/claim-templates/app", "Authorization", tok))
			require.NotNil(t, v.MayOrder)
			assert.Equal(t, tc.appMay, *v.MayOrder)
			require.NotNil(t, v.Profile)
			assert.Equal(t, tc.appMatch, v.Profile.Match)

			w := apiOrder(s, appOrder, body, "Authorization", tok)
			assert.Equal(t, tc.appOrder, w.Code, w.Body.String())
			assert.Equal(t, tc.appOrder == http.StatusOK, *rendered)
			if tc.appOrder == http.StatusForbidden {
				assert.Contains(t, w.Body.String(), "forbidden: no role profile for this template")
			}

			// a "*" profile covers every role: narrowed, never refused
			w = apiOrder(s, "/api/v1/claim-templates/wild/order?notify=false", `{"parameters":{"size":"small"}}`, "Authorization", tok)
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
	}
}

// A role the template's own orderRoles does not list stays refused for
// the missing role, whatever the switch.
func TestRoleCoverageMissingRoleUnchanged(t *testing.T) {
	s, iss, _ := newCoverageServer(t, func(c *auth.Config) { c.RequireRoleCoverage = true })
	w := apiOrder(s, "/api/v1/claim-templates/deployed/order?notify=false", `{"parameters":{"size":"small"}}`, "Authorization", token(t, iss, "developer"))
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "forbidden: missing role for this template")
}

// An order service (AUTH_SERVICE_CALLERS) is covered by the roles of its own
// token, like any caller; ordering for an owner does not change them.
func TestRoleCoverageServiceCaller(t *testing.T) {
	s, iss, rendered := newCoverageServer(t, func(c *auth.Config) {
		c.RequireRoleCoverage = true
		c.ServiceCallers = []string{"order-service"}
	})
	const appOrder = "/api/v1/claim-templates/app/order?notify=false"
	body := `{"parameters":{"size":"small","order_id":"o-1"}}`

	w := apiOrder(s, appOrder, body, "Authorization", tokenSub(t, iss, "order-service", "team-b"))
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.False(t, *rendered)

	w = apiOrder(s, appOrder, body, "Authorization", tokenSub(t, iss, "order-service", "developer"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, *rendered)
}

// The UI order with a forwarded identity follows the same rule.
func TestRoleCoverageUIForwarded(t *testing.T) {
	form := url.Values{"size": {"small"}, "_action": {"order"}}
	for _, on := range []bool{false, true} {
		s, _, rendered := newCoverageServer(t, func(c *auth.Config) {
			c.TrustForwardedUser = true
			c.RequireRoleCoverage = on
		})
		// the preview (no identity parameters) tells an uncovered caller
		preview := url.Values{"size": {"small"}, "_action": {"preview"}}
		body := serve(s, http.MethodPost, "/ui/templates/app/render", preview, auth.HeaderForwardedUser, "some-user", auth.HeaderForwardedGroups, "team-b").Body.String()
		if on {
			assert.Contains(t, body, "An order would be refused: "+msgNoRoleProfile)
		} else {
			assert.NotContains(t, body, "An order would be refused")
		}
		*rendered = false

		w := serve(s, http.MethodPost, "/ui/templates/app/render", form, auth.HeaderForwardedUser, "some-user", auth.HeaderForwardedGroups, "team-b")
		if on {
			assert.Equal(t, http.StatusForbidden, w.Code)
			assert.False(t, *rendered)
		} else {
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.True(t, *rendered)
		}
	}
}

// Without order auth the switch has nothing to decide on: every order goes
// through as before, and /health does not show the coverage.
func TestRoleCoverageNoAuth(t *testing.T) {
	s, err := NewServerWithTemplates(coverageTemplates())
	require.NoError(t, err)
	rendered := false
	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		rendered = true
		return "kind: X\n", nil
	}
	s.sendNotification = func(notify.HomerunMessage) {}
	w := apiOrder(s, "/api/v1/claim-templates/app/order?notify=false", `{"parameters":{"size":"large"}}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, rendered)

	assert.Nil(t, s.UncoveredOrderRoles())
	var h map[string]interface{}
	require.NoError(t, json.Unmarshal(apiGet(s, "/health").Body.Bytes(), &h))
	assert.NotContains(t, h, "uncoveredOrderRoles")
}

// /health lists the uncovered orderRoles per template and the mode while
// order auth is on; the service stays healthy either way.
func TestHealthShowsUncoveredOrderRoles(t *testing.T) {
	type health struct {
		Status              string `json:"status"`
		UncoveredOrderRoles *struct {
			Mode      string              `json:"mode"`
			Templates map[string][]string `json:"templates"`
		} `json:"uncoveredOrderRoles"`
	}
	read := func(s *Server) health {
		w := apiGet(s, "/health")
		require.Equal(t, http.StatusOK, w.Code)
		var h health
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &h))
		return h
	}
	want := map[string][]string{"app": {"team-b"}, "open": {claimtemplate.AnyRole}}

	for on, mode := range map[bool]string{false: CoverageFailOpen, true: CoverageFailClosed} {
		s, _, _ := newCoverageServer(t, func(c *auth.Config) { c.RequireRoleCoverage = on })
		h := read(s)
		assert.Equal(t, "healthy", h.Status)
		require.NotNil(t, h.UncoveredOrderRoles, mode)
		assert.Equal(t, mode, h.UncoveredOrderRoles.Mode)
		assert.Equal(t, want, h.UncoveredOrderRoles.Templates)
		assert.Equal(t, http.StatusOK, apiGet(s, "/ready").Code)
	}

	// templates without orderRoles for admins only: no "*" to cover
	s, _, _ := newCoverageServer(t, func(c *auth.Config) {
		c.RequireRoleCoverage = true
		c.TemplatesWithoutOrderRoles = auth.WithoutOrderRolesAdmin
	})
	assert.Equal(t, map[string][]string{"app": {"team-b"}}, read(s).UncoveredOrderRoles.Templates)

	// every role covered: shown with an empty map
	s.UpdateTemplates(coverageTemplates()[1:3])
	h := read(s)
	require.NotNil(t, h.UncoveredOrderRoles)
	require.NotNil(t, h.UncoveredOrderRoles.Templates)
	assert.Empty(t, h.UncoveredOrderRoles.Templates)
}

func TestUncoveredRoles(t *testing.T) {
	tm := coverageTemplates()
	cfg := auth.Config{AdminRoles: []string{"platform-admin"}}
	assert.Equal(t, []string{"team-b"}, uncoveredRoles(tm[0], cfg))
	assert.Empty(t, uncoveredRoles(tm[1], cfg))
	assert.Empty(t, uncoveredRoles(tm[2], cfg))
	assert.Equal(t, []string{claimtemplate.AnyRole}, uncoveredRoles(tm[3], cfg))
	cfg.TemplatesWithoutOrderRoles = auth.WithoutOrderRolesAdmin
	assert.Empty(t, uncoveredRoles(tm[3], cfg))
}
