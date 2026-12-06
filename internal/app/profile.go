package app

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/functions"
	"gopkg.in/yaml.v3"
)

// profileYAML represents the structure of the profile file.
// Support both "templates" and the common misspelling "tenplates".
type profileYAML struct {
	Name      string                  `yaml:"name,omitempty"`
	Templates []TemplateEntry         `yaml:"templates"`
	Tenplates []TemplateEntry         `yaml:"tenplates"`
	Functions []functions.FunctionDef `yaml:"functions,omitempty"`
}

// ProfileResult holds everything loaded from a profile file.
type ProfileResult struct {
	Name      string // profile name (from YAML or derived from filename)
	Templates []*claimtemplate.ClaimTemplate
	Sources   []string
	Functions *functions.Registry
	// Missing lists the template entries the profile names that could not be
	// fetched and never loaded (entry => last error), see MissingTemplates
	// (#167).
	Missing map[string]string
	// Stale lists the template entries served from their last good content
	// because the latest fetch failed (entry => details), see StaleTemplates.
	Stale map[string]StaleTemplate
	// Refused lists the templates whose deployment profiles are invalid
	// (metadata.name => reason, #180). Their entry is in Missing as well;
	// the server serves no template of that name from any source, so a
	// template never goes out without the profiles meant to narrow it.
	Refused map[string]string
	// Unresolved lists the entries with deployment profiles that failed
	// before their template's name was ever known (entry => reason, #180),
	// e.g. a URL that never loaded. Any template could be theirs, so while
	// one is unresolved only templates narrowed by deployment profiles are
	// served (FilterRefused).
	Unresolved map[string]string
}

// LoadProfileWithFunctions loads templates and functions from a profile file.
// It fetches every remote entry (a fresh ProfileLoader, nothing remembered).
func LoadProfileWithFunctions(profilePath string) (*ProfileResult, error) {
	l := NewProfileLoader()
	ps := l.newPass(true)
	defer ps.cancel()
	return l.loadProfile(ps, profilePath)
}

// loadProfile loads one profile within a load pass.
func (l *ProfileLoader) loadProfile(ps *loadPass, profilePath string) (*ProfileResult, error) {
	p, err := parseProfile(ps.ctx, profilePath)
	if err != nil {
		return nil, err
	}

	profileName := resolveProfileName(p, profilePath)
	lr := l.loadTemplateEntries(ps, p)
	templates := lr.templates

	// Tag every template with the profile name
	for _, t := range templates {
		t.Metadata.Profile = profileName
	}

	return &ProfileResult{
		Name:       profileName,
		Templates:  templates,
		Sources:    lr.sources,
		Functions:  functions.NewRegistry(p.Functions),
		Missing:    lr.missing,
		Stale:      lr.stale,
		Refused:    lr.refused,
		Unresolved: lr.unresolved,
	}, nil
}

// WithheldTemplate is a template not served because of deployment
// profiles (#180); /health lists it under withheldTemplates.
type WithheldTemplate struct {
	// Reason is "refused" (its name was refused: a failed entry with
	// deployment profiles, or copies with different ones) or "unresolved"
	// (an entry with deployment profiles failed before its template's name
	// was known, so every template without deployment profiles is held).
	Reason string `json:"reason"`
	// Detail says which entry and why.
	Detail string `json:"detail"`
}

// Reasons of WithheldTemplate.
const (
	WithheldRefused    = "refused"
	WithheldUnresolved = "unresolved"
)

