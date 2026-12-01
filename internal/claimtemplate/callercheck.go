package claimtemplate

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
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
	// StrictTypes checks every value against its declared type first
	// (TypeError); a value of the wrong type gets only that message, so
	// pattern and length cannot be sidestepped with another type.
	StrictTypes bool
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
		profileStrings(eff, c.Base, input, fields)
	}
	if c.StrictTypes {
		active, _ := ActiveParams(eff, input)
		for _, p := range eff.Spec.Parameters {
			v, sent := input[p.Name]
			if !sent || isEmpty(v) || !active[p.Name] {
				continue // the default or the required check decides; an inactive value is dropped
			}
			if msg := TypeError(p, v); msg != "" {
				fields[p.Name] = msg
			}
		}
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
	if c.Base != nil {
		profileDefaults(eff, c.Base, out)
		if c.StrictTypes {
			clearEmpty(eff, c.Base, out)
		}
	}
	return out, nil
}

// clearEmpty: an empty value ("", null, []) for a parameter the profile
// limits takes the effective default, or is left out. Kept, the merge would
// pass it on and the KCL module would use its own fallback, which the
// profile does not limit.
func clearEmpty(eff, base *ClaimTemplate, out map[string]interface{}) {
	for _, p := range eff.Spec.Parameters {
		v, sent := out[p.Name]
		if !sent || !isEmpty(v) {
			continue
		}
		bp, ok := base.Param(p.Name)
		if !ok || !limited(p, bp) {
			continue
		}
		if p.Default != nil {
			out[p.Name] = p.Default
		} else {
			delete(out, p.Name)
		}
	}
}

// limited: the profile changes p (enum, default, fixed, pattern, lengths).
func limited(p, bp Parameter) bool {
	return !slices.Equal(p.Enum, bp.Enum) || p.Fixed || narrowsText(p, bp) ||
		fmt.Sprint(p.Default) != fmt.Sprint(bp.Default)
}

// profileDefaults puts the profile's default into out for every active
// parameter the caller left out whose default the profile changed. The merge
// of an order fills it anyway; a caller that hands the checked parameters on
// (order-pr dispatches them to a workflow that renders with another login)
// needs them in the result.
func profileDefaults(eff, base *ClaimTemplate, out map[string]interface{}) {
	active, _ := ActiveParams(eff, out)
	for _, p := range eff.Spec.Parameters {
		if !active[p.Name] || p.Default == nil || p.ValueFrom != nil {
			continue
		}
		if v, sent := out[p.Name]; sent && !isEmpty(v) {
			continue
		}
		bp, ok := base.Param(p.Name)
		if ok && fmt.Sprint(bp.Default) == fmt.Sprint(p.Default) {
			continue
		}
		out[p.Name] = p.Default
	}
}

// profileStrings refuses a value that is not a string for a parameter whose
// pattern or lengths the profile narrows: CheckValue checks those only on
// strings, so a number or a list would pass the profile's limit.
func profileStrings(eff, base *ClaimTemplate, input map[string]interface{}, fields FieldErrors) {
	for _, p := range eff.Spec.Parameters {
		v, sent := input[p.Name]
		if !sent || isEmpty(v) || fields[p.Name] != "" {
			continue
		}
		if _, isString := v.(string); isString {
			continue
		}
		bp, ok := base.Param(p.Name)
		if !ok || !narrowsText(p, bp) {
			continue
		}
		fields[p.Name] = "must be a string"
	}
}

// narrowsText: the profile adds a pattern or narrows a length of p.
func narrowsText(p, bp Parameter) bool {
	return p.ProfilePattern != "" || p.Pattern != bp.Pattern ||
		!sameInt(p.MinLength, bp.MinLength) || !sameInt(p.MaxLength, bp.MaxLength)
}

func sameInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// roleMessages rewrites the message of each field the full template base
// would have accepted: the profile is what refuses it.
func roleMessages(eff, base *ClaimTemplate, input map[string]interface{}, fields FieldErrors) {
	if len(fields) == 0 {
		return
	}
	// Both checks see the caller's effective values: a profile default of a
	// controlling parameter (use_case) holds for the template's rule too.
	_, effValues := ActiveParams(eff, input)
	for _, p := range eff.Spec.Parameters {
		if _, bad := fields[p.Name]; !bad {
			continue
		}
		v, sent := input[p.Name]
		if !sent || isEmpty(v) {
			continue // a missing value or a default: the template's message
		}
		bp, ok := base.Param(p.Name)
		if !ok {
			continue
		}
		if msg := CheckValue(bp, v, effValues); msg != "" {
			fields[p.Name] = msg // the full template refuses it too: its message
			continue
		}
		fields[p.Name] = roleMessage(p, bp, effValues)
	}
}

// roleMessage is why the profile refuses a value of p (bp: the full
// template's parameter); it names only the limits the profile adds.
func roleMessage(p, bp Parameter, values map[string]interface{}) string {
	if p.Fixed {
		return fmt.Sprintf("is fixed to %v for your role", p.Default)
	}
	if allowed := p.AllowedValues(values); allowed != nil && !slices.Equal(p.Enum, bp.Enum) {
		return fmt.Sprintf("%s (allowed: %s)", msgNotForRole, strings.Join(allowed, ", "))
	}
	var rules []string
	if p.MinLength != nil && !sameInt(p.MinLength, bp.MinLength) {
		rules = append(rules, fmt.Sprintf("at least %d characters", *p.MinLength))
	}
	if p.MaxLength != nil && !sameInt(p.MaxLength, bp.MaxLength) {
		rules = append(rules, fmt.Sprintf("at most %d characters", *p.MaxLength))
	}
	if p.ProfilePattern != "" {
		rules = append(rules, "matching "+p.ProfilePattern)
	} else if p.Pattern != bp.Pattern {
		rules = append(rules, "matching "+p.Pattern)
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

// TypeError says why v is not a value of p's declared type, or "".
//   - string: a string
//   - boolean: a bool, or "true" / "false"
//   - integer: a whole JSON number, or a string of decimal digits (an
//     optional leading -); clients that send every value as a string (the
//     claims CLI's -p key=value) stay valid
//   - number: a JSON number, or a string that parses as one
//   - array, and any multiselect parameter: a list of strings
//
// Other or missing types are not checked.
func TypeError(p Parameter, v interface{}) string {
	if p.Multiselect || p.Type == "array" {
		switch t := v.(type) {
		case []string:
			return ""
		case []interface{}:
			for _, it := range t {
				if _, ok := it.(string); !ok {
					return "must be a list of strings"
				}
			}
			return ""
		}
		return "must be a list of strings"
	}
	switch p.Type {
	case "string":
		if _, ok := v.(string); !ok {
			return "must be a string"
		}
	case "boolean":
		switch t := v.(type) {
		case bool:
		case string:
			if t != "true" && t != "false" {
				return "must be true or false"
			}
		default:
			return "must be true or false"
		}
	case "integer":
		switch t := v.(type) {
		case int, int32, int64:
		case float64:
			if t != math.Trunc(t) || math.IsInf(t, 0) {
				return "must be a whole number"
			}
		case string:
			if !integerString.MatchString(t) {
				return "must be a whole number"
			}
		default:
			return "must be a whole number"
		}
	case "number":
		switch t := v.(type) {
		case int, int32, int64, float64:
		case string:
			if _, err := strconv.ParseFloat(t, 64); err != nil {
				return "must be a number"
			}
		default:
			return "must be a number"
		}
	}
	return ""
}

var integerString = regexp.MustCompile(`^-?[0-9]+$`)
