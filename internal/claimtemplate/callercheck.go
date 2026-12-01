package claimtemplate

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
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
	in := input
	typeFields := FieldErrors{}
	if c.StrictTypes {
		in, typeFields = coerceInput(eff, input)
	}
	out, err := CheckParams(eff, in)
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
		roleMessages(eff, c.Base, in, fields)
		profileStrings(eff, c.Base, in, fields)
	}
	// a wrong type is the only message for its field
	for k, v := range typeFields {
		fields[k] = v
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

// coerceInput is input with every value of an active declared parameter
// converted to its type (Coerce); the checks and the render see the
// converted value. A value for a field the profile fixes or hides is
// dropped: the fixed value or the default replaces it. A value that does
// not convert is left out and named in the second result.
func coerceInput(eff *ClaimTemplate, input map[string]interface{}) (map[string]interface{}, FieldErrors) {
	out := make(map[string]interface{}, len(input))
	for k, v := range input {
		out[k] = v
	}
	fields := FieldErrors{}
	// The caller's values of fields the profile fixes or hides go first,
	// shown or not: a fixed controlling value decides which fields are shown.
	for _, p := range eff.Spec.Parameters {
		if p.Fixed {
			delete(out, p.Name)
		}
	}
	active, _ := ActiveParams(eff, out)
	for _, p := range eff.Spec.Parameters {
		v, sent := out[p.Name]
		if !sent || !active[p.Name] {
			continue
		}
		if s, isString := v.(string); isString && strings.TrimSpace(s) == "" {
			v = "" // whitespace only: empty
			out[p.Name] = v
		}
		if isEmpty(v) {
			// The default or the required check decides. An empty value
			// is kept only where it is one of the type: "" for a string,
			// [] for a list; anything else (null, "" for a number) goes.
			if !emptyOfType(p, v) {
				delete(out, p.Name)
			}
			continue
		}
		cv, msg := Coerce(p, v)
		if msg != "" {
			fields[p.Name] = msg
			delete(out, p.Name)
			continue
		}
		out[p.Name] = cv
	}
	return out, fields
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

// emptyOfType: v is the empty value of p's type ("" for a string, an empty
// list for a list parameter).
func emptyOfType(p Parameter, v interface{}) bool {
	if p.Multiselect || p.Type == "array" {
		switch t := v.(type) {
		case []string:
			return len(t) == 0
		case []interface{}:
			return len(t) == 0
		}
		return false
	}
	s, isString := v.(string)
	return isString && s == "" && (p.Type == "" || p.Type == "string")
}

// Coerce converts v to p's declared type, or says why it cannot.
//   - string: a string; a number or a bool becomes its text ("2", "true");
//     a list or an object is refused
//   - boolean: a bool or "true" / "false", as the string "true" / "false"
//   - integer: a whole number, or a string of decimal digits (optional
//     leading -), as its decimal text
//   - number: a finite number, or a string that parses as one, as its text
//   - array, and any multiselect parameter: a list of scalars, a YAML/JSON
//     flow list in a string ("[a, b]"), or a single scalar (a list with
//     one item); the items become strings; anything else is refused
//
// Numbers and booleans become strings because that is what every client
// that sends -p key=value sends, and what the render passes to KCL. A
// parameter without a type is a string. Other types are left as they are.
func Coerce(p Parameter, v interface{}) (interface{}, string) {
	if p.Multiselect || p.Type == "array" {
		list, ok := toStringList(v)
		if !ok {
			return nil, "must be a list of strings"
		}
		return list, ""
	}
	switch p.Type {
	case "string", "":
		// a parameter without a type is a string (the render passes it as
		// one), so pattern and length apply to it as text
		if s, ok := scalarText(v); ok {
			return s, ""
		}
		return nil, "must be a string"
	case "boolean":
		switch t := v.(type) {
		case bool:
			return strconv.FormatBool(t), ""
		case string:
			if t == "true" || t == "false" {
				return t, ""
			}
		}
		return nil, "must be true or false"
	case "integer":
		switch t := v.(type) {
		case float64:
			if t == math.Trunc(t) && !math.IsInf(t, 0) {
				return strconv.FormatFloat(t, 'f', -1, 64), ""
			}
		case int:
			return strconv.Itoa(t), ""
		case int64:
			return strconv.FormatInt(t, 10), ""
		case string:
			if integerString.MatchString(t) {
				if n, err := strconv.ParseInt(t, 10, 64); err == nil {
					return strconv.FormatInt(n, 10), "" // "007" -> "7"
				}
			}
		}
		return nil, "must be a whole number"
	case "number":
		switch t := v.(type) {
		case float64:
			if !math.IsInf(t, 0) && !math.IsNaN(t) {
				return strconv.FormatFloat(t, 'f', -1, 64), ""
			}
		case int:
			return strconv.Itoa(t), ""
		case int64:
			return strconv.FormatInt(t, 10), ""
		case string:
			if decimalString.MatchString(t) {
				if f, err := strconv.ParseFloat(t, 64); err == nil && !math.IsInf(f, 0) {
					return strconv.FormatFloat(f, 'f', -1, 64), ""
				}
			}
		}
		return nil, "must be a number"
	}
	return v, ""
}

// scalarText is a string, number or bool as text.
func scalarText(v interface{}) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, true
	case bool:
		return strconv.FormatBool(t), true
	case float64:
		if math.IsInf(t, 0) || math.IsNaN(t) {
			return "", false
		}
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	}
	return "", false
}

// toStringList is v as a list of strings (see Coerce).
func toStringList(v interface{}) ([]string, bool) {
	var items []interface{}
	switch t := v.(type) {
	case []string:
		return t, true
	case []interface{}:
		items = t
	case string:
		s := strings.TrimSpace(t)
		if !strings.HasPrefix(s, "[") {
			return []string{t}, true
		}
		if err := yaml.Unmarshal([]byte(s), &items); err != nil {
			return nil, false
		}
	default:
		s, ok := scalarText(v)
		if !ok {
			return nil, false
		}
		return []string{s}, true
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, ok := scalarText(it)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

var (
	integerString = regexp.MustCompile(`^-?[0-9]+$`)
	// decimalString: no hex, no exponent tricks, no NaN/Inf
	decimalString = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
)
