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
	// remaining entries are not fetched in this pass and count as missing
	// with a transient error, so the next reload tick tries them again. Many
	// unreachable URLs therefore cannot hold up the start for minutes.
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
		return se.code == http.StatusTooManyRequests || se.code >= 500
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
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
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
			return nil, fmt.Errorf("%w (after %d attempts, fetch budget of %s used up)", err, attempt, FetchBudget)
		}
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
//   - When a fetch fails with a transient error, an entry that was loaded
//     before keeps its previous content: a rate limit or a network blip never
//     removes a template from the catalog. A final error (404, 403, ...)
//     drops the previous content: the template leaves the catalog and is
//     listed as missing, with its next try.
//
// Local entries are read on every pass; they need no network.
type ProfileLoader struct {
	mu      sync.Mutex
	entries map[string]*entryState
	now     func() time.Time
}

// entryState is what the loader remembers about one remote template entry.
type entryState struct {
	body          []byte    // last good content; nil if never loaded or dropped after a final error
	err           error     // last fetch error; nil after a success
	final         bool      // err is final (404, ...), see transient
	finalFailures int       // consecutive final errors; a transient error or a success resets it
	nextTry       time.Time // a catch-up pass does not fetch before
}

// NewProfileLoader returns a loader without remembered entries.
func NewProfileLoader() *ProfileLoader {
	return &ProfileLoader{entries: make(map[string]*entryState), now: time.Now}
}

// loadPass is one load of all profiles: its budget and, per remote entry, the
// result already got in this pass (an entry in two profiles is fetched once).
type loadPass struct {
	ctx    context.Context
	cancel context.CancelFunc
	full   bool
	seen   map[string]entryResult
}

type entryResult struct {
	body []byte
	err  error
}

func (l *ProfileLoader) newPass(full bool) *loadPass {
	ctx, cancel := context.WithTimeout(context.Background(), FetchBudget)
	return &loadPass{ctx: ctx, cancel: cancel, full: full, seen: make(map[string]entryResult)}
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
func (l *ProfileLoader) remote(ps *loadPass, e string) ([]byte, error) {
	if r, ok := ps.seen[e]; ok {
		return r.body, r.err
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
		if err == nil {
			*st = entryState{body: body}
			r.body = body
			break
		}
		st.err, st.final = err, !transient(err)
		if st.final {
			st.finalFailures++
			// the source says the template is gone: do not keep serving
			// a stale copy, show it as missing instead
			if st.body != nil {
				log.Printf("⚠️  fetch %s failed with a final error: %v (removing the template loaded before)", e, err)
			}
			st.body = nil
		} else {
			st.finalFailures = 0
		}
		st.nextTry = now.Add(st.retryDelay())
		if st.body != nil {
			log.Printf("⚠️  fetch %s failed: %v (keeping the template loaded before)", e, st.describe())
			r.body = st.body
		} else {
			r.err = st.describe()
		}
	}
	ps.seen[e] = r
	return r.body, r.err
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
