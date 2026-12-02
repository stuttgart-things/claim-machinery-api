package app

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	// fetched (entry => last error), see MissingTemplates (#167).
	Missing map[string]string
}

// LoadProfileWithFunctions loads templates and functions from a profile file.
func LoadProfileWithFunctions(profilePath string) (*ProfileResult, error) {
	p, err := parseProfile(profilePath)
	if err != nil {
		return nil, err
	}

	profileName := resolveProfileName(p, profilePath)
	templates, sources, missing := loadTemplateEntries(p)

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
	}, nil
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
func LoadMultipleProfiles(profilePaths string) ([]*ProfileResult, error) {
	paths := SplitProfilePaths(profilePaths)
	var results []*ProfileResult

	for _, p := range paths {
		result, err := LoadProfileWithFunctions(p)
		if err != nil {
			return nil, fmt.Errorf("load profile %s: %w", p, err)
		}
		results = append(results, result)
	}

	return results, nil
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
	p, err := parseProfile(profilePath)
	if err != nil {
		return nil, nil, err
	}

	templates, sources, _ := loadTemplateEntries(p)
	return templates, sources, nil
}

// parseProfile reads and parses a profile YAML from a local path or URL.
func parseProfile(profilePath string) (*profileYAML, error) {
	var reader io.ReadCloser

	if strings.HasPrefix(profilePath, "http://") || strings.HasPrefix(profilePath, "https://") {
		tmpPath, err := downloadToTemp(profilePath)
		if err != nil {
			return nil, fmt.Errorf("download profile from %s: %w", profilePath, err)
		}
		defer func() { _ = os.Remove(tmpPath) }()
		f, err := os.Open(tmpPath)
		if err != nil {
			return nil, fmt.Errorf("open downloaded profile: %w", err)
		}
		reader = f
	} else {
		f, err := os.Open(profilePath)
		if err != nil {
			return nil, fmt.Errorf("open profile: %w", err)
		}
		reader = f
	}
	defer func() { _ = reader.Close() }()

	var p profileYAML
	if err := yaml.NewDecoder(reader).Decode(&p); err != nil {
		return nil, fmt.Errorf("parse profile yaml: %w", err)
	}
	return &p, nil
}

// ProfileTemplateEntries returns the template entries (local paths or URLs)
// listed in a profile, without loading them.
func ProfileTemplateEntries(profilePath string) ([]string, error) {
	p, err := parseProfile(profilePath)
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
// fetch them again (#167).
func loadTemplateEntries(p *profileYAML) ([]*claimtemplate.ClaimTemplate, []string, map[string]string) {
	entries := profileEntries(p)

	var (
		out     []*claimtemplate.ClaimTemplate
		sources []string
		missing map[string]string
	)
	skip := func(e string, err error) {
		if missing == nil {
			missing = make(map[string]string)
		}
		missing[e] = err.Error()
	}

	for _, e := range entries {
		localPath := e
		if strings.HasPrefix(e, "http://") || strings.HasPrefix(e, "https://") {
			pth, err := downloadToTemp(e)
			if err != nil {
				log.Printf("⚠️  skip unreachable URL %s: %v", e, err)
				skip(e, err)
				continue
			}
			defer func() { _ = os.Remove(pth) }()
			localPath = pth
		} else {
			// Ensure local path exists
			if _, err := os.Stat(localPath); err != nil {
				log.Printf("⚠️  missing local template %s: %v (skipping)", localPath, err)
				skip(e, err)
				continue
			}
		}

		tmpl, err := claimtemplate.LoadClaimTemplate(localPath)
		if err != nil {
			log.Printf("⚠️  failed to load template %s: %v (skipping)", e, err)
			continue
		}
		out = append(out, tmpl)
		sources = append(sources, e)
	}

	return out, sources, missing
}

// Retries of a remote fetch that failed with a transient error (#167):
// FetchAttempts tries in all, waiting FetchBackoff, then twice as long, ...
// Variables so tests can shorten them.
var (
	FetchAttempts = 4
	FetchBackoff  = time.Second
)

// statusError is a fetch answered with a status outside 2xx/3xx.
type statusError struct {
	status string
	code   int
}

func (e *statusError) Error() string { return "unexpected status: " + e.status }

// transient reports whether a fetch error may pass on its own: a network
// error (timeout, DNS, refused), 429 or a 5xx. Other statuses (404, 403) are
// final.
func transient(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.code == http.StatusTooManyRequests || se.code >= 500
	}
	return true
}

// downloadToTemp fetches a URL into a temp file, retrying transient errors
// with backoff.
func downloadToTemp(u string) (string, error) {
	backoff := FetchBackoff
	for attempt := 1; ; attempt++ {
		pth, err := downloadOnce(u)
		if err == nil || !transient(err) || attempt >= FetchAttempts {
			if err != nil && attempt > 1 {
				err = fmt.Errorf("%w (after %d attempts)", err, attempt)
			}
			return pth, err
		}
		log.Printf("[profiles] fetch %s failed: %v (attempt %d/%d, retry in %s)", u, err, attempt, FetchAttempts, backoff)
		time.Sleep(backoff)
		backoff *= 2
	}
}

func downloadOnce(u string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(u)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return "", &statusError{status: resp.Status, code: resp.StatusCode}
	}

	// Make a temp file with a stable extension if possible
	ext := filepath.Ext(u)
	f, err := os.CreateTemp("", "claim-template-*"+ext)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
