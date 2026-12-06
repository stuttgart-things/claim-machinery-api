package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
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

	assert.Equal(t, TemplateEntry{Source: "plain.yaml", Line: 3}, entries[0])
	assert.Equal(t, TemplateEntry{Source: "spaced.yaml", Line: 4}, entries[1])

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

	assert.ErrorContains(t, entries[5].Err, "(line 18): source is missing")
	assert.Error(t, entries[6].Err)
	assert.Equal(t, "template entry at line 19", entries[6].key())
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

// The object form works for remote entries too (the last-good case is
// TestDeploymentProfilesOnStaleTemplate).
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

// The misspelled list key "tenplates" takes the object form as well.
func TestProfileObjectEntryTenplates(t *testing.T) {
	dir := t.TempDir()
	tmpl := writeTemplate(t, dir, "bucket.yaml", profiledTemplateYAML)
	res, err := LoadProfileWithFunctions(writeProfile(t, dir, "tenplates:\n  - source: "+tmpl+"\n    profiles:\n      - roles: [ops]\n        parameters:\n          size: {enum: [large], default: large}\n"))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.True(t, res.Templates[0].DeploymentProfiles)
	assert.Equal(t, []string{"ops"}, res.Templates[0].Spec.Profiles[0].Roles)
}

// A remote template served from its last good content keeps its
// deployment profiles; when the profiles turn invalid meanwhile, it is
// refused by the name of its last good content, not served unpinned.
func TestDeploymentProfilesOnStaleTemplate(t *testing.T) {
	shortRetry(t, 1)
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(profiledTemplateYAML))
	}))
	defer srv.Close()
	u := srv.URL + "/bucket.yaml"
	dir := t.TempDir()
	profile := func(pin string) string {
		return writeProfile(t, dir, "templates:\n  - source: "+u+"\n    profiles:\n      - roles: [ops]\n        parameters:\n          cluster: {enum: ["+pin+"], default: "+pin+"}\n")
	}
	l := NewProfileLoader()
	res, err := l.LoadMultipleProfiles(profile("cluster-b"), true)
	require.NoError(t, err)
	require.Len(t, res[0].Templates, 1)

	// the URL fails: last good content, still with the deployment profiles
	down.Store(true)
	res, err = l.LoadMultipleProfiles(profile("cluster-b"), true)
	require.NoError(t, err)
	require.Len(t, res[0].Templates, 1)
	b := res[0].Templates[0]
	assert.True(t, b.DeploymentProfiles)
	assert.Equal(t, []string{"cluster-b"}, b.ProfileFor([]string{"ops"}).Parameters["cluster"].Enum)
	assert.Contains(t, res[0].Stale, u)

	// the profiles turn invalid while the URL still fails: refused by name
	res, err = l.LoadMultipleProfiles(profile("cluster-c"), true)
	require.NoError(t, err)
	assert.Empty(t, res[0].Templates)
	assert.Contains(t, res[0].Missing[u], "invalid deployment profiles")
	assert.Contains(t, res[0].Refused, "bucket")
	assert.Empty(t, res[0].Unresolved)
}

// An entry with deployment profiles that failed after its source loaded
// once refuses the remembered name, not every template.
func TestFailedEntryRefusesRememberedName(t *testing.T) {
	dir := t.TempDir()
	tmpl := writeTemplate(t, dir, "bucket.yaml", profiledTemplateYAML)
	profile := writeProfile(t, dir, "templates:\n  - source: "+tmpl+"\n    profiles:\n      - roles: [ops]\n        parameters:\n          size: {enum: [large], default: large}\n")
	l := NewProfileLoader()
	_, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)

	require.NoError(t, os.Remove(tmpl))
	res, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	assert.Contains(t, res[0].Refused, "bucket")
	assert.Empty(t, res[0].Unresolved)

	// a fresh loader never knew the name: unresolved
	res, err = NewProfileLoader().LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	assert.Empty(t, res[0].Refused)
	assert.Contains(t, res[0].Unresolved, tmpl)
	assert.Contains(t, res[0].Missing[tmpl], "template name unknown")
}

