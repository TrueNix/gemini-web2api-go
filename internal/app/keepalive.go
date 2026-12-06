package app

import (
	"sync"
	"time"
)

// streamKeepalive periodically writes something the client ignores onto the connection while
// a streaming request waits on the upstream (#70).
//
// Why: before the upstream emits its first character we write not a single byte, and
// middleware like nginx (proxy_read_timeout defaults to 60s), Cloudflare, and newapi see the
// connection idle and return a 504 of their own, cutting it off -- when on our side we're
// actually still waiting and eventually succeed.
//
// Cost: opening the stream sends the 200 response headers first, and a later failure can't
// change the status code, only error within the stream. So it's off by default, and sends
// the first ping only after a full interval of continuous idleness -- requests that fail in
// seconds (pool full, downgrade, prompt too long) still return the correct HTTP status code,
// and only the genuinely slow ones get locked into a 200.
//
// Concurrency: ping is written from a background goroutine, and the body is written from the
// request goroutine's onDelta/onReasoning, both serialized through mu. After the upstream
// call returns you must Stop first (which waits for the background to exit), after which the
// cleanup and error handling return to a single goroutine and need no lock.
type streamKeepalive struct {
	mu   sync.Mutex
	last time.Time
	stop chan struct{}
	done chan struct{}
}

// startKeepalive starts a keepalive per stream_keepalive_sec; returns nil when set to 0
// (methods on nil are all no-ops).
func startKeepalive(ping func()) *streamKeepalive {
	sec := rtCfg().StreamKeepaliveSec
	if sec <= 0 {
		return nil
	}
	return startKeepaliveEvery(time.Duration(sec)*time.Second, ping)
}

func startKeepaliveEvery(interval time.Duration, ping func()) *streamKeepalive {
	k := &streamKeepalive{last: time.Now(), stop: make(chan struct{}), done: make(chan struct{})}
	tick := interval / 4
	if tick > time.Second {
		tick = time.Second
	}
	go func() {
		defer close(k.done)
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-k.stop:
				return
			case now := <-t.C:
				k.mu.Lock()
				if now.Sub(k.last) >= interval {
					ping()
					k.last = now
				}
				k.mu.Unlock()
			}
		}
	}()
	return k
}

// guard wraps the callback that writes the body to the connection: mutually exclusive with
// ping, and counts the write time as activity (if the body is streaming there's no need to ping).
func (k *streamKeepalive) guard(f func(string)) func(string) {
	if k == nil || f == nil {
		return f
	}
	return func(s string) {
		k.mu.Lock()
		defer k.mu.Unlock()
		f(s)
		k.last = time.Now()
	}
}

// Stop stops the background and waits for it to exit. Safe to call repeatedly.
func (k *streamKeepalive) Stop() {
	if k == nil {
		return
	}
	k.mu.Lock()
	select {
	case <-k.stop:
	default:
		close(k.stop)
	}
	k.mu.Unlock()
	<-k.done
}
