package claimtemplate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		usage string
		want  string
	}{
		"unset":   {"", ""},
		"blank":   {"  \n", ""},
		"text":    {"# Use it\n\nkubectl get ns", ""},
		"all":     {"{{ .order.id }} {{ .order.pr }} {{ .params.name }} {{ .xr.kind }} {{ index .live \"IP\" }} {{ .cluster.name }}", ""},
		"blocks":  {"{{ if .live.Ready }}ok{{ else }}{{ .order.phase }}{{ end }}{{ with .xr }}{{ .namespace }}{{ end }}{{ range $k, $v := .params }}{{ $k }}={{ $v }} {{ .x }}{{ end }}", ""},
		"dollar":  {"{{ with .xr }}{{ $.cluster.name }}{{ end }}", ""},
		"builtin": {"{{ printf \"%s\" .params.name | len }}", ""},
		"parse":   {"{{ .params.name ", "spec.usage"},
		"func":    {"{{ lookup .params.name }}", "function \"lookup\" not defined"},
		"unknown": {"{{ .foo }}", "unknown placeholder(s) .foo"},
		"in if":   {"{{ if .secret }}x{{ end }}", ".secret"},
		"in pipe": {"{{ .params.name | printf \"%s %s\" .Name }}", ".Name"},
		"range":   {"{{ range .items }}{{ . }}{{ end }}", ".items"},
		"with $":  {"{{ with .xr }}{{ $.bad }}{{ end }}", ".bad"},
		"else":    {"{{ with .xr }}{{ .kind }}{{ else }}{{ .nope }}{{ end }}", ".nope"},
		"two":     {"{{ .a }}{{ .b }}{{ .a }}", ".a, .b"},
	} {
		t.Run(name, func(t *testing.T) {
			got := (&ClaimTemplate{Spec: ClaimTemplateSpec{Usage: tc.usage}}).CheckUsage()
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// spec.platformUsage is checked like spec.usage (#200); problems name the
// field, both are reported when both are wrong.
func TestCheckPlatformUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		usage, platform string
		want            []string
	}{
		"unset":    {"", "", nil},
		"valid":    {"{{ .params.name }}", "kubectl get {{ .xr.kind }} {{ .xr.name }} on {{ $.cluster.name }}", nil},
		"parse":    {"", "{{ .xr.name ", []string{"spec.platformUsage:"}},
		"func":     {"", "{{ lookup .xr }}", []string{"spec.platformUsage:", "function \"lookup\" not defined"}},
		"unknown":  {"", "{{ .composition }}", []string{"spec.platformUsage: unknown placeholder(s) .composition"}},
		"user ok":  {"{{ .foo }}", "{{ .xr.kind }}", []string{"spec.usage: unknown placeholder(s) .foo"}},
		"both bad": {"{{ .foo }}", "{{ .bar }}", []string{"spec.usage: unknown placeholder(s) .foo", "; spec.platformUsage: unknown placeholder(s) .bar"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := (&ClaimTemplate{Spec: ClaimTemplateSpec{Usage: tc.usage, PlatformUsage: tc.platform}}).CheckUsage()
			if (len(tc.want) == 0) != (got == "") {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("got %q, want %q", got, w)
				}
			}
			if tc.platform != "" && tc.usage == "" && strings.Contains(got, "spec.usage") {
				t.Errorf("names spec.usage: %q", got)
			}
		})
	}
}

func TestLoadRefusesBadPlatformUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.yaml")
	write := func(platform string) {
		body := "apiVersion: resources.stuttgart-things.com/v1alpha1\nkind: ClaimTemplate\nmetadata:\n  name: platform-usage-load\nspec:\n  type: x\n  source: oci://example/x\n  usage: \"{{ .params.name }}\"\n  platformUsage: " + platform + "\n  parameters: []\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`"{{ .foo }}"`)
	if _, err := LoadClaimTemplate(path); err == nil || !strings.Contains(err.Error(), "spec.platformUsage") {
		t.Fatalf("unknown placeholder loaded: %v", err)
	}
	if !strings.Contains(Invalid()["platform-usage-load"], "spec.platformUsage") {
		t.Errorf("not in Invalid(): %q", Invalid()["platform-usage-load"])
	}
	write(`"{{ .xr.name "`)
	if _, err := LoadClaimTemplate(path); err == nil || !strings.Contains(err.Error(), "spec.platformUsage") {
		t.Fatalf("parse error loaded: %v", err)
	}
	write(`"kubectl get {{ .xr.kind }} {{ .xr.name }}"`)
	tmpl, err := LoadClaimTemplate(path)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.Spec.PlatformUsage != "kubectl get {{ .xr.kind }} {{ .xr.name }}" {
		t.Errorf("%q", tmpl.Spec.PlatformUsage)
	}
	if Invalid()["platform-usage-load"] != "" {
		t.Error("still in Invalid()")
	}
}

func TestLoadRefusesBadUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.yaml")
	write := func(usage string) {
		body := "apiVersion: resources.stuttgart-things.com/v1alpha1\nkind: ClaimTemplate\nmetadata:\n  name: usage-load\nspec:\n  type: x\n  source: oci://example/x\n  usage: " + usage + "\n  parameters: []\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`"{{ .foo }}"`)
	if _, err := LoadClaimTemplate(path); err == nil || !strings.Contains(err.Error(), "spec.usage") {
		t.Fatalf("unknown placeholder loaded: %v", err)
	}
	if Invalid()["usage-load"] == "" {
		t.Error("not in Invalid()")
	}
	write(`"{{ .params.name "`)
	if _, err := LoadClaimTemplate(path); err == nil || !strings.Contains(err.Error(), "spec.usage") {
		t.Fatalf("parse error loaded: %v", err)
	}
	write(`"kubectl -n {{ .params.namespace }} get all"`)
	tmpl, err := LoadClaimTemplate(path)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.Spec.Usage != "kubectl -n {{ .params.namespace }} get all" {
		t.Errorf("%q", tmpl.Spec.Usage)
	}
	if Invalid()["usage-load"] != "" {
		t.Error("still in Invalid()")
	}
}