// FilterRefused removes from templates (all sources merged) what the
// profiles refused (#180), so no copy of a refused template is served
// without the deployment profiles meant to narrow it:
//   - a template whose name a profile refused, from any source;
//   - while an entry with deployment profiles is unresolved (its name never
//     known), every template without deployment profiles: any of them could
//     be the one it narrows. This is the closed choice; it lasts until the
//     entry's source was read once (a later failure refuses by the name read
//     then, and by `name:`). A `name:` is refused right away, but does not
//     end the unresolved state before the source was read: it may be a typo.
//     Templates with deployment profiles from other entries are served
//     meanwhile, with those entries' pins.
//
// It returns the kept templates and the withheld ones (name => why).
func FilterRefused(templates []*claimtemplate.ClaimTemplate, results []*ProfileResult) ([]*claimtemplate.ClaimTemplate, map[string]WithheldTemplate) {
	refused := RefusedTemplates(results)
	var unresolved []string
	for _, r := range results {
		for e := range r.Unresolved {
			unresolved = append(unresolved, e)
		}
	}
	sort.Strings(unresolved)
	var kept []*claimtemplate.ClaimTemplate
	var withheld map[string]WithheldTemplate
	hold := func(name string, w WithheldTemplate) {
		if withheld == nil {
			withheld = make(map[string]WithheldTemplate)
		}
		withheld[name] = w
	}
	for _, t := range templates {
		if why, ok := refused[t.Metadata.Name]; ok {
			hold(t.Metadata.Name, WithheldTemplate{Reason: WithheldRefused, Detail: why})
			continue
		}
		if len(unresolved) > 0 && !t.DeploymentProfiles {
			hold(t.Metadata.Name, WithheldTemplate{Reason: WithheldUnresolved, Detail: "entries with deployment profiles whose template name is unknown: " + strings.Join(unresolved, ", ")})
			continue
		}
		kept = append(kept, t)
	}
	return kept, withheld
}

// RefusedTemplates merges the Refused entries of several profile results
// (metadata.name => reason). It returns nil when none was refused.
func RefusedTemplates(results []*ProfileResult) map[string]string {
	var out map[string]string
	for _, r := range results {
		for n, why := range r.Refused {
			if out == nil {
				out = make(map[string]string)
			}
			out[n] = why
		}
	}
	return out
}

// StaleTemplates merges the Stale entries of several profile results. It
// returns nil when no template is served from a last good state.
func StaleTemplates(results []*ProfileResult) map[string]StaleTemplate {
	var out map[string]StaleTemplate
	for _, r := range results {
		for e, st := range r.Stale {
			if out == nil {
				out = make(map[string]StaleTemplate)
			}
			out[e] = st
		}
	}
	return out
}

// MissingTemplates merges the Missing entries of several profile results
// (entry => last error). It returns nil when every entry was fetched.
func MissingTemplates(results []*ProfileResult) map[string]string {
	var out map[string]string
	for _, r := range results {
		for e, why := range r.Missing {
			if out == nil {
				out = make(map[string]string)
			}
			out[e] = why
		}
	}
	return out
}

// LoadMultipleProfiles loads templates and functions from multiple colon-separated profile paths.
// Templates are merged by metadata.name (later profiles override earlier ones on conflict).
// Functions from all profiles are merged; duplicate function names cause an error.
// It fetches every remote entry (a fresh ProfileLoader, nothing remembered);
// the server uses ProfileLoader.LoadMultipleProfiles to keep state between
// reloads.
func LoadMultipleProfiles(profilePaths string) ([]*ProfileResult, error) {
	return NewProfileLoader().LoadMultipleProfiles(profilePaths, true)
}

// MergeProfileResults merges multiple ProfileResults into consolidated templates, sources, and functions.
// Duplicate function names across profiles cause an error. Copies of one
// template are merged by MergeTemplate; two copies with different
// deployment profiles add the name to the later result's Refused.
func MergeProfileResults(results []*ProfileResult) ([]*claimtemplate.ClaimTemplate, *functions.Registry, map[string]string, error) {
	merged := make(map[string]*claimtemplate.ClaimTemplate)
	importSources := make(map[string]string)
	var allFuncDefs []functions.FunctionDef
	seenFuncs := make(map[string]string) // func name -> profile name

	for _, r := range results {
		for i, t := range r.Templates {
			replaced, conflict := MergeTemplate(merged, t)
			if conflict != "" {
				// FilterRefused withholds the name from every source
				if r.Refused == nil {
					r.Refused = make(map[string]string)
				}
				r.Refused[t.Metadata.Name] = conflict
			}
			if replaced && i < len(r.Sources) {
				importSources[t.Metadata.Name] = r.Sources[i]
			}
		}

		// Collect functions, checking for duplicates
		for _, fd := range r.Functions.Defs() {
			if existingProfile, exists := seenFuncs[fd.Name]; exists {
				return nil, nil, nil, fmt.Errorf("duplicate function %q in profiles %q and %q", fd.Name, existingProfile, r.Name)
			}
			seenFuncs[fd.Name] = r.Name
			allFuncDefs = append(allFuncDefs, fd)
		}
	}

	templates := make([]*claimtemplate.ClaimTemplate, 0, len(merged))
	for _, t := range merged {
		templates = append(templates, t)
	}

	return templates, functions.NewRegistry(allFuncDefs), importSources, nil
}

