package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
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
	ok := retryProfileLoad(stop, server, app.NewProfileLoader(), false, "", profile, time.Millisecond, 5*time.Millisecond)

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
	ok := retryProfileLoad(stop, server, app.NewProfileLoader(), false, "", filepath.Join(t.TempDir(), "missing.yaml"), time.Millisecond, 5*time.Millisecond)

	assert.False(t, ok)
	assert.True(t, server.ProfilesPending())
}

// shortFetch makes remote fetches fast for a test: one attempt, no wait.
func shortFetch(t *testing.T) {
	t.Helper()
	attempts, backoff := app.FetchAttempts, app.FetchBackoff
	app.FetchAttempts, app.FetchBackoff = 1, time.Millisecond
	t.Cleanup(func() { app.FetchAttempts, app.FetchBackoff = attempts, backoff })
}

// templateYAML is a minimal valid template named name.
func templateYAML(name string) string {
	return "apiVersion: v1\nkind: ClaimTemplate\nmetadata:\n  name: " + name + "\nspec:\n  type: test\n  source: oci://example/x\n"
}

// startServer loads the profile like runServer does and returns the server
// with the loader the watcher has to share.
func startServer(t *testing.T, profile string) (*api.Server, *app.ProfileLoader) {
	t.Helper()
	loader := app.NewProfileLoader()
	templates, reg, sources, missing, stale, err := loadMergedTemplates(loader, true, false, "", profile)
	require.NoError(t, err)
	server, err := api.NewServerWithTemplates(templates)
	require.NoError(t, err)
	server.SetFunctions(reg)
	server.SetImportSources(sources)
	server.SetMissingTemplates(missing)
	server.SetStaleTemplates(stale)
	return server, loader
}

// watch runs the reload watcher until the test ends.
func watch(t *testing.T, server *api.Server, loader *app.ProfileLoader, profile string) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		watchProfilesForReload(stop, server, loader, profile, false, "", 10*time.Millisecond)
		close(done)
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// A template URL that answers 429 at start is missing, shows up in
// MissingTemplates, and is loaded by the next reload tick although the
// profile did not change (#167).
func TestReloadCatchesUpOnMissingTemplate(t *testing.T) {
	shortFetch(t)
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(templateYAML("late")))
	}))
	defer srv.Close()

	dir := t.TempDir()
	local := filepath.Join(dir, "local.yaml")
	writeFile(t, local, templateYAML("early"))
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+local+"\n  - "+srv.URL+"/late.yaml\n")

	server, loader := startServer(t, profile)
	require.Equal(t, []string{"early"}, server.TemplateNames())
	require.Contains(t, server.MissingTemplates()[srv.URL+"/late.yaml"], "429")

	// The URL answers from now on; the watcher's starting hash already
	// covers it, so only the catch-up for missing templates loads it.
	healthy.Store(true)
	watch(t, server, loader, profile)

	assert.Eventually(t, func() bool {
		return len(server.TemplateNames()) == 2 && server.MissingTemplates() == nil
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"early", "late"}, server.TemplateNames())
}

