package cmd

import (
	"os"
	"path/filepath"
	"slices"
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

	templates, _, sources, missing, _, err := loadMergedTemplates(app.NewProfileLoader(), true, true, tdir, profile)
	require.NoError(t, err)
	require.Len(t, templates, 1)
	assert.Equal(t, "other", templates[0].Metadata.Name)
	assert.NotContains(t, sources, "bucket")
	assert.Contains(t, missing[tmpl], "invalid deployment profiles")
}
