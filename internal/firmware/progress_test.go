package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

func request(t *testing.T, s *service, user, method, path string, body any, expected int) []byte {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := (routesapi.Request{Method: method, Path: path, Principal: user, Body: raw}).HTTP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != expected {
		t.Fatalf("%s %s: got %d %s, wanted %d", method, path, w.Code, w.Body.String(), expected)
	}
	return w.Body.Bytes()
}

func readStatus(t *testing.T, s *service) progress {
	t.Helper()
	data := request(t, s, caller, "GET", "/progress", nil, 200)
	var jobs map[string]progress
	if err := json.Unmarshal(data, &jobs); err != nil {
		t.Fatal(err)
	}
	return jobs[printerID]
}

func step(t *testing.T, s *service, action string, state progress) progress {
	t.Helper()
	request(t, s, caller, "POST", "/upgrade/demo/"+action, map[string]string{"attempt": state.Attempt}, 200)
	return readStatus(t, s)
}

func runUpgrade(t *testing.T, s *service, u update) string {
	t.Helper()
	if code := s.begin(t.Context(), caller, printerID, u); code != "" {
		return code
	}
	s.workers.Wait()
	state := readStatus(t, s)
	if state.Phase == "ready" {
		state = step(t, s, "copy", state)
	}
	if state.Phase == "uploading" {
		state = step(t, s, "install", state)
	}
	if state.Failure != "" {
		return state.Failure
	}
	return state.Phase
}

func TestUpgradeResumesWithoutReplayingCommands(t *testing.T) {
	s, p, u := fixture(t)
	p.noRestart = true
	request(t, s, caller, "POST", "/upgrade/demo", u, 202)
	s.workers.Wait()
	job := readStatus(t, s)
	if job.Phase != "ready" || job.Percent != 100 || job.Attempt == "" || p.sent.Path != "" {
		t.Fatal(job)
	}
	if got := request(t, s, "user:other", "GET", "/progress", nil, 200); strings.TrimSpace(string(got)) != "{}" {
		t.Fatalf("exposed status %s", got)
	}
	token := map[string]string{"attempt": job.Attempt}
	request(t, s, "user:other", "POST", "/upgrade/demo/copy", token, 409)
	request(t, s, caller, "POST", "/upgrade/demo/copy", map[string]string{"attempt": "stale"}, 409)
	request(t, s, caller, "POST", "/upgrade/demo/install", token, 409)
	job = step(t, s, "copy", job)
	if job.Phase != "uploading" || job.Transfer != "copy" || p.commands != 0 {
		t.Fatal(job)
	}
	request(t, s, caller, "POST", "/upgrade/demo/copy", token, 409)
	request(t, s, caller, "POST", "/upgrade/demo/install", map[string]string{"attempt": job.Attempt, "path": "usb/foreign.bbf"}, 400)
	job = step(t, s, "install", job)
	if job.Phase != "installing" || p.commands != 1 {
		t.Fatal(job)
	}
	request(t, s, caller, "POST", "/upgrade/demo/install", token, 409)
	p.d.Connected = false
	p.d.Firmware = "9.2.0+17496"
	if state := readStatus(t, s); state.Phase != "waiting" {
		t.Fatal(state)
	}
	p.d.Connected = true
	if state := readStatus(t, s); state.Phase != "" || p.commands != 1 {
		t.Fatal(state)
	}
}

func TestDownloadOutlivesCallerAndDoesNotBlockOffers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, p, u := fixture(t)
		s.cache.data.Next = time.Time{}
		s.cache.data.Earliest = time.Time{}
		s.cache.data.ETag = "stable"
		s.cache.client.Transport = transport(func(r *http.Request) *http.Response {
			if r.URL.String() == releasesURL {
				time.Sleep(12 * time.Second)
				return reply(304, "")
			}
			time.Sleep(14 * time.Second)
			if r.Context().Err() != nil {
				t.Error("request cancellation reached the download")
			}
			return reply(200, sample)
		})
		start := time.Now()
		request(t, s, caller, "POST", "/upgrade/demo", u, 202)
		synctest.Wait()
		rows := request(t, s, caller, "GET", "/updates", nil, 200)
		if !strings.Contains(string(rows), u.Target) || time.Since(start) != 0 || readStatus(t, s).Phase != "downloading" {
			t.Fatal("blocked by GitHub")
		}
		time.Sleep(27 * time.Second)
		if state := readStatus(t, s); state.Phase != "ready" || p.sent.Path != "" {
			t.Fatal(state)
		}
		time.Sleep(copyLimit)
		if code := readStatus(t, s).Failure; code != "expired" {
			t.Fatal(code)
		}
		time.Sleep(errorDuration + time.Second)
		if state := readStatus(t, s); state.Attempt != "" {
			t.Fatal(state)
		}
		files, err := os.ReadDir(p.dir + "/print")
		if err != nil || len(files) != 0 {
			t.Fatal("expired files", files, err)
		}
	})
}

