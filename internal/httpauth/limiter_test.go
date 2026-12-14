package httpauth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func from(remote, token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = remote
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func serve(h http.Handler, req *http.Request) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// /metrics answered every wrong token at once, so a token could be guessed as
// fast as the network allowed. A source over its budget is now refused before
// its token is looked at, and that costs the server nothing but a map entry.
func TestBearer_LimitsWrongTokensPerSource(t *testing.T) {
	h := Bearer("s3cret", okHandler())
	for i := range failureBurst {
		require.Equal(t, http.StatusUnauthorized, serve(h, from("192.0.2.7:1000", fmt.Sprintf("guess-%d", i))))
	}
	require.Equal(t, http.StatusTooManyRequests, serve(h, from("192.0.2.7:1001", "guess")))
	// Even the right token: the source cannot learn which guess was right.
	require.Equal(t, http.StatusTooManyRequests, serve(h, from("192.0.2.7:1002", "s3cret")))
	// Another source is not affected.
	require.Equal(t, http.StatusOK, serve(h, from("192.0.2.8:1000", "s3cret")))
}

func TestFailureLimiter_Refills(t *testing.T) {
	l := NewFailureLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	req := from("192.0.2.7:1000", "")
	for range failureBurst {
		require.True(t, l.Take(req))
	}
	require.False(t, l.Take(req))
	now = now.Add(failureRefill)
	require.True(t, l.Take(req), "one more try after the refill period")
	require.False(t, l.Take(req))
}

func TestFailureLimiter_TableIsBounded(t *testing.T) {
	l := NewFailureLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	for i := range maxFailureSources + 100 {
		req := from(fmt.Sprintf("10.%d.%d.%d:1", i>>16&0xff, i>>8&0xff, i&0xff), "")
		l.Take(req)
	}
	require.LessOrEqual(t, len(l.sources), maxFailureSources)

	// Spreading over fresh addresses once the table is full only drains the
	// shared overflow budget.
	for i := range failureBurst {
		l.Take(from(fmt.Sprintf("172.16.0.%d:1", i), ""))
	}
	require.False(t, l.Take(from("172.16.1.1:1", "")))

	// Sources that recovered their whole budget make room again.
	now = now.Add(failureBurst * failureRefill)
	l.Take(from("172.16.1.2:1", ""))
	require.True(t, l.Take(from("172.16.1.3:1", "")))
	require.LessOrEqual(t, len(l.sources), maxFailureSources)
}

// One customer's IPv6 prefix is one source: spreading guesses over its
// addresses, or its /64s, shares one budget; another /56 has its own.
func TestFailureLimiter_IPv6SourcesShareTheirPrefix(t *testing.T) {
	l := NewFailureLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	for i := range failureBurst {
		l.Take(from(fmt.Sprintf("[2001:db8:0:%x::%x]:1", i, i+1), ""))
	}
	require.False(t, l.Take(from("[2001:db8:0:ff::1]:1", "")), "another /64 of the same /56")
	require.True(t, l.Take(from("[2001:db8:0:100::1]:1", "")), "the next /56")
	require.Len(t, l.sources, 2, "one entry per /56")
	require.Equal(t, "192.0.2.7", sourceOf(from("[::ffff:192.0.2.7]:1", "")))
}

// Parallel attempts from one source are charged as they are checked: no more
// than the burst get through, however many run at once.
func TestFailureLimiter_TakeIsAtomic(t *testing.T) {
	l := NewFailureLimiter()
	var taken atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Take(from("192.0.2.7:1000", "")) {
				taken.Add(1)
			}
		}()
	}
	wg.Wait()
	require.LessOrEqual(t, taken.Load(), int32(failureBurst+1), "one refill may land during the run")
	require.Positive(t, taken.Load())
}

// A right token costs nothing: Refund gives back what Take charged.
func TestFailureLimiter_RefundRestoresTheBudget(t *testing.T) {
	l := NewFailureLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	req := from("192.0.2.7:1000", "")
	for range 3 * failureBurst {
		require.True(t, l.Take(req))
		l.Refund(req)
	}
	for range failureBurst {
		require.True(t, l.Take(req))
	}
	require.False(t, l.Take(req))
}

