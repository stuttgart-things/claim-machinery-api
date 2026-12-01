package claimtemplate

import (
	"strings"
	"testing"
)

// fixed on a parameter a valueFrom function fills would be ignored by the
// merge: refused (#154 step 3). hidden keeps working.
func TestCheckLimitFixedValueFrom(t *testing.T) {
	p := Parameter{Name: "net", Type: "string", ValueFrom: &ValueFromSpec{Function: "ip"}}
	got := checkLimit(p, ParameterLimit{Fixed: "10.0.0.1"})
	if len(got) != 1 || !strings.Contains(got[0], "valueFrom (ip)") {
		t.Fatalf("checkLimit = %v, want the valueFrom refusal", got)
	}
	p.Default = "x"
	if got := checkLimit(p, ParameterLimit{Hidden: true}); len(got) != 0 {
		t.Fatalf("hidden on valueFrom: %v, want none", got)
	}
}

// A fixed parameter gets its value when it is missing or empty.
func TestCheckParamsFillsFixed(t *testing.T) {
	tmpl := &ClaimTemplate{Spec: ClaimTemplateSpec{Parameters: []Parameter{{Name: "lab", Type: "string", Default: "a", Fixed: true}}}}
	for _, in := range []map[string]interface{}{{}, {"lab": ""}} {
		out, err := CheckParams(tmpl, in)
		if err != nil || out["lab"] != "a" {
			t.Fatalf("CheckParams(%v) = %v, %v; want lab=a", in, out, err)
		}
	}
	if _, err := CheckParams(tmpl, map[string]interface{}{"lab": "b"}); err == nil {
		t.Fatal("another value: want an error")
	}
}

// CheckCaller: unknown parameters, the exceptions, role messages.
func TestCheckCaller(t *testing.T) {
	base := &ClaimTemplate{Spec: ClaimTemplateSpec{Parameters: []Parameter{
		{Name: "size", Type: "string", Enum: []string{"small", "large"}},
	}}}
	eff := base.Effective(&RoleProfile{Roles: []string{"dev"}, Parameters: map[string]ParameterLimit{"size": {Enum: []string{"small"}}}})
	strict := CallerCheck{Base: base, RejectUnknown: true, Allow: ServiceParams}

	_, err := CheckCaller(eff, map[string]interface{}{"size": "large", "cpu": "8", "order_id": "o"}, strict)
	verr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("err = %v, want a ValidationError", err)
	}
	want := FieldErrors{"size": "not allowed for your role (allowed: small)", "cpu": "not a parameter of this template"}
	if len(verr.Fields) != len(want) || verr.Fields["size"] != want["size"] || verr.Fields["cpu"] != want["cpu"] {
		t.Fatalf("fields = %v, want %v", verr.Fields, want)
	}
	// not strict: unknown parameters pass, as CheckParams
	if _, err := CheckCaller(base, map[string]interface{}{"size": "large", "cpu": "8"}, CallerCheck{}); err != nil {
		t.Fatalf("not strict: %v", err)
	}
}

// fixed on a multiselect parameter is refused (a single value is no list).
func TestCheckLimitFixedMultiselect(t *testing.T) {
	p := Parameter{Name: "features", Type: "string", Multiselect: true, Enum: []string{"a", "b"}}
	got := checkLimit(p, ParameterLimit{Fixed: "a"})
	found := false
	for _, g := range got {
		found = found || strings.Contains(g, "list parameter")
	}
	if !found {
		t.Fatalf("checkLimit = %v, want the multiselect refusal", got)
	}
}

// TypeError per declared type: the value is strict, the encoding as a
// string (the claims CLI's -p key=value) stays valid.
func TestTypeError(t *testing.T) {
	str := Parameter{Name: "s", Type: "string"}
	boo := Parameter{Name: "b", Type: "boolean"}
	num := Parameter{Name: "i", Type: "integer"}
	flt := Parameter{Name: "n", Type: "number"}
	arr := Parameter{Name: "a", Type: "array"}
	msel := Parameter{Name: "m", Type: "string", Multiselect: true, Enum: []string{"x", "y"}}
	cases := []struct {
		p    Parameter
		v    interface{}
		want string
	}{
		{str, "web", ""},
		{str, float64(12345), "must be a string"},
		{str, []interface{}{"webserverxyz"}, "must be a string"},
		{str, true, "must be a string"},
		{boo, true, ""},
		{boo, "false", ""},
		{boo, "yes", "must be true or false"},
		{boo, float64(1), "must be true or false"},
		{num, float64(3), ""},
		{num, "3", ""},
		{num, "-2", ""},
		{num, float64(2.5), "must be a whole number"},
		{num, "3a", "must be a whole number"},
		{num, []interface{}{"3"}, "must be a whole number"},
		{flt, "2.5", ""},
		{flt, float64(2.5), ""},
		{flt, "x", "must be a number"},
		{arr, []interface{}{"a", "b"}, ""},
		{arr, []string{"a"}, ""},
		{arr, "a", "must be a list of strings"},
		{arr, []interface{}{"a", float64(1)}, "must be a list of strings"},
		{msel, []interface{}{"x"}, ""},
		{msel, "x", "must be a list of strings"},
		{Parameter{Name: "u"}, float64(1), ""}, // no type: not checked
	}
	for _, c := range cases {
		if got := TypeError(c.p, c.v); got != c.want {
			t.Errorf("TypeError(%s %s, %#v) = %q, want %q", c.p.Type, c.p.Name, c.v, got, c.want)
		}
	}
}

