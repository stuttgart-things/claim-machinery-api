package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Remote fetches of profiles and templates (#167). Variables so tests can
// shorten them.
var (
	// FetchAttempts is how often one fetch is tried in all when it fails
	// with a transient error, waiting FetchBackoff, then twice as long, ...
	FetchAttempts = 4
	FetchBackoff  = time.Second
	// FetchTimeout bounds a single request.
	FetchTimeout = 30 * time.Second
	// FetchBudget bounds all fetches of one load pass (start-up, a reload or
	// a catch-up), retries and waits included. Once it is used up, the
	// remaining entries are not fetched in this pass and fail with a
	// transient error (missing, or stale if loaded before), so the next
	// reload tick tries them again. Many unreachable URLs therefore cannot
	// hold up the start for minutes.
	FetchBudget = 60 * time.Second
	// FinalRetryBackoff and FinalRetryBackoffMax space out the catch-up
	// fetches of an entry that failed with a final error (404, 403, ...):
	// FinalRetryBackoff after the first failure, doubling with every further
	// one, at most FinalRetryBackoffMax. A transient error (429, 5xx,
	// timeout, ...) is fetched again on the next tick. A reload after a
	// profile change fetches every entry at once, whatever its backoff.
	FinalRetryBackoff    = 5 * time.Minute
	FinalRetryBackoffMax = time.Hour
)

// LoaderUserAgent is the User-Agent of the profile and template fetches, so
// they can be told apart from the auto-reload's change check in logs.
const LoaderUserAgent = "claim-machinery-api (profile loader)"

// TransientStatus reports whether an HTTP status may pass on its own (429 or
// a 5xx); any other status outside 2xx/3xx is final.
func TransientStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// statusError is a fetch answered with a status outside 2xx/3xx.
type statusError struct {
	status string
	code   int
}

func (e *statusError) Error() string { return "unexpected status: " + e.status }

// transient reports whether a fetch error may pass on its own: 429, a 5xx, a
// timeout (incl. a used-up fetch budget), a DNS error, a refused or a reset
// connection. Everything else (404, 403, a TLS or URL error, ...) is final.
func transient(err error) bool {
	if err == nil {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return TransientStatus(se.code)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}

// isRemote reports whether a profile path or template entry is a URL.
func isRemote(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// fetchWithRetry fetches a URL, retrying transient errors with backoff while
// the pass budget in ctx lasts.
func fetchWithRetry(ctx context.Context, u string) ([]byte, error) {
	backoff := FetchBackoff
	var lastErr error
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				// used up while waiting for the next attempt: keep the
				// error that made us wait
				return nil, fmt.Errorf("fetch budget of %s used up after %d attempts: %w", FetchBudget, attempt-1, lastErr)
			}
			return nil, fmt.Errorf("not fetched, fetch budget of %s used up: %w", FetchBudget, context.DeadlineExceeded)
		}
		body, err := fetchOnce(ctx, u)
		if err == nil {
			return body, nil
		}
		if !transient(err) || attempt >= FetchAttempts {
			if attempt > 1 {
				err = fmt.Errorf("%w (after %d attempts)", err, attempt)
			}
			return nil, err
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < backoff {
			return nil, fmt.Errorf("fetch budget of %s used up after %d attempts: %w", FetchBudget, attempt, err)
		}
		lastErr = err
		log.Printf("[profiles] fetch %s failed: %v (attempt %d/%d, retry in %s)", u, err, attempt, FetchAttempts, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// fetchOnce GETs a URL and returns its body.
func fetchOnce(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", LoaderUserAgent)
	client := &http.Client{Timeout: FetchTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return nil, &statusError{status: resp.Status, code: resp.StatusCode}
	}
	return io.ReadAll(resp.Body)
}

// ProfileLoader loads profiles and remembers, per remote template entry, the
// last good content and the last error, between the start-up load and the
// reloads of a running server (#167):
//
//   - A full pass (start-up, profile change) fetches every remote entry.
//   - A catch-up pass (no profile change, but entries Due) fetches only the
//     entries that failed and whose backoff has passed; every other entry
//     keeps the content loaded before, without a request.
//   - When a fetch fails, with any error (429, 5xx, but also 404, 403), an
//     entry that was loaded before keeps its last good content and is
//     reported as stale (StaleTemplate). Template URLs are pinned: a 404 on
//     a URL that loaded before means a deleted tag, an outage or a
//     misconfiguration, not a changed template, and must not take ordering
//     down. A template leaves the catalog only when no profile names it.
//   - An entry that never loaded is missing (ProfileResult.Missing).
//
// Local entries are read on every pass; they need no network.
type ProfileLoader struct {
	mu      sync.Mutex
	entries map[string]*entryState
	// names is the last metadata.name read from each template source,
	// local or remote, also from a body that failed to load (#180): when an
	// entry with deployment profiles fails later, its name is refused.
	names map[string]string
	now   func() time.Time
}

// entryState is what the loader remembers about one remote template entry.
type entryState struct {
	body          []byte    // last good content (parses as a template); nil if it never loaded
	name          string    // metadata.name of body
	err           error     // last fetch error; nil after a success
	final         bool      // err is final (404, ...), see transient
	finalFailures int       // consecutive final errors; a transient error or a success resets it
	failingSince  time.Time // first failure since the last success
	nextTry       time.Time // a catch-up pass does not fetch before
}

// StaleTemplate is a template entry served from its last good content
// because its latest fetch failed (#167); /health shows it.
type StaleTemplate struct {
	// Template is the metadata.name of the template served.
	Template string `json:"template"`
	// Error is the latest fetch error.
	Error string `json:"error"`
	// Since is the first failed fetch since the last success.
	Since time.Time `json:"since"`
	// NextTry is when the reload fetches it again after a final error;
	// nil after a transient one (next tick).
	NextTry *time.Time `json:"nextTry,omitempty"`
	// Served says what the catalog serves meanwhile.
	Served string `json:"served"`
}

// staleServed is StaleTemplate.Served.
const staleServed = "last good content"

// NewProfileLoader returns a loader without remembered entries.
func NewProfileLoader() *ProfileLoader {
	return &ProfileLoader{entries: make(map[string]*entryState), names: make(map[string]string), now: time.Now}
}

// loadPass is one load of all profiles: its budget and, per remote entry, the
// result already got in this pass (an entry in two profiles is fetched once).
type loadPass struct {
	ctx    context.Context
	cancel context.CancelFunc
	full   bool
	seen   map[string]entryResult
	// named are the template sources the profiles of this pass name
	named map[string]bool
}

type entryResult struct {
	body  []byte
	err   error
	stale *StaleTemplate // set when body is the last good content of a failing entry
}

func (l *ProfileLoader) newPass(full bool) *loadPass {
	ctx, cancel := context.WithTimeout(context.Background(), FetchBudget)
	return &loadPass{ctx: ctx, cancel: cancel, full: full, seen: make(map[string]entryResult), named: make(map[string]bool)}
}

// LoadMultipleProfiles loads the colon-separated profiles like the package
// function LoadMultipleProfiles. full fetches every remote template entry;
// otherwise only the failed entries that are due are fetched (catch-up) and
// all others keep their previous content.
func (l *ProfileLoader) LoadMultipleProfiles(profilePaths string, full bool) ([]*ProfileResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ps := l.newPass(full)
	defer ps.cancel()

	var results []*ProfileResult
	for _, p := range SplitProfilePaths(profilePaths) {
		result, err := l.loadProfile(ps, p)
		if err != nil {
			return nil, fmt.Errorf("load profile %s: %w", p, err)
		}
		results = append(results, result)
	}
	// forget entries no profile names any more
	for e := range l.entries {
		if _, ok := ps.seen[e]; !ok {
			delete(l.entries, e)
		}
	}
	for e := range l.names {
		if !ps.named[e] {
			delete(l.names, e)
		}
	}
	return results, nil
}

// Due returns the remote template entries a catch-up pass would fetch now:
// those whose last fetch failed and whose backoff has passed, sorted.
func (l *ProfileLoader) Due() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	var out []string
	for e, st := range l.entries {
		if st.err != nil && !now.Before(st.nextTry) {
			out = append(out, e)
		}
	}
	sort.Strings(out)
	return out
}

// remote returns the content of a remote template entry for this pass,
// fetching it when the pass is full, the entry is new, or it failed and its
// backoff has passed. Caller holds l.mu.
func (l *ProfileLoader) remote(ps *loadPass, e string) entryResult {
	if r, ok := ps.seen[e]; ok {
		return r
	}
	st := l.entries[e]
	if st == nil {
		st = &entryState{}
		l.entries[e] = st
	}
	now := l.now()
	isNew := st.body == nil && st.err == nil
	due := ps.full || isNew || (st.err != nil && !now.Before(st.nextTry))

	var r entryResult
	switch {
	case !due && st.body != nil:
		r.body = st.body
	case !due:
		r.err = st.describe()
	default:
		body, err := fetchWithRetry(ps.ctx, e)
		var name string
		if err == nil {
			if n := rawName(body); n != "" {
				l.names[e] = n
			}
			// take a new body over only once it parses as a template: a 200
			// with e.g. an HTML error page must not replace the last good one
			if tmpl, perr := loadTemplateBytes(e, body); perr != nil {
				err = fmt.Errorf("parse template: %w", perr)
			} else {
				name = tmpl.Metadata.Name
			}
		}
		if err == nil {
			*st = entryState{body: body, name: name}
			r.body = body
			break
		}
		if st.err == nil {
			st.failingSince = now
		}
		st.err, st.final = err, !transient(err)
		if st.final {
			st.finalFailures++
		} else {
			st.finalFailures = 0
		}
		st.nextTry = now.Add(st.retryDelay())
		if st.body != nil {
			log.Printf("⚠️  fetch %s failed: %v (serving the last good content)", e, st.describe())
			r.body = st.body
		} else {
			r.err = st.describe()
		}
	}
	if r.body != nil && st.err != nil {
		r.stale = &StaleTemplate{Template: st.name, Error: st.err.Error(), Since: st.failingSince, Served: staleServed}
		if st.final {
			next := st.nextTry
			r.stale.NextTry = &next
		}
	}
	ps.seen[e] = r
	return r
}

// retryDelay is how long a catch-up pass waits before fetching a failed entry
// again: nothing after a transient error, a capped exponential backoff after
// a final one (counting only consecutive final errors, so the first is
// always FinalRetryBackoff).
func (st *entryState) retryDelay() time.Duration {
	if !st.final {
		return 0
	}
	d := FinalRetryBackoff
	for i := 1; i < st.finalFailures && d < FinalRetryBackoffMax; i++ {
		d *= 2
	}
	if d > FinalRetryBackoffMax {
		d = FinalRetryBackoffMax
	}
	return d
}

// describe is the last error as /health and the log show it.
func (st *entryState) describe() error {
	if st.final {
		return fmt.Errorf("%w (final error, next try after %s)", st.err, st.nextTry.UTC().Format(time.RFC3339))
	}
	return st.err
}
