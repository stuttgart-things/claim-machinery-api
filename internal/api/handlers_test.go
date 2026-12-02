package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/render/rendertest"
)

// testdataDir returns the absolute path to the shared claimtemplate testdata directory.
func testdataDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "failed to determine test file path")
	return filepath.Join(filepath.Dir(file), "..", "claimtemplate", "testdata")
}

func TestHealthCheck(t *testing.T) {
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "healthy")
}

func TestListTemplates(t *testing.T) {
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request
	req := httptest.NewRequest(http.MethodGet, "/api/v1/claim-templates", nil)
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusOK, w.Code)

	// Parse response
	var resp ClaimTemplateListResponse
	err = json.NewDecoder(w.Body).Decode(&resp)
	require.NoError(t, err)

	assert.Equal(t, "api.claim-machinery.io/v1alpha1", resp.APIVersion)
	assert.Equal(t, "ClaimTemplateList", resp.Kind)
	assert.NotEmpty(t, resp.Items)
}

func TestGetTemplate(t *testing.T) {
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request
	req := httptest.NewRequest(http.MethodGet, "/api/v1/claim-templates/volumeclaim-simple", nil)
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusOK, w.Code)

	// Parse response
	var resp map[string]interface{}
	err = json.NewDecoder(w.Body).Decode(&resp)
	require.NoError(t, err)

	assert.Contains(t, resp, "metadata")
	assert.Contains(t, resp, "spec")
}

func TestGetTemplate_NotFound(t *testing.T) {
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request for non-existent template
	req := httptest.NewRequest(http.MethodGet, "/api/v1/claim-templates/nonexistent", nil)
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestOrderClaim(t *testing.T) {
	// orders volumeclaim-simple, an OCI source: the kcl CLI and ghcr.io (#164)
	rendertest.RequireKCL(t)
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request body
	reqBody := OrderRequest{
		Parameters: map[string]interface{}{
			"namespace": "test-namespace",
		},
	}
	body, err := json.Marshal(reqBody)
	require.NoError(t, err)

	// Create request
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/claim-templates/volumeclaim-simple/order",
		bytes.NewReader(body),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusOK, w.Code)

	// Parse response
	var resp OrderResponse
	err = json.NewDecoder(w.Body).Decode(&resp)
	require.NoError(t, err)

	assert.Equal(t, "api.claim-machinery.io/v1alpha1", resp.APIVersion)
	assert.Equal(t, "OrderResponse", resp.Kind)
	assert.NotEmpty(t, resp.Rendered)
}

func TestOrderClaim_NotFound(t *testing.T) {
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request body
	reqBody := OrderRequest{Parameters: map[string]interface{}{}}
	body, err := json.Marshal(reqBody)
	require.NoError(t, err)

	// Create request for non-existent template
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/claim-templates/nonexistent/order",
		bytes.NewReader(body),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestOrderClaim_InvalidBody(t *testing.T) {
	// Create server
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	// Create request with invalid JSON
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/claim-templates/volumeclaim-simple/order",
		bytes.NewReader([]byte("invalid json")),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	// Handle request
	server.router.ServeHTTP(w, req)

	// Assertions
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// While profiles are pending, /health stays 200 (liveness) and /ready is 503.
func TestReadyCheckFollowsProfilesPending(t *testing.T) {
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}

	assert.Equal(t, http.StatusOK, get("/ready").Code)

	server.SetProfilesPending(true)
	w := get("/ready")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), `"profiles":"pending"`)
	h := get("/health")
	assert.Equal(t, http.StatusOK, h.Code)
	assert.Contains(t, h.Body.String(), `"profiles":"pending"`)

	server.SetProfilesPending(false)
	w = get("/ready")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"profiles":"loaded"`)
}

// TestHealthShowsInvalidTemplates (#154): a template refused for a
// widening profile shows up in /health, which stays 200.
func TestHealthShowsInvalidTemplates(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(bad, []byte(`apiVersion: resources.stuttgart-things.com/v1alpha1
kind: ClaimTemplate
metadata:
  name: health-invalid-profile
spec:
  type: xr-test
  source: oci://example/x
  parameters:
    - name: size
      type: string
      enum: [small, medium]
  profiles:
    - roles: [backstage-developer]
      parameters:
        size: {enum: [small, xxl]}
`), 0o600))
	_, err := claimtemplate.LoadClaimTemplate(bad)
	require.Error(t, err)

	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Status           string            `json:"status"`
		InvalidTemplates map[string]string `json:"invalidTemplates"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "healthy", body.Status)
	assert.Contains(t, body.InvalidTemplates["health-invalid-profile"], "enum value xxl is not allowed")
}

// TestHealthShowsMissingTemplates (#167): a template a profile names but
// that could not be fetched shows up in /health with its error; /health and
// /ready stay 200.
func TestHealthShowsMissingTemplates(t *testing.T) {
	server, err := NewServer(testdataDir(t))
	require.NoError(t, err)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	assert.NotContains(t, get("/health").Body.String(), "missingTemplates")

	url := "https://example.invalid/t.yaml"
	server.SetMissingTemplates(map[string]string{url: "unexpected status: 429 Too Many Requests (after 4 attempts)"})
	w := get("/health")
	assert.Equal(t, http.StatusOK, w.Code)
	var body struct {
		MissingTemplates map[string]string `json:"missingTemplates"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Contains(t, body.MissingTemplates[url], "429")
	assert.Equal(t, http.StatusOK, get("/ready").Code)

	server.SetMissingTemplates(nil)
	assert.NotContains(t, get("/health").Body.String(), "missingTemplates")
}