// FilterRefused: a refused name goes from every source; while an entry is
// unresolved only templates with deployment profiles stay.
func TestFilterRefused(t *testing.T) {
	mk := func(name string, dp bool) *claimtemplate.ClaimTemplate {
		return &claimtemplate.ClaimTemplate{Metadata: claimtemplate.ClaimTemplateMetadata{Name: name}, DeploymentProfiles: dp}
	}
	all := []*claimtemplate.ClaimTemplate{mk("a", false), mk("b", true), mk("c", false)}
	kept, withheld := FilterRefused(all, []*ProfileResult{{Refused: map[string]string{"a": "x"}}})
	assert.Equal(t, []string{"b", "c"}, names(kept))
	assert.Equal(t, map[string]WithheldTemplate{"a": {Reason: WithheldRefused, Detail: "x"}}, withheld)

	kept, withheld = FilterRefused(all, []*ProfileResult{{}, {Unresolved: map[string]string{"u": "x"}}})
	assert.Equal(t, []string{"b"}, names(kept))
	require.Len(t, withheld, 2)
	assert.Equal(t, WithheldUnresolved, withheld["a"].Reason)
	assert.Contains(t, withheld["c"].Detail, "u")

	kept, withheld = FilterRefused(all, nil)
	assert.Len(t, kept, 3)
	assert.Empty(t, withheld)
}

// MergeTemplate: a pinned copy is never replaced by an unpinned one;
// pinned copies that differ conflict; equal ones merge.
func TestMergeTemplate(t *testing.T) {
	pinned := func(enum ...string) *claimtemplate.ClaimTemplate {
		return &claimtemplate.ClaimTemplate{Metadata: claimtemplate.ClaimTemplateMetadata{Name: "x"}, DeploymentProfiles: true,
			Spec: claimtemplate.ClaimTemplateSpec{Profiles: []claimtemplate.RoleProfile{{Roles: []string{"r"}, Parameters: map[string]claimtemplate.ParameterLimit{"p": {Enum: enum}}}}}}
	}
	plain := &claimtemplate.ClaimTemplate{Metadata: claimtemplate.ClaimTemplateMetadata{Name: "x"}}

	m := map[string]*claimtemplate.ClaimTemplate{}
	taken, conflict := MergeTemplate(m, plain)
	assert.True(t, taken)
	assert.Empty(t, conflict)
	a := pinned("a")
	taken, _ = MergeTemplate(m, a)
	assert.True(t, taken, "pinned replaces plain")
	taken, conflict = MergeTemplate(m, plain)
	assert.False(t, taken, "plain never replaces pinned")
	assert.Empty(t, conflict)
	assert.Same(t, a, m["x"])
	taken, conflict = MergeTemplate(m, pinned("a"))
	assert.True(t, taken)
	assert.Empty(t, conflict, "equal pins merge")
	taken, conflict = MergeTemplate(m, pinned("b"))
	assert.False(t, taken)
	assert.Contains(t, conflict, "different deployment profiles")
}

// The object form's name: a failed entry refuses only that name (never
// unresolved); a template with another name is refused, both names.
func TestEntryName(t *testing.T) {
	dir := t.TempDir()
	tmpl := writeTemplate(t, dir, "bucket.yaml", profiledTemplateYAML)
	pins := "    profiles:\n      - roles: [ops]\n        parameters:\n          size: {enum: [large], default: large}\n"

	// never read: the name is refused, and the entry is unresolved too (the
	// name may be a typo)
	res, err := LoadProfileWithFunctions(writeProfile(t, dir, "templates:\n  - source: "+filepath.Join(dir, "absent.yaml")+"\n    name: bucket\n"+pins))
	require.NoError(t, err)
	assert.Contains(t, res.Refused, "bucket")
	assert.NotEmpty(t, res.Unresolved)

	res, err = LoadProfileWithFunctions(writeProfile(t, dir, "templates:\n  - source: "+tmpl+"\n    name: other\n"+pins))
	require.NoError(t, err)
	assert.Empty(t, res.Templates)
	assert.Contains(t, res.Refused, "other")
	assert.Contains(t, res.Refused, "bucket")
	assert.Contains(t, res.Missing[tmpl], "does not have the name the entry declares")

	res, err = LoadProfileWithFunctions(writeProfile(t, dir, "templates:\n  - source: "+tmpl+"\n    name: bucket\n"+pins))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.True(t, res.Templates[0].DeploymentProfiles)

	// read once: a later failure refuses the declared and the read name,
	// and is not unresolved
	l := NewProfileLoader()
	profile := writeProfile(t, dir, "templates:\n  - source: "+tmpl+"\n    name: bucket\n"+pins)
	_, err = l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.NoError(t, os.Remove(tmpl))
	rs, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	assert.Contains(t, rs[0].Refused, "bucket")
	assert.Empty(t, rs[0].Unresolved)

	// a typo next to the name, never read: the name and unresolved
	res, err = LoadProfileWithFunctions(writeProfile(t, dir, "templates:\n  - source: "+filepath.Join(dir, "absent.yaml")+"\n    name: bucket\n    profile: []\n"))
	require.NoError(t, err)
	assert.Contains(t, res.Refused, "bucket")
	assert.NotEmpty(t, res.Unresolved)
}