// MergeTemplate puts t into merged under its metadata.name, by the rule
// for two copies of one template (#180), and reports whether t was taken:
//   - a copy with deployment profiles is never replaced by one without:
//     the pinned copy stays (closed), with a warning;
//   - two copies with different deployment profiles: conflict (the name is
//     to be refused, the reason returned);
//   - otherwise the later copy wins, as before.
func MergeTemplate(merged map[string]*claimtemplate.ClaimTemplate, t *claimtemplate.ClaimTemplate) (bool, string) {
	prev := merged[t.Metadata.Name]
	switch {
	case prev == nil || !prev.DeploymentProfiles:
		merged[t.Metadata.Name] = t
		return true, ""
	case !t.DeploymentProfiles:
		log.Printf("⚠️  template %s: a later copy without deployment profiles (profile %q) is ignored, the one with them (profile %q) stays", t.Metadata.Name, t.Metadata.Profile, prev.Metadata.Profile)
		return false, ""
	case !reflect.DeepEqual(prev.Spec.Profiles, t.Spec.Profiles):
		why := fmt.Sprintf("two copies with different deployment profiles (profiles %q and %q)", prev.Metadata.Profile, t.Metadata.Profile)
		log.Printf("⚠️  template %s: %s: refused", t.Metadata.Name, why)
		return false, why
	default:
		merged[t.Metadata.Name] = t
		return true, ""
	}
}

// SplitProfilePaths splits a colon-separated list of profile paths.
// Supports both local paths and URLs (colons in http:// and https://, in a
// host:port and in IPv6 literals are preserved).
func SplitProfilePaths(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	var paths []string
	remaining := raw
	for remaining != "" {
		// Check for URL prefix
		if strings.HasPrefix(remaining, "http://") || strings.HasPrefix(remaining, "https://") {
			// Find the next colon that is NOT part of the URL scheme
			scheme := "http://"
			if strings.HasPrefix(remaining, "https://") {
				scheme = "https://"
			}
			rest := remaining[len(scheme):]
			idx := urlSeparatorIndex(rest)
			if idx == -1 {
				paths = append(paths, remaining)
				break
			}
			paths = append(paths, remaining[:len(scheme)+idx])
			remaining = rest[idx+1:]
		} else {
			idx := strings.Index(remaining, ":")
			if idx == -1 {
				paths = append(paths, remaining)
				break
			}
			paths = append(paths, remaining[:idx])
			remaining = remaining[idx+1:]
		}
	}

	// Trim whitespace from each path
	var cleaned []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	return cleaned
}

// urlSeparatorIndex returns the index of the colon in rest (a URL without its
// scheme) that separates it from the next profile path, or -1 if there is none.
// A colon inside an IPv6 literal ("[::1]") or one that introduces a port
// (":<digits>" followed by "/", "?", "#", ":" or end of string) is part of the URL.
func urlSeparatorIndex(rest string) int {
	start := 0
	if strings.HasPrefix(rest, "[") {
		if end := strings.Index(rest, "]"); end != -1 {
			start = end + 1
		}
	}
	idx := strings.Index(rest[start:], ":")
	if idx == -1 {
		return -1
	}
	idx += start
	if n := portLen(rest[idx+1:]); n > 0 {
		after := idx + 1 + n
		next := strings.Index(rest[after:], ":")
		if next == -1 {
			return -1
		}
		return after + next
	}
	return idx
}

// portLen returns the length of a leading port number in s, or 0 if s does not
// start with digits followed by "/", "?", "#", ":" or end of string.
func portLen(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	if n == 0 {
		return 0
	}
	if n == len(s) || strings.ContainsRune("/?#:", rune(s[n])) {
		return n
	}
	return 0
}

