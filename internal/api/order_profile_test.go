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

// A fixed field: another value is refused; omitted or sent empty, the fixed
// value is rendered.
func TestOrderProfileFixed(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")

	w := apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"name": "web", "lab": "b"}), "Authorization", dev)
	assert.Equal(t, "is fixed to a for your role", paramErrorOf(t, w.Code, w.Body).Fields["lab"])

	for _, params := range []map[string]interface{}{{"name": "web"}, {"name": "web", "lab": ""}} {
		*got = nil
		w = apiOrder(s, vmOrder, orderJSON(params), "Authorization", dev)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "a", (*got)["lab"], "params %v", params)
	}
}

// A hidden field keeps the template's default; narrowed lengths apply; a
// value the template's own pattern refuses keeps the template's message.
func TestOrderProfileHiddenAndLength(t *testing.T) {
	s, iss, got := newProfileOrderServer(t, nil)
	dev := token(t, iss, "backstage-developer")

	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "zone": "z2"}), "Authorization", dev)
	assert.Equal(t, "is fixed to z1 for your role", paramErrorOf(t, w.Code, w.Body).Fields["zone"])

	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web"}), "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "z1", (*got)["zone"])

	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "webserver"}), "Authorization", dev)
	assert.Equal(t, "not allowed for your role (at most 5 characters)", paramErrorOf(t, w.Code, w.Body).Fields["name"])

	// a value that is not a string cannot slip past the profile's length
	for _, v := range []interface{}{[]string{"webserver"}, 12345, true} {
		w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": v}), "Authorization", dev)
		assert.Equal(t, "must be a string", paramErrorOf(t, w.Code, w.Body).Fields["name"], "%#v", v)
	}
	// an admin is not type-checked (unchanged)
	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "web", "zone": "z1"}), "Authorization", token(t, iss, "backstage-platform"))
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w = apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "WEB"}), "Authorization", dev)
	assert.Equal(t, "does not match ^[a-z]+$", paramErrorOf(t, w.Code, w.Body).Fields["name"])
}

// Several bad fields come in one 400.
func TestOrderProfileAllFields(t *testing.T) {
	s, iss, _ := newProfileOrderServer(t, nil)
	w := apiOrder(s, vm2Order, orderJSON(map[string]interface{}{"name": "webserver", "size": "large", "zone": "z2", "cpu": "32"}),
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

	// what an order service sets itself is let through
	service := map[string]interface{}{"name": "web", "order_id": "o-1", "management_cluster": "mc", "source_path": "orders/web.yaml", "environment_config": "lab"}
	w = apiOrder(s, vmOrder, orderJSON(service), "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "lab", (*got)["environment_config"])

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

// The web UI through sthings-portal: the form is the effective one, and an
// order outside the profile is refused like the API's.
func TestOrderProfileUI(t *testing.T) {
	s, _, got := newProfileOrderServer(t, func(c *auth.Config) { c.TrustForwardedUser = true })
	fwd := []string{"X-Forwarded-User", "patrick@sthings.example", "X-Forwarded-Groups", "backstage-developer"}

	body := serve(s, http.MethodGet, "/ui/templates/vm", nil, fwd...).Body.String()
	assert.NotContains(t, body, `name="lab"`, "a fixed field is not in the form")
	assert.Contains(t, body, `<option value="medium"`)
	assert.NotContains(t, body, `<option value="large"`)

	form := url.Values{"_action": {"order"}, "name": {"web"}, "size": {"large"}}
	w := serve(s, http.MethodPost, "/ui/templates/vm/render", form, append(fwd, "HX-Request", "true")...)
	assert.Contains(t, w.Body.String(), "not allowed for your role")
	assert.Nil(t, *got)

	form.Set("size", "small")
	form.Set("lab", "b") // not in the form; never taken from it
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
