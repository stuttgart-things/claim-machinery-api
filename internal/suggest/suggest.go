// Package suggest turns free text into a suggested order (#146): a template
// and parameter values, with where each value comes from and what is still
// missing. It renders, orders and stores nothing.
//
// The model only proposes. Which templates it may choose from, which
// parameters it sees and which values survive is decided here, with the same
// rules an order is checked against (claimtemplate.CheckParams).
package suggest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
)

// Where a suggested value comes from.
const (
	SourceSaid    = "said"    // the intent says so; Why quotes it
	SourceAssumed = "assumed" // the model's conclusion; Why is its reason
)

const (
	maxTexts   = 5
	maxTextLen = 300
)

// Provenance says why a value is suggested.
type Provenance struct {
	Source string `json:"source"`
	Why    string `json:"why,omitempty"`
}

// Suggestion is a proposed order. Template is empty when none fits.
type Suggestion struct {
	Template   string                 `json:"template"`
	Parameters map[string]interface{} `json:"parameters"`
	Provenance map[string]Provenance  `json:"provenance"`
	// Missing are the parameters the orderer still has to give: required
	// ones without a suggestion, and ones whose suggested value or default
	// the template (or the caller's profile) does not allow. They are not
	// in Parameters.
	Missing      []string `json:"missing"`
	Questions    []string `json:"questions"`
	Alternatives []string `json:"alternatives"`
	// NotCovered quotes what the intent asks for but the template has no
	// parameter for, e.g. a lifetime: said back instead of dropped silently.
	NotCovered []string `json:"notCovered"`
	// Model is what the endpoint says has answered; a gateway may name only
	// its alias.
	Model string `json:"model,omitempty"`
}

// templateAnswer and parameterAnswer are the schemas of the model's answers.
type templateAnswer struct {
	Template     *string       `json:"template"`
	Alternatives []alternative `json:"alternatives"`
	Questions    []string      `json:"questions"`
}

// alternative is another template, with the words of the intent for it.
type alternative struct {
	Name  string `json:"name"`
	Quote string `json:"quote"`
}

// UnmarshalJSON also takes a bare name, i.e. one without a quote: not worth
// failing the whole suggestion for.
func (a *alternative) UnmarshalJSON(b []byte) error {
	if json.Unmarshal(b, &a.Name) == nil {
		return nil
	}
	type plain alternative
	return json.Unmarshal(b, (*plain)(a))
}

type parameterAnswer struct {
	Parameters *[]parameterValue `json:"parameters"`
	NotCovered []string          `json:"notCovered"`
	Questions  []string          `json:"questions"`
}

type parameterValue struct {
	Name   string      `json:"name"`
	Value  interface{} `json:"value"`
	Source string      `json:"source"`
	Quote  string      `json:"quote"`
	Why    string      `json:"why"`
}

// Suggest proposes an order for intent. candidates are the templates the
// caller may order, each as the caller's profile narrows it
// (claimtemplate.Effective); with exactly one the model does not choose.
func (s *Suggester) Suggest(ctx context.Context, intent string, candidates []*claimtemplate.ClaimTemplate) (*Suggestion, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	out := &Suggestion{
		Parameters:   map[string]interface{}{},
		Provenance:   map[string]Provenance{},
		Missing:      []string{},
		Questions:    []string{},
		Alternatives: []string{},
		NotCovered:   []string{},
	}
	if len(candidates) == 0 {
		return nil, errors.New("no candidate templates")
	}
	tmpl := candidates[0]
	var others choice
	if len(candidates) > 1 {
		var err error
		if tmpl, others, err = s.choose(ctx, intent, candidates, out); err != nil {
			return nil, err
		}
		if tmpl == nil {
			return out, nil
		}
	}
	out.Template = tmpl.Metadata.Name
	if err := s.fill(ctx, intent, tmpl, out); err != nil {
		return nil, err
	}
	for _, alt := range others.alternatives {
		if speaksAgainst(alt.Quote, intent, tmpl, out.Provenance) {
			out.Alternatives = append(out.Alternatives, alt.Name)
		}
	}
	if len(out.Alternatives) > 0 {
		out.Questions = texts(append(others.questions, out.Questions...))
	}
	for _, t := range candidates {
		n := t.Metadata.Name
		if n != out.Template && !slices.Contains(out.Alternatives, n) && offersMore(t, tmpl, out.NotCovered) {
			out.Alternatives = append(out.Alternatives, n)
		}
	}
	return out, nil
}

// offersMore: other has an allowed value for something the chosen template has
// no parameter for, e.g. "podman" (#214). The model chooses before it sees
// parameters, so it cannot know. Only whole words count, as the value is
// written.
func offersMore(other, chosen *claimtemplate.ClaimTemplate, notCovered []string) bool {
	return slices.ContainsFunc(notCovered, func(quote string) bool {
		return hasValue(other, quote) && !hasValue(chosen, quote)
	})
}

