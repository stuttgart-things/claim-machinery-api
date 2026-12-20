package claimtemplate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckChangeable(t *testing.T) {
	for name, tc := range map[string]struct {
		spec ClaimTemplateSpec
		want []string
	}{
		"none": {ClaimTemplateSpec{Parameters: []Parameter{{Name: "size"}}}, nil},
		"plain": {ClaimTemplateSpec{Parameters: []Parameter{
			{Name: "size", Changeable: true, Enum: []string{"small", "large"}},
		}}, nil},
		"identity": {ClaimTemplateSpec{Parameters: []Parameter{
			{Name: "owner", Changeable: true, Identity: IdentityOwner},
		}}, []string{"parameter owner: changeable cannot be combined with identity: owner"}},
		"secret": {ClaimTemplateSpec{Secrets: []SecretTemplate{
			{Name: "creds", Parameters: []Parameter{{Name: "password", Changeable: true}}},
		}}, []string{"secret creds, key password: secret keys cannot be changeable"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := (&ClaimTemplate{Spec: tc.spec}).CheckChangeable()
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestChangeableParameters(t *testing.T) {
	tmpl := &ClaimTemplate{Spec: ClaimTemplateSpec{Parameters: []Parameter{
		{Name: "name"}, {Name: "size", Changeable: true}, {Name: "disk", Changeable: true},
	}}}
	assert.Equal(t, []string{"size", "disk"}, tmpl.ChangeableParameters())
}

func TestLoadChangeable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	ok := write("ok.yaml", `apiVersion: resources.stuttgart-things.com/v1alpha1
kind: ClaimTemplate
metadata:
  name: changeable-ok
spec:
  type: vm
  source: oci://example/vm
  parameters:
    - name: size
      title: Size
      type: string
      enum: [small, large]
      changeable: true
`)
	tmpl, err := LoadClaimTemplate(ok)
	require.NoError(t, err)
	assert.True(t, tmpl.Spec.Parameters[0].Changeable)

	bad := write("bad.yaml", `apiVersion: resources.stuttgart-things.com/v1alpha1
kind: ClaimTemplate
metadata:
  name: changeable-bad
spec:
  type: vm
  source: oci://example/vm
  parameters:
    - name: owner
      title: Owner
      type: string
      identity: owner
      changeable: true
`)
	_, err = LoadClaimTemplate(bad)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "changeable cannot be combined with identity"), err.Error())
}
