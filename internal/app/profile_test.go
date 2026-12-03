package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadTemplatesFromProfile_LocalFile(t *testing.T) {
	templates, sources, err := LoadTemplatesFromProfile("testdata/profile.yaml")
	require.NoError(t, err)
	require.Len(t, templates, 1)
	require.Len(t, sources, 1)
	require.Equal(t, "test-simple", templates[0].Metadata.Name)
}

func TestLoadTemplatesFromProfile_HTTPProfile(t *testing.T) {
	// Read the template file to serve it
	templateData, err := os.ReadFile("testdata/simple-template.yaml")
	require.NoError(t, err)

	// Start a test HTTP server that serves the template and profile
	mux := http.NewServeMux()
	mux.HandleFunc("/template.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		_, _ = w.Write(templateData)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Create a profile that references the HTTP-served template
	profileContent := fmt.Sprintf("templates:\n  - %s/template.yaml\n", srv.URL)
	profileFile, err := os.CreateTemp(t.TempDir(), "profile-*.yaml")
	require.NoError(t, err)
	_, err = profileFile.WriteString(profileContent)
	require.NoError(t, err)
	_ = profileFile.Close()

	templates, sources, err := LoadTemplatesFromProfile(profileFile.Name())
	require.NoError(t, err)
	require.Len(t, templates, 1)
	require.Equal(t, "test-simple", templates[0].Metadata.Name)
	require.Len(t, sources, 1)
}

func TestLoadTemplatesFromProfile_HTTPProfilePath(t *testing.T) {
	// Read the template file to serve it
	templateData, err := os.ReadFile("testdata/simple-template.yaml")
	require.NoError(t, err)

	// Start a test HTTP server that serves both the profile and template
	mux := http.NewServeMux()
	mux.HandleFunc("/template.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		_, _ = w.Write(templateData)
	})

	var srv *httptest.Server
	mux.HandleFunc("/profile.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		_, _ = fmt.Fprintf(w, "templates:\n  - %s/template.yaml\n", srv.URL)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	// Call LoadTemplatesFromProfile with an HTTP URL as the profile path
	templates, sources, err := LoadTemplatesFromProfile(srv.URL + "/profile.yaml")
	require.NoError(t, err)
	require.Len(t, templates, 1)
	require.Equal(t, "test-simple", templates[0].Metadata.Name)
	require.Len(t, sources, 1)
}

func TestLoadTemplatesFromProfile_MissingFile(t *testing.T) {
	_, _, err := LoadTemplatesFromProfile("testdata/nonexistent.yaml")
	require.Error(t, err)
	require.Contains(t, err.Error(), "open profile")
}

func TestLoadProfileWithFunctions_ParsesFunctions(t *testing.T) {
	result, err := LoadProfileWithFunctions("testdata/profile-with-functions.yaml")
	require.NoError(t, err)
	require.Len(t, result.Templates, 1)
	require.Equal(t, "test-simple", result.Templates[0].Metadata.Name)
	require.NotNil(t, result.Functions)
	require.True(t, result.Functions.Has("get-ip"))
	require.False(t, result.Functions.Has("nonexistent"))
}

func TestLoadProfileWithFunctions_NoFunctions(t *testing.T) {
	result, err := LoadProfileWithFunctions("testdata/profile.yaml")
	require.NoError(t, err)
	require.Len(t, result.Templates, 1)
	require.NotNil(t, result.Functions)
	require.False(t, result.Functions.Has("get-ip"))
}

func TestLoadProfileWithFunctions_ProfileName(t *testing.T) {
	result, err := LoadProfileWithFunctions("testdata/profile-named.yaml")
	require.NoError(t, err)
	require.Equal(t, "Flux Kustomizations", result.Name)
	require.Len(t, result.Templates, 1)
	require.Equal(t, "Flux Kustomizations", result.Templates[0].Metadata.Profile)
}

func TestLoadProfileWithFunctions_ProfileNameFallback(t *testing.T) {
	result, err := LoadProfileWithFunctions("testdata/profile.yaml")
	require.NoError(t, err)
	require.Equal(t, "profile", result.Name)
	require.Equal(t, "profile", result.Templates[0].Metadata.Profile)
}

func TestSplitProfilePaths_Single(t *testing.T) {
	paths := SplitProfilePaths("testdata/profile.yaml")
	require.Equal(t, []string{"testdata/profile.yaml"}, paths)
}

func TestSplitProfilePaths_Multiple(t *testing.T) {
	paths := SplitProfilePaths("testdata/profile.yaml:testdata/profile-second.yaml")
	require.Equal(t, []string{"testdata/profile.yaml", "testdata/profile-second.yaml"}, paths)
}

func TestSplitProfilePaths_WithURLs(t *testing.T) {
	paths := SplitProfilePaths("https://example.com/profile.yaml:testdata/profile.yaml:http://local/p.yaml")
	require.Equal(t, []string{"https://example.com/profile.yaml", "testdata/profile.yaml", "http://local/p.yaml"}, paths)
}

func TestSplitProfilePaths_Table(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{"url with port", "https://host:8443/p.yaml", []string{"https://host:8443/p.yaml"}},
		{"two urls, first with port", "https://a:8443/p.yaml:https://b/q.yaml", []string{"https://a:8443/p.yaml", "https://b/q.yaml"}},
		{"local, url with port, local", "local.yaml:http://host:8080/p.yaml:other.yaml", []string{"local.yaml", "http://host:8080/p.yaml", "other.yaml"}},
		{"port without path", "http://host:8080", []string{"http://host:8080"}},
		{"port without path, then local", "http://host:8080:other.yaml", []string{"http://host:8080", "other.yaml"}},
		{"ipv6 literal with port", "http://[::1]:8080/p.yaml", []string{"http://[::1]:8080/p.yaml"}},
		{"ipv6 literal without port, then local", "http://[::1]/p.yaml:a.yaml", []string{"http://[::1]/p.yaml", "a.yaml"}},
		{"httptest style url", "http://127.0.0.1:34567/profile.yaml", []string{"http://127.0.0.1:34567/profile.yaml"}},
		{"cluster service url", "http://svc.ns:8080/p.yaml:a.yaml", []string{"http://svc.ns:8080/p.yaml", "a.yaml"}},
		{"local paths unchanged", "a.yaml:b.yaml", []string{"a.yaml", "b.yaml"}},
		{"urls without port unchanged", "https://a/p.yaml:http://b/q.yaml", []string{"https://a/p.yaml", "http://b/q.yaml"}},
		{"url then non-port name", "http://host:a.yaml", []string{"http://host", "a.yaml"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, SplitProfilePaths(tt.raw))
		})
	}
}