// hasValue: an allowed value of an offered parameter is among the words of the
// text. Single characters (size "S") and plain numbers say too little.
func hasValue(t *claimtemplate.ClaimTemplate, text string) bool {
	in := " " + strings.Join(words(text), " ") + " "
	for _, p := range offeredParams(t) {
		for _, v := range p.Enum {
			w := strings.Join(words(v), " ")
			if len(w) > 1 && strings.ContainsFunc(w, unicode.IsLetter) && strings.Contains(in, " "+w+" ") {
				return true
			}
		}
	}
	return false
}

// choice is what else could be meant. Whether it is worth asking shows only
// once the chosen template is filled in.
type choice struct {
	alternatives []alternative
	questions    []string
}

// choose lets the model pick the template; nil when none fits, then out says
// what to ask. A name that is no candidate is an error.
func (s *Suggester) choose(ctx context.Context, intent string, candidates []*claimtemplate.ClaimTemplate, out *Suggestion) (*claimtemplate.ClaimTemplate, choice, error) {
	var others choice
	type entry struct {
		Name        string   `json:"name"`
		Title       string   `json:"title,omitempty"`
		Description string   `json:"description,omitempty"`
		Tags        []string `json:"tags,omitempty"`
	}
	byName := make(map[string]*claimtemplate.ClaimTemplate, len(candidates))
	list := make([]entry, 0, len(candidates))
	for _, t := range candidates {
		m := t.Metadata
		byName[m.Name] = t
		list = append(list, entry{m.Name, m.Title, m.Description, m.Tags})
	}
	user, err := prompt("templates", list, intent)
	if err != nil {
		return nil, others, err
	}
	var a templateAnswer
	if out.Model, err = s.ask(ctx, choosePrompt, user, &a); err != nil {
		return nil, others, err
	}
	if a.Template == nil {
		return nil, others, fmt.Errorf("%w: no template field", ErrBadAnswer)
	}
	for _, alt := range a.Alternatives {
		known := slices.ContainsFunc(others.alternatives, func(o alternative) bool { return o.Name == alt.Name })
		if byName[alt.Name] != nil && alt.Name != *a.Template && !known {
			others.alternatives = append(others.alternatives, alt)
		}
	}
	others.questions = a.Questions
	if *a.Template == "" {
		for _, alt := range others.alternatives {
			out.Alternatives = append(out.Alternatives, alt.Name)
		}
		out.Questions = texts(others.questions)
		return nil, others, nil
	}
	tmpl := byName[*a.Template]
	if tmpl == nil {
		return nil, others, fmt.Errorf("%w: a template that is not on offer", ErrBadAnswer)
	}
	return tmpl, others, nil
}

// fill lets the model propose parameter values and keeps the valid ones.
func (s *Suggester) fill(ctx context.Context, intent string, tmpl *claimtemplate.ClaimTemplate, out *Suggestion) error {
	offered := offeredParams(tmpl)
	if len(offered) == 0 {
		return nil
	}
	m := tmpl.Metadata
	user, err := prompt("template", map[string]interface{}{
		"name": m.Name, "title": m.Title, "description": m.Description, "parameters": describe(offered),
	}, intent)
	if err != nil {
		return err
	}
	var a parameterAnswer
	model, err := s.ask(ctx, fillPrompt, user, &a)
	if err != nil {
		return err
	}
	if model != "" {
		out.Model = model
	}
	if a.Parameters == nil {
		return fmt.Errorf("%w: no parameters field", ErrBadAnswer)
	}

	values := map[string]interface{}{}
	rejected := map[string]bool{}
	for _, v := range *a.Parameters {
		if v.Source != SourceSaid && v.Source != SourceAssumed {
			return fmt.Errorf("%w: unknown source of a value", ErrBadAnswer)
		}
		i := slices.IndexFunc(offered, func(p claimtemplate.Parameter) bool { return p.Name == v.Name })
		if i < 0 || isBlank(v.Value) {
			continue // hidden, bound to the login, invented, or no value
		}
		if _, twice := values[v.Name]; twice {
			return fmt.Errorf("%w: two values for one parameter", ErrBadAnswer)
		}
		cv, msg := claimtemplate.Coerce(offered[i], v.Value)
		if msg != "" {
			rejected[v.Name] = true
			continue
		}
		values[v.Name] = cv
		out.Provenance[v.Name] = provenance(v, intent)
	}

	values, out.Missing = check(tmpl, offered, values, rejected)
	for name := range out.Provenance {
		if _, kept := values[name]; !kept {
			delete(out.Provenance, name)
		}
	}
	for _, p := range offered {
		if v, ok := values[p.Name]; ok {
			out.Parameters[p.Name] = native(p, v)
		}
	}
	for _, q := range texts(a.NotCovered) {
		if quoted(q, intent) {
			out.NotCovered = append(out.NotCovered, q)
		}
	}
	if len(out.Missing) > 0 {
		out.Questions = texts(a.Questions)
	}
	return nil
}