// With StrictTypes a wrong type is the only message for the field: a list
// cannot sidestep a profile's maxLength.
func TestCheckCallerStrictTypes(t *testing.T) {
	base := &ClaimTemplate{Spec: ClaimTemplateSpec{Parameters: []Parameter{
		{Name: "name", Type: "string"},
		{Name: "workers", Type: "integer"},
	}}}
	eff := base.Effective(&RoleProfile{Roles: []string{"dev"}, Parameters: map[string]ParameterLimit{"name": {MaxLength: intp(5)}}})
	_, err := CheckCaller(eff, map[string]interface{}{"name": []interface{}{"webserverxyz"}, "workers": "two"},
		CallerCheck{Base: base, StrictTypes: true})
	verr, ok := err.(*ValidationError)
	if !ok || verr.Fields["name"] != "must be a string" || verr.Fields["workers"] != "must be a whole number" {
		t.Fatalf("err = %v", err)
	}
	if _, err := CheckCaller(eff, map[string]interface{}{"name": "web", "workers": "2", "empty": ""}, CallerCheck{Base: base, StrictTypes: true}); err != nil {
		t.Fatalf("valid values: %v", err)
	}
}

func intp(i int) *int { return &i }

// An empty value for a parameter the profile limits takes the effective
// default or is left out: the KCL module's own fallback is not limited.
func TestCheckCallerEmptyLimited(t *testing.T) {
	base := &ClaimTemplate{Spec: ClaimTemplateSpec{Parameters: []Parameter{
		{Name: "size", Type: "string", Enum: []string{"small", "large"}},
		{Name: "zone", Type: "string", Default: "z1", Enum: []string{"z1", "z2"}},
		{Name: "note", Type: "string"},
	}}}
	eff := base.Effective(&RoleProfile{Roles: []string{"dev"}, Parameters: map[string]ParameterLimit{
		"size": {Enum: []string{"small"}}, "zone": {Enum: []string{"z1"}},
	}})
	out, err := CheckCaller(eff, map[string]interface{}{"size": "", "zone": nil, "note": ""}, CallerCheck{Base: base, StrictTypes: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["size"]; ok {
		t.Errorf("size = %v, want left out (no default)", out["size"])
	}
	if out["zone"] != "z1" {
		t.Errorf("zone = %v, want the default z1", out["zone"])
	}
	if v, ok := out["note"]; !ok || v != "" {
		t.Errorf("note = %v, want kept (not limited)", v)
	}
}

// The template's own rule is checked with the caller's effective values: a
// profile default of the controlling parameter holds there too.
func TestCheckCallerBaseContext(t *testing.T) {
	base := &ClaimTemplate{Spec: ClaimTemplateSpec{Parameters: []Parameter{
		{Name: "use_case", Type: "string", Default: "prod", Enum: []string{"prod", "dev"}},
		{Name: "size", Type: "string", Enum: []string{"small", "medium", "large"},
			EnumWhen: map[string]map[string][]string{"use_case": {"prod": {"large"}}}},
	}}}
	eff := base.Effective(&RoleProfile{Roles: []string{"dev"}, Parameters: map[string]ParameterLimit{
		"use_case": {Default: "dev"}, "size": {Enum: []string{"small"}},
	}})
	_, err := CheckCaller(eff, map[string]interface{}{"size": "medium"}, CallerCheck{Base: base})
	verr, ok := err.(*ValidationError)
	if !ok || verr.Fields["size"] != "not allowed for your role (allowed: small)" {
		t.Fatalf("err = %v", err)
	}
}

// default on a valueFrom parameter would be overridden by the function.
func TestCheckLimitDefaultValueFrom(t *testing.T) {
	p := Parameter{Name: "net", Type: "string", ValueFrom: &ValueFromSpec{Function: "ip"}}
	got := checkLimit(p, ParameterLimit{Default: "x"})
	if len(got) == 0 || !strings.Contains(got[0], "default does not apply") {
		t.Fatalf("checkLimit = %v", got)
	}
}
