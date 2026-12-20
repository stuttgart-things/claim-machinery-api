package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth/authtest"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/dispatch/dispatchtest"
)

// Orders are checked against the caller's role profile (#154, step 3).

// conditionedTemplate: vm2 is open to every role; developers get a smaller
// size (intersected with enumWhen), a hidden zone and a shorter name, every
// other role (catch-all) only small.
func conditionedTemplate() *claimtemplate.ClaimTemplate {
	return &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "vm2"},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/vm2", Tag: "1.0.0",
			Parameters: []claimtemplate.Parameter{
				{Name: "name", Type: "string", Pattern: "^[a-z]+$"},
				{Name: "use_case", Type: "string", Default: "baseos", Enum: []string{"baseos", "dev"}},
				{Name: "size", Type: "string", Default: "medium", Enum: []string{"small", "medium", "large"},
					EnumWhen: map[string]map[string][]string{"use_case": {"dev": {"medium", "large"}}}},
				{Name: "zone", Type: "string", Default: "z1", Enum: []string{"z1", "z2"}},
			},
			Profiles: []claimtemplate.RoleProfile{
				{Roles: []string{"backstage-developer"}, Parameters: map[string]claimtemplate.ParameterLimit{
					"size": {Enum: []string{"small", "medium"}},
					"zone": {Hidden: true},
					"name": {MaxLength: ptrInt(5)},
				}},
				{Roles: []string{claimtemplate.AnyRole}, Parameters: map[string]claimtemplate.ParameterLimit{
					"size": {Enum: []string{"small"}, Default: "small"},
				}},
			},
		},
	}
}

// newProfileOrderServer is newViewServer with vm2 and a render that keeps
// the parameters it got.
func newProfileOrderServer(t *testing.T, mod func(*auth.Config)) (*Server, *authtest.Issuer, *map[string]interface{}) {
	t.Helper()
	s, iss := newViewServer(t, mod)
	extra := conditionedTemplate()
	require.Empty(t, extra.CheckProfiles())
	s.UpdateTemplates(append(profiledTemplates(), extra))
	var got map[string]interface{}
	s.render = func(_ *claimtemplate.ClaimTemplate, params map[string]interface{}) (string, error) {
		got = params
		return "kind: X\n", nil
	}
	return s, iss, &got
}

const (
	vmOrder  = "/api/v1/claim-templates/vm/order?notify=false"
	vm2Order = "/api/v1/claim-templates/vm2/order?notify=false"
)

func orderJSON(params map[string]interface{}) string {
	b, _ := json.Marshal(map[string]interface{}{"parameters": params})
	return string(b)
}

func paramErrorOf(t *testing.T, code int, w interface{ Bytes() []byte }) ParamErrorResponse {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, code, string(w.Bytes()))
	return decodeParamError(t, w.Bytes())
}

// A value the template allows but the profile does not: 400 per field,
// saying so, with the profile that applied.
func TestOrderProfileOutside(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")

	w := apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "large"}), "Authorization", dev)
	resp := paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, "invalid parameters", resp.Error)
	assert.Equal(t, "not allowed for your role (allowed: small, medium)", resp.Fields["size"])
	require.NotNil(t, resp.Profile)
	assert.Equal(t, MatchProfile, resp.Profile.Match)
	assert.Equal(t, 0, *resp.Profile.Index)
	assert.Nil(t, *got, "nothing rendered")

	// inside the profile: rendered
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "medium"}), "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "medium", (*got)["size"])

	// a team profile with its own enum
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "small"}), "Authorization", token(t, iss, "backstage-team-sre"))
	resp = paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, "not allowed for your role (allowed: medium, large)", resp.Fields["size"])
	assert.Equal(t, 1, *resp.Profile.Index)

	// a value the template itself refuses keeps the template's message
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "huge"}), "Authorization", dev)
	resp = paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, "must be one of small, medium, large, got huge", resp.Fields["size"])
}