// check removes from values what the template does not allow and what does
// not apply (showWhen), and names what is missing, in template order.
// Removing a value can change which others apply or are allowed, so it runs
// until nothing is removed anymore.
func check(tmpl *claimtemplate.ClaimTemplate, offered []claimtemplate.Parameter, values map[string]interface{}, rejected map[string]bool) (map[string]interface{}, []string) {
	var fields claimtemplate.FieldErrors
	for {
		fields = nil
		_, err := claimtemplate.CheckParams(tmpl, values)
		var verr *claimtemplate.ValidationError
		if errors.As(err, &verr) {
			fields = verr.Fields
		}
		removed := false
		for name := range fields {
			if _, ok := values[name]; ok {
				delete(values, name)
				rejected[name] = true
				removed = true
			}
		}
		if !removed {
			break
		}
	}
	active, effective := claimtemplate.ActiveParams(tmpl, values)
	missing := []string{}
	for _, p := range offered {
		if !active[p.Name] {
			delete(values, p.Name)
			continue
		}
		if _, ok := values[p.Name]; ok {
			continue
		}
		// Required free text is missing even with a default: name "demo" is
		// an example, not the orderer's choice. The default of a list of
		// allowed values is a real one.
		open := p.Required && (p.Default == nil || p.AllowedValues(effective) == nil)
		if open || rejected[p.Name] || fields[p.Name] != "" {
			missing = append(missing, p.Name)
		}
	}
	return values, missing
}

// offeredParams are the parameters the model may see and set: not hidden,
// not fixed by the caller's profile, not bound to the login, not set by the
// order service, and not computed by a function.
func offeredParams(t *claimtemplate.ClaimTemplate) []claimtemplate.Parameter {
	var out []claimtemplate.Parameter
	for _, p := range t.Spec.Parameters {
		if p.Hidden || p.Fixed || p.Identity != "" || p.ValueFrom != nil ||
			p.Name == claimtemplate.IdentityOwner || slices.Contains(claimtemplate.ServiceParams, p.Name) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// provenance keeps "said" only when the quote really is in the intent.
func provenance(v parameterValue, intent string) Provenance {
	if q := clean(v.Quote); v.Source == SourceSaid && quoted(q, intent) {
		return Provenance{Source: SourceSaid, Why: q}
	}
	return Provenance{Source: SourceAssumed, Why: clean(v.Why)}
}

// quoted: q is not empty and its words are in the intent.
func quoted(q, intent string) bool {
	return q != "" && strings.Contains(fold(intent), fold(q))
}

// speaksAgainst: the quote is in the intent and has a word that the chosen
// template does not account for, neither in how it describes itself nor in the
// values taken from the intent. "small VM" is no reason to offer another
// template when the chosen one is a VM with a size. The model likes to offer
// every template of a kind.
func speaksAgainst(quote, intent string, chosen *claimtemplate.ClaimTemplate, values map[string]Provenance) bool {
	if !quoted(quote, intent) {
		return false
	}
	m := chosen.Metadata
	own := words(strings.Join(append([]string{m.Name, m.Title, m.Description}, m.Tags...), " "))
	for _, v := range values {
		if v.Source == SourceSaid {
			own = append(own, words(v.Why)...)
		}
	}
	return slices.ContainsFunc(words(quote), func(w string) bool { return !slices.Contains(own, w) })
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func fold(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// texts are the model's non-empty sentences, cleaned and limited.
func texts(in []string) []string {
	out := []string{}
	for _, s := range in {
		if s = clean(s); s != "" && !slices.Contains(out, s) && len(out) < maxTexts {
			out = append(out, s)
		}
	}
	return out
}

// clean puts a text of the model on one line and cuts it.
func clean(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > maxTextLen {
		s = string(r[:maxTextLen-1]) + "…"
	}
	return s
}

func isBlank(v interface{}) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(t) == ""
	case []interface{}:
		return len(t) == 0
	}
	return false
}

// native is a checked value in its JSON type: Coerce turns booleans and
// numbers into text.
func native(p claimtemplate.Parameter, v interface{}) interface{} {
	s, ok := v.(string)
	if !ok {
		return v
	}
	switch p.Type {
	case "boolean":
		return s == "true"
	case "integer", "number":
		return json.Number(s)
	}
	return v
}
