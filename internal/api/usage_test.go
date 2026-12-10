package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// spec.usage is served unchanged (#198), also in a caller's effective view.
func TestTemplateUsage(t *testing.T) {
	s, iss := newViewServer(t, nil)
	tmpls := profiledTemplates()
	const usage = "Connect: `ssh {{ .live.IP }}` ({{ .params.name }} on {{ .cluster.name }})"
	tmpls[0].Spec.Usage = usage
	s.UpdateTemplates(tmpls)
	usageOf := func(body []byte) string {
		var v struct {
			Spec struct {
				Usage string `json:"usage"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal(body, &v))
		return v.Spec.Usage
	}

	assert.Equal(t, usage, usageOf(apiGet(s, vmPath).Body.Bytes()))
	w := apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-developer"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, usage, usageOf(w.Body.Bytes()), "effective view")
	// a template without spec.usage has none in the answer
	assert.NotContains(t, apiGet(s, "/api/v1/claim-templates/open").Body.String(), `"usage"`)
}

// spec.platformUsage is served unchanged next to spec.usage (#200), also in
// a caller's effective view; no role filtering here.
func TestTemplatePlatformUsage(t *testing.T) {
	s, iss := newViewServer(t, nil)
	tmpls := profiledTemplates()
	const usage = "Connect: `ssh {{ .live.IP }}`"
	const platform = "`kubectl get {{ .xr.kind }} {{ .xr.name }}` on {{ .cluster.name }}"
	tmpls[0].Spec.Usage = usage
	tmpls[0].Spec.PlatformUsage = platform
	s.UpdateTemplates(tmpls)
	of := func(body []byte) (string, string) {
		var v struct {
			Spec struct {
				Usage         string `json:"usage"`
				PlatformUsage string `json:"platformUsage"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal(body, &v))
		return v.Spec.Usage, v.Spec.PlatformUsage
	}

	u, p := of(apiGet(s, vmPath).Body.Bytes())
	assert.Equal(t, usage, u)
	assert.Equal(t, platform, p)
	w := apiGet(s, vmPath, "Authorization", token(t, iss, "backstage-developer"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	u, p = of(w.Body.Bytes())
	assert.Equal(t, usage, u, "effective view")
	assert.Equal(t, platform, p, "effective view")
	// a template without spec.platformUsage has none in the answer
	assert.NotContains(t, apiGet(s, "/api/v1/claim-templates/open").Body.String(), `"platformUsage"`)
}
