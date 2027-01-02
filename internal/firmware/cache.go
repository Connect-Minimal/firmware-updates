package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const pollInterval = time.Hour

// The body and its validators must always describe the same response.
// Persist the next allowed request as well, including after a rate limit.
type snapshot struct {
	Body           []release
	ETag, Modified string
	Next, Earliest time.Time
	Failures       int
}

type cache struct {
	refresh sync.Mutex
	mu      sync.Mutex
	data    snapshot
	path    string
	client  *http.Client
	now     func() time.Time
	wake    chan struct{}

	printDir string
	imageDir string
	fileMu   sync.Mutex
	pending  map[string]*imageFetch
}

func newCache(dir string, client *http.Client) *cache {
	c := &cache{
		path:     filepath.Join(dir, "buddy-releases.json"),
		printDir: filepath.Join(dir, "print"),
		imageDir: filepath.Join(dir, "images"),
		pending:  make(map[string]*imageFetch),
		client:   client,
		now:      time.Now,
		wake:     make(chan struct{}, 1),
	}
	if raw, err := os.ReadFile(c.path); err == nil {
		var saved snapshot
		if json.Unmarshal(raw, &saved) == nil && (saved.Body != nil || saved.Failures > 0) {
			// A previous build may have scheduled a longer interval. Preserve
			// GitHub's minimum wait and any outstanding error backoff.
			if saved.Failures == 0 && saved.Next.After(c.now().Add(pollInterval)) {
				saved.Next = saved.Earliest
			}
			c.data = saved
		}
	}
	return c
}

func (c *cache) persist(data snapshot) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err = os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

// A published release slice is immutable. Browser reads never contact GitHub.
func (c *cache) current() ([]release, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data.Failures > 0 {
		return nil, c.data.Next
	}
	return c.data.Body, c.data.Next
}

// Follow the persisted deadline even with no UI clients. A confirmed upgrade
// can revalidate early and change both the offers and the next deadline.
func (c *cache) run(ctx context.Context, notify func(context.Context) error) {
	previous, _ := c.current()
	pending := false
	for ctx.Err() == nil {
		_, _ = c.get(ctx, false) // failures and their retry times are recorded in the cache
		if ctx.Err() != nil {
			return
		}
		current, next := c.current()
		// Readers can see an empty catalog during an outage even if the
		// notification failed. Retry it even when a 304 restores the old offers.
		if pending || offersChanged(previous, current) {
			emitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := notify(emitCtx)
			cancel()
			pending = err != nil
			if err == nil {
				previous = current
			} else if ctx.Err() == nil {
				log.Printf("cannot announce firmware changes: %v", err)
				// Retry the notification without fetching the catalog again.
				if retry := c.now().Add(time.Minute); retry.Before(next) {
					next = retry
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-time.After(next.Sub(c.now())):
		}
	}
}

// Serialize scheduled checks and upgrade revalidation.
func (c *cache) get(parent context.Context, recheck bool) ([]release, error) {
	c.refresh.Lock()
	defer c.refresh.Unlock()
	// Never hold the snapshot lock across GitHub I/O or disk writes.
	c.mu.Lock()
	data := c.data
	c.mu.Unlock()
	if err := parent.Err(); err != nil {
		return nil, err
	}
	now := c.now()
	if now.Before(data.Next) && (!recheck || now.Before(data.Earliest) || data.Failures > 0) {
		if data.Failures > 0 {
			return nil, errors.New("release check deferred")
		}
		return data.Body, nil
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", agent)
	if data.ETag != "" {
		req.Header.Set("If-None-Match", data.ETag)
	} else if data.Modified != "" {
		req.Header.Set("If-Modified-Since", data.Modified)
	}
	resp, err := c.client.Do(req)
	now = c.now()
	earliest := now.Add(time.Minute)
	if err == nil {
		defer resp.Body.Close()
		earliest = serverLimit(resp.Header, now)
		err = data.accept(resp)
	}
	if err != nil && parent.Err() != nil {
		return nil, parent.Err()
	}
	data.Earliest = earliest
	if err != nil {
		data.Failures = min(data.Failures+1, 9)
		delay := min(time.Minute<<(data.Failures-1), pollInterval)
		data.Next = later(now.Add(delay), earliest)
		log.Printf("Buddy release check failed (%v), retry after %s", err, data.Next)
	} else {
		data.Failures = 0
		data.Next = later(now.Add(pollInterval), earliest)
	}
	c.mu.Lock()
	c.data = data
	c.mu.Unlock()
	if saveErr := c.persist(data); saveErr != nil {
		log.Printf("cannot save release cache: %v", saveErr)
	}
	if recheck {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
	if err != nil {
		return nil, err
	}
	return data.Body, nil
}

func (data *snapshot) accept(resp *http.Response) error {
	etag, modified := resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")
	switch resp.StatusCode {
	case http.StatusNotModified:
		if data.Body == nil || (data.ETag == "" && data.Modified == "") {
			return errors.New("304 without cached releases")
		}
		if etag != "" {
			data.ETag = etag
		}
		if modified != "" {
			data.Modified = modified
		}
	case http.StatusOK:
		const limit = 8 << 20
		b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil || len(b) > limit {
			return errors.New("cannot read releases")
		}
		var body []release
		if json.Unmarshal(b, &body) != nil || body == nil {
			return errors.New("invalid release list")
		}
		*data = snapshot{Body: body, ETag: etag, Modified: modified}
	default:
		return fmt.Errorf("GitHub HTTP %d", resp.StatusCode)
	}
	return nil
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func serverLimit(h http.Header, now time.Time) time.Time {
	until := now.Add(time.Minute)
	seconds := func(s string) {
		if n, err := strconv.ParseUint(strings.Trim(s, " \""), 10, 32); err == nil {
			until = later(until, now.Add(time.Duration(n)*time.Second))
		}
	}
	seconds(h.Get("X-Poll-Interval"))
	seconds(h.Get("Retry-After"))
	if date, err := http.ParseTime(h.Get("Retry-After")); err == nil {
		until = later(until, date)
	}
	for _, part := range strings.Split(h.Get("Cache-Control"), ",") {
		if n, found := strings.CutPrefix(strings.ToLower(strings.TrimSpace(part)), "max-age="); found {
			seconds(n)
		}
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			until = later(until, time.Unix(reset, 0))
		}
	}
	return until
}
