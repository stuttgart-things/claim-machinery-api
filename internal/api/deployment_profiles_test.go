package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/app"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/notify"
)

// The template "vm" as a shared module would ship it: developers get size
// small|medium (its own spec.profiles), the cluster is free.
const sharedVMYAML = `apiVersion: v1
kind: ClaimTemplate
metadata:
  name: vm
  title: VM
spec:
  type: test
  source: oci://example/vm
  orderRoles: [backstage-developer]
  parameters:
    - name: size
      type: string
      default: small
      enum: [small, medium, large]
    - name: cluster
      type: string
      default: cluster-a
      enum: [cluster-a, cluster-b]
    - name: path
      type: string
  profiles:
    - roles: [backstage-developer]
      parameters:
        size: {enum: [small, medium]}
`

// The deployment's profile file pins the cluster and the path for
// developers; it replaces the template's own profile, so size is free again
// for them (replace semantics, no merge).
const deploymentProfiles = `
    profiles:
      - roles: [backstage-developer]
        parameters:
          cluster: {fixed: cluster-b}
          path: {pattern: "^orders/dev-[a-z0-9-]+\\.yaml$"}
`

// newDeploymentProfileServer loads vm through a profile file in the object
// form, like the server does, and serves it with order auth on.
func newDeploymentProfileServer(t *testing.T) (*Server, string, *map[string]interface{}) {
	t.Helper()
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "vm.yaml")
	require.NoError(t, os.WriteFile(tmpl, []byte(sharedVMYAML), 0o600))
	profile := filepath.Join(dir, "profile.yaml")
	require.NoError(t, os.WriteFile(profile, []byte("templates:\n  - source: "+tmpl+deploymentProfiles), 0o600))
	res, err := app.LoadProfileWithFunctions(profile)
	require.NoError(t, err)
	require.Empty(t, res.Missing)
	require.Len(t, res.Templates, 1)

	s, iss := newViewServer(t, nil)
	s.UpdateTemplates(res.Templates)
	var got map[string]interface{}
	s.render = func(_ *claimtemplate.ClaimTemplate, params map[string]interface{}) (string, error) {
		got = params
		return "kind: X\n", nil
	}
	s.sendNotification = func(notify.HomerunMessage) {}
	return s, token(t, iss, "backstage-developer"), &got
}

// Deployment profiles apply in list, detail, order and whoami exactly like
// profiles in the template (#180), and replace the template's own.
func TestDeploymentProfilesApply(t *testing.T) {
	s, dev, got := newDeploymentProfileServer(t)

	// list and detail: the deployment's profile, not the template's
	items := listOf(t, apiGet(s, listPath, "Authorization", dev))
	require.Equal(t, []string{"vm"}, names(items))
	vm := items[0]
	require.NotNil(t, vm.Profile)
	assert.Equal(t, MatchProfile, vm.Profile.Match)
	assert.Equal(t, 0, *vm.Profile.Index)
	cluster := paramOf(vm, "cluster")
	assert.True(t, cluster.Fixed && !cluster.Hidden, "profile fixed: fixed, not hidden (#179)")
	assert.Equal(t, "cluster-b", cluster.Default)
	assert.Equal(t, `^orders/dev-[a-z0-9-]+\.yaml$`, paramOf(vm, "path").Pattern)
	assert.Equal(t, []string{"small", "medium", "large"}, paramOf(vm, "size").Enum, "the template's own profile is replaced")
	assert.Equal(t, vm, detailOf(t, apiGet(s, vmPath, "Authorization", dev)))

	// whoami
	w := apiGet(s, "/api/v1/whoami", "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var who WhoamiResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &who))
	require.Len(t, who.Templates, 1)
	assert.Equal(t, MatchProfile, who.Templates[0].Profile.Match)
	assert.Equal(t, []string{"backstage-developer"}, who.Templates[0].Profile.Roles)

	// order: the pins are enforced, the replaced limit is not
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"path": "orders/prod.yaml"}), "Authorization", dev)
	resp := paramErrorOf(t, w.Code, w.Body)
	assert.Contains(t, resp.Fields["path"], "not allowed for your role")
	assert.Nil(t, *got, "nothing rendered")

	// a fixed field's value is replaced by the pinned one; size large is
	// allowed since the template's own profile is replaced
	w = apiOrder(s, vmOrder, orderJSON(map[string]interface{}{"cluster": "cluster-a", "size": "large", "path": "orders/dev-x.yaml"}), "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "cluster-b", (*got)["cluster"])
	assert.Equal(t, "large", (*got)["size"])
}

// /health lists the templates whose profiles come from the profile file.
func TestHealthShowsTemplatesWithDeploymentProfiles(t *testing.T) {
	read := func(s *Server) map[string]json.RawMessage {
		w := apiGet(s, "/health")
		require.Equal(t, http.StatusOK, w.Code)
		var h map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &h))
		return h
	}

	s, _, _ := newDeploymentProfileServer(t)
	assert.JSONEq(t, `["vm"]`, string(read(s)["templatesWithDeploymentProfiles"]))
	assert.Equal(t, []string{"vm"}, s.TemplatesWithDeploymentProfiles())

	// templates with their own profiles only: no field
	s2, _ := newViewServer(t, nil)
	assert.NotContains(t, read(s2), "templatesWithDeploymentProfiles")
}

// /health lists withheld templates with their reason.
func TestHealthShowsWithheldTemplates(t *testing.T) {
	s, _ := newViewServer(t, nil)
	w := apiGet(s, "/health")
	assert.NotContains(t, w.Body.String(), "withheldTemplates")

	s.SetWithheldTemplates(map[string]app.WithheldTemplate{"bucket": {Reason: app.WithheldRefused, Detail: "x"}})
	w = apiGet(s, "/health")
	require.Equal(t, http.StatusOK, w.Code)
	var h map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &h))
	assert.JSONEq(t, `{"bucket":{"reason":"refused","detail":"x"}}`, string(h["withheldTemplates"]))
}