// While one template is missing, the catch-up fetches only that one: a
// template loaded before stays in the catalog even when its URL answers 429
// now (#167 review). Before, every catch-up tick reloaded all templates and
// dropped the healthy one on its first 429.
func TestReloadCatchUpKeepsLoadedTemplates(t *testing.T) {
	shortFetch(t)
	var aBusy, bHealthy atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/a.yaml", func(w http.ResponseWriter, r *http.Request) {
		if aBusy.Load() {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(templateYAML("a")))
	})
	mux.HandleFunc("/b.yaml", func(w http.ResponseWriter, r *http.Request) {
		if !bHealthy.Load() {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(templateYAML("b")))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	profile := filepath.Join(t.TempDir(), "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+srv.URL+"/a.yaml\n  - "+srv.URL+"/b.yaml\n")

	server, loader := startServer(t, profile)
	require.Equal(t, []string{"a"}, server.TemplateNames())
	require.Contains(t, server.MissingTemplates(), srv.URL+"/b.yaml")

	// a is rate limited from now on; b stays missing for a few ticks, then
	// answers. a must stay loaded the whole time.
	aBusy.Store(true)
	watch(t, server, loader, profile)
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		require.Equal(t, []string{"a"}, server.TemplateNames())
		time.Sleep(5 * time.Millisecond)
	}
	bHealthy.Store(true)
	assert.Eventually(t, func() bool {
		return len(server.TemplateNames()) == 2 && server.MissingTemplates() == nil
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"a", "b"}, server.TemplateNames())
}

// hashChecks counts the change check's requests; tests wait until the
// watcher has taken its starting hash before they change a source.
type hashChecks struct{ n atomic.Int32 }

func (c *hashChecks) add(r *http.Request) {
	if r.Header.Get("User-Agent") == hashUserAgent {
		c.n.Add(1)
	}
}

// waitTicks waits until the change check ran at least n more times.
func (c *hashChecks) waitTicks(t *testing.T, n int32) {
	t.Helper()
	target := c.n.Load() + n
	require.Eventually(t, func() bool { return c.n.Load() >= target }, 2*time.Second, 2*time.Millisecond)
}

// loaderRequests counts the profile loader's requests (not the change
// check's) per path.
type loaderRequests struct{ counts sync.Map }

func (c *loaderRequests) add(r *http.Request) {
	if r.Header.Get("User-Agent") != app.LoaderUserAgent {
		return
	}
	n, _ := c.counts.LoadOrStore(r.URL.Path, new(atomic.Int32))
	n.(*atomic.Int32).Add(1)
}

func (c *loaderRequests) get(path string) int32 {
	n, ok := c.counts.Load(path)
	if !ok {
		return 0
	}
	return n.(*atomic.Int32).Load()
}

// A catch-up tick fetches only the missing entry: the loader sends no
// request for a template that is loaded and healthy (#167 review). A
// fallback to a full load on every tick fails this.
func TestReloadCatchUpSkipsHealthyTemplates(t *testing.T) {
	shortFetch(t)
	var reqs loaderRequests
	mux := http.NewServeMux()
	mux.HandleFunc("/a.yaml", func(w http.ResponseWriter, r *http.Request) {
		reqs.add(r)
		_, _ = w.Write([]byte(templateYAML("a")))
	})
	mux.HandleFunc("/b.yaml", func(w http.ResponseWriter, r *http.Request) {
		reqs.add(r)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	profile := filepath.Join(t.TempDir(), "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+srv.URL+"/a.yaml\n  - "+srv.URL+"/b.yaml\n")

	server, loader := startServer(t, profile)
	require.Equal(t, []string{"a"}, server.TemplateNames())
	require.Equal(t, int32(1), reqs.get("/a.yaml"))
	require.Equal(t, int32(1), reqs.get("/b.yaml"))

	watch(t, server, loader, profile)
	assert.Eventually(t, func() bool { return reqs.get("/b.yaml") >= 4 }, 2*time.Second, 5*time.Millisecond, "catch-up ticks fetch b")
	assert.Equal(t, int32(1), reqs.get("/a.yaml"), "catch-up must not fetch the loaded template a")
	assert.Equal(t, []string{"a"}, server.TemplateNames())
}

// A loaded template whose URL starts answering 404 stays in the catalog
// from its last good content and shows up as stale: the final status
// changes the profile hash, the full reload keeps the template and reports
// it (#167). When the URL answers again it is fresh again.
func TestReloadKeepsTemplateOnFinalError(t *testing.T) {
	shortFetch(t)
	var gone atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/a.yaml", func(w http.ResponseWriter, r *http.Request) {
		if gone.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(templateYAML("a")))
	})
	var checks hashChecks
	mux.HandleFunc("/b.yaml", func(w http.ResponseWriter, r *http.Request) {
		checks.add(r)
		_, _ = w.Write([]byte(templateYAML("b")))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	profile := filepath.Join(t.TempDir(), "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+srv.URL+"/a.yaml\n  - "+srv.URL+"/b.yaml\n")

	server, loader := startServer(t, profile)
	require.Equal(t, []string{"a", "b"}, server.TemplateNames())
	watch(t, server, loader, profile)
	checks.waitTicks(t, 2) // starting hash taken

	gone.Store(true)
	assert.Eventually(t, func() bool { return server.StaleTemplates() != nil }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"a", "b"}, server.TemplateNames())
	assert.Nil(t, server.MissingTemplates())
	st := server.StaleTemplates()[srv.URL+"/a.yaml"]
	assert.Equal(t, "a", st.Template)
	assert.Contains(t, st.Error, "404")
	assert.NotNil(t, st.NextTry)

	// the hash stays the same while it answers 404: no reload, still stale
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, []string{"a", "b"}, server.TemplateNames())
	assert.Contains(t, server.StaleTemplates(), srv.URL+"/a.yaml")

	gone.Store(false)
	assert.Eventually(t, func() bool { return server.StaleTemplates() == nil }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"a", "b"}, server.TemplateNames())
}

// One entry that answers 404 for good does not block change detection for
// the rest of the profile: a changed template is loaded (#167 review).
func TestReloadDetectsChangeDespiteFinalEntry(t *testing.T) {
	shortFetch(t)
	var name atomic.Value
	name.Store("b")
	mux := http.NewServeMux()
	mux.HandleFunc("/gone.yaml", http.NotFound)
	var checks hashChecks
	mux.HandleFunc("/b.yaml", func(w http.ResponseWriter, r *http.Request) {
		checks.add(r)
		_, _ = w.Write([]byte(templateYAML(name.Load().(string))))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	profile := filepath.Join(t.TempDir(), "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+srv.URL+"/gone.yaml\n  - "+srv.URL+"/b.yaml\n")

	server, loader := startServer(t, profile)
	require.Equal(t, []string{"b"}, server.TemplateNames())
	require.Contains(t, server.MissingTemplates()[srv.URL+"/gone.yaml"], "404")
	watch(t, server, loader, profile)
	checks.waitTicks(t, 2) // starting hash taken

	name.Store("c")
	assert.Eventually(t, func() bool {
		names := server.TemplateNames()
		return len(names) == 1 && names[0] == "c"
	}, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, server.MissingTemplates()[srv.URL+"/gone.yaml"], "404")
}

// A transient failure in the change check alone causes no reload: the
// profile hash is "no change" for that tick (no reload loop on 429).
func TestProfileHashTransientIsNoChange(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := int(status.Load()); c != http.StatusOK {
			http.Error(w, "x", c)
			return
		}
		_, _ = w.Write([]byte(templateYAML("a")))
	}))
	defer srv.Close()
	profile := filepath.Join(t.TempDir(), "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+srv.URL+"/a.yaml\n")

	ok200, ok := profileHash(profile)
	require.True(t, ok)
	for _, c := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
		status.Store(int32(c))
		_, ok = profileHash(profile)
		assert.False(t, ok, "status %d", c)
	}
	status.Store(http.StatusNotFound)
	h404, ok := profileHash(profile)
	require.True(t, ok)
	assert.NotEqual(t, ok200, h404)
	status.Store(http.StatusOK)
	again, ok := profileHash(profile)
	require.True(t, ok)
	assert.Equal(t, ok200, again)
}

// A change whose reload fails (here: the templates directory is gone for a
// while) is not lost: the hash is taken over only after a successful
// reload, so the next tick reloads it (#167 review).
func TestReloadRetriesChangeAfterFailedReload(t *testing.T) {
	dir := t.TempDir()
	tdir := filepath.Join(dir, "templates")
	require.NoError(t, os.Mkdir(tdir, 0o755))
	local := filepath.Join(dir, "b.yaml")
	writeFile(t, local, templateYAML("b"))
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, profile, "templates:\n  - "+local+"\n")

	loader := app.NewProfileLoader()
	templates, reg, sources, _, _, err := loadMergedTemplates(loader, true, true, tdir, profile)
	require.NoError(t, err)
	server, err := api.NewServerWithTemplates(templates)
	require.NoError(t, err)
	server.SetFunctions(reg)
	server.SetImportSources(sources)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		watchProfilesForReload(stop, server, loader, profile, true, tdir, 10*time.Millisecond)
		close(done)
	}()
	defer func() { close(stop); <-done }()
	time.Sleep(50 * time.Millisecond) // starting hash taken

	// the change is detected while every reload fails
	require.NoError(t, os.Rename(tdir, tdir+".off"))
	writeFile(t, local, templateYAML("c"))
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, []string{"b"}, server.TemplateNames())

	// once the reload works again, the change is loaded
	require.NoError(t, os.Rename(tdir+".off", tdir))
	assert.Eventually(t, func() bool {
		names := server.TemplateNames()
		return len(names) == 1 && names[0] == "c"
	}, 2*time.Second, 10*time.Millisecond)
}