// Loopback clients whose owner is known each get their own budget, so one
// local user that keeps failing leaves the operator's sign-in alone.
func TestBearer_LoopbackUsersHaveTheirOwnBudget(t *testing.T) {
	owners := map[string]string{"127.0.0.1:2000": "uid:1001", "127.0.0.1:3000": "uid:1000"}
	prev := loopbackOwner
	loopbackOwner = func(r *http.Request) string { return owners[r.RemoteAddr] }
	t.Cleanup(func() { loopbackOwner = prev })

	h := Bearer("s3cret", okHandler())
	for i := range failureBurst {
		require.Equal(t, http.StatusUnauthorized, serve(h, from("127.0.0.1:2000", fmt.Sprintf("guess-%d", i))))
	}
	require.Equal(t, http.StatusTooManyRequests, serve(h, from("127.0.0.1:2000", "s3cret")))
	require.Equal(t, http.StatusOK, serve(h, from("127.0.0.1:3000", "s3cret")))
	// A loopback client whose owner is unknown falls back to its address.
	require.Equal(t, "127.0.0.1", sourceOf(from("127.0.0.1:4000", "")))
}

// A loopback request with the right token names its source only once some
// loopback source owes failures; until then nothing is looked up.
func TestFailureLimiter_LoopbackLooksUpOnlyAfterFailures(t *testing.T) {
	var lookups atomic.Int64
	prev := loopbackOwner
	loopbackOwner = func(r *http.Request) string {
		lookups.Add(1)
		return map[string]string{"127.0.0.1:2000": "uid:1001", "127.0.0.1:3000": "uid:1000"}[r.RemoteAddr]
	}
	t.Cleanup(func() { loopbackOwner = prev })

	l := NewFailureLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	for range 5 {
		require.True(t, l.Attempt(from("127.0.0.1:3000", ""), yes))
	}
	require.Zero(t, lookups.Load(), "right tokens with no failures around need no lookup")

	for range failureBurst {
		require.True(t, l.Attempt(from("127.0.0.1:2000", ""), no))
	}
	require.False(t, l.Attempt(from("127.0.0.1:2000", ""), yes), "a source out of failures is refused, the right token too")
	require.True(t, l.Attempt(from("127.0.0.1:3000", ""), yes), "another local user is not")
	require.Positive(t, lookups.Load())

	// Once every loopback source has recovered, lookups stop again.
	now = now.Add(failureBurst * failureRefill)
	before := lookups.Load()
	require.True(t, l.Attempt(from("127.0.0.1:3000", ""), yes))
	require.Equal(t, before, lookups.Load())
}

func yes() bool { return true }
func no() bool  { return false }

// A source out of failures is refused before its token is compared.
func TestFailureLimiter_RefusedSourceTokenIsNotChecked(t *testing.T) {
	l := NewFailureLimiter()
	l.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	req := from("192.0.2.7:1000", "")
	for range failureBurst {
		require.True(t, l.Attempt(req, no))
	}
	checked := false
	require.False(t, l.Attempt(req, func() bool { checked = true; return true }))
	require.False(t, checked, "the token of a refused source was compared")
}

// Parallel wrong attempts from one loopback source, starting with no
// failures owed, are charged one by one: no more than the budget get past the
// limiter, and the rest are refused. Run with -race.
func TestFailureLimiter_ConcurrentLoopbackAttemptsAreAtomic(t *testing.T) {
	prev := loopbackOwner
	loopbackOwner = func(*http.Request) string { return "uid:1001" }
	t.Cleanup(func() { loopbackOwner = prev })
	l := NewFailureLimiter()
	l.now = func() time.Time { return time.Unix(1_700_000_000, 0) }

	var passed, compared atomic.Int64
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Attempt(from("127.0.0.1:2000", ""), func() bool { compared.Add(1); return false }) {
				passed.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int64(failureBurst), passed.Load())
	// Once the budget is used up, a token is no longer compared.
	checked := false
	require.False(t, l.Attempt(from("127.0.0.1:2000", ""), func() bool { checked = true; return true }))
	require.False(t, checked)
}