// A field the profile fixes: whatever the caller sends -- another value,
// nothing, empty -- is ignored, the fixed value is rendered.
func TestOrderProfileFixed(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")

	for _, params := range []map[string]interface{}{{"name": "web"}, {"name": "web", "lab": ""}, {"name": "web", "lab": "b"}, {"name": "web", "lab": 7}} {
		*got = nil
		w := apiOrder(s, vmOrder, orderJSON(params), "Authorization", dev)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "a", (*got)["lab"], "params %v", params)
	}
}

// A hidden field keeps the template's default; narrowed lengths apply; a
// value the template's own pattern refuses keeps the template's message.
func TestOrderProfileHiddenAndLength(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")

	// a hidden field: the value sent is ignored, the default rendered
	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "zone": "z2"}), "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "z1", (*got)["zone"])

	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "webserver"}), "Authorization", dev)
	assert.Equal(t, "not allowed for your role (at most 5 characters)", paramErrorOf(t, w.Code, w.Body).Fields["name"])

	// a value that is not a string cannot slip past the profile's length
	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": []string{"webserver"}}), "Authorization", dev)
	assert.Equal(t, "must be a string", paramErrorOf(t, w.Code, w.Body).Fields["name"])
	// a number is checked as the text the module gets: "123456" breaks the
	// template's pattern like the string would
	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": 123456}), "Authorization", dev)
	assert.Equal(t, "does not match ^[a-z]+$", paramErrorOf(t, w.Code, w.Body).Fields["name"])
	// an admin is not type-checked (unchanged)
	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "zone": "z1"}), "Authorization", token(t, iss, "backstage-platform"))
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "WEB"}), "Authorization", dev)
	assert.Equal(t, "does not match ^[a-z]+$", paramErrorOf(t, w.Code, w.Body).Fields["name"])
}

// Several bad fields come in one 400.
func TestOrderProfileAllFields(t *testing.T) {
	s, iss, _ := newProfileOrderServer(t, nil)
	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "webserver", "size": "large", "use_case": 3, "cpu": "32"}),
		"Authorization", token(t, iss, "backstage-developer"))
	resp := paramErrorOf(t, w.Code, w.Body)
	assert.Len(t, resp.Fields, 4, resp.Fields)
}

// The profile enum intersects enumWhen: the template's rule keeps its own
// message, the profile's limit says so.
func TestOrderProfileEnumWhen(t *testing.T) {
	s, iss, _ := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")
	order := func(size string) *ParamErrorResponse {
		w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "use_case": "dev", "size": size}), "Authorization", dev)
		if w.Code == http.StatusOK {
			return nil
		}
		resp := paramErrorOf(t, w.Code, w.Body)
		return &resp
	}
	assert.Equal(t, "not allowed for your role (allowed: medium)", order("large").Fields["size"])
	assert.Equal(t, "use_case dev allows medium or large, got small", order("small").Fields["size"], "the template's own rule")
	assert.Nil(t, order("medium"))
}

// The catch-all profile applies to a role no other profile names; an admin
// gets the full template.
func TestOrderProfileCatchAllAndAdmin(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)

	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "size": "medium"}), "Authorization", token(t, iss, "backstage-team-sre"))
	resp := paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, "not allowed for your role (allowed: small)", resp.Fields["size"])
	assert.Equal(t, []string{claimtemplate.AnyRole}, resp.Profile.Roles)

	// the catch-all's default fills a missing size
	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web"}), "Authorization", token(t, iss, "backstage-team-sre"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "small", (*got)["size"])

	admin := token(t, iss, "backstage-platform")
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "large", "lab": "b"}), "Authorization", admin)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "large", (*got)["size"])
	assert.Equal(t, "b", (*got)["lab"])
}

// No permission for the template stays 403, before any field check.
func TestOrderProfileForbiddenFirst(t *testing.T) {
	s, iss, _ := newProfileOrderServer(t, nil)
	w := apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "huge"}), "Authorization", token(t, iss, "backstage-team-other"))
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
}

