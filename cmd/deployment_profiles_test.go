package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/app"
)

// bucketYAML is a template with an enum parameter and its own profile.
const bucketYAML = `apiVersion: v1
kind: ClaimTemplate
metadata:
  name: bucket
spec:
  type: test
  source: oci://example/bucket
  parameters:
    - name: cluster
      type: string
      default: cluster-a
      enum: [cluster-a, cluster-b]
  profiles:
    - roles: [developer]
      parameters:
        cluster: {enum: [cluster-a, cluster-b]}
`

// bucketProfile is a profile naming tmpl with deployment profiles that pin
// cluster for developers (an empty pin = the plain string form).
func bucketProfile(tmpl, pin string) string {
	if pin == "" {
		return "templates:\n  - " + tmpl + "\n"
	}
	return "templates:\n  - source: " + tmpl + "\n    profiles:\n      - roles: [developer]\n        parameters:\n          cluster: {enum: [" + pin + "], default: " + pin + "}\n"
}

// The auto-reload picks up a change of the deployment profiles in the
// profile file (#180), like a change of the template list: a new pin, an
// invalid one (the template leaves the catalog, reported as missing, never
// served unpinned), and back to the plain string form (the template's own
// profiles again).
func TestReloadPicksUpDeploymentProfileChange(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "bucket.yaml")
	writeFile(t, tmpl, bucketYAML)
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, profile, bucketProfile(tmpl, "cluster-a"))

	server, loader := startServer(t, profile)
	enum := func() []string {
		b := server.Template("bucket")
		if b == nil {
			return nil
		}
		pr := b.ProfileFor([]string{"developer"})
		if pr == nil {
			return nil
		}
		return pr.Parameters["cluster"].Enum
	}
	require.Equal(t, []string{"cluster-a"}, enum())
	require.Equal(t, []string{"bucket"}, server.TemplatesWithDeploymentProfiles())
	watch(t, server, loader, profile)
	time.Sleep(50 * time.Millisecond) // starting hash taken

	// a new pin
	writeFile(t, profile, bucketProfile(tmpl, "cluster-b"))
	assert.Eventually(t, func() bool { return slices.Equal(enum(), []string{"cluster-b"}) }, 2*time.Second, 10*time.Millisecond)

	// an invalid pin: not served, missing
	writeFile(t, profile, bucketProfile(tmpl, "cluster-c"))
	assert.Eventually(t, func() bool {
		return len(server.TemplateNames()) == 0 && server.MissingTemplates()[tmpl] != ""
	}, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, server.MissingTemplates()[tmpl], "invalid deployment profiles")
	assert.Empty(t, server.TemplatesWithDeploymentProfiles())

	// the plain form: the template's own profile again
	writeFile(t, profile, bucketProfile(tmpl, ""))
	assert.Eventually(t, func() bool {
		return slices.Equal(enum(), []string{"cluster-a", "cluster-b"}) && server.MissingTemplates() == nil
	}, 2*time.Second, 10*time.Millisecond)
	assert.False(t, server.Template("bucket").DeploymentProfiles)
	assert.Empty(t, server.TemplatesWithDeploymentProfiles())
}

// A template refused for its deployment profiles is not served from the
// templates directory either: that copy has no deployment profiles, so it
// would go out with less narrowing than the deployment asked for.
func TestRefusedTemplateNotServedFromDir(t *testing.T) {
	dir := t.TempDir()
	tdir := filepath.Join(dir, "templates")
	require.NoError(t, os.Mkdir(tdir, 0o755))
	writeFile(t, filepath.Join(tdir, "bucket.yaml"), bucketYAML)
	writeFile(t, filepath.Join(tdir, "other.yaml"), templateYAML("other"))
	tmpl := filepath.Join(dir, "bucket.yaml")
	writeFile(t, tmpl, bucketYAML)
	profile := filepath.Join(dir, "profile.yaml")
	writeFile(t, profile, bucketProfile(tmpl, "cluster-c"))

	ml, err := loadMergedTemplates(app.NewProfileLoader(), true, true, tdir, profile)
	require.NoError(t, err)
	templates, sources, missing := ml.templates, ml.sources, ml.missing
	require.Len(t, templates, 1)
	assert.Equal(t, "other", templates[0].Metadata.Name)
	assert.NotContains(t, sources, "bucket")
	assert.Contains(t, missing[tmpl], "invalid deployment profiles")
}

// keptYAML is a template the failing profile pins validly: it stays.
const keptYAML = `apiVersion: v1
kind: ClaimTemplate
metadata:
  name: kept
spec:
  type: test
  source: oci://example/kept
  parameters:
    - name: cluster
      type: string
      default: cluster-a
      enum: [cluster-a, cluster-b]
`

