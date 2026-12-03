package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// simpleTemplate is the content of testdata/simple-template.yaml.
func simpleTemplate(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/simple-template.yaml")
	require.NoError(t, err)
	return b
}

// setVar sets a package variable for the test and restores it afterwards.
func setVar[T any](t *testing.T, v *T, val T) {
	t.Helper()
	old := *v
	*v = val
	t.Cleanup(func() { *v = old })
}

// A template URL that answers 503 a few times is retried and loaded (#167).
func TestProfileTemplateRetriedOn5xx(t *testing.T) {
	shortRetry(t, 4)
	body := simpleTemplate(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	res, err := LoadProfileWithFunctions(profileFor(t, srv.URL+"/template.yaml"))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.Empty(t, res.Missing)
	assert.Equal(t, int32(3), calls.Load())
}

// A request that times out is retried and loaded (#167).
func TestProfileTemplateRetriedOnTimeout(t *testing.T) {
	shortRetry(t, 3)
	setVar(t, &FetchTimeout, 50*time.Millisecond)
	body := simpleTemplate(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			select { // hang until the client gives up
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	res, err := LoadProfileWithFunctions(profileFor(t, srv.URL+"/template.yaml"))
	require.NoError(t, err)
	require.Len(t, res.Templates, 1)
	assert.Empty(t, res.Missing)
	assert.Equal(t, int32(2), calls.Load())
}

// All fetches of one pass share FetchBudget: many hanging URLs cannot hold
// up the start; the ones not fetched are missing with a transient error.
func TestProfileFetchBudget(t *testing.T) {
	shortRetry(t, 4)
	setVar(t, &FetchBudget, 200*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	var entries []string
	for i := 0; i < 10; i++ {
		entries = append(entries, fmt.Sprintf("%s/t%d.yaml", srv.URL, i))
	}
	l := NewProfileLoader()
	start := time.Now()
	results, err := l.LoadMultipleProfiles(profileFor(t, entries...), true)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	missing := MissingTemplates(results)
	require.Len(t, missing, 10)
	assert.Contains(t, missing[entries[9]], "fetch budget")
	assert.Len(t, l.Due(), 10, "budget errors are transient: due on the next tick")
}

// When the budget does not last until the next attempt, the error keeps
// the failure that made the fetch wait.
func TestFetchBudgetKeepsLastError(t *testing.T) {
	shortRetry(t, 4)
	setVar(t, &FetchBackoff, time.Second)
	setVar(t, &FetchBudget, 100*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), FetchBudget)
	defer cancel()
	_, err := fetchWithRetry(ctx, srv.URL+"/t.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetch budget of 100ms used up after 1 attempts")
	assert.Contains(t, err.Error(), "503")
	assert.True(t, transient(err))
}

// In a catch-up pass only failed entries are fetched; a full pass that fails
// on a template loaded before keeps that template (#167 review).
func TestProfileLoaderKeepsLoadedTemplates(t *testing.T) {
	shortRetry(t, 1)
	body := simpleTemplate(t)
	var busy atomic.Bool
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if busy.Load() {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	profile := profileFor(t, srv.URL+"/template.yaml")
	l := NewProfileLoader()

	results, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	require.Equal(t, int32(1), calls.Load())

	// catch-up: nothing failed, nothing fetched, the template stays
	busy.Store(true)
	results, err = l.LoadMultipleProfiles(profile, false)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	assert.Equal(t, int32(1), calls.Load())
	assert.Empty(t, l.Due())

	// full pass (profile change) answered 429: the previous content stays,
	// not missing, and the entry is due for the next tick
	results, err = l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	assert.Empty(t, results[0].Missing)
	stale := StaleTemplates(results)[srv.URL+"/template.yaml"]
	assert.Contains(t, stale.Error, "429")
	assert.Nil(t, stale.NextTry, "transient: next tick")
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, []string{srv.URL + "/template.yaml"}, l.Due())

	// the catch-up refreshes it once the URL answers
	busy.Store(false)
	_, err = l.LoadMultipleProfiles(profile, false)
	require.NoError(t, err)
	assert.Equal(t, int32(3), calls.Load())
	assert.Empty(t, l.Due())
}

// A final error (404) is not fetched again on every tick: the catch-up waits
// FinalRetryBackoff, doubling up to FinalRetryBackoffMax; a full pass fetches
// it at once (#167 review).
func TestProfileLoaderBacksOffFinalErrors(t *testing.T) {
	shortRetry(t, 4)
	setVar(t, &FinalRetryBackoff, time.Minute)
	setVar(t, &FinalRetryBackoffMax, 3*time.Minute)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	entry := srv.URL + "/gone.yaml"
	profile := profileFor(t, entry)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := NewProfileLoader()
	l.now = func() time.Time { return now }
	catchUp := func() map[string]string {
		t.Helper()
		results, err := l.LoadMultipleProfiles(profile, false)
		require.NoError(t, err)
		return MissingTemplates(results)
	}

	results, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load(), "a final status is not retried")
	assert.Contains(t, MissingTemplates(results)[entry], "404")
	assert.Contains(t, MissingTemplates(results)[entry], "final error, next try after 2026-01-01T00:01:00Z")

	// not due before the backoff: no fetch, still missing
	now = now.Add(59 * time.Second)
	assert.Empty(t, l.Due())
	assert.Contains(t, catchUp()[entry], "404")
	assert.Equal(t, int32(1), calls.Load())

	// due after 1m; the next wait doubles to 2m, then caps at 3m
	for i, wait := range []time.Duration{time.Second, 2 * time.Minute, 3 * time.Minute, 3 * time.Minute} {
		now = now.Add(wait)
		require.Equal(t, []string{entry}, l.Due(), "step %d", i)
		catchUp()
		require.Equal(t, int32(2+i), calls.Load(), "step %d", i)
		now = now.Add(time.Second)
		require.Empty(t, l.Due(), "step %d", i)
		now = now.Add(-time.Second)
	}

	// a full pass fetches it whatever the backoff
	_, err = l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	assert.Equal(t, int32(6), calls.Load())

	// an entry no profile names any more is forgotten
	_, err = l.LoadMultipleProfiles(profileFor(t, "testdata/simple-template.yaml"), true)
	require.NoError(t, err)
	now = now.Add(time.Hour)
	assert.Empty(t, l.Due())
}

// A final error (404) on a template loaded before keeps it in the catalog
// from its last good content and reports it as stale with the error, since
// and next try; template URLs are pinned, so a 404 means an outage or a
// deleted tag, not a changed template (#167). A template that never loaded
// and fails finally stays missing (TestProfileLoaderBacksOffFinalErrors).
func TestProfileLoaderFinalErrorKeepsLoadedTemplate(t *testing.T) {
	shortRetry(t, 4)
	setVar(t, &FinalRetryBackoff, time.Minute)
	body := simpleTemplate(t)
	var gone atomic.Bool
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if gone.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	entry := srv.URL + "/template.yaml"
	profile := profileFor(t, entry)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	l := NewProfileLoader()
	l.now = func() time.Time { return now }

	results, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	name := results[0].Templates[0].Metadata.Name
	assert.Nil(t, StaleTemplates(results))

	// the URL answers 404 now (full pass, e.g. after a change was detected)
	gone.Store(true)
	results, err = l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1, "a loaded template stays on a final error")
	assert.Empty(t, results[0].Missing)
	st := StaleTemplates(results)[entry]
	assert.Equal(t, name, st.Template)
	assert.Contains(t, st.Error, "404")
	assert.Equal(t, t0, st.Since)
	require.NotNil(t, st.NextTry)
	assert.Equal(t, t0.Add(time.Minute), *st.NextTry)
	assert.Equal(t, "last good content", st.Served)
	assert.Equal(t, int32(2), calls.Load())

	// a catch-up within the backoff does not fetch; still served and stale
	now = now.Add(30 * time.Second)
	results, err = l.LoadMultipleProfiles(profile, false)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	assert.Contains(t, StaleTemplates(results), entry)
	assert.Equal(t, int32(2), calls.Load())

	// after the backoff the catch-up fetches again; once it answers the
	// entry is fresh, not stale
	gone.Store(false)
	now = now.Add(30 * time.Second)
	results, err = l.LoadMultipleProfiles(profile, false)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	assert.Nil(t, StaleTemplates(results))
	assert.Equal(t, int32(3), calls.Load())

	// it leaves the catalog only when the profile no longer names it
	results, err = l.LoadMultipleProfiles(profileFor(t, "testdata/simple-template.yaml"), true)
	require.NoError(t, err)
	assert.Nil(t, StaleTemplates(results))
	assert.Empty(t, l.Due())
}

// Earlier transient failures do not lengthen the backoff of a final error:
// the first final error always waits FinalRetryBackoff.
func TestProfileLoaderFinalBackoffIgnoresTransientFailures(t *testing.T) {
	shortRetry(t, 1)
	setVar(t, &FinalRetryBackoff, time.Minute)
	setVar(t, &FinalRetryBackoffMax, time.Hour)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 3 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	entry := srv.URL + "/template.yaml"
	profile := profileFor(t, entry)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := NewProfileLoader()
	l.now = func() time.Time { return now }

	_, err := l.LoadMultipleProfiles(profile, true) // 503
	require.NoError(t, err)
	for i := 0; i < 3; i++ { // 503, 503, then 404
		require.Equal(t, []string{entry}, l.Due(), "step %d", i)
		_, err = l.LoadMultipleProfiles(profile, false)
		require.NoError(t, err)
	}
	require.Equal(t, int32(4), calls.Load())
	now = now.Add(time.Minute - time.Second)
	assert.Empty(t, l.Due())
	now = now.Add(time.Second)
	assert.Equal(t, []string{entry}, l.Due())
}

// Only consecutive final errors lengthen the backoff: 404 -> 503 -> 404
// waits the first level (FinalRetryBackoff) again, not the doubled one.
func TestProfileLoaderFinalBackoffResetsAfterTransient(t *testing.T) {
	shortRetry(t, 1)
	setVar(t, &FinalRetryBackoff, time.Minute)
	setVar(t, &FinalRetryBackoffMax, time.Hour)
	statuses := []int{http.StatusNotFound, http.StatusServiceUnavailable, http.StatusNotFound}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(statuses) {
			i = len(statuses) - 1
		}
		http.Error(w, "x", statuses[i])
	}))
	defer srv.Close()
	entry := srv.URL + "/template.yaml"
	profile := profileFor(t, entry)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := NewProfileLoader()
	l.now = func() time.Time { return now }

	_, err := l.LoadMultipleProfiles(profile, true) // 404
	require.NoError(t, err)
	now = now.Add(time.Minute)
	require.Equal(t, []string{entry}, l.Due())
	_, err = l.LoadMultipleProfiles(profile, false) // 503
	require.NoError(t, err)
	require.Equal(t, []string{entry}, l.Due(), "transient: due at once")
	results, err := l.LoadMultipleProfiles(profile, false) // 404
	require.NoError(t, err)
	require.Equal(t, int32(3), calls.Load())
	assert.Contains(t, MissingTemplates(results)[entry], "next try after 2026-01-01T00:02:00Z")
	now = now.Add(time.Minute - time.Second)
	assert.Empty(t, l.Due())
	now = now.Add(time.Second)
	assert.Equal(t, []string{entry}, l.Due())
}

