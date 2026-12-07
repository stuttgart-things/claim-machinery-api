package claimtemplate

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func param(t *ClaimTemplate, name string) Parameter {
	for _, p := range t.Spec.Parameters {
		if p.Name == name {
			return p
		}
	}
	panic("no parameter " + name)
}

func developerProfile() RoleProfile {
	return RoleProfile{Roles: []string{"backstage-developer"}, Parameters: map[string]ParameterLimit{
		"size":           {Enum: []string{"small", "medium"}},
		"lab":            {Fixed: "labul-proxmox"},
		"use_case":       {Enum: []string{"baseos", "dev"}},
		"dev_go_version": {Hidden: true},
		"name":           {Pattern: "^dev-", MaxLength: ptr(20)},
		"comment":        {Pattern: "^[a-z ]*$", MinLength: ptr(2)},
		"ssh":            {Fixed: true},
	}}
}

func TestEffective(t *testing.T) {
	tmpl := profiledVM(developerProfile())
	before, _ := json.Marshal(tmpl)
	eff := tmpl.Effective(&tmpl.Spec.Profiles[0])

	if after, _ := json.Marshal(tmpl); string(after) != string(before) {
		t.Fatal("Effective changed the template")
	}
	if eff.Spec.Profiles != nil {
		t.Error("spec.profiles in the effective schema")
	}
	size := param(eff, "size")
	if !reflect.DeepEqual(size.Enum, []string{"small", "medium"}) || size.EnumWhen == nil {
		t.Errorf("size: enum %v enumWhen %v", size.Enum, size.EnumWhen)
	}
	// enumWhen still narrows: dev allows large and xlarge, the profile
	// small and medium, together nothing
	if got := size.AllowedValues(map[string]interface{}{"use_case": "dev"}); len(got) != 0 {
		t.Errorf("size under dev: %v", got)
	}
	lab := param(eff, "lab")
	// profile fixed: fixed, not hidden (#179)
	if lab.Hidden || !lab.Fixed || lab.Default != "labul-proxmox" || !reflect.DeepEqual(lab.Enum, []string{"labul-proxmox"}) {
		t.Errorf("lab: %+v", lab)
	}
	ssh := param(eff, "ssh")
	if ssh.Hidden || !ssh.Fixed || ssh.Default != true || ssh.Enum != nil {
		t.Errorf("ssh (boolean fixed, no enum): %+v", ssh)
	}
	// profile hidden: hidden and fixed
	gov := param(eff, "dev_go_version")
	if !gov.Hidden || !gov.Fixed || gov.Default != "1.26" || gov.ShowWhen == nil {
		t.Errorf("dev_go_version: %+v", gov)
	}
	name := param(eff, "name")
	if name.Pattern != "^[a-z][a-z0-9-]*$" || name.ProfilePattern != "^dev-" || *name.MaxLength != 20 {
		t.Errorf("name: pattern %q profilePattern %q maxLength %d", name.Pattern, name.ProfilePattern, *name.MaxLength)
	}
	comment := param(eff, "comment")
	if comment.Pattern != "^[a-z ]*$" || comment.ProfilePattern != "" || *comment.MinLength != 2 {
		t.Errorf("comment: %+v", comment)
	}
	// untouched parameters stay as they are
	if !reflect.DeepEqual(param(eff, "owner"), param(tmpl, "owner")) {
		t.Error("owner changed")
	}

	// the effective parameters check values the profile's way
	for _, c := range []struct {
		p    Parameter
		v    interface{}
		want string
	}{
		{name, "dev-a", ""},
		{name, "web", "does not match ^dev-"},
		{name, "dev-" + strings.Repeat("a", 17), "at most 20"},
		{lab, "labda-vsphere", "fixed to labul-proxmox"},
		{ssh, false, "fixed to true"},
		{ssh, "true", ""},
		{gov, "1.25", "fixed to 1.26"},
		{size, "large", "must be one of small, medium"},
	} {
		got := CheckValue(c.p, c.v, nil)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s=%v: got %q, want %q", c.p.Name, c.v, got, c.want)
		}
	}

	// the JSON clients read
	raw, _ := json.Marshal(lab)
	if !strings.Contains(string(raw), `"fixed":true`) {
		t.Errorf("lab JSON: %s", raw)
	}
	raw, _ = json.Marshal(param(tmpl, "lab"))
	if strings.Contains(string(raw), "fixed") {
		t.Errorf("template JSON with fixed: %s", raw)
	}
}

