package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/api"
	"github.com/stuttgart-things/claim-machinery-api/internal/app"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestProfileHashChangesWithReferencedTemplate(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "template.yaml")
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, tmpl, "kind: ClaimTemplate\nmetadata:\n  name: a\n")
	writeFile(t, profile, "templates:\n  - "+tmpl+"\n")

	before, ok := profileHash(profile)
	require.True(t, ok)

	again, ok := profileHash(profile)
	require.True(t, ok)
	assert.Equal(t, before, again, "unchanged sources must hash the same")

	// Only the template changes, the profile file stays byte-identical.
	writeFile(t, tmpl, "kind: ClaimTemplate\nmetadata:\n  name: a\n  description: changed\n")
	after, ok := profileHash(profile)
	require.True(t, ok)
	assert.NotEqual(t, before, after, "a changed template must change the profile hash")
}

func TestProfileHashRemoteTemplate(t *testing.T) {
	body := "kind: ClaimTemplate\nmetadata:\n  name: remote\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	profile := filepath.Join(t.TempDir(), "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+srv.URL+"/template.yaml\n")

	before, ok := profileHash(profile)
	require.True(t, ok)

	body = "kind: ClaimTemplate\nmetadata:\n  name: remote\n  description: changed\n"
	after, ok := profileHash(profile)
	require.True(t, ok)
	assert.NotEqual(t, before, after)
}

func TestProfileHashNotOKWhenSourceUnreadable(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+filepath.Join(dir, "missing.yaml")+"\n")

	_, ok := profileHash(profile)
	assert.False(t, ok, "an unreadable template must not count as a change")

	_, ok = profileHash(filepath.Join(dir, "no-such-profile.yaml"))
	assert.False(t, ok)
}

func TestAnyRemote(t *testing.T) {
	assert.False(t, anyRemote(nil))
	assert.False(t, anyRemote([]string{"a.yaml", "/tmp/b.yaml"}))
	assert.True(t, anyRemote([]string{"a.yaml", "https://example.com/p.yaml"}))
	assert.True(t, anyRemote([]string{"http://example.com/p.yaml"}))
}

// A profile that fails at start is loaded by the background retry, which
// then clears the pending state (#107). The profile appears only after a few
// failed attempts. (A local file stands in for the URL: SplitProfilePaths cuts
// URLs at a port colon, and httptest URLs always carry a port.)
func TestRetryProfileLoadRecoversAfterFailures(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "template.yaml")
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, tmpl, "apiVersion: v1\nkind: ClaimTemplate\nmetadata:\n  name: recovered\nspec:\n  type: test\n  source: oci://example/x\n")
	time.AfterFunc(20*time.Millisecond, func() {
		_ = os.WriteFile(profile, []byte("templates:\n  - "+tmpl+"\n"), 0o644)
	})

	server, err := api.NewServerWithTemplates(nil)
	require.NoError(t, err)
	server.SetProfilesPending(true)

	stop := make(chan struct{})
	defer close(stop)
	ok := retryProfileLoad(stop, server, false, "", profile, time.Millisecond, 5*time.Millisecond)

	require.True(t, ok)
	assert.False(t, server.ProfilesPending())
	assert.Equal(t, []string{"recovered"}, server.TemplateNames())
}

func TestRetryProfileLoadStops(t *testing.T) {
	server, err := api.NewServerWithTemplates(nil)
	require.NoError(t, err)
	server.SetProfilesPending(true)

	stop := make(chan struct{})
	time.AfterFunc(20*time.Millisecond, func() { close(stop) })
	ok := retryProfileLoad(stop, server, false, "", filepath.Join(t.TempDir(), "missing.yaml"), time.Millisecond, 5*time.Millisecond)

	assert.False(t, ok)
	assert.True(t, server.ProfilesPending())
}

// A template URL that answers 429 at start is missing, shows up in
// MissingTemplates, and is loaded by the next reload tick although the
// profile did not change (#167).
func TestReloadCatchesUpOnMissingTemplate(t *testing.T) {
	attempts, backoff := app.FetchAttempts, app.FetchBackoff
	app.FetchAttempts, app.FetchBackoff = 1, time.Millisecond
	t.Cleanup(func() { app.FetchAttempts, app.FetchBackoff = attempts, backoff })

	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("apiVersion: v1\nkind: ClaimTemplate\nmetadata:\n  name: late\nspec:\n  type: test\n  source: oci://example/x\n"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	local := filepath.Join(dir, "local.yaml")
	writeFile(t, local, "apiVersion: v1\nkind: ClaimTemplate\nmetadata:\n  name: early\nspec:\n  type: test\n  source: oci://example/x\n")
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+local+"\n  - "+srv.URL+"/late.yaml\n")

	templates, reg, sources, missing, err := loadMergedTemplates(false, "", profile)
	require.NoError(t, err)
	server, err := api.NewServerWithTemplates(templates)
	require.NoError(t, err)
	server.SetFunctions(reg)
	server.SetImportSources(sources)
	server.SetMissingTemplates(missing)
	require.Equal(t, []string{"early"}, server.TemplateNames())
	require.Contains(t, server.MissingTemplates()[srv.URL+"/late.yaml"], "429")

	// The URL answers from now on; the watcher's starting hash already
	// covers it, so only the catch-up for missing templates loads it.
	healthy.Store(true)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		watchProfilesForReload(stop, server, profile, false, "", 10*time.Millisecond)
		close(done)
	}()
	defer func() { close(stop); <-done }()

	assert.Eventually(t, func() bool {
		return len(server.TemplateNames()) == 2 && server.MissingTemplates() == nil
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"early", "late"}, server.TemplateNames())
}