// An entry with deployment profiles that fails for any reason never lets
// another copy of its template be served without them (#180 review): not
// from the templates dir, not from a second profile. When the name can be
// read (typo in the entry, invalid embedded profiles) only that name is
// refused; when it was never known (first fetch failed, local file
// missing) only templates with deployment profiles are served.
func TestFailedDeploymentEntryIsFailClosed(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	shortFetch(t)

	pins := "    profiles:\n      - roles: [developer]\n        parameters:\n          cluster: {enum: [cluster-a], default: cluster-a}\n"
	for _, tc := range []struct {
		name  string
		entry func(dir string) string // the failing entry of profile A
		want  []string
	}{
		{"typo in the entry", func(dir string) string {
			p := filepath.Join(dir, "a-bucket.yaml")
			writeFile(t, p, bucketYAML)
			return "  - source: " + p + "\n    profiles:\n      - roles: [developer]\n        paramters:\n          cluster: {enum: [cluster-a]}\n"
		}, []string{"kept", "other"}},
		{"invalid embedded profiles", func(dir string) string {
			p := filepath.Join(dir, "a-bucket.yaml")
			writeFile(t, p, strings.Replace(bucketYAML, "cluster: {enum: [cluster-a, cluster-b]}", "cluster: {enum: [cluster-z]}", 1))
			return "  - source: " + p + "\n" + pins
		}, []string{"kept", "other"}},
		{"first fetch fails", func(string) string {
			return "  - source: " + gone.URL + "/bucket.yaml\n" + pins
		}, []string{"kept"}},
		{"local file missing", func(dir string) string {
			return "  - source: " + filepath.Join(dir, "absent.yaml") + "\n" + pins
		}, []string{"kept"}},
	} {
		for _, copyIn := range []string{"dir", "profile"} {
			t.Run(tc.name+"/copy in "+copyIn, func(t *testing.T) {
				dir := t.TempDir()
				tdir := filepath.Join(dir, "templates")
				require.NoError(t, os.Mkdir(tdir, 0o755))
				kept := filepath.Join(dir, "kept.yaml")
				writeFile(t, kept, keptYAML)
				profileA := filepath.Join(dir, "a.yaml")
				writeFile(t, profileA, "templates:\n"+tc.entry(dir)+"  - source: "+kept+"\n"+pins)

				profiles := profileA
				if copyIn == "dir" {
					writeFile(t, filepath.Join(tdir, "bucket.yaml"), bucketYAML)
					writeFile(t, filepath.Join(tdir, "other.yaml"), templateYAML("other"))
				} else {
					b, o := filepath.Join(dir, "b-bucket.yaml"), filepath.Join(dir, "b-other.yaml")
					writeFile(t, b, bucketYAML)
					writeFile(t, o, templateYAML("other"))
					profileB := filepath.Join(dir, "b.yaml")
					writeFile(t, profileB, "templates:\n  - "+b+"\n  - "+o+"\n")
					profiles = profileA + ":" + profileB
				}

				ml, err := loadMergedTemplates(app.NewProfileLoader(), true, copyIn == "dir", tdir, profiles)
				require.NoError(t, err)
				templates, sources, missing := ml.templates, ml.sources, ml.missing
				got := []string{}
				for _, tm := range templates {
					got = append(got, tm.Metadata.Name)
				}
				slices.Sort(got)
				assert.Equal(t, tc.want, got)
				assert.NotContains(t, sources, "bucket")
				assert.Len(t, missing, 1)
			})
		}
	}
}

// A template refused in profile A is not served from profile B either,
// even when B pins it validly: a refused name is served from no source.
func TestRefusedInOneProfileServedInNone(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "bucket.yaml")
	writeFile(t, tmpl, bucketYAML)
	a, b := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")
	writeFile(t, a, bucketProfile(tmpl, "cluster-c"))
	writeFile(t, b, bucketProfile(tmpl, "cluster-b"))
	for _, order := range []string{a + ":" + b, b + ":" + a} {
		ml, err := loadMergedTemplates(app.NewProfileLoader(), true, false, "", order)
		require.NoError(t, err)
		templates, missing := ml.templates, ml.missing
		assert.Empty(t, templates, order)
		assert.Contains(t, missing[tmpl], "invalid deployment profiles")
	}
}

// The pinned copy wins over an unpinned one, whatever the order: a later
// profile (deploy.yaml:base.yaml and base.yaml:deploy.yaml) or a plain entry
// next to the object entry in one file (#181 review).
func TestPinnedCopyWins(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "bucket.yaml")
	writeFile(t, tmpl, bucketYAML)
	object := "  - source: " + tmpl + "\n    profiles:\n      - roles: [developer]\n        parameters:\n          cluster: {enum: [cluster-b], default: cluster-b}\n"
	plain := "  - " + tmpl + "\n"
	deploy, base := filepath.Join(dir, "deploy.yaml"), filepath.Join(dir, "base.yaml")
	writeFile(t, deploy, "templates:\n"+object)
	writeFile(t, base, "templates:\n"+plain)
	objPlain, plainObj := filepath.Join(dir, "op.yaml"), filepath.Join(dir, "po.yaml")
	writeFile(t, objPlain, "templates:\n"+object+plain)
	writeFile(t, plainObj, "templates:\n"+plain+object)

	for _, profiles := range []string{deploy + ":" + base, base + ":" + deploy, objPlain, plainObj} {
		ml, err := loadMergedTemplates(app.NewProfileLoader(), true, false, "", profiles)
		require.NoError(t, err)
		require.Len(t, ml.templates, 1, profiles)
		b := ml.templates[0]
		assert.True(t, b.DeploymentProfiles, profiles)
		assert.Equal(t, []string{"cluster-b"}, b.ProfileFor([]string{"developer"}).Parameters["cluster"].Enum, profiles)
		assert.Equal(t, tmpl, ml.sources["bucket"])
		assert.Empty(t, ml.withheld)
	}
}

