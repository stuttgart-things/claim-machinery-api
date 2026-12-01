package claimtemplate

import (
	"fmt"
	"slices"
	"strings"
)

// Checking an order against the caller's role profile (#154, step 3).
//
// The order paths check a caller's parameters against the template as the
// caller's profile narrows it (Effective) instead of the full template.
// CheckCaller does that and adds two things CheckParams leaves to the full
// template:
//
//   - a value the full template would accept but the profile does not gets
//     a message that says so ("not allowed for your role (allowed: ...)",
//     "is fixed to X for your role"), so the caller can tell a role limit
//     from a typo;
//   - with RejectUnknown, a parameter the template does not declare is
//     refused. claim-machinery-api passes every parameter to the KCL module
//     as a -D option, and modules read inputs with option(name) -- an
//     undeclared parameter would bypass the profile (e.g. cpu next to a
//     size the profile limits). Names in Allow are exempt: parameters the
//     order service sets itself (ServiceParams).

// ServiceParams are the parameters an order service sets itself on every
// order, whether or not the template declares them: the order's ID, the
// management cluster, the orderer, the order file's path and the
// EnvironmentConfig. CheckCaller lets them through without a declaration.
var ServiceParams = []string{"order_id", "management_cluster", "requested_by", "source_path", "environment_config"}

// CallerCheck says how CheckCaller checks an order.
type CallerCheck struct {
	// Base is the full template, for telling a role limit from a template
	// rule. nil: no role messages.
	Base *ClaimTemplate
	// RejectUnknown refuses parameters the template does not declare,
	// except those in Allow.
	RejectUnknown bool
	Allow         []string
}

// Messages of CheckCaller.
const (
	msgNotForRole = "not allowed for your role"
	msgUnknown    = "not a parameter of this template"
)

// CheckCaller is CheckParams on the effective template eff (Effective) with
// the caller rules of c. The error is a *ValidationError with every field
// that is wrong.
func CheckCaller(eff *ClaimTemplate, input map[string]interface{}, c CallerCheck) (map[string]interface{}, error) {
	out, err := CheckParams(eff, input)
	fields := FieldErrors{}
	if err != nil {
		verr, ok := err.(*ValidationError)
		if !ok {
			return nil, err
		}
		for k, v := range verr.Fields {
			fields[k] = v
		}
	}
	if c.Base != nil {
		roleMessages(eff, c.Base, input, fields)
	}
	if c.RejectUnknown {
		declared := make(map[string]bool, len(eff.Spec.Parameters))
		for _, p := range eff.Spec.Parameters {
			declared[p.Name] = true
		}
		for k := range input {
			if !declared[k] && !slices.Contains(c.Allow, k) {
				fields[k] = msgUnknown
			}
		}
	}
	if len(fields) > 0 {
		return nil, &ValidationError{Fields: fields}
	}
	return out, nil
}

// roleMessages rewrites the message of each field the full template base
// would have accepted: the profile is what refuses it.
func roleMessages(eff, base *ClaimTemplate, input map[string]interface{}, fields FieldErrors) {
	if len(fields) == 0 {
		return
	}
	_, effValues := ActiveParams(eff, input)
	_, baseValues := ActiveParams(base, input)
	for _, p := range eff.Spec.Parameters {
		if _, bad := fields[p.Name]; !bad {
			continue
		}
		v, sent := input[p.Name]
		if !sent || isEmpty(v) {
			continue // a missing value or a default: the template's message
		}
		bp, ok := base.Param(p.Name)
		if !ok || CheckValue(bp, v, baseValues) != "" {
			continue // the full template refuses it too
		}
		fields[p.Name] = roleMessage(p, effValues)
	}
}

// roleMessage is why the profile refuses a value of p.
func roleMessage(p Parameter, values map[string]interface{}) string {
	if p.Fixed {
		return fmt.Sprintf("is fixed to %v for your role", p.Default)
	}
	if allowed := p.AllowedValues(values); allowed != nil {
		return fmt.Sprintf("%s (allowed: %s)", msgNotForRole, strings.Join(allowed, ", "))
	}
	var rules []string
	if p.MinLength != nil {
		rules = append(rules, fmt.Sprintf("at least %d characters", *p.MinLength))
	}
	if p.MaxLength != nil {
		rules = append(rules, fmt.Sprintf("at most %d characters", *p.MaxLength))
	}
	for _, pat := range []string{p.Pattern, p.ProfilePattern} {
		if pat != "" {
			rules = append(rules, "matching "+pat)
		}
	}
	if len(rules) == 0 {
		return msgNotForRole
	}
	return fmt.Sprintf("%s (%s)", msgNotForRole, strings.Join(rules, ", "))
}

// Param is the parameter called name.
func (t *ClaimTemplate) Param(name string) (Parameter, bool) {
	for _, p := range t.Spec.Parameters {
		if p.Name == name {
			return p, true
		}
	}
	return Parameter{}, false
}