// A parameter the template does not declare reaches the KCL module as a -D
// option: refused for a non-admin, except the ones an order service sets.
// An admin and an API without order auth pass it on as before.
func TestOrderProfileUnknownParameter(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")

	w := apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "small", "cpu": "32"}), "Authorization", dev)
	resp := paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, map[string]string{"cpu": "not a parameter of this template"}, map[string]string(resp.Fields))
	assert.Nil(t, *got)

	// a template without profiles: the same rule
	w = apiOrder(s, "/api/v1/claim-templates/open/order?notify=false", orderJSON(map[string]interface{}{"y": "1", "cpu": "32"}), "Authorization", dev)
	assert.Equal(t, "not a parameter of this template", paramErrorOf(t, w.Code, w.Body).Fields["cpu"])

	// what an order service sets itself: refused for anyone else ...
	service := map[string]interface{}{"name": "web", "order_id": "o-1", "management_cluster": "mc", "source_path": "orders/web.yaml", "environment_config": "lab"}
	w = apiOrder(s, vmOrder, orderJSON(service), "Authorization", dev)
	resp = paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, "not a parameter of this template", resp.Fields["management_cluster"])
	assert.Len(t, resp.Fields, 4)

	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "cpu": "32"}), "Authorization", token(t, iss, "backstage-platform"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "32", (*got)["cpu"])
}

// Without order auth profiles do not apply (as in step 2).
func TestOrderProfileAuthOff(t *testing.T) {
	s, err := NewServerWithTemplates(profiledTemplates())
	require.NoError(t, err)
	var got map[string]interface{}
	s.render = func(_ *claimtemplate.ClaimTemplate, params map[string]interface{}) (string, error) {
		got = params
		return "kind: X\n", nil
	}
	w := apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "size": "large", "lab": "b", "cpu": "32"}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "large", got["size"])
	assert.Equal(t, "b", got["lab"])
	assert.Equal(t, "32", got["cpu"])
}

// order-pr checks the same and hands the workflow the checked parameters,
// with the fixed value.
func TestOrderProfileOrderPR(t *testing.T) {
	s, iss, _ := newProfileOrderServer(t, nil)
	gh := dispatchtest.New(t)
	s.SetDispatch(gh.Client(t))
	dev := token(t, iss, "backstage-developer")
	const path = "/api/v1/claim-templates/vm/order-pr"

	w := apiOrder(s, path, orderJSON(map[string]interface{}{"name": "web", "size": "large", "cpu": "32"}), "Authorization", dev)
	resp := paramErrorOf(t, w.Code, w.Body)
	assert.Equal(t, "not allowed for your role (allowed: small, medium)", resp.Fields["size"])
	assert.Equal(t, "not a parameter of this template", resp.Fields["cpu"])
	require.NotNil(t, resp.Profile)
	assert.Empty(t, gh.Recorded())

	w = apiOrder(s, path, orderJSON(map[string]interface{}{"name": "web", "size": "small", "lab": ""}), "Authorization", dev)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	rec := gh.Recorded()
	require.Len(t, rec, 1)
	var params map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(rec[0].Inputs["params"]), &params))
	assert.Equal(t, "a", params["lab"])

	// a profile default reaches the workflow, which renders with another
	// login: the team profile's medium, not the template's small
	w = apiOrder(s, path, orderJSON(map[string]interface{}{"name": "web"}), "Authorization", token(t, iss, "backstage-team-sre"))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	rec = gh.Recorded()
	require.Len(t, rec, 2)
	params = nil
	require.NoError(t, json.Unmarshal([]byte(rec[1].Inputs["params"]), &params))
	assert.Equal(t, "medium", params["size"])
}

// A profile pattern applies in addition to the template's, with its own
// message.
func TestOrderProfilePattern(t *testing.T) {
	s, iss, _ := newProfileOrderServer(t, nil)
	next := append(profiledTemplates(), conditionedTemplate())
	next[3].Spec.Profiles[0].Parameters["name"] = claimtemplate.ParameterLimit{Pattern: "^dev"}
	require.Empty(t, next[3].CheckProfiles())
	s.UpdateTemplates(next)
	dev := token(t, iss, "backstage-developer")
	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web"}), "Authorization", dev)
	assert.Equal(t, "not allowed for your role (matching ^dev)", paramErrorOf(t, w.Code, w.Body).Fields["name"])
	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "devweb"}), "Authorization", dev)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// The web UI form names a profile pattern next to the field (#208): the
