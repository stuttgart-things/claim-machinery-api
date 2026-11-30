package claimtemplate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func ptr(i int) *int { return &i }

// profiledVM is native-vm-labul-proxmox in small: what #154's example
// profile narrows.
func profiledVM(profiles ...RoleProfile) *ClaimTemplate {
	t := &ClaimTemplate{Metadata: ClaimTemplateMetadata{Name: "vm"}}
	t.Spec.Parameters = []Parameter{
		{Name: "name", Type: "string", Required: true, Pattern: "^[a-z][a-z0-9-]*$", MaxLength: ptr(30)},
		{Name: "size", Type: "string", Default: "small", Enum: []string{"small", "medium", "large", "xlarge"},
			EnumWhen: map[string]map[string][]string{"use_case": {"dev": {"large", "xlarge"}}}},
		{Name: "lab", Type: "string", Default: "labul-proxmox", Enum: []string{"labul-proxmox", "labda-vsphere"}},
		{Name: "use_case", Type: "string", Default: "baseos", Enum: []string{"baseos", "dev", "kind"}},
		{Name: "dev_go_version", Type: "string", Default: "1.26", ShowWhen: map[string][]string{"use_case": {"dev"}}},
		{Name: "comment", Type: "string"},
		{Name: "ssh", Type: "boolean", Default: true},
		{Name: "owner", Type: "string", Identity: IdentityOwner},
	}
	t.Spec.Profiles = profiles
	return t
}

func TestCheckProfilesNarrowing(t *testing.T) {
	ok := profiledVM(
		RoleProfile{Roles: []string{"backstage-developer"}, Parameters: map[string]ParameterLimit{
			"size":           {Enum: []string{"small", "medium"}},
			"lab":            {Fixed: "labul-proxmox"},
			"use_case":       {Enum: []string{"baseos", "dev"}},
			"dev_go_version": {Hidden: true},
			"name":           {Pattern: "^dev-", MaxLength: ptr(20)},
			"comment":        {Enum: []string{"none"}}, // a new enum for a free parameter narrows it
			"ssh":            {Fixed: true},
			"owner":          {Enum: []string{"group:default/hill-valley"}},
		}},
		RoleProfile{Roles: []string{"backstage-team-hill-valley"}, Parameters: map[string]ParameterLimit{
			"size": {Enum: []string{"small", "medium", "large"}},
		}},
		RoleProfile{Roles: []string{AnyRole}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}},
	)
	if problems := ok.CheckProfiles(); len(problems) != 0 {
		t.Fatalf("a narrowing profile was refused: %v", problems)
	}
}

func TestCheckProfilesRefused(t *testing.T) {
	for name, c := range map[string]struct {
		profiles []RoleProfile
		want     string
	}{
		"enum widens":       {one("size", ParameterLimit{Enum: []string{"small", "huge"}}), "enum value huge is not allowed"},
		"fixed outside":     {one("lab", ParameterLimit{Fixed: "labxx"}), "fixed value labxx is not allowed"},
		"fixed vs pattern":  {one("name", ParameterLimit{Fixed: "Bad Name"}), "does not match"},
		"fixed boolean":     {one("ssh", ParameterLimit{Fixed: "maybe"}), "must be true or false"},
		"fixed too long":    {one("name", ParameterLimit{Fixed: strings.Repeat("a", 31)}), "fixed value " + strings.Repeat("a", 31) + " is not allowed by the template (allows at most 30 characters)"},
		"fixed list":        {one("size", ParameterLimit{Fixed: []interface{}{"small"}}), "single value"},
		"fixed with enum":   {one("size", ParameterLimit{Fixed: "small", Enum: []string{"small"}}), "fixed goes alone"},
		"hidden no default": {one("comment", ParameterLimit{Hidden: true}), "hidden needs a default"},
		"hidden with enum":  {one("size", ParameterLimit{Hidden: true, Enum: []string{"small"}}), "hidden and enum"},
		"identity fixed":    {one("owner", ParameterLimit{Fixed: "group:default/x"}), "bound to the login"},
		"maxLength wider":   {one("name", ParameterLimit{MaxLength: ptr(40)}), "maxLength 40 is above the template's 30"},
		"min above max":     {one("name", ParameterLimit{MinLength: ptr(31)}), "no value fits"},
		"negative length":   {one("name", ParameterLimit{MinLength: ptr(-1)}), "minLength is negative"},
		"bad pattern":       {one("name", ParameterLimit{Pattern: "("}), "does not compile"},
		"pattern on bool":   {one("ssh", ParameterLimit{Pattern: "^t"}), "apply to strings"},
		"unknown parameter": {one("cpu", ParameterLimit{Enum: []string{"2"}}), "not a parameter of the template"},
		"empty limit":       {one("size", ParameterLimit{}), "sets no limit"},
		"duplicate enum":    {one("size", ParameterLimit{Enum: []string{"small", "small"}}), "lists small twice"},
		"no roles":          {[]RoleProfile{{Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}}}, "names no roles"},
		"empty role":        {[]RoleProfile{{Roles: []string{" "}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}}}, "empty role"},
		"after catch-all": {[]RoleProfile{
			{Roles: []string{AnyRole}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}},
			{Roles: []string{"backstage-developer"}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"medium"}}}},
		}, "it never applies"},
	} {
		problems := profiledVM(c.profiles...).CheckProfiles()
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, problems)
		}
	}
}