func TestSplitProfilePaths_Empty(t *testing.T) {
	paths := SplitProfilePaths("")
	require.Nil(t, paths)
}

func TestLoadMultipleProfiles(t *testing.T) {
	results, err := LoadMultipleProfiles("testdata/profile-named.yaml:testdata/profile-second.yaml")
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, "Flux Kustomizations", results[0].Name)
	require.Equal(t, "Crossplane Claims", results[1].Name)
}

func TestMergeProfileResults(t *testing.T) {
	results, err := LoadMultipleProfiles("testdata/profile-named.yaml:testdata/profile-second.yaml")
	require.NoError(t, err)

	templates, reg, sources, err := MergeProfileResults(results)
	require.NoError(t, err)
	require.Len(t, templates, 2)
	require.NotNil(t, reg)
	require.Len(t, sources, 2)

	// Check profiles are tagged
	profileSet := map[string]bool{}
	for _, t := range templates {
		profileSet[t.Metadata.Profile] = true
	}
	require.True(t, profileSet["Flux Kustomizations"])
	require.True(t, profileSet["Crossplane Claims"])
}

func TestMergeProfileResults_DuplicateFunctionError(t *testing.T) {
	results, err := LoadMultipleProfiles("testdata/profile-with-functions.yaml:testdata/profile-duplicate-func.yaml")
	require.NoError(t, err)

	_, _, _, err = MergeProfileResults(results)
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate function")
	require.Contains(t, err.Error(), "get-ip")
}

// shortRetry makes the remote fetch retry fast for a test (#167).
func shortRetry(t *testing.T, attempts int) {
	t.Helper()
	a, b := FetchAttempts, FetchBackoff
	FetchAttempts, FetchBackoff = attempts, time.Millisecond
	t.Cleanup(func() { FetchAttempts, FetchBackoff = a, b })
}

// profileFor writes a local profile listing the given template entries.
func profileFor(t *testing.T, entries ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "profile.yaml")
	content := "templates:\n"
	for _, e := range entries {
		content += "  - " + e + "\n"
	}
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

// A template URL that answers 429 a few times is retried and loaded (#167).
func TestProfileTemplateRetriedOnTransientStatus(t *testing.T) {
	shortRetry(t, 4)
	templateData, err := os.ReadFile("testdata/simple-template.yaml")
	require.NoError(t, err)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write(templateData)
	}))
	defer srv.Close()

	res, err := LoadProfileWithFunctions(profileFor(t, srv.URL+"/template.yaml"))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.Empty(t, res.Missing)
	assert.Equal(t, int32(3), calls.Load())
}

// A template URL that keeps failing is skipped and reported as missing with
// its error; a final status (404) is not retried (#167).
func TestProfileTemplateMissingReported(t *testing.T) {
	shortRetry(t, 3)
	var calls429, calls404 atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/busy.yaml", func(w http.ResponseWriter, r *http.Request) {
		calls429.Add(1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	mux.HandleFunc("/gone.yaml", func(w http.ResponseWriter, r *http.Request) {
		calls404.Add(1)
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	local := filepath.Join(t.TempDir(), "absent.yaml")

	res, err := LoadProfileWithFunctions(profileFor(t, srv.URL+"/busy.yaml", srv.URL+"/gone.yaml", local, "testdata/simple-template.yaml"))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.Equal(t, int32(3), calls429.Load())
	assert.Equal(t, int32(1), calls404.Load())
	require.Len(t, res.Missing, 3)
	assert.Contains(t, res.Missing[srv.URL+"/busy.yaml"], "429")
	assert.Contains(t, res.Missing[srv.URL+"/busy.yaml"], "after 3 attempts")
	assert.Contains(t, res.Missing[srv.URL+"/gone.yaml"], "404")
	assert.Contains(t, res.Missing, local)

	assert.Equal(t, res.Missing, MissingTemplates([]*ProfileResult{res, {Name: "other"}}))
	assert.Nil(t, MissingTemplates([]*ProfileResult{{Name: "other"}}))
}
