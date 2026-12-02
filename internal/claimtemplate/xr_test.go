package claimtemplate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckXR(t *testing.T) {
	for name, tc := range map[string]struct {
		xr   *XRType
		want string
	}{
		"unset":         {nil, ""},
		"complete":      {&XRType{APIVersion: "storage.example.com/v1alpha1", Kind: "Bucket"}, ""},
		"no kind":       {&XRType{APIVersion: "storage.example.com/v1alpha1"}, "needs apiVersion and kind"},
		"no apiVersion": {&XRType{Kind: "Bucket"}, "needs apiVersion and kind"},
		"no group":      {&XRType{APIVersion: "v1", Kind: "Bucket"}, "want group/version"},
		"too many":      {&XRType{APIVersion: "a/b/c", Kind: "Bucket"}, "want group/version"},
	} {
		t.Run(name, func(t *testing.T) {
			got := (&ClaimTemplate{Spec: ClaimTemplateSpec{XR: tc.xr}}).CheckXR()
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadRefusesIncompleteXR(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.yaml")
	write := func(xr string) {
		body := "apiVersion: resources.stuttgart-things.com/v1alpha1\nkind: ClaimTemplate\nmetadata:\n  name: xr-load\nspec:\n  type: x\n  source: oci://example/x\n" + xr + "  parameters: []\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("  xr:\n    kind: Bucket\n")
	if _, err := LoadClaimTemplate(path); err == nil || !strings.Contains(err.Error(), "spec.xr") {
		t.Fatalf("incomplete spec.xr loaded: %v", err)
	}
	if Invalid()["xr-load"] == "" {
		t.Error("not in Invalid()")
	}
	write("  xr:\n    apiVersion: storage.example.com/v1alpha1\n    kind: Bucket\n")
	tmpl, err := LoadClaimTemplate(path)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.Spec.XR == nil || tmpl.Spec.XR.Kind != "Bucket" || tmpl.Spec.XR.APIVersion != "storage.example.com/v1alpha1" {
		t.Errorf("%+v", tmpl.Spec.XR)
	}
	if Invalid()["xr-load"] != "" {
		t.Error("still in Invalid()")
	}
}

const (
	vmDoc = `apiVersion: compute.example.com/v1alpha1
kind: VM
metadata:
  name: web1
  annotations:
    stuttgart-things.com/source-path: orders/web1.yaml
`
	cmDoc = `apiVersion: v1
kind: ConfigMap
metadata:
  name: extra
`
)

func TestRenderedXR(t *testing.T) {
	for name, tc := range map[string]struct {
		rendered string
		want     XRType
		wantErr  bool
	}{
		"one":                   {vmDoc, XRType{"compute.example.com/v1alpha1", "VM"}, false},
		"source-path wins":      {cmDoc + "---\n" + vmDoc, XRType{"compute.example.com/v1alpha1", "VM"}, false},
		"else the first object": {"---\n" + cmDoc + "---\n" + strings.Replace(vmDoc, "    stuttgart-things.com/source-path: orders/web1.yaml\n", "    x: y\n", 1), XRType{"v1", "ConfigMap"}, false},
		"empty":                 {"", XRType{}, true},
		"not YAML":              {"a: [", XRType{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := RenderedXR(tc.rendered)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err %v", err)
			}
			if got != tc.want {
				t.Errorf("got %v", got)
			}
		})
	}
}

func TestCheckRenderedXR(t *testing.T) {
	tmpl := &ClaimTemplate{Metadata: ClaimTemplateMetadata{Name: "vm"}}
	if err := tmpl.CheckRenderedXR(cmDoc); err != nil {
		t.Errorf("no spec.xr: %v", err)
	}
	tmpl.Spec.XR = &XRType{APIVersion: "compute.example.com/v1alpha1", Kind: "VM"}
	if err := tmpl.CheckRenderedXR(cmDoc + "---\n" + vmDoc); err != nil {
		t.Errorf("match: %v", err)
	}
	var me *XRMismatchError
	for _, r := range []string{
		strings.Replace(vmDoc, "kind: VM", "kind: OtherVM", 1),
		strings.Replace(vmDoc, "v1alpha1", "v1beta1", 1),
	} {
		if err := tmpl.CheckRenderedXR(r); !errors.As(err, &me) {
			t.Errorf("mismatch accepted: %v", err)
		}
	}
	if err := tmpl.CheckRenderedXR(""); err == nil {
		t.Error("empty render accepted")
	}
}
