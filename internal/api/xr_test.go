package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
)

// spec.xr is served as it is: without a token, in the list and in the
// caller's effective view; a render that is not the declared XR is refused.
func TestTemplateXR(t *testing.T) {
	s, iss := newViewServer(t, nil)
	tmpls := profiledTemplates()
	tmpls[0].Spec.XR = &claimtemplate.XRType{APIVersion: "compute.example.com/v1alpha1", Kind: "VM"}
	s.UpdateTemplates(tmpls)
	want := `{"apiVersion":"compute.example.com/v1alpha1","kind":"VM"}`
	xrOf := func(body []byte) string {
		var v struct {
			Spec struct {
				XR json.RawMessage `json:"xr"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal(body, &v))
		return string(v.Spec.XR)
	}

	assert.JSONEq(t, want, xrOf(apiGet(s, vmPath).Body.Bytes()))
	dev := token(t, iss, "backstage-developer")
	w := apiGet(s, vmPath, "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, want, xrOf(w.Body.Bytes()), "effective view")
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	require.NoError(t, json.Unmarshal(apiGet(s, listPath, "Authorization", dev).Body.Bytes(), &list))
	found := false
	for _, it := range list.Items {
		var m struct {
			Metadata struct{ Name string } `json:"metadata"`
		}
		require.NoError(t, json.Unmarshal(it, &m))
		if m.Metadata.Name == "vm" {
			found = true
			assert.JSONEq(t, want, xrOf(it), "list")
		}
	}
	assert.True(t, found, "vm in the list")
	// a template without spec.xr has none in the answer
	assert.NotContains(t, apiGet(s, "/api/v1/claim-templates/open").Body.String(), `"xr"`)

	order := `{"parameters":{"name":"web"}}`
	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		return "apiVersion: compute.example.com/v1alpha1\nkind: VM\nmetadata:\n  name: web\n  annotations:\n    stuttgart-things.com/source-path: o/web.yaml\n", nil
	}
	w = apiOrder(s, vmOrder, order, "Authorization", dev)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())

	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		return "apiVersion: compute.example.com/v1alpha1\nkind: OtherVM\nmetadata:\n  name: web\n", nil
	}
	w = apiOrder(s, vmOrder, order, "Authorization", dev)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "declares spec.xr")
	assert.Contains(t, w.Body.String(), "OtherVM")
}

// A mismatch is refused before anything goes out: no notification, no
// dispatch, 500 on every path; the source-path document is the XR even
// after another object.
func TestTemplateXRMismatchSendsNothing(t *testing.T) {
	s, iss, gh, sent := newOrderPRServer(t, nil)
	tmpls := []*claimtemplate.ClaimTemplate{uiTestTemplate()}
	tmpls[0].Spec.XR = &claimtemplate.XRType{APIVersion: "compute.example.com/v1alpha1", Kind: "VM"}
	s.UpdateTemplates(tmpls)
	tok := bearer(t, iss)
	extra := "apiVersion: compute.example.com/v1alpha1\nkind: VM\nmetadata:\n  name: not-the-xr\n---\n"

	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		return extra + "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\n  annotations:\n    stuttgart-things.com/source-path: o/web.yaml\n", nil
	}
	w := apiOrder(s, "/api/v1/claim-templates/vm/order", orderBody, "Authorization", tok)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "Kind=ConfigMap")
	expectNoNotification(t, sent)

	w = apiOrder(s, prPath, orderBody, "Authorization", tok)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Empty(t, gh.Recorded())

	body := serve(s, http.MethodPost, "/ui/templates/vm/render", url.Values{"vmName": {"web1"}}, "Authorization", tok).Body.String()
	assert.Contains(t, body, "declares spec.xr")
	assert.NotContains(t, body, "name: web\n")
	expectNoNotification(t, sent)

	// the matching render goes out, with its notification
	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n---\napiVersion: compute.example.com/v1alpha1\nkind: VM\nmetadata:\n  name: web\n  annotations:\n    stuttgart-things.com/source-path: o/web.yaml\n", nil
	}
	w = apiOrder(s, "/api/v1/claim-templates/vm/order", orderBody, "Authorization", tok)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	expectNotification(t, sent)
}