// A 200 whose body is not a template (e.g. an HTML error page) does not
// replace the last good content: the template stays, reported stale with
// the parse error; an entry that never loaded is missing with it (#167).
func TestProfileLoaderUnparseableBodyKeepsLastGood(t *testing.T) {
	shortRetry(t, 1)
	setVar(t, &FinalRetryBackoff, time.Minute)
	body := simpleTemplate(t)
	var broken atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/good.yaml", func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			_, _ = w.Write([]byte("<html><body>maintenance</body></html>"))
			return
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/html.yaml", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><body>maintenance</body></html>"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	good, html := srv.URL+"/good.yaml", srv.URL+"/html.yaml"
	profile := profileFor(t, good, html)
	l := NewProfileLoader()

	results, err := l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1)
	name := results[0].Templates[0].Metadata.Name
	assert.Contains(t, results[0].Missing[html], "parse template")
	assert.Contains(t, results[0].Missing[html], "final error")

	broken.Store(true)
	results, err = l.LoadMultipleProfiles(profile, true)
	require.NoError(t, err)
	require.Len(t, results[0].Templates, 1, "the last good template stays")
	assert.Equal(t, name, results[0].Templates[0].Metadata.Name)
	st := StaleTemplates(results)[good]
	assert.Equal(t, name, st.Template)
	assert.Contains(t, st.Error, "parse template")
	assert.NotNil(t, st.NextTry)
	assert.NotContains(t, results[0].Missing, good)
}

func TestTransient(t *testing.T) {
	// a refused connection: dial a port nobody listens on
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	_, refused := fetchOnce(context.Background(), "http://"+addr+"/x")
	require.Error(t, refused)

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"429", &statusError{code: 429}, true},
		{"500", &statusError{code: 500}, true},
		{"503", &statusError{code: 503}, true},
		{"404", &statusError{code: 404}, false},
		{"403", &statusError{code: 403}, false},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		{"dns", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "x.invalid"}}, true},
		{"refused", refused, true},
		{"reset", &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{"other", errors.New("tls: bad certificate"), false},
		{"canceled", context.Canceled, false},
		{"nil", nil, false},
	} {
		assert.Equal(t, tc.want, transient(tc.err), tc.name)
	}
}