func TestLostTransferEvidenceStopsUpgrade(t *testing.T) {
	for _, test := range []string{"no cursor", "resync", "broken stream", "interrupted"} {
		t.Run(test, func(t *testing.T) {
			s, p, u := fixture(t)
			sub := s.subscribe
			s.subscribe = func(ctx context.Context, params busapi.SubscribeParams, apply func(busapi.Window) error) error {
				if test == "no cursor" {
					return nil
				}
				if params.Resume != "" {
					switch test {
					case "resync":
						_ = apply(busapi.Window{Resync: true})
					case "broken stream":
						return errors.New("disconnected")
					case "interrupted":
						p.settled.State = "interrupted"
					}
				}
				return sub(ctx, params, apply)
			}
			if code := runUpgrade(t, s, u); code != "transfer" || p.commands != 0 {
				t.Fatal(code)
			}
			if test == "no cursor" && p.sent.Path != "" {
				t.Fatal("sent without a cursor")
			}
		})
	}
}

func TestUpgradeRechecksPermissionsAndRelease(t *testing.T) {
	for _, phase := range []string{"copy", "install"} {
		for _, change := range []string{"configure", "model", "release"} {
			t.Run(phase+"/"+change, func(t *testing.T) {
				s, p, u := fixture(t)
				request(t, s, caller, "POST", "/upgrade/demo", u, 202)
				s.workers.Wait()
				job := readStatus(t, s)
				if phase == "install" {
					job = step(t, s, "copy", job)
				}
				switch change {
				case "configure":
					p.deny = change
				case "model":
					p.d.Model = "COREONE_INDX"
				case "release":
					s.cache.data.Body = nil
				}
				state := step(t, s, phase, job)
				if state.Failure == "" || p.commands != 0 || (phase == "copy" && p.sent.Path != "") {
					t.Fatal(state)
				}
			})
		}
	}
}

func TestCompetingTabsClaimEachOperationOnce(t *testing.T) {
	s, p, u := fixture(t)
	request(t, s, caller, "POST", "/upgrade/demo", u, 202)
	s.workers.Wait()
	for _, action := range []string{"copy", "install"} {
		job := readStatus(t, s)
		body, _ := json.Marshal(map[string]string{"attempt": job.Attempt})
		handler := s.routes()
		start := make(chan struct{})
		const tabs = 8
		replies := make(chan int, tabs)
		for range tabs {
			req, err := (routesapi.Request{Method: "POST", Path: "/upgrade/demo/" + action, Body: body, Principal: caller}).HTTP(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				<-start
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				replies <- w.Code
			}()
		}
		close(start)
		accepted := 0
		for range tabs {
			switch status := <-replies; status {
			case 200:
				accepted++
			case 409:
			default:
				t.Fatalf("unexpected HTTP status %d", status)
			}
		}
		if accepted != 1 {
			t.Fatalf("%s accepted %d times", action, accepted)
		}
	}
	if p.commands != 1 {
		t.Fatalf("issued %d flash requests", p.commands)
	}
}

func TestProgressSignalsCoalesceAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := fixture(t)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		count := 0
		for range 100 {
			s.signal()
		}
		go s.announce(ctx, func(context.Context) error {
			count++
			if count == 1 {
				return errors.New("bus offline")
			}
			return nil
		})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if count != 2 {
			t.Fatalf("expected one notification and one retry, got %d", count)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if count != 2 {
			t.Fatal("notification without a change")
		}
	})
}

func TestDownloadMeterOnlyReportsChanges(t *testing.T) {
	var values []int
	meter := downloadMeter{total: 1000, report: func(n int) { values = append(values, n) }}
	for _, n := range []int{1, 9, 1, 499, 490} {
		_, _ = meter.Write(make([]byte, n))
	}
	if len(values) != 3 || values[0] != 1 || values[1] != 51 || values[2] != 99 {
		t.Fatal(values)
	}
}