// input's pattern attribute holds only the template's.
func TestOrderProfilePatternUI(t *testing.T) {
	s, _, _ := newProfileOrderServer(t, func(c *auth.Config) { c.TrustForwardedUser = true })
	next := append(profiledTemplates(), conditionedTemplate())
	next[3].Spec.Profiles[0].Parameters["name"] = claimtemplate.ParameterLimit{Pattern: "^dev"}
	require.Empty(t, next[3].CheckProfiles())
	s.UpdateTemplates(next)
	fwd := []string{"X-Forwarded-User", "patrick@sthings.example", "X-Forwarded-Groups", "backstage-developer"}
	body := serve(s, http.MethodGet, "/ui/templates/vm2", nil, fwd...).Body.String()
	assert.Contains(t, body, `pattern="^[a-z]&#43;$"`)
	assert.Contains(t, body, `For your role: must also match <code>^dev</code>.`)

	admin := []string{"X-Forwarded-User", "patrick@sthings.example", "X-Forwarded-Groups", "backstage-platform"}
	assert.NotContains(t, serve(s, http.MethodGet, "/ui/templates/vm2", nil, admin...).Body.String(), "For your role")
}

// The web UI through sthings-portal: the form is the effective one, and an
// order outside the profile is refused like the API's.
func TestOrderProfileUI(t *testing.T) {
	s, _, got := newProfileOrderServer(t, func(c *auth.Config) { c.TrustForwardedUser = true })
	fwd := []string{"X-Forwarded-User", "patrick@sthings.example", "X-Forwarded-Groups", "backstage-developer"}

	body := serve(s, http.MethodGet, "/ui/templates/vm", nil, fwd...).Body.String()
	// a fixed field is shown read-only, a hidden one not at all (#179)
	assert.Contains(t, body, `<input id="p-lab" name="lab" type="text" value="a" readonly`)
	assert.Contains(t, body, `<option value="medium"`)
	assert.NotContains(t, body, `<option value="large"`)

	form := url.Values{"_action": {"order"}, "name": {"web"}, "size": {"large"}}
	w := serve(s, http.MethodPost, "/ui/templates/vm/render", form, append(fwd, "HX-Request", "true")...)
	assert.Contains(t, w.Body.String(), "not allowed for your role")
	assert.Nil(t, *got)

	form.Set("size", "small")
	form.Set("lab", "b") // read-only in the form; never taken from it
	w = serve(s, http.MethodPost, "/ui/templates/vm/render", form, append(fwd, "HX-Request", "true")...)
	require.False(t, strings.Contains(w.Body.String(), "not allowed"), w.Body.String())
	assert.Equal(t, "a", (*got)["lab"])

	// a preview with the login is checked the same way
	preview := url.Values{"_action": {"preview"}, "name": {"web"}, "size": {"large"}}
	w = serve(s, http.MethodPost, "/ui/templates/vm/render", preview, append(fwd, "HX-Request", "true")...)
	assert.Contains(t, w.Body.String(), "not allowed for your role")

	// an admin sees the full form
	admin := []string{"X-Forwarded-User", "patrick@sthings.example", "X-Forwarded-Groups", "backstage-platform"}
	assert.Contains(t, serve(s, http.MethodGet, "/ui/templates/vm", nil, admin...).Body.String(), `<option value="large"`)
}

// tokenSub is a token for subject sub with roles.
func tokenSub(t *testing.T, iss *authtest.Issuer, sub string, roles ...string) string {
	c := iss.Claims(orderAudience)
	c["sub"] = sub
	r := map[string]any{}
	for _, role := range roles {
		r[role] = map[string]any{"1": "org"}
	}
	c[auth.ZitadelRolesClaim] = r
	return "Bearer " + iss.Sign(t, c)
}

