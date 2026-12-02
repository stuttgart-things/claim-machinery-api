package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/notify"
)

// AUTH_TEMPLATES_WITHOUT_ORDER_ROLES (#170): the template "open" of
// profiledTemplates has no orderRoles. With "any" every caller may order it,
// with "admin" only admins (backstage-platform); list, detail, order and
// whoami give the same answer.
func TestTemplatesWithoutOrderRoles(t *testing.T) {
	const openOrder = "/api/v1/claim-templates/open/order"
	for _, tc := range []struct {
		mode       string
		devMay     bool
		devListed  []string
		devWhoami  []string
		devOrderOK int
	}{
		{mode: "", devMay: true, devListed: []string{"open", "vm"}, devWhoami: []string{"open", "vm"}, devOrderOK: http.StatusOK},
		{mode: auth.WithoutOrderRolesAny, devMay: true, devListed: []string{"open", "vm"}, devWhoami: []string{"open", "vm"}, devOrderOK: http.StatusOK},
		{mode: auth.WithoutOrderRolesAdmin, devMay: false, devListed: []string{"vm"}, devWhoami: []string{"vm"}, devOrderOK: http.StatusForbidden},
	} {
		t.Run("mode="+tc.mode, func(t *testing.T) {
			s, iss := newViewServer(t, func(c *auth.Config) { c.TemplatesWithoutOrderRoles = tc.mode })
			var rendered map[string]interface{}
			s.render = func(_ *claimtemplate.ClaimTemplate, p map[string]interface{}) (string, error) {
				rendered = p
				return "kind: X\n", nil
			}
			s.sendNotification = func(notify.HomerunMessage) {}
			dev := token(t, iss, "backstage-developer")
			admin := token(t, iss, "backstage-platform")

			// list
			assert.Equal(t, tc.devListed, names(listOf(t, apiGet(s, listPath, "Authorization", dev))))
			assert.Equal(t, []string{"open", "platform-only", "vm"}, names(listOf(t, apiGet(s, listPath, "Authorization", admin))))

			// detail: served, with mayOrder
			v := detailOf(t, apiGet(s, "/api/v1/claim-templates/open", "Authorization", dev))
			require.NotNil(t, v.MayOrder)
			assert.Equal(t, tc.devMay, *v.MayOrder)
			v = detailOf(t, apiGet(s, "/api/v1/claim-templates/open", "Authorization", admin))
			assert.True(t, *v.MayOrder)

			// order
			w := apiOrder(s, openOrder, `{"parameters":{"y":"1"}}`, "Authorization", dev)
			assert.Equal(t, tc.devOrderOK, w.Code, w.Body.String())
			if tc.devOrderOK == http.StatusForbidden {
				assert.Contains(t, w.Body.String(), "forbidden: missing role for this template")
				assert.Nil(t, rendered)
			}
			rendered = nil
			w = apiOrder(s, openOrder, `{"parameters":{"y":"1"}}`, "Authorization", admin)
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.NotNil(t, rendered)

			// whoami
			who := func(tok string) []string {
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
			assert.Equal(t, tc.devWhoami, who(dev))
			assert.Equal(t, []string{"open", "platform-only", "vm"}, who(admin))
		})
	}
}

// The UI order with a forwarded identity follows the same rule (#170).
func TestTemplatesWithoutOrderRolesUIForwarded(t *testing.T) {
	path := "/ui/templates/open/render"
	form := url.Values{"y": {"1"}, "_action": {"order"}}
	s, _ := newViewServer(t, func(c *auth.Config) {
		c.TrustForwardedUser = true
		c.TemplatesWithoutOrderRoles = auth.WithoutOrderRolesAdmin
	})
	ordered := false
	s.render = func(*claimtemplate.ClaimTemplate, map[string]interface{}) (string, error) {
		ordered = true
		return "kind: X\n", nil
	}
	s.sendNotification = func(notify.HomerunMessage) {}

	w := serve(s, http.MethodPost, path, form, auth.HeaderForwardedUser, "dev-user", auth.HeaderForwardedGroups, "backstage-developer")
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.False(t, ordered)

	w = serve(s, http.MethodPost, path, form, auth.HeaderForwardedUser, "dev-user", auth.HeaderForwardedGroups, "backstage-platform")
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, ordered)
}

// /health lists the templates without orderRoles and the mode while order
// auth is on (#170); /ready does not depend on it.
func TestHealthShowsTemplatesWithoutOrderRoles(t *testing.T) {
	type health struct {
		TemplatesWithoutOrderRoles *struct {
			Mode      string   `json:"mode"`
			Templates []string `json:"templates"`
		} `json:"templatesWithoutOrderRoles"`
	}
	read := func(s *Server) health {
		w := apiGet(s, "/health")
		require.Equal(t, http.StatusOK, w.Code)
		var h health
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &h))
		return h
	}

	for _, mode := range []string{auth.WithoutOrderRolesAny, auth.WithoutOrderRolesAdmin} {
		s, _ := newViewServer(t, func(c *auth.Config) { c.TemplatesWithoutOrderRoles = mode })
		h := read(s)
		require.NotNil(t, h.TemplatesWithoutOrderRoles, mode)
		assert.Equal(t, mode, h.TemplatesWithoutOrderRoles.Mode)
		assert.Equal(t, []string{"open"}, h.TemplatesWithoutOrderRoles.Templates)
		assert.Equal(t, http.StatusOK, apiGet(s, "/ready").Code)
	}

	// every template declares orderRoles: the mode is still shown, with an
	// empty list, so the switch can be checked after the last fix
	s, _ := newViewServer(t, func(c *auth.Config) { c.TemplatesWithoutOrderRoles = auth.WithoutOrderRolesAdmin })
	var withRoles []*claimtemplate.ClaimTemplate
	for _, tm := range profiledTemplates() {
		if len(tm.Spec.OrderRoles) > 0 {
			withRoles = append(withRoles, tm)
		}
	}
	s.UpdateTemplates(withRoles)
	h := read(s)
	require.NotNil(t, h.TemplatesWithoutOrderRoles)
	assert.Equal(t, auth.WithoutOrderRolesAdmin, h.TemplatesWithoutOrderRoles.Mode)
	require.NotNil(t, h.TemplatesWithoutOrderRoles.Templates)
	assert.Empty(t, h.TemplatesWithoutOrderRoles.Templates)

	// order auth off: not shown
	s, err := NewServerWithTemplates(profiledTemplates())
	require.NoError(t, err)
	assert.Nil(t, read(s).TemplatesWithoutOrderRoles)
}
