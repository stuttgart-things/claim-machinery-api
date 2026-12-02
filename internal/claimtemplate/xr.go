package claimtemplate

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

// XRType is the XR a template renders (spec.xr): every order of the template
// is one XR of this apiVersion and kind. Optional. Clients learn the kind
// from it before they render, e.g. an order service that offers a template
// only on the management clusters that take its kind; so it must not differ
// from what the module renders (CheckRenderedXR).
type XRType struct {
	// APIVersion is group/version, e.g. storage.example.com/v1alpha1.
	APIVersion string `yaml:"apiVersion" json:"apiVersion"`
	Kind       string `yaml:"kind" json:"kind"`
}

// String is "apiVersion, Kind=kind", as in messages.
func (x XRType) String() string { return x.APIVersion + ", Kind=" + x.Kind }

// CheckXR says what is wrong with spec.xr, or "" when it is unset or
// complete: both fields, apiVersion as group/version.
func (t *ClaimTemplate) CheckXR() string {
	x := t.Spec.XR
	if x == nil {
		return ""
	}
	if x.APIVersion == "" || x.Kind == "" {
		return fmt.Sprintf("spec.xr needs apiVersion and kind (got %q/%q)", x.APIVersion, x.Kind)
	}
	if g, v, ok := strings.Cut(x.APIVersion, "/"); !ok || g == "" || v == "" || strings.Contains(v, "/") {
		return fmt.Sprintf("spec.xr.apiVersion %q: want group/version", x.APIVersion)
	}
	return ""
}

// AnnotationSourcePath marks the document that is the order's own file:
// the XR (the same rule as the order service and the claims CLI).
const AnnotationSourcePath = "stuttgart-things.com/source-path"

// XRMismatchError: the render's XR is not the one spec.xr declares. The
// template or its module is wrong, not the order.
type XRMismatchError struct {
	Template           string
	Declared, Rendered XRType
}

func (e *XRMismatchError) Error() string {
	return fmt.Sprintf("template %s declares spec.xr %s, but it rendered %s", e.Template, e.Declared, e.Rendered)
}

// RenderedXR is the main object of a render: the first document that
// carries the stuttgart-things.com/source-path annotation, else the first
// document with an apiVersion and kind. (The order service groups documents
// into files by target-path first; for the renders of a claim module, one
// source-path document, both pick the same one.) A render without an object,
// e.g. only a top-level items: list, is an error.
func RenderedXR(rendered string) (XRType, error) {
	dec := yaml.NewDecoder(strings.NewReader(rendered))
	var first *XRType
	for {
		var doc struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
			Metadata   struct {
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"metadata"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return XRType{}, fmt.Errorf("reading the render: %w", err)
		}
		if doc.APIVersion == "" || doc.Kind == "" {
			continue
		}
		x := XRType{APIVersion: doc.APIVersion, Kind: doc.Kind}
		if doc.Metadata.Annotations[AnnotationSourcePath] != "" {
			return x, nil
		}
		if first == nil {
			first = &x
		}
	}
	if first == nil {
		return XRType{}, errors.New("the render holds no object")
	}
	return *first, nil
}

// CheckRenderedXR checks a render against spec.xr: nil when the template
// declares none or the render's XR (RenderedXR) is exactly the declared
// apiVersion and kind, else an *XRMismatchError (or the reading error).
func (t *ClaimTemplate) CheckRenderedXR(rendered string) error {
	if t.Spec.XR == nil {
		return nil
	}
	got, err := RenderedXR(rendered)
	if err != nil {
		return fmt.Errorf("template %s declares spec.xr %s: %w", t.Metadata.Name, *t.Spec.XR, err)
	}
	if got != *t.Spec.XR {
		return &XRMismatchError{Template: t.Metadata.Name, Declared: *t.Spec.XR, Rendered: got}
	}
	return nil
}