// Only a configured order service (AUTH_SERVICE_CALLERS, by token subject)
// may set the service parameters on a template that does not declare them;
// a developer setting management_cluster gets a 400.
func TestOrderProfileServiceCallers(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, func(c *auth.Config) { c.ServiceCallers = []string{"mos-machine-user"} })
	params := map[string]interface{}{"name": "web", "management_cluster": "machinery-x", "order_id": "o-1"}

	w := apiOrder(s, vmOrder, orderJSON(params), "Authorization", tokenSub(t, iss, "developer-1", "backstage-developer"))
	assert.Equal(t, "not a parameter of this template", paramErrorOf(t, w.Code, w.Body).Fields["management_cluster"])

	w = apiOrder(s, vmOrder, orderJSON(params), "Authorization", tokenSub(t, iss, "mos-machine-user", "backstage-developer"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "machinery-x", (*got)["management_cluster"])

	// a declared one: the profile decides, for everybody
	next := append(profiledTemplates(), conditionedTemplate())
	next[0].Spec.Parameters = append(next[0].Spec.Parameters, claimtemplate.Parameter{Name: "management_cluster", Type: "string"})
	s.UpdateTemplates(next)
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "management_cluster": "machinery-y"}), "Authorization", tokenSub(t, iss, "developer-1", "backstage-developer"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "machinery-y", (*got)["management_cluster"])
	next[0].Spec.Profiles[0].Parameters["management_cluster"] = claimtemplate.ParameterLimit{Enum: []string{"machinery-z"}}
	require.Empty(t, next[0].CheckProfiles())
	s.UpdateTemplates(next)
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "management_cluster": "machinery-y"}), "Authorization", tokenSub(t, iss, "developer-1", "backstage-developer"))
	assert.Equal(t, "not allowed for your role (allowed: machinery-z)", paramErrorOf(t, w.Code, w.Body).Fields["management_cluster"])
}

// A value is converted to its declared type and checked as converted; the
// converted value is what the render gets.
func TestOrderProfileCoerce(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	next := append(profiledTemplates(), conditionedTemplate())
	next[3].Spec.Parameters = append(next[3].Spec.Parameters,
		claimtemplate.Parameter{Name: "runner_count", Type: "string", Default: "1"},
		claimtemplate.Parameter{Name: "access_modes", Type: "array"},
		claimtemplate.Parameter{Name: "toolchain", Type: "boolean"},
	)
	s.UpdateTemplates(next)
	dev := token(t, iss, "backstage-developer")

	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "runner_count": 2, "access_modes": "[ReadWriteOnce]", "toolchain": true}), "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "2", (*got)["runner_count"])
	assert.Equal(t, []string{"ReadWriteOnce"}, (*got)["access_modes"])
	assert.Equal(t, "true", (*got)["toolchain"])

	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "access_modes": "[a,"}), "Authorization", dev)
	assert.Equal(t, "must be a list of strings", paramErrorOf(t, w.Code, w.Body).Fields["access_modes"])
}

// A profile hidden field stays out of the UI form and keeps the template's
// default; a profile fixed one is shown read-only (#179).
func TestOrderProfileUIHidden(t *testing.T) {
	s, _, got := newProfileOrderServer(t, func(c *auth.Config) { c.TrustForwardedUser = true })
	fwd := []string{"X-Forwarded-User", "patrick@sthings.example", "X-Forwarded-Groups", "backstage-developer"}

	body := serve(s, http.MethodGet, "/ui/templates/vm2", nil, fwd...).Body.String()
	assert.NotContains(t, body, `name="zone"`, "a hidden field is not in the form")
	assert.NotContains(t, body, "readonly", "no field of vm2 is fixed for the developer")

	form := url.Values{"_action": {"order"}, "name": {"web"}, "zone": {"z2"}}
	w := serve(s, http.MethodPost, "/ui/templates/vm2/render", form, append(fwd, "HX-Request", "true")...)
	require.NotNil(t, *got, w.Body.String())
	assert.Equal(t, "z1", (*got)["zone"])
}

// The answer carries the parameters the template was rendered with: what
// the caller sent plus the profile's and the template's defaults, so a
// client can describe the order without guessing them.
func TestOrderResponseEffectiveParameters(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)

	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web"}), "Authorization", token(t, iss, "backstage-team-sre"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp OrderResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "web", resp.Parameters["name"])
	assert.Equal(t, "small", resp.Parameters["size"], "the catch-all profile's default")
	assert.Equal(t, "baseos", resp.Parameters["use_case"], "the template's default")
	assert.Equal(t, "z1", resp.Parameters["zone"], "the template's default")
	assert.Equal(t, *got, resp.Parameters, "exactly what was rendered")
}