// TestCheckProfilesFixedTooShort: a fixed value below the template's
// minLength makes the template invalid, like one outside its enum,
// pattern or maxLength (TestCheckProfilesRefused).
func TestCheckProfilesFixedTooShort(t *testing.T) {
	tmpl := profiledVM(one("comment", ParameterLimit{Fixed: "x"})...)
	for i := range tmpl.Spec.Parameters {
		if tmpl.Spec.Parameters[i].Name == "comment" {
			tmpl.Spec.Parameters[i].MinLength = ptr(2)
		}
	}
	if got := strings.Join(tmpl.CheckProfiles(), "\n"); !strings.Contains(got, "fixed value x is not allowed by the template (needs at least 2 characters)") {
		t.Errorf("got %q", got)
	}
}

func one(param string, l ParameterLimit) []RoleProfile {
	return []RoleProfile{{Roles: []string{"backstage-developer"}, Parameters: map[string]ParameterLimit{param: l}}}
}

func TestProfileFor(t *testing.T) {
	dev := RoleProfile{Roles: []string{"backstage-developer"}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}}
	team := RoleProfile{Roles: []string{"backstage-team-hill-valley", "order-vm-large"}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small", "large"}}}}
	rest := RoleProfile{Roles: []string{AnyRole}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}}
	tm := profiledVM(team, dev, rest)
	for _, c := range []struct {
		roles []string
		want  string
	}{
		{[]string{"backstage-developer"}, "backstage-developer"},
		{[]string{"backstage-developer", "order-vm-large"}, "backstage-team-hill-valley"}, // first match wins
		{[]string{"portal-user"}, AnyRole},
		{nil, AnyRole},
	} {
		got := tm.ProfileFor(c.roles)
		if got == nil || got.Roles[0] != c.want {
			t.Errorf("%v: got %+v, want the profile of %s", c.roles, got, c.want)
		}
	}
	if got := profiledVM(dev).ProfileFor([]string{"portal-user"}); got != nil {
		t.Errorf("no matching profile: want the full template, got %+v", got)
	}
}

// TestLoadRefusesWideningProfile: the loader refuses a template whose
// profile widens it and reports it in Invalid; once fixed, it loads and
// leaves Invalid.
func TestLoadRefusesWideningProfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vm.yaml")
	write := func(p []RoleProfile) {
		tm := profiledVM(p...)
		tm.APIVersion, tm.Kind = "resources.stuttgart-things.com/v1alpha1", "ClaimTemplate"
		tm.Metadata.Name = "profile-load-test"
		b, err := yaml.Marshal(tm)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(one("size", ParameterLimit{Enum: []string{"small", "huge"}}))
	if _, err := LoadClaimTemplate(path); err == nil || !strings.Contains(err.Error(), "invalid profiles") {
		t.Fatalf("widening profile loaded: %v", err)
	}
	if why := Invalid()["profile-load-test"]; !strings.Contains(why, "enum value huge") {
		t.Fatalf("Invalid: %q", why)
	}
	write(one("size", ParameterLimit{Enum: []string{"small"}}))
	tm, err := LoadClaimTemplate(path)
	if err != nil || len(tm.Spec.Profiles) != 1 || tm.Spec.Profiles[0].Parameters["size"].Enum[0] != "small" {
		t.Fatalf("narrowing profile: %+v %v", tm, err)
	}
	if _, still := Invalid()["profile-load-test"]; still {
		t.Fatal("fixed template still listed as invalid")
	}
}

// TestProfilesYAML: the YAML of #154 parses into the types.
func TestProfilesYAML(t *testing.T) {
	src := `
spec:
  orderRoles: [backstage-developer, backstage-platform]
  profiles:
    - roles: [backstage-developer]
      parameters:
        size:      {enum: [small, medium]}
        lab:       {fixed: labul-proxmox}
        use_case:  {enum: [baseos, dev]}
        dev_go_version: {hidden: true}
    - roles: [backstage-team-hill-valley]
      parameters:
        size: {enum: [small, medium, large]}
`
	var tm ClaimTemplate
	if err := yaml.Unmarshal([]byte(src), &tm); err != nil {
		t.Fatal(err)
	}
	p := tm.Spec.Profiles
	if len(p) != 2 || p[0].Parameters["lab"].Fixed != "labul-proxmox" || !p[0].Parameters["dev_go_version"].Hidden ||
		len(p[1].Parameters["size"].Enum) != 3 {
		t.Fatalf("profiles %+v", p)
	}
}
