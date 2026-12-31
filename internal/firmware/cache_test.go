package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestHourlyChecksWithoutBrowsers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		stable := example(imageFamily("COREONE"), "9.2.0")
		newer := example(imageFamily("COREONE"), "9.2.1")
		beta := example(imageFamily("COREONE"), "10.0.0")
		beta.Prerelease = true
		var requests, signals atomic.Int32
		client := &http.Client{Transport: transport(func(r *http.Request) *http.Response {
			requests.Add(1)
			if r.Method != http.MethodGet || r.URL.String() != releasesURL || r.Header.Get("Accept") != "application/vnd.github+json" {
				t.Errorf("unexpected request %s %s (Accept: %s)", r.Method, r.URL, r.Header.Get("Accept"))
			}
			if requests.Load() > 1 && r.Header.Get("If-None-Match") != `"tag"` {
				t.Error("lost validator")
			}
			body := []release{stable}
			switch requests.Load() {
			case 2:
				return reply(304, "")
			case 3:
				body = []release{beta, stable}
			case 4:
				body = []release{newer, stable}
			case 5:
				body = []release{}
			}
			encoded, _ := json.Marshal(body)
			return reply(200, string(encoded), "ETag", `"tag"`)
		})}
		notify := func(context.Context) error { signals.Add(1); return nil }
		check := func(wantRequests, wantSignals int32) {
			t.Helper()
			synctest.Wait()
			if requests.Load() != wantRequests || signals.Load() != wantSignals {
				t.Fatalf("requests/signals = %d/%d, want %d/%d", requests.Load(), signals.Load(), wantRequests, wantSignals)
			}
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go newCache(dir, client).run(ctx, notify)
		check(1, 1)
		time.Sleep(30 * time.Minute)
		stop()
		check(1, 1)
		ctx, stop = context.WithCancel(t.Context())
		defer stop()
		go newCache(dir, client).run(ctx, notify)
		time.Sleep(30*time.Minute - time.Second)
		check(1, 1)
		time.Sleep(time.Second)
		check(2, 1) // unchanged 304
		time.Sleep(time.Hour)
		check(3, 1) // prerelease only
		time.Sleep(time.Hour)
		check(4, 2) // new stable release
		time.Sleep(time.Hour)
		check(5, 3) // withdrawn
		stop()
		time.Sleep(2 * time.Hour)
		check(5, 3)
	})
}

func TestShutdownCancelsReleaseCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache(t.TempDir(), &http.Client{Transport: transport(func(r *http.Request) *http.Response {
			<-r.Context().Done()
			return reply(http.StatusRequestTimeout, "")
		})})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.run(ctx, func(context.Context) error {
				t.Error("announced a cancelled fetch")
				return nil
			})
		}()
		synctest.Wait()
		stop()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("worker remained active after shutdown")
		}
		if c.data.Failures != 0 {
			t.Fatal("shutdown was recorded as a failed check")
		}
	})
}

func TestPollRespectsLimitsAndRetriesNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body, _ := json.Marshal([]release{example(imageFamily("XL"), "9.2.0")})
		var requests, signals atomic.Int32
		c := newCache(t.TempDir(), &http.Client{Transport: transport(func(*http.Request) *http.Response {
			requests.Add(1)
			switch requests.Load() {
			case 1:
				return reply(200, string(body), "ETag", "unchanged", "X-Poll-Interval", "7200")
			case 2:
				return reply(429, "", "Retry-After", "900")
			default:
				return reply(304, "")
			}
		})})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go c.run(ctx, func(context.Context) error {
			signals.Add(1)
			if signals.Load() == 1 {
				return errors.New("bus unavailable")
			}
			return nil
		})
		time.Sleep(2*time.Hour - time.Second)
		synctest.Wait()
		if requests.Load() != 1 || signals.Load() != 2 {
			t.Fatal("notification retry fetched GitHub or ignored the poll limit")
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if rows, _ := c.current(); rows != nil || requests.Load() != 2 || signals.Load() != 3 {
			t.Fatal("stale offers visible or retry too early")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if rows, _ := c.current(); len(rows) != 1 || requests.Load() != 3 || signals.Load() != 4 {
			t.Fatal("304 recovery did not republish offers")
		}
	})
}

func TestUpdatesWithdrawOffersDuringBackoffAndRestoreOn304(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, printer, offer := fixture(t)
		s.cache.data.ETag = "known"
		var requests, signals atomic.Int32
		s.cache.client.Transport = transport(func(r *http.Request) *http.Response {
			if r.URL.String() != releasesURL || r.Header.Get("If-None-Match") != "known" {
				t.Errorf("unexpected release request: %s %v", r.URL, r.Header)
			}
			if requests.Add(1) == 1 {
				return reply(429, "", "Retry-After", "60")
			}
			return reply(304, "")
		})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go s.cache.run(ctx, func(context.Context) error {
			// A browser that opens during the outage sees an empty map
			// even if the withdrawal notification failed. It needs the
			// recovery event when the retry and the 304 coincide.
			if signals.Add(1) == 1 {
				return errors.New("bus unavailable")
			}
			return nil
		})
		check := func(available bool, count int32) {
			t.Helper()
			synctest.Wait()
			body := request(t, s, caller, "GET", "/updates", nil, 200)
			var offers map[string]update
			if err := json.Unmarshal(body, &offers); err != nil || offers == nil {
				t.Fatalf("expected an offer map, got %s", body)
			}
			if (available && offers[printerID] != offer) || (!available && len(offers) != 0) {
				t.Fatalf("available=%v, got %s", available, body)
			}
			if requests.Load() != count || signals.Load() != count {
				t.Fatalf("requests/signals = %d/%d, want %d/%d", requests.Load(), signals.Load(), count, count)
			}
		}
		check(true, 0)
		time.Sleep(pollInterval)
		check(false, 1)
		request(t, s, caller, "POST", "/upgrade/demo", offer, 409)
		if printer.sent.Path != "" || printer.commands != 0 {
			t.Fatal("accepted an unavailable release")
		}
		time.Sleep(time.Minute - time.Second)
		check(false, 1)
		time.Sleep(time.Second)
		check(true, 2)
	})
}

func TestRevalidationWakesWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests, signals atomic.Int32
		c := newCache(t.TempDir(), &http.Client{Transport: transport(func(*http.Request) *http.Response {
			requests.Add(1)
			if requests.Load() == 1 {
				return reply(200, "[]")
			}
			body, _ := json.Marshal([]release{example(imageFamily("COREONE"), "9.2.1")})
			return reply(200, string(body))
		})})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go c.run(ctx, func(context.Context) error { signals.Add(1); return nil })
		time.Sleep(15 * time.Minute)
		if _, err := c.get(ctx, true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(45 * time.Minute)
		synctest.Wait()
		if requests.Load() != 2 || signals.Load() != 1 {
			t.Fatal("early revalidation was duplicated or not announced")
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if requests.Load() != 3 || signals.Load() != 1 {
			t.Fatal("hourly deadline did not move with revalidation")
		}
	})
}

type transport func(*http.Request) *http.Response

func (fn transport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r), nil }
func reply(status int, body string, fields ...string) *http.Response {
	h := http.Header{}
	for i := 0; i < len(fields); i += 2 {
		h.Set(fields[i], fields[i+1])
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Header: h}
}

func TestConditionalCache(t *testing.T) {
	const modified = "Wed, 21 Oct 2015 07:28:00 GMT"
	for _, etag := range []string{`W/"123"`, ""} {
		t.Run("etag="+etag, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now()
			var requests atomic.Int32
			client := &http.Client{Transport: transport(func(r *http.Request) *http.Response {
				if r.URL.String() != releasesURL {
					t.Error("requested firmware without confirmation")
				}
				if requests.Add(1) == 1 {
					return reply(200, `[{"tag_name":"v9.2.0"}]`, "ETag", etag, "Last-Modified", modified, "X-Poll-Interval", "25200")
				}
				since := r.Header.Get("If-Modified-Since")
				if r.Header.Get("If-None-Match") != etag || (etag != "" && since != "") || (etag == "" && since != modified) {
					t.Errorf("validators: %v", r.Header)
				}
				return reply(304, "")
			})}
			c := newCache(dir, client)
			c.now = func() time.Time { return now }
			var group sync.WaitGroup
			check := func() {
				rows, err := c.get(t.Context(), false)
				if err != nil || len(rows) != 1 || rows[0].Tag != "v9.2.0" {
					t.Errorf("lost release: %v %v", rows, err)
				}
			}
			for range 32 {
				group.Go(check)
			}
			group.Wait()
			c = newCache(dir, client)
			c.now = func() time.Time { return now }
			now = now.Add(pollInterval)
			check()
			_, _ = c.get(t.Context(), true)
			if requests.Load() != 1 {
				t.Fatal("lost cache, poll interval or coalescing")
			}
			now = now.Add(7*time.Hour - pollInterval)
			check()
			check()
			if requests.Load() != 2 {
				t.Fatal("missing conditional request or repeated after 304")
			}
		})
	}
}

func TestBackoffSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	count := 0
	client := &http.Client{Transport: transport(func(r *http.Request) *http.Response {
		count++
		switch count {
		case 1:
			return reply(403, "", "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1800003600", "Retry-After", "120")
		case 2:
			return reply(429, "", "Retry-After", "600")
		case 3:
			return reply(500, "")
		case 4:
			return reply(200, "bad json")
		case 5:
			return reply(304, "")
		default:
			return reply(200, "[]")
		}
	})}
	for i, wait := range []time.Duration{time.Hour, 10 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute} {
		c := newCache(dir, client)
		c.now = func() time.Time { return now }
		if _, err := c.get(t.Context(), false); err == nil {
			t.Fatal("failed request accepted")
		}
		now = now.Add(wait - time.Second)
		c = newCache(dir, client)
		c.now = func() time.Time { return now }
		if _, err := c.get(t.Context(), true); err == nil || count != i+1 {
			t.Fatalf("premature retry %d", count)
		}
		now = now.Add(time.Second)
	}
	c := newCache(dir, client)
	c.now = func() time.Time { return now }
	if _, err := c.get(t.Context(), false); err != nil || count != 6 || c.data.Failures != 0 {
		t.Fatal("did not recover")
	}
}

func TestServerLimit(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	until := now.Add(time.Hour)
	for k, v := range map[string]string{"Retry-After": until.UTC().Format(http.TimeFormat), "Cache-Control": "public, max-age=3600", "X-Poll-Interval": "3600"} {
		if !serverLimit(reply(200, "", k, v).Header, now).Equal(until) {
			t.Errorf("ignored %s", k)
		}
	}
}
