package httpauth

import (
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/peercred"
)

// loopbackOwner names the local user behind a loopback request; tests swap it.
var loopbackOwner = peercred.HTTPLoopbackOwner

// Failure budget per source address: a burst of failureBurst wrong tokens,
// then one more every failureRefill. An honest client with a stale token
// fails a few times and stops; anything faster is guessing.
const (
	failureBurst  = 10
	failureRefill = time.Second
	// maxFailureSources bounds the table. When it is full and no entry has
	// recovered its whole budget, new sources share one overflow budget, so
	// an attacker spreading over many addresses gains nothing by filling it.
	//
	// The trade-off, accepted: an attacker who keeps maxFailureSources
	// sources each failing about once a second (an entry recovers its budget
	// a second after one failure) also uses up the overflow budget of every
	// other source, which is then refused, the right token included, until
	// the attack stops. Keying IPv6 sources by /56 (sourceOf) puts that out of
	// reach of one customer's prefix; it needs thousands of IPv4 addresses or
	// separate IPv6 allocations. Guessing a token of 32 or more characters is
	// out of reach either way; the limiter keeps failures from being cheap.
	maxFailureSources = 4096
)

// overflowSource is the key every source shares once the table is full.
const overflowSource = "\x00overflow"

// FailureLimiter limits how fast one source address can try tokens. It never
// sleeps or holds a request: a source over its budget is answered at once,
// before its token is checked, so the limiter cannot be used to tie up
// goroutines, and its memory is bounded by maxFailureSources.
type FailureLimiter struct {
	mu      sync.Mutex
	sources map[string]*failureBudget
	// loopback lists the sources charged for loopback requests that have
	// not recovered their whole budget. While it is empty, a loopback
	// request with the right token is let in without naming its source,
	// which on Linux means reading the socket tables.
	loopback map[string]bool
	now      func() time.Time
}

type failureBudget struct {
	tokens float64
	at     time.Time
}

// NewFailureLimiter returns an empty limiter.
func NewFailureLimiter() *FailureLimiter {
	return &FailureLimiter{sources: make(map[string]*failureBudget), loopback: make(map[string]bool), now: time.Now}
}

// ipv6SourceBits is the prefix an IPv6 source is counted by: one customer
// usually gets a /48 or a /56, so counting each address, or each /64, would
// let one customer spread over the whole table.
const ipv6SourceBits = 56

// sourceOf is the connection's source address, never a forwarded header: an
// IPv4 address, or the /56 an IPv6 address lies in. A loopback client is
// named by the user owning its socket where the platform can tell (Linux),
// so one local user that keeps failing does not use up the budget of the
// others on the same host, the operator's included.
func sourceOf(r *http.Request) string {
	if owner := loopbackOwner(r); owner != "" {
		return owner
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(ipv6SourceBits, 128)).String() + "/56"
}

// refill brings b up to date at now and returns it.
func refill(b *failureBudget, now time.Time) *failureBudget {
	b.tokens += float64(now.Sub(b.at)) / float64(failureRefill)
	if b.tokens > failureBurst {
		b.tokens = failureBurst
	}
	b.at = now
	return b
}

// budgetLocked returns the budget of source, or nil when the source has none
// recorded (a full budget). With create, it records one, making room by
// dropping sources that have recovered their whole budget, or falling back to
// the shared overflow budget.
func (l *FailureLimiter) budgetLocked(source string, now time.Time, create bool) *failureBudget {
	if b, ok := l.sources[source]; ok {
		return refill(b, now)
	}
	if !create {
		if l.fullLocked() {
			if b, ok := l.sources[overflowSource]; ok {
				return refill(b, now)
			}
		}
		return nil
	}
	if l.fullLocked() {
		for k, b := range l.sources {
			if k != overflowSource && refill(b, now).tokens >= failureBurst {
				delete(l.sources, k)
			}
		}
	}
	if l.fullLocked() {
		source = overflowSource
		if b, ok := l.sources[source]; ok {
			return refill(b, now)
		}
	}
	b := &failureBudget{tokens: failureBurst, at: now}
	l.sources[source] = b
	return b
}