// resolveProfileName returns the profile name from the YAML or derives it from the file path.
func resolveProfileName(p *profileYAML, profilePath string) string {
	if p.Name != "" {
		return p.Name
	}
	// Derive from filename: /path/to/flux-profiles.yaml -> "flux-profiles"
	base := filepath.Base(profilePath)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// LoadTemplatesFromProfile loads claim templates from a YAML profile file.
// profilePath can be a local file path or an HTTP/HTTPS URL. Individual
// entries inside the profile can also be local paths or URLs.
func LoadTemplatesFromProfile(profilePath string) ([]*claimtemplate.ClaimTemplate, []string, error) {
	l := NewProfileLoader()
	ps := l.newPass(true)
	defer ps.cancel()
	p, err := parseProfile(ps.ctx, profilePath)
	if err != nil {
		return nil, nil, err
	}

	lr := l.loadTemplateEntries(ps, p)
	return lr.templates, lr.sources, nil
}

// parseProfile reads and parses a profile YAML from a local path or URL.
// A remote profile is fetched with retries within ctx (the pass budget).
func parseProfile(ctx context.Context, profilePath string) (*profileYAML, error) {
	var data []byte
	if isRemote(profilePath) {
		body, err := fetchWithRetry(ctx, profilePath)
		if err != nil {
			return nil, fmt.Errorf("download profile from %s: %w", profilePath, err)
		}
		data = body
	} else {
		body, err := os.ReadFile(profilePath)
		if err != nil {
			return nil, fmt.Errorf("open profile: %w", err)
		}
		data = body
	}

	var p profileYAML
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&p); err != nil {
		return nil, fmt.Errorf("parse profile yaml: %w", err)
	}
	return &p, nil
}

// ProfileTemplateEntries returns the sources (local paths or URLs) of the
// template entries listed in a profile, without loading them. Deployment
// profiles are part of the profile file itself, so a change to them changes
// the profile's own hash (#180).
func ProfileTemplateEntries(profilePath string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), FetchBudget)
	defer cancel()
	p, err := parseProfile(ctx, profilePath)
	if err != nil {
		return nil, err
	}
	var sources []string
	for _, e := range profileEntries(p) {
		if e.Source != "" {
			sources = append(sources, e.Source)
		}
	}
	return sources, nil
}

// profileEntries returns the template entries of a parsed profile, without
// empty plain strings; an entry that failed to parse is kept (with Err).
func profileEntries(p *profileYAML) []TemplateEntry {
	var entries []TemplateEntry
	for _, e := range append(append([]TemplateEntry{}, p.Templates...), p.Tenplates...) {
		if e.Source != "" || e.Err != nil {
			entries = append(entries, e)
		}
	}
	return entries
}

// entriesResult is what loadTemplateEntries returns.
type entriesResult struct {
	templates  []*claimtemplate.ClaimTemplate
	sources    []string
	missing    map[string]string
	stale      map[string]StaleTemplate
	refused    map[string]string
	unresolved map[string]string
}