func TestEffectiveNil(t *testing.T) {
	tmpl := profiledVM(developerProfile())
	eff := tmpl.Effective(nil)
	if eff.Spec.Profiles != nil || !reflect.DeepEqual(eff.Spec.Parameters, tmpl.Spec.Parameters) {
		t.Errorf("nil profile: %+v", eff.Spec)
	}
	if len(tmpl.Spec.Profiles) != 1 {
		t.Error("Effective(nil) changed the template")
	}
}

// TestProfileDefault (#154): strict. A template default outside the
// profile's limits needs a default in the profile; nothing moves it
// silently.
func TestProfileDefault(t *testing.T) {
	refused := map[string]struct {
		l    ParameterLimit
		want string
	}{
		"template default outside enum": {ParameterLimit{Enum: []string{"medium", "large"}}, "the template's default small is not allowed by the profile"},
		"template default vs pattern":   {ParameterLimit{Pattern: "^x"}, "the template's default labul-proxmox is not allowed by the profile"},
		"default outside profile enum":  {ParameterLimit{Enum: []string{"medium"}, Default: "large"}, "default large is not allowed by the profile"},
		"default outside template":      {ParameterLimit{Default: "huge"}, "default huge is not allowed by the template"},
		"default with fixed":            {ParameterLimit{Fixed: "small", Default: "small"}, "fixed goes alone"},
		"default with hidden":           {ParameterLimit{Hidden: true, Default: "medium"}, "use fixed"},
	}
	for name, c := range refused {
		p := "size"
		if strings.Contains(name, "pattern") {
			p = "lab"
		}
		problems := strings.Join(profiledVM(one(p, c.l)...).CheckProfiles(), "\n")
		if !strings.Contains(problems, c.want) {
			t.Errorf("%s: want %q, got %q", name, c.want, problems)
		}
	}

	// with its own default the profile is valid, and the form starts there
	ok := profiledVM(one("size", ParameterLimit{Enum: []string{"medium", "large"}, Default: "medium"})...)
	if problems := ok.CheckProfiles(); len(problems) != 0 {
		t.Fatalf("refused: %v", problems)
	}
	if d := param(ok.Effective(&ok.Spec.Profiles[0]), "size").Default; d != "medium" {
		t.Errorf("effective default %v", d)
	}
	// a default alone (no other limit) is a limit too
	alone := profiledVM(one("use_case", ParameterLimit{Default: "dev"})...)
	if problems := alone.CheckProfiles(); len(problems) != 0 {
		t.Errorf("default alone refused: %v", problems)
	}
	// fixed to another value than the template's default: valid, the
	// fixed value is the default
	other := profiledVM(one("lab", ParameterLimit{Fixed: "labda-vsphere"})...)
	other.Spec.Profiles = append(other.Spec.Profiles, one("ssh", ParameterLimit{Fixed: false})...)
	other.Spec.Profiles[1].Roles = []string{"other"}
	if problems := other.CheckProfiles(); len(problems) != 0 {
		t.Errorf("fixed to another value refused: %v", problems)
	}
	if d := param(other.Effective(&other.Spec.Profiles[0]), "lab").Default; d != "labda-vsphere" {
		t.Errorf("fixed default %v", d)
	}
	// a parameter without a template default needs none in the profile
	free := profiledVM(one("comment", ParameterLimit{Enum: []string{"a", "b"}})...)
	if problems := free.CheckProfiles(); len(problems) != 0 {
		t.Errorf("no default refused: %v", problems)
	}
}

func TestProfileIndex(t *testing.T) {
	tmpl := profiledVM(developerProfile(),
		RoleProfile{Roles: []string{"backstage-team-x"}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}})
	for _, c := range []struct {
		roles []string
		want  int
	}{
		{[]string{"backstage-developer"}, 0},
		{[]string{"backstage-team-x", "backstage-developer"}, 0},
		{[]string{"backstage-team-x"}, 1},
		{[]string{"other"}, -1},
		{nil, -1},
	} {
		if got := tmpl.ProfileIndex(c.roles); got != c.want {
			t.Errorf("%v: %d, want %d", c.roles, got, c.want)
		}
		if pr := tmpl.ProfileFor(c.roles); (pr == nil) != (c.want < 0) || (pr != nil && !slices.Equal(pr.Roles, tmpl.Spec.Profiles[c.want].Roles)) {
			t.Errorf("ProfileFor %v", c.roles)
		}
	}
}
