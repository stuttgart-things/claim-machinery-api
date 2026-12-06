package app

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"gopkg.in/yaml.v3"
)

// TemplateEntry is one entry of a profile's template list (#180): a plain
// string (a local path or URL) or an object that also attaches role
// profiles to the template:
//
//	templates:
//	  - https://example.com/a.yaml          # plain
//	  - source: https://example.com/b.yaml  # object form
//	    profiles:
//	      - roles: [developer]
//	        parameters:
//	          size: {enum: [small]}
//
// Profiles of an entry (deployment profiles) replace the template's own
// spec.profiles. They are checked like the template's own
// (ClaimTemplate.CheckProfiles); an entry whose profiles are invalid is not
// served.
type TemplateEntry struct {
	// Source is the local path or URL of the template.
	Source string
	// Profiles are the deployment profiles; empty keeps the template's own
	// spec.profiles.
	Profiles []claimtemplate.RoleProfile
	// Err is why the entry could not be parsed (an unknown key, a wrong
	// type, no source). Such an entry is not loaded and is reported as
	// missing, instead of failing the whole profile: an entry with a typo
	// in its profiles must never be served without them.
	Err error
}

// entryObject is the object form of a TemplateEntry.
type entryObject struct {
	Source   string                      `yaml:"source"`
	Profiles []claimtemplate.RoleProfile `yaml:"profiles,omitempty"`
}

// UnmarshalYAML reads a plain string or the object form. The object form is
// decoded strictly (unknown keys are an error, e.g. "profile:" for
// "profiles:" or "paramters:"), since a dropped key would serve the template
// with less narrowing than intended. Errors are kept in Err, not returned,
// so one broken entry does not stop the others from loading.
func (e *TemplateEntry) UnmarshalYAML(n *yaml.Node) error {
	*e = TemplateEntry{}
	switch n.Kind {
	case yaml.ScalarNode:
		var s string
		if err := n.Decode(&s); err != nil {
			e.Err = err
			return nil
		}
		e.Source = strings.TrimSpace(s)
		return nil
	case yaml.MappingNode:
		// re-encode the node to decode it with KnownFields: a yaml.Node
		// has no strict decode of its own
		raw, err := yaml.Marshal(n)
		if err != nil {
			e.Err = err
			return nil
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		var obj entryObject
		if err := dec.Decode(&obj); err != nil {
			// keep the source, if readable, so the error is reported under it
			var loose entryObject
			_ = n.Decode(&loose)
			e.Source = strings.TrimSpace(loose.Source)
			e.Err = fmt.Errorf("invalid template entry: %w", err)
			return nil
		}
		e.Source = strings.TrimSpace(obj.Source)
		e.Profiles = obj.Profiles
		if e.Source == "" {
			e.Err = fmt.Errorf("invalid template entry: source is missing")
		}
		return nil
	default:
		e.Err = fmt.Errorf("invalid template entry (line %d): want a path, a URL or {source, profiles}", n.Line)
		return nil
	}
}

// key is how the entry is named in Missing: its source, or its position
// when it has none.
func (e TemplateEntry) key(i int) string {
	if e.Source != "" {
		return e.Source
	}
	return fmt.Sprintf("templates[%d]", i)
}

// applyProfiles replaces tmpl's spec.profiles with the entry's deployment
// profiles and checks them like the template's own. It returns an error,
// and leaves tmpl unusable, when they are invalid; with no deployment
// profiles it changes nothing.
func (e TemplateEntry) applyProfiles(tmpl *claimtemplate.ClaimTemplate) error {
	if len(e.Profiles) == 0 {
		return nil
	}
	tmpl.Spec.Profiles = e.Profiles
	tmpl.DeploymentProfiles = true
	if problems := tmpl.CheckProfiles(); len(problems) > 0 {
		return fmt.Errorf("template %s: invalid deployment profiles: %s", tmpl.Metadata.Name, strings.Join(problems, "; "))
	}
	return nil
}
