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
