package claimtemplate

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// AnyRole in RoleProfile.Roles matches every role: a profile for
// "everybody else", as the last entry.
const AnyRole = "*"

// RoleProfile narrows a template's form for some roles (#154). It only
// narrows: CheckProfiles refuses a profile that would allow more than the
// template does.
type RoleProfile struct {
	// Roles of which the caller needs one (ZITADEL roles, as in
	// orderRoles; "*" = any role).
	Roles []string `yaml:"roles" json:"roles"`
	// Parameters are the limits per template parameter.
	Parameters map[string]ParameterLimit `yaml:"parameters" json:"parameters"`
}

// ParameterLimit narrows one parameter for a profile.
type ParameterLimit struct {
	// Enum is the allowed values: a subset of the template's enum (or a new
	// enum for a free parameter). It intersects what enumWhen allows.
	Enum []string `yaml:"enum,omitempty" json:"enum,omitempty"`
	// Fixed sets the value; the field is shown read-only and another value
	// is refused.
	// It must be a value the template allows.
	Fixed interface{} `yaml:"fixed,omitempty" json:"fixed,omitempty"`
	// Hidden hides the field and takes the template's default; another
	// value is refused. Needs a default.
	Hidden bool `yaml:"hidden,omitempty" json:"hidden,omitempty"`
	// Default replaces the template's default for the profile. It must be
	// allowed by the template and by the profile's own limits. When the
	// template's default is outside the profile's limits (e.g. not in its
	// enum), the profile must set one: the template is invalid otherwise,
	// a default is never moved silently.
	Default interface{} `yaml:"default,omitempty" json:"default,omitempty"`
	// Pattern is a pattern the value must match in addition to the
	// template's own (both apply).
	Pattern string `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	// MinLength and MaxLength may only be stricter than the template's.
	MinLength *int `yaml:"minLength,omitempty" json:"minLength,omitempty"`
	MaxLength *int `yaml:"maxLength,omitempty" json:"maxLength,omitempty"`
}

func (l ParameterLimit) empty() bool {
	return len(l.Enum) == 0 && l.Fixed == nil && !l.Hidden && l.Default == nil && l.Pattern == "" && l.MinLength == nil && l.MaxLength == nil
}

// CheckProfiles returns what is wrong with the template's profiles: a
// profile that widens the template, names an unknown parameter, has no
// roles, or can never apply. Any problem makes the template invalid: the
// loader refuses it (LoadClaimTemplate).
func (t *ClaimTemplate) CheckProfiles() []string {
	params := make(map[string]Parameter, len(t.Spec.Parameters))
	for _, p := range t.Spec.Parameters {
		params[p.Name] = p
	}
	var problems []string
	add := func(i int, format string, args ...interface{}) {
		problems = append(problems, fmt.Sprintf("profiles[%d]: ", i)+fmt.Sprintf(format, args...))
	}
	catchAll := -1
	for i, pr := range t.Spec.Profiles {
		if catchAll >= 0 {
			add(i, "comes after profiles[%d] with roles [%s], which matches every role: it never applies", catchAll, AnyRole)
		}
		if len(pr.Roles) == 0 {
			add(i, "names no roles")
		}
		for _, r := range pr.Roles {
			switch strings.TrimSpace(r) {
			case "":
				add(i, "has an empty role")
			case AnyRole:
				catchAll = i
			}
		}
		names := make([]string, 0, len(pr.Parameters))
		for n := range pr.Parameters {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			p, ok := params[n]
			if !ok {
				add(i, "parameter %s: not a parameter of the template", n)
				continue
			}
			for _, why := range checkLimit(p, pr.Parameters[n]) {
				add(i, "parameter %s: %s", n, why)
			}
		}
	}
	return problems
}

// checkLimit says how l would widen p, or why it makes no sense.
func checkLimit(p Parameter, l ParameterLimit) []string {
	var out []string
	if l.empty() {
		return []string{"sets no limit"}
	}
	if p.Identity != "" && (l.Fixed != nil || l.Hidden) {
		out = append(out, fmt.Sprintf("is bound to the login (identity: %s): fixed and hidden do not apply", p.Identity))
	}
	if l.Fixed != nil && (p.Multiselect || p.Type == "array") {
		out = append(out, "fixed does not apply to a list parameter (use enum with one value)")
	}
	if l.Default != nil && p.ValueFrom != nil {
		out = append(out, fmt.Sprintf("is filled by valueFrom (%s): default does not apply", p.ValueFrom.Function))
	}
	if l.Fixed != nil && p.ValueFrom != nil {
		// the order's merge resolves valueFrom first and overrides any
		// value, so the fixed one would be ignored silently
		out = append(out, fmt.Sprintf("is filled by valueFrom (%s): fixed does not apply", p.ValueFrom.Function))
	}
	if l.Fixed != nil && (l.Hidden || len(l.Enum) > 0 || l.Default != nil) {
		out = append(out, "fixed goes alone (it hides the field and allows one value)")
	}
	if l.Hidden && l.Default != nil {
		out = append(out, "hidden keeps the template's default; for another value use fixed")
	}
	if l.Hidden && len(l.Enum) > 0 {
		out = append(out, "hidden and enum together make no sense (a hidden field keeps its default)")
	}
	if l.Hidden && p.Default == nil {
		out = append(out, "hidden needs a default in the template")
	}
	// values the template must allow: the enum's and the fixed one
	seen := map[string]bool{}
	for _, v := range l.Enum {
		if seen[v] {
			out = append(out, fmt.Sprintf("enum lists %s twice", v))
			continue
		}
		seen[v] = true
		if why := CheckValue(p, v, nil); why != "" {
			out = append(out, fmt.Sprintf("enum value %s is not allowed by the template (%s)", v, why))
		}
	}
	if l.Fixed != nil {
		switch l.Fixed.(type) {
		case []interface{}, map[string]interface{}:
			out = append(out, "fixed must be a single value")
		default:
			if why := CheckValue(p, l.Fixed, nil); why != "" {
				out = append(out, fmt.Sprintf("fixed value %v is not allowed by the template (%s)", l.Fixed, why))
			}
		}
	}
	if l.Pattern != "" {
		if _, err := regexp.Compile(l.Pattern); err != nil {
			out = append(out, fmt.Sprintf("pattern does not compile: %v", err))
		}
	}
	if (l.Pattern != "" || l.MinLength != nil || l.MaxLength != nil) && p.Type != "" && p.Type != "string" {
		out = append(out, fmt.Sprintf("pattern, minLength and maxLength apply to strings, not %s", p.Type))
	}
	if l.MinLength != nil {
		switch {
		case *l.MinLength < 0:
			out = append(out, "minLength is negative")
		case p.MinLength != nil && *l.MinLength < *p.MinLength:
			out = append(out, fmt.Sprintf("minLength %d is below the template's %d", *l.MinLength, *p.MinLength))
		}
	}
	if l.MaxLength != nil {
		switch {
		case *l.MaxLength < 0:
			out = append(out, "maxLength is negative")
		case p.MaxLength != nil && *l.MaxLength > *p.MaxLength:
			out = append(out, fmt.Sprintf("maxLength %d is above the template's %d", *l.MaxLength, *p.MaxLength))
		}
	}
	lo, hi := l.MinLength, l.MaxLength
	if lo == nil {
		lo = p.MinLength
	}
	if hi == nil {
		hi = p.MaxLength
	}
	if lo != nil && hi != nil && *lo > *hi {
		out = append(out, fmt.Sprintf("minLength %d is above maxLength %d: no value fits", *lo, *hi))
	}
	if len(out) > 0 {
		return out
	}
	// The default the profile's form starts with must pass the profile's
	// limits: its own default, else the template's (strict, no silent
	// fallback to another value).
	eff := applyLimit(p, l)
	if l.Default != nil {
		if why := CheckValue(p, l.Default, nil); why != "" {
			out = append(out, fmt.Sprintf("default %v is not allowed by the template (%s)", l.Default, why))
		} else if why := CheckValue(eff, l.Default, nil); why != "" {
			out = append(out, fmt.Sprintf("default %v is not allowed by the profile (%s)", l.Default, why))
		}
	} else if l.Fixed == nil && !isEmpty(p.Default) && CheckValue(p, p.Default, nil) == "" {
		// (fixed sets the value itself; the template's default does not apply)
		if why := CheckValue(eff, p.Default, nil); why != "" {
			out = append(out, fmt.Sprintf("the template's default %v is not allowed by the profile (%s): set a default in the profile", p.Default, why))
		}
	}
	return out
}

// ProfileFor is the profile that applies to a caller with roles, or nil
// (the full template: no profile names one of the roles). Admins are not
// asked: they get the full template.
func (t *ClaimTemplate) ProfileFor(roles []string) *RoleProfile {
	if i := t.ProfileIndex(roles); i >= 0 {
		return &t.Spec.Profiles[i]
	}
	return nil
}

// ProfileIndex is the index in spec.profiles of the profile that applies
// to a caller with roles, or -1 (none: the full template).
func (t *ClaimTemplate) ProfileIndex(roles []string) int {
	for i, pr := range t.Spec.Profiles {
		for _, r := range pr.Roles {
			if r == AnyRole || slices.Contains(roles, r) {
				return i
			}
		}
	}
	return -1
}

// invalid are the templates refused for their profiles, by name, for
// /health: set when a load refuses one, cleared when it loads again.
var invalid = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

func recordInvalid(name, why string) {
	invalid.Lock()
	defer invalid.Unlock()
	if why == "" {
		delete(invalid.m, name)
		return
	}
	invalid.m[name] = why
}

// Invalid returns the templates refused for their profiles (name =>
// reason), for /health.
func Invalid() map[string]string {
	invalid.Lock()
	defer invalid.Unlock()
	out := make(map[string]string, len(invalid.m))
	for k, v := range invalid.m {
		out[k] = v
	}
	return out
}
