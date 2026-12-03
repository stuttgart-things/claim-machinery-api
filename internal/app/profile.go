package app

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/functions"
	"gopkg.in/yaml.v3"
)

// profileYAML represents the structure of the profile file.
// Support both "templates" and the common misspelling "tenplates".
type profileYAML struct {
	Name      string                  `yaml:"name,omitempty"`
	Templates []string                `yaml:"templates"`
	Tenplates []string                `yaml:"tenplates"`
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
	templates, sources, missing, stale := l.loadTemplateEntries(ps, p)

	// Tag every template with the profile name
	for _, t := range templates {
		t.Metadata.Profile = profileName
	}

	return &ProfileResult{
		Name:      profileName,
		Templates: templates,
		Sources:   sources,
		Functions: functions.NewRegistry(p.Functions),
		Missing:   missing,
		Stale:     stale,
	}, nil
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
// Duplicate function names across profiles cause an error.
func MergeProfileResults(results []*ProfileResult) ([]*claimtemplate.ClaimTemplate, *functions.Registry, map[string]string, error) {
	merged := make(map[string]*claimtemplate.ClaimTemplate)
	importSources := make(map[string]string)
	var allFuncDefs []functions.FunctionDef
	seenFuncs := make(map[string]string) // func name -> profile name

	for _, r := range results {
		for i, t := range r.Templates {
			merged[t.Metadata.Name] = t
			if i < len(r.Sources) {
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

	templates, sources, _, _ := l.loadTemplateEntries(ps, p)
	return templates, sources, nil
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

// ProfileTemplateEntries returns the template entries (local paths or URLs)
// listed in a profile, without loading them.
func ProfileTemplateEntries(profilePath string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), FetchBudget)
	defer cancel()
	p, err := parseProfile(ctx, profilePath)
	if err != nil {
		return nil, err
	}
	return profileEntries(p), nil
}

// profileEntries returns the non-empty template entries of a parsed profile.
func profileEntries(p *profileYAML) []string {
	var entries []string
	for _, e := range append(append([]string{}, p.Templates...), p.Tenplates...) {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

// loadTemplateEntries resolves template entries (local or remote) from a parsed
// profile. Entries that could not be fetched are skipped and returned in
// missing (entry => error), so the server can show them and the reload can
// fetch them again (#167). Remote entries go through l.remote: in a catch-up
// pass only the failed ones are fetched, and a template loaded before stays,
// from its last good content, when its fetch fails (returned in stale).
func (l *ProfileLoader) loadTemplateEntries(ps *loadPass, p *profileYAML) ([]*claimtemplate.ClaimTemplate, []string, map[string]string, map[string]StaleTemplate) {
	entries := profileEntries(p)

	var (
		out     []*claimtemplate.ClaimTemplate
		sources []string
		missing map[string]string
		stale   map[string]StaleTemplate
	)
	skip := func(e string, err error) {
		if missing == nil {
			missing = make(map[string]string)
		}
		missing[e] = err.Error()
	}

	for _, e := range entries {
		var (
			tmpl *claimtemplate.ClaimTemplate
			err  error
		)
		if isRemote(e) {
			r := l.remote(ps, e)
			if r.err != nil {
				log.Printf("⚠️  skip unreachable URL %s: %v", e, r.err)
				skip(e, r.err)
				continue
			}
			tmpl, err = loadTemplateBytes(e, r.body)
			if err == nil && r.stale != nil {
				if stale == nil {
					stale = make(map[string]StaleTemplate)
				}
				st := *r.stale
				st.Template = tmpl.Metadata.Name
				stale[e] = st
			}
		} else {
			// Ensure local path exists
			if _, serr := os.Stat(e); serr != nil {
				log.Printf("⚠️  missing local template %s: %v (skipping)", e, serr)
				skip(e, serr)
				continue
			}
			tmpl, err = claimtemplate.LoadClaimTemplate(e)
		}
		if err != nil {
			log.Printf("⚠️  failed to load template %s: %v (skipping)", e, err)
			continue
		}
		out = append(out, tmpl)
		sources = append(sources, e)
	}

	return out, sources, missing, stale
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