// loadTemplateEntries resolves template entries (local or remote) from a parsed
// profile. Entries that could not be fetched are skipped and returned in
// missing (entry => error), so the server can show them and the reload can
// fetch them again (#167). Remote entries go through l.remote: in a catch-up
// pass only the failed ones are fetched, and a template loaded before stays,
// from its last good content, when its fetch fails (returned in stale).
//
// An entry with deployment profiles (#180) gets them in place of the
// template's spec.profiles. When such an entry fails for any reason (it
// does not parse, its source cannot be fetched or loaded, its profiles are
// invalid) it is skipped and in missing, and its template's name is in
// refused, so that no other source serves the template without them. The
// name comes from the template itself (read leniently, also when it is
// invalid) or from the last time the source was read; when it was never
// known, the entry is in unresolved (see FilterRefused).
func (l *ProfileLoader) loadTemplateEntries(ps *loadPass, p *profileYAML) entriesResult {
	var res entriesResult
	skip := func(e string, err error) {
		if res.missing == nil {
			res.missing = make(map[string]string)
		}
		res.missing[e] = err.Error()
	}
	// fail skips an entry; one with deployment profiles also refuses its
	// template's name, or is unresolved without one
	fail := func(entry TemplateEntry, err error) {
		skip(entry.key(), err)
		if !entry.narrows() {
			return
		}
		// the declared name, and the name last read from the source: only
		// that one is certain. Until the source was read once, a declared
		// name may be a typo, so the entry is unresolved as well.
		if res.refused == nil {
			res.refused = make(map[string]string)
		}
		if entry.Name != "" {
			res.refused[entry.Name] = fmt.Sprintf("%s: %v", entry.key(), err)
		}
		if n := l.names[entry.Source]; entry.Source != "" && n != "" {
			res.refused[n] = fmt.Sprintf("%s: %v", entry.key(), err)
			return
		}
		if res.unresolved == nil {
			res.unresolved = make(map[string]string)
		}
		res.unresolved[entry.key()] = err.Error()
		res.missing[entry.key()] += " (template name unknown: only templates with deployment profiles are served until it loads)"
	}

	for _, entry := range profileEntries(p) {
		e := entry.Source
		if e != "" {
			ps.named[e] = true
		}
		if entry.Err != nil {
			// learn the template's name from the source, if readable, to
			// refuse it
			if e != "" {
				l.readName(ps, e)
			}
			log.Printf("⚠️  skip template entry %s: %v", entry.key(), entry.Err)
			fail(entry, entry.Err)
			continue
		}
		var (
			tmpl     *claimtemplate.ClaimTemplate
			err      error
			stalePtr *StaleTemplate
		)
		if isRemote(e) {
			r := l.remote(ps, e)
			if r.err != nil {
				log.Printf("⚠️  skip unreachable URL %s: %v", e, r.err)
				fail(entry, r.err)
				continue
			}
			tmpl, err = loadTemplateBytes(e, r.body)
			stalePtr = r.stale
		} else {
			body, rerr := os.ReadFile(e)
			if rerr != nil {
				log.Printf("⚠️  missing local template %s: %v (skipping)", e, rerr)
				fail(entry, rerr)
				continue
			}
			if n := rawName(body); n != "" {
				l.names[e] = n
			}
			tmpl, err = claimtemplate.LoadClaimTemplate(e)
		}
		if err != nil {
			log.Printf("⚠️  failed to load template %s: %v (skipping)", e, err)
			if entry.narrows() {
				// a plain entry keeps the behaviour before #180: only
				// logged (invalid templates are in /health invalidTemplates)
				fail(entry, err)
			}
			continue
		}
		l.names[e] = tmpl.Metadata.Name
		if entry.Name != "" && entry.Name != tmpl.Metadata.Name {
			merr := fmt.Errorf("template %s does not have the name the entry declares (name: %s)", tmpl.Metadata.Name, entry.Name)
			log.Printf("⚠️  refuse template %s: %v (not served)", e, merr)
			fail(entry, merr)
			continue
		}
		if perr := entry.applyProfiles(tmpl); perr != nil {
			log.Printf("⚠️  refuse template %s: %v (not served)", e, perr)
			fail(entry, perr)
			continue
		}
		if tmpl.DeploymentProfiles {
			log.Printf("template %s (%s): %d deployment profile(s) replace its spec.profiles", tmpl.Metadata.Name, e, len(entry.Profiles))
		}
		if stalePtr != nil {
			if res.stale == nil {
				res.stale = make(map[string]StaleTemplate)
			}
			res.stale[e] = *stalePtr
		}
		res.templates = append(res.templates, tmpl)
		res.sources = append(res.sources, e)
	}
	return res
}

// readName reads source only to learn its template's name (into l.names),
// for an entry that failed to parse: a remote source through l.remote (no
// second fetch in the pass), a local one from disk.
func (l *ProfileLoader) readName(ps *loadPass, source string) {
	if isRemote(source) {
		_ = l.remote(ps, source)
		return
	}
	if body, err := os.ReadFile(source); err == nil {
		if n := rawName(body); n != "" {
			l.names[source] = n
		}
	}
}

// loadTemplateBytes parses a fetched template through a temp file, so it
// goes through the same checks as a local one.
func loadTemplateBytes(u string, body []byte) (*claimtemplate.ClaimTemplate, error) {
	f, err := os.CreateTemp("", "claim-template-*"+filepath.Ext(u))
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return claimtemplate.LoadClaimTemplate(f.Name())
}
