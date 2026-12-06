package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"gopkg.in/yaml.v3"
)

// profiledTemplateYAML is a template with its own spec.profiles: developers
// get size small or medium.
const profiledTemplateYAML = `apiVersion: v1
kind: ClaimTemplate
metadata:
  name: bucket
spec:
  type: test
  source: oci://example/bucket
  orderRoles: [developer, ops]
  parameters:
    - name: size
      type: string
      default: small
      enum: [small, medium, large]
    - name: cluster
      type: string
      default: cluster-a
      enum: [cluster-a, cluster-b]
    - name: path
      type: string
  profiles:
    - roles: [developer]
      parameters:
        size: {enum: [small, medium]}
`

// writeTemplate writes content to a template file in dir and returns its path.
func writeTemplate(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

// writeProfile writes a profile file with the given body in dir.
func writeProfile(t *testing.T, dir, body string) string {
	t.Helper()
	return writeTemplate(t, dir, "profile.yaml", body)
}

func byName(ts []*claimtemplate.ClaimTemplate) map[string]*claimtemplate.ClaimTemplate {
	out := make(map[string]*claimtemplate.ClaimTemplate, len(ts))
	for _, tm := range ts {
		out[tm.Metadata.Name] = tm
	}
	return out
}

func TestTemplateEntryUnmarshal(t *testing.T) {
	var p profileYAML
	require.NoError(t, yaml.Unmarshal([]byte(`
templates:
  - plain.yaml
  - "  spaced.yaml  "
  - source: object.yaml
    profiles:
      - roles: [developer]
        parameters:
          size: {enum: [small]}
  - source: typo.yaml
    profile:
      - roles: [developer]
  - source: limit-typo.yaml
    profiles:
      - roles: [developer]
        parameters:
          size: {enumm: [small]}
  - profiles: []
  - [a, b]
  - ""
`), &p))
	entries := profileEntries(&p)
	require.Len(t, entries, 7)

	assert.Equal(t, TemplateEntry{Source: "plain.yaml"}, entries[0])
	assert.Equal(t, TemplateEntry{Source: "spaced.yaml"}, entries[1])

	assert.Equal(t, "object.yaml", entries[2].Source)
	require.NoError(t, entries[2].Err)
	require.Len(t, entries[2].Profiles, 1)
	assert.Equal(t, []string{"developer"}, entries[2].Profiles[0].Roles)
	assert.Equal(t, []string{"small"}, entries[2].Profiles[0].Parameters["size"].Enum)

	// an unknown key, also deep inside a limit, is an error of the entry,
	// never a silently dropped profile
	assert.Equal(t, "typo.yaml", entries[3].Source)
	require.Error(t, entries[3].Err)
	assert.Contains(t, entries[3].Err.Error(), "profile")
	assert.Equal(t, "limit-typo.yaml", entries[4].Source)
	require.Error(t, entries[4].Err)
	assert.Contains(t, entries[4].Err.Error(), "enumm")

	assert.ErrorContains(t, entries[5].Err, "source is missing")
	assert.Error(t, entries[6].Err)
	assert.Equal(t, "templates[6]", entries[6].key(6))
}

// Plain string entries load as before: the template keeps its own
// spec.profiles and is not marked as having deployment profiles.
func TestProfileStringEntriesUnchanged(t *testing.T) {
	dir := t.TempDir()
	tmpl := writeTemplate(t, dir, "bucket.yaml", profiledTemplateYAML)
	res, err := LoadProfileWithFunctions(writeProfile(t, dir, "templates:\n  - "+tmpl+"\n"))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	got := res.Templates[0]
	assert.False(t, got.DeploymentProfiles)
	require.Len(t, got.Spec.Profiles, 1)
	assert.Equal(t, []string{"small", "medium"}, got.Spec.Profiles[0].Parameters["size"].Enum)
	assert.Empty(t, res.Missing)
	assert.Empty(t, res.Refused)
	assert.Equal(t, []string{tmpl}, res.Sources)
}

// Deployment profiles replace the template's own spec.profiles: the
// template's developer profile (size small|medium) is gone, only the
// deployment's apply. An object entry without profiles keeps the
// template's own.
func TestProfileObjectEntryReplacesProfiles(t *testing.T) {
	dir := t.TempDir()
	tmpl := writeTemplate(t, dir, "bucket.yaml", profiledTemplateYAML)
	plain := writeTemplate(t, dir, "plain.yaml", templateYAMLNamed("plain"))
	res, err := LoadProfileWithFunctions(writeProfile(t, dir, `templates:
  - source: `+tmpl+`
    profiles:
      - roles: [ops]
        parameters:
          cluster: {enum: [cluster-b], default: cluster-b}
          path: {pattern: "^orders/ops-[a-z0-9-]+\\.yaml$"}
  - source: `+plain+`
`))
	require.NoError(t, err)
	require.Empty(t, res.Missing)
	got := byName(res.Templates)
	require.Len(t, got, 2)

	b := got["bucket"]
	assert.True(t, b.DeploymentProfiles)
	require.Len(t, b.Spec.Profiles, 1)
	assert.Equal(t, []string{"ops"}, b.Spec.Profiles[0].Roles)
	assert.Nil(t, b.ProfileFor([]string{"developer"}), "the template's own developer profile is replaced")
	pr := b.ProfileFor([]string{"ops"})
	require.NotNil(t, pr)
	assert.Equal(t, []string{"cluster-b"}, pr.Parameters["cluster"].Enum)
	assert.Equal(t, `^orders/ops-[a-z0-9-]+\.yaml$`, pr.Parameters["path"].Pattern)

	assert.False(t, got["plain"].DeploymentProfiles)
}

// Invalid deployment profiles make the entry fail like a failed fetch: not
// served, reported in Missing (and Refused by name); the other entries
// load. Never the template without the profiles.
func TestProfileObjectEntryInvalidProfiles(t *testing.T) {
	dir := t.TempDir()
	tmpl := writeTemplate(t, dir, "bucket.yaml", profiledTemplateYAML)
	plain := writeTemplate(t, dir, "plain.yaml", templateYAMLNamed("plain"))
	for name, profiles := range map[string]string{
		"unknown parameter": `
      - roles: [ops]
        parameters:
          region: {enum: [eu]}`,
		"widens the enum": `
      - roles: [ops]
        parameters:
          cluster: {enum: [cluster-c]}`,
		"no roles": `
      - parameters:
          size: {enum: [small]}`,
		"unknown key": `
      - roles: [ops]
        paramters:
          size: {enum: [small]}`,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := LoadProfileWithFunctions(writeProfile(t, dir, "templates:\n  - source: "+tmpl+"\n    profiles:"+profiles+"\n  - "+plain+"\n"))
			require.NoError(t, err, "one bad entry does not fail the profile")
			assert.Equal(t, []string{"plain"}, names(res.Templates))
			require.Contains(t, res.Missing, tmpl)
			assert.Equal(t, []string{plain}, res.Sources)
			if name != "unknown key" {
				assert.Contains(t, res.Missing[tmpl], "invalid deployment profiles")
				assert.Contains(t, res.Refused, "bucket")
			} else {
				assert.Contains(t, res.Missing[tmpl], "invalid template entry")
			}
		})
	}
}

// The object form works for remote entries too, and the deployment
// profiles also apply to a template served from its last good content.
func TestProfileObjectEntryRemote(t *testing.T) {
	shortRetry(t, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(profiledTemplateYAML))
	}))
	defer srv.Close()
	dir := t.TempDir()
	res, err := LoadProfileWithFunctions(writeProfile(t, dir, `templates:
  - source: `+srv.URL+`/bucket.yaml
    profiles:
      - roles: ["*"]
        parameters:
          size: {fixed: small}
`))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.True(t, res.Templates[0].DeploymentProfiles)
	assert.Equal(t, "small", res.Templates[0].ProfileFor([]string{"anyone"}).Parameters["size"].Fixed)
}

func names(ts []*claimtemplate.ClaimTemplate) []string {
	out := []string{}
	for _, tm := range ts {
		out = append(out, tm.Metadata.Name)
	}
	return out
}

// templateYAMLNamed is a minimal valid template named name.
func templateYAMLNamed(name string) string {
	return "apiVersion: v1\nkind: ClaimTemplate\nmetadata:\n  name: " + name + "\nspec:\n  type: test\n  source: oci://example/x\n"
}