// Two copies with different deployment profiles: the name is refused, in
// either order, and /health would list it as withheld; equal ones serve.
func TestDifferentPinsRefused(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "bucket.yaml")
	writeFile(t, tmpl, bucketYAML)
	a, b, c := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml"), filepath.Join(dir, "c.yaml")
	writeFile(t, a, bucketProfile(tmpl, "cluster-a"))
	writeFile(t, b, bucketProfile(tmpl, "cluster-b"))
	writeFile(t, c, bucketProfile(tmpl, "cluster-a"))
	for _, order := range []string{a + ":" + b, b + ":" + a} {
		ml, err := loadMergedTemplates(app.NewProfileLoader(), true, false, "", order)
		require.NoError(t, err)
		assert.Empty(t, ml.templates, order)
		require.Contains(t, ml.withheld, "bucket")
		assert.Equal(t, app.WithheldRefused, ml.withheld["bucket"].Reason)
		assert.Contains(t, ml.withheld["bucket"].Detail, "different deployment profiles")
	}
	ml, err := loadMergedTemplates(app.NewProfileLoader(), true, false, "", a+":"+c)
	require.NoError(t, err)
	assert.Len(t, ml.templates, 1)
}

// withheld says why: refused by name, or unresolved.
func TestWithheldReasons(t *testing.T) {
	dir := t.TempDir()
	tdir := filepath.Join(dir, "templates")
	require.NoError(t, os.Mkdir(tdir, 0o755))
	writeFile(t, filepath.Join(tdir, "other.yaml"), templateYAML("other"))
	pins := "    profiles:\n      - roles: [developer]\n        parameters:\n          cluster: {enum: [cluster-a], default: cluster-a}\n"
	absent := filepath.Join(dir, "absent.yaml")

	profile := filepath.Join(dir, "p.yaml")
	writeFile(t, profile, "templates:\n  - source: "+absent+"\n"+pins)
	ml, err := loadMergedTemplates(app.NewProfileLoader(), true, true, tdir, profile)
	require.NoError(t, err)
	assert.Empty(t, ml.templates)
	assert.Equal(t, app.WithheldUnresolved, ml.withheld["other"].Reason)
	assert.Contains(t, ml.withheld["other"].Detail, absent)

	// with name, after the source was read once: only that name, the rest
	// serves
	writeFile(t, filepath.Join(tdir, "bucket.yaml"), bucketYAML)
	src := filepath.Join(dir, "src-bucket.yaml")
	writeFile(t, src, bucketYAML)
	writeFile(t, profile, "templates:\n  - source: "+src+"\n    name: bucket\n"+pins)
	loader := app.NewProfileLoader()
	_, err = loadMergedTemplates(loader, true, true, tdir, profile)
	require.NoError(t, err)
	require.NoError(t, os.Remove(src))
	ml, err = loadMergedTemplates(loader, true, true, tdir, profile)
	require.NoError(t, err)
	require.Len(t, ml.templates, 1)
	assert.Equal(t, "other", ml.templates[0].Metadata.Name)
	assert.Equal(t, app.WithheldRefused, ml.withheld["bucket"].Reason)
	assert.NotContains(t, ml.withheld, "other")
}

// A typo in name: while the source has never loaded (404 since start) does
// not let the real template through from the templates dir (#181 review).
func TestNameTypoDuringFirstOutage(t *testing.T) {
	shortFetch(t)
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	dir := t.TempDir()
	tdir := filepath.Join(dir, "templates")
	require.NoError(t, os.Mkdir(tdir, 0o755))
	writeFile(t, filepath.Join(tdir, "bucket.yaml"), bucketYAML)
	profile := filepath.Join(dir, "p.yaml")
	writeFile(t, profile, "templates:\n  - source: "+gone.URL+"/bucket.yaml\n    name: buckett\n    profiles:\n      - roles: [developer]\n        parameters:\n          cluster: {enum: [cluster-a], default: cluster-a}\n")

	ml, err := loadMergedTemplates(app.NewProfileLoader(), true, true, tdir, profile)
	require.NoError(t, err)
	assert.Empty(t, ml.templates, "bucket is not served")
	assert.Equal(t, app.WithheldUnresolved, ml.withheld["bucket"].Reason)
}
