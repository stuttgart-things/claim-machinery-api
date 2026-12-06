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
	// Name, optional in the object form, is the metadata.name the template
	// must have. A failed entry with a name refuses just that name, never
	// every template (see FilterRefused); a template with another name is
	// refused.
	Name string
	// Profiles are the deployment profiles; empty keeps the template's own
	// spec.profiles.
	Profiles []claimtemplate.RoleProfile
	// Err is why the entry could not be parsed (an unknown key, a wrong
	// type, no source). Such an entry is not loaded and is reported as
	// missing, instead of failing the whole profile: an entry with a typo
	// in its profiles must never be served without them.
	Err error
	// Line is the entry's line in the profile file, for messages.
	Line int
}

// entryObject is the object form of a TemplateEntry.
type entryObject struct {
	Source   string                      `yaml:"source"`
	Name     string                      `yaml:"name,omitempty"`
	Profiles []claimtemplate.RoleProfile `yaml:"profiles,omitempty"`
}

// UnmarshalYAML reads a plain string or the object form. The object form is
// decoded strictly (unknown keys are an error, e.g. "profile:" for
// "profiles:" or "paramters:"), since a dropped key would serve the template
// with less narrowing than intended. Errors are kept in Err, not returned,
// so one broken entry does not stop the others from loading.
func (e *TemplateEntry) UnmarshalYAML(n *yaml.Node) error {
	*e = TemplateEntry{Line: n.Line}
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
			e.Name = strings.TrimSpace(loose.Name)
			e.Err = fmt.Errorf("invalid template entry (line %d): %w", n.Line, err)
			return nil
		}
		e.Source = strings.TrimSpace(obj.Source)
		e.Name = strings.TrimSpace(obj.Name)
		e.Profiles = obj.Profiles
		if e.Source == "" {
			e.Err = fmt.Errorf("invalid template entry (line %d): source is missing", n.Line)
		}
		return nil
	default:
		e.Err = fmt.Errorf("invalid template entry (line %d): want a path, a URL or {source, profiles}", n.Line)
		return nil
	}
}

// key is how the entry is named in Missing: its source, or its line in the
// profile file when it has none.
func (e TemplateEntry) key() string {
	if e.Source != "" {
		return e.Source
	}
	return fmt.Sprintf("template entry at line %d", e.Line)
}

// narrows reports whether the entry is meant to narrow its template with
// deployment profiles: it has some, or it failed to parse (and may have
// had some). A failure of such an entry must refuse the template's name.
func (e TemplateEntry) narrows() bool {
	return len(e.Profiles) > 0 || e.Err != nil || e.Name != ""
}

// rawName is metadata.name of a template body, read leniently (also from a
// template that is invalid otherwise), or "".
func rawName(body []byte) string {
	var t struct {
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
	}
	if yaml.Unmarshal(body, &t) != nil {
		return ""
	}
	return strings.TrimSpace(t.Metadata.Name)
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
