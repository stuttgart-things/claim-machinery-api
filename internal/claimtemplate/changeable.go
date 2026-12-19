package claimtemplate

import "fmt"

// CheckChangeable lists what is wrong with the template's changeable
// parameters (machinery-order-service ADR 0009): an identity parameter
// cannot be changeable (the owner is a visibility grant, ADR 0001 there,
// and gets an action of its own), nor can a secret key (secret values never
// pass through the API, so nothing could re-render them).
func (t *ClaimTemplate) CheckChangeable() []string {
	var problems []string
	for _, p := range t.Spec.Parameters {
		if p.Changeable && p.Identity != "" {
			problems = append(problems, fmt.Sprintf("parameter %s: changeable cannot be combined with identity: %s", p.Name, p.Identity))
		}
	}
	for _, s := range t.Spec.Secrets {
		for _, p := range s.Parameters {
			if p.Changeable {
				problems = append(problems, fmt.Sprintf("secret %s, key %s: secret keys cannot be changeable", s.Name, p.Name))
			}
		}
	}
	return problems
}

// ChangeableParameters names the template's changeable parameters, in
// template order.
func (t *ClaimTemplate) ChangeableParameters() []string {
	var names []string
	for _, p := range t.Spec.Parameters {
		if p.Changeable {
			names = append(names, p.Name)
		}
	}
	return names
}
