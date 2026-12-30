package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/suggest/suggesttest"
)

const suggestPath = "/api/v1/claim-templates/suggest"

func TestSuggestOffByDefault(t *testing.T) {
	s, _ := newCondServer(t)
	assert.Equal(t, http.StatusNotFound, apiOrder(s, suggestPath, `{"intent":"a vm"}`).Code)
}

func TestSuggestAPI(t *testing.T) {
	s, rendered := newCondServer(t)
	sent := captureNotifications(s)
	llm := suggesttest.New(t, `{"parameters":[{"name":"size","value":"small","source":"said","quote":"small","why":""}],"questions":["Name?"]}`)
	s.SetSuggester(llm.Suggester(t, time.Second))
	w := apiOrder(s, suggestPath, `{"intent":"small vm","template":"cvm"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"apiVersion":"api.claim-machinery.io/v1alpha1","kind":"OrderSuggestion","template":"cvm",
		"parameters":{"size":"small"},"provenance":{"size":{"source":"said","why":"small"}},
		"missing":["vmName"],"questions":["Name?"],"alternatives":[],"notCovered":[],"model":"answered-by"}`, w.Body.String())
	assert.Empty(t, *rendered, "nothing is rendered")
	expectNoNotification(t, sent)

	for body, want := range map[string]int{
		`{`:              http.StatusBadRequest,
		`{"intent":" "}`: http.StatusBadRequest,
		`{"intent":"` + strings.Repeat("ä", maxIntent+1) + `"}`:      http.StatusBadRequest,
		`{"intent":"` + strings.Repeat("a", maxSuggestBody+1) + `"}`: http.StatusRequestEntityTooLarge,
		`{"intent":"a vm","template":"nope"}`:                        http.StatusNotFound,
	} {
		assert.Equal(t, want, apiOrder(s, suggestPath, body).Code, body[:min(len(body), 40)])
	}
	assert.Len(t, llm.Requests(), 1, "a refused request costs nothing")
}

// Only what the caller may order is offered, as its profile narrows it.
func TestSuggestCaller(t *testing.T) {
	s, iss := newViewServer(t, func(c *auth.Config) { c.TemplatesWithoutOrderRoles = auth.WithoutOrderRolesAdmin })
	llm := suggesttest.New(t, `{"parameters":[{"name":"size","value":"large","source":"said","quote":"large","why":""},{"name":"lab","value":"b","source":"said","quote":"b","why":""}],"questions":[]}`)
	s.SetSuggester(llm.Suggester(t, time.Second))
	dev := token(t, iss, "backstage-developer")

	assert.Equal(t, http.StatusUnauthorized, apiOrder(s, suggestPath, `{"intent":"a large vm"}`).Code)
	assert.Equal(t, http.StatusForbidden, apiOrder(s, suggestPath, `{"intent":"x","template":"platform-only"}`, "Authorization", dev).Code)
	assert.Equal(t, http.StatusForbidden, apiOrder(s, suggestPath, `{"intent":"x"}`, "Authorization", token(t, iss, "nobody")).Code)
	require.Empty(t, llm.Requests())

	w := apiOrder(s, suggestPath, `{"intent":"a large vm in b"}`, "Authorization", dev)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got SuggestResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "vm", got.Template)
	assert.Empty(t, got.Parameters, "large is not for developers, lab is fixed")
	assert.Equal(t, []string{"size"}, got.Missing)
	reqs := llm.Requests()
	require.Len(t, reqs, 1, "vm is the only template a developer may order")
	assert.NotContains(t, reqs[0].User, "large\"")
	assert.NotContains(t, reqs[0].User, `"lab"`)
}

func TestSuggestErrorsAndLog(t *testing.T) {
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(before) })

	s, _ := newCondServer(t)
	call := func(l *suggesttest.LLM, timeout time.Duration) int {
		s.SetSuggester(l.Suggester(t, timeout))
		w := apiOrder(s, suggestPath, `{"intent":"for project-nimbus","template":"cvm"}`)
		assert.NotContains(t, w.Body.String(), "upstream detail")
		return w.Code
	}
	busy, down, slow := suggesttest.New(t), suggesttest.New(t), suggesttest.New(t)
	busy.Status, down.Status, slow.Delay = http.StatusTooManyRequests, http.StatusInternalServerError, time.Second
	assert.Equal(t, http.StatusServiceUnavailable, call(busy, time.Second))
	assert.Equal(t, http.StatusBadGateway, call(down, time.Second))
	assert.Equal(t, http.StatusGatewayTimeout, call(slow, 50*time.Millisecond))
	assert.Equal(t, http.StatusBadGateway, call(suggesttest.New(t, "sure, project-nimbus!"), time.Second))
	assert.Equal(t, http.StatusOK, call(suggesttest.New(t, `{"parameters":[{"name":"vmName","value":"nimbus","source":"assumed","quote":"","why":"w"}]}`), time.Second))
	assert.Contains(t, logged.String(), `[suggest] template="cvm"`)
	assert.NotContains(t, logged.String(), "nimbus", "neither intent nor values are logged")
}

// A model may take longer than the server's write timeout.
func TestSuggestOutlivesServerTimeouts(t *testing.T) {
	s, _ := newCondServer(t)
	llm := suggesttest.New(t, `{"parameters":[]}`)
	llm.Delay = 700 * time.Millisecond
	s.SetSuggester(llm.Suggester(t, 5*time.Second))
	s.http.ReadTimeout, s.http.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.http.Serve(ln) }()
	t.Cleanup(func() { _ = s.http.Close() })

	resp, err := http.Post("http://"+ln.Addr().String()+suggestPath, "application/json", strings.NewReader(`{"intent":"a vm","template":"cvm"}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(b))
	assert.Contains(t, string(b), "OrderSuggestion")
}