// fullLocked reports whether every per-source slot is taken; the overflow
// budget has a slot of its own, so the table never exceeds maxFailureSources.
func (l *FailureLimiter) fullLocked() bool {
	n := len(l.sources)
	if _, ok := l.sources[overflowSource]; ok {
		n--
	}
	return n >= maxFailureSources-1
}

// Take charges one attempt to r's source before its token is checked, and
// reports false, charging nothing, when the source has none left: refuse the
// request without checking the token. Checking and charging under one lock
// means parallel attempts from one source cannot all be checked before any is
// charged. Call Refund when the token was right.
//
// The source is resolved before the lock is taken: naming a loopback client
// may read the socket tables.
func (l *FailureLimiter) Take(r *http.Request) bool {
	source := sourceOf(r)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if b := l.budgetLocked(source, now, false); b != nil && b.tokens < 1 {
		return false
	}
	b := l.budgetLocked(source, now, true)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	if loopbackRequest(r) {
		// A full table charges the shared overflow budget instead.
		if l.sources[source] != b {
			source = overflowSource
		}
		l.loopback[source] = true
	}
	return true
}

// Refund gives back the attempt Take charged to r's source, whose token was
// right.
func (l *FailureLimiter) Refund(r *http.Request) {
	source := sourceOf(r)
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.budgetLocked(source, l.now(), false); b != nil {
		b.tokens = min(b.tokens+1, failureBurst)
	}
}

// Attempt checks one token attempt from r and reports whether to go on:
// false means refuse the request (Refuse), and then right is never called.
// Otherwise right has compared the token, and its result is the caller's to
// act on; a wrong token has been charged to r's source.
//
// The decision, the comparison and the charge are made under one lock, so
// parallel attempts from one source cannot all be compared before any is
// charged, and a source out of failures never has its token compared. right
// must be cheap and must not block: a constant-time comparison.
//
// Naming a loopback source may read the socket tables, which is done
// outside the lock and only when needed: while no loopback source owes
// failures, no loopback budget can be short, so the token is compared
// without naming the source, and the source is named only to charge a wrong
// token. After a lookup the state is checked again under the lock.
func (l *FailureLimiter) Attempt(r *http.Request, right func() bool) bool {
	isLoopback := loopbackRequest(r)
	source, named := "", false
	if !isLoopback {
		source, named = sourceOf(r), true
	}
	wrong := false // the token was compared, and was wrong
	for {
		l.mu.Lock()
		now := l.now()
		if !named {
			if l.loopbackOwedLocked(now) {
				l.mu.Unlock()
				source, named = sourceOf(r), true
				continue
			}
			if right() {
				l.mu.Unlock()
				return true
			}
			l.mu.Unlock()
			wrong = true
			source, named = sourceOf(r), true
			continue
		}
		ok := l.attemptLocked(source, now, isLoopback, wrong, right)
		l.mu.Unlock()
		return ok
	}
}

// attemptLocked is Attempt for a named source. With wrong, the token is
// already known to be wrong and is only charged. l.mu must be held.
func (l *FailureLimiter) attemptLocked(source string, now time.Time, isLoopback, wrong bool, right func() bool) bool {
	if b := l.budgetLocked(source, now, false); b != nil && b.tokens < 1 {
		return false
	}
	if !wrong && right() {
		return true
	}
	b := l.budgetLocked(source, now, true)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	if isLoopback {
		// A full table charges the shared overflow budget instead.
		if l.sources[source] != b {
			source = overflowSource
		}
		l.loopback[source] = true
	}
	return true
}

// loopbackOwedLocked reports whether a loopback source has not recovered its
// whole budget, forgetting those that have.
func (l *FailureLimiter) loopbackOwedLocked(now time.Time) bool {
	for source := range l.loopback {
		b, ok := l.sources[source]
		if !ok || refill(b, now).tokens >= failureBurst {
			delete(l.loopback, source)
		}
	}
	return len(l.loopback) > 0
}

// loopbackRequest reports whether r came over loopback.
func loopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Refuse answers a request from a source over its budget.
func Refuse(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "too many failed attempts; try again later", http.StatusTooManyRequests)
}
