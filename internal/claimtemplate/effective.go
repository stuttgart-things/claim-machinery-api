package claimtemplate

import (
	"fmt"
	"slices"
)

// Effective is the template as a caller under the profile pr sees it
// (#154): a copy with the profile's limits applied to its parameters and
// without spec.profiles. nil (an admin, or a caller no profile names) gives
// the full template, also without spec.profiles. t is not changed.
//
// Per limited parameter:
//   - enum: the profile's enum (clients intersect it with enumWhen)
//   - fixed: fixed: true, default = the value (a string also gets
//     enum: [value]); not hidden: clients show it read-only (#179)
//   - hidden: hidden and fixed: true, keeps the template's default; clients
//     do not show it
//   - default: the profile's default
//   - pattern: the template's pattern when it has none, else
//     profilePattern (both apply)
//   - minLength / maxLength: the stricter ones
func (t *ClaimTemplate) Effective(pr *RoleProfile) *ClaimTemplate {
	out := *t
	out.Spec.Profiles = nil
	out.Spec.Parameters = slices.Clone(t.Spec.Parameters)
	if pr == nil {
		return &out
	}
	for i, p := range out.Spec.Parameters {
		if l, ok := pr.Parameters[p.Name]; ok {
			out.Spec.Parameters[i] = applyLimit(p, l)
		}
	}
	return &out
}

// applyLimit is p narrowed by l (see Effective).
func applyLimit(p Parameter, l ParameterLimit) Parameter {
	if len(l.Enum) > 0 {
		p.Enum = slices.Clone(l.Enum)
	}
	if l.Default != nil {
		p.Default = l.Default
	}
	if l.Fixed != nil {
		p.Fixed, p.Default = true, l.Fixed
		if p.Type == "" || p.Type == "string" {
			p.Enum = []string{fmt.Sprint(l.Fixed)}
		}
	}
	if l.Hidden {
		p.Hidden, p.Fixed = true, true
	}
	if l.Pattern != "" {
		if p.Pattern == "" {
			p.Pattern = l.Pattern
		} else {
			p.ProfilePattern = l.Pattern
		}
	}
	if l.MinLength != nil && (p.MinLength == nil || *l.MinLength > *p.MinLength) {
		v := *l.MinLength
		p.MinLength = &v
	}
	if l.MaxLength != nil && (p.MaxLength == nil || *l.MaxLength < *p.MaxLength) {
		v := *l.MaxLength
		p.MaxLength = &v
	}
	return p
}
