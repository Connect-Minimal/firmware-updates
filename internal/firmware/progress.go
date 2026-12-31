package firmware

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

const (
	copyLimit     = 10 * time.Minute
	restartLimit  = 5 * time.Minute
	errorDuration = 30 * time.Second
)

// The public state is read only by the user who confirmed this attempt.
// All mutable fields are guarded by service.mu. No device or network call
// holds that lock. Files, cursors and command arguments stay on the server.
type progress struct {
	Attempt  string `json:"attempt"`
	Phase    string `json:"phase"`
	Percent  int    `json:"percent,omitempty"`
	Transfer string `json:"transfer,omitempty"`
	Failure  string `json:"failure,omitempty"`
}

type attempt struct {
	user, id     string
	selection    update
	size         int64
	file, cursor string
	state        progress
	deadline     time.Time
	timer        *time.Timer
}

// Events carry no device, user, file or transfer identifiers. Coalesce
// progress across the fleet and retry a failed notification independently.
func (s *service) signal() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *service) announce(ctx context.Context, emit func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.changed:
		}
		call, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := emit(call)
		cancel()
		gap := 250 * time.Millisecond
		if err != nil && ctx.Err() == nil {
			log.Printf("cannot announce upgrade progress: %v", err)
			s.signal()
			gap = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(gap):
		}
	}
}

func (s *service) begin(ctx context.Context, user, id string, selection update) string {
	if !s.ready(ctx, user, id, selection) {
		return "unavailable"
	}
	releases, _ := s.cache.current()
	selected, image, ok := latest(releases, selection.Model, selection.Installed)
	if !ok || selected != selection {
		return "changed"
	}
	if !s.hasUSB(ctx, user, id, image.Size) || ctx.Err() != nil {
		return "usb"
	}
	j := &attempt{
		user: user, id: id, selection: selection, size: image.Size,
		state: progress{Attempt: rand.Text(), Phase: "downloading"},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs == nil {
		s.jobs = make(map[string]*attempt)
	}
	if s.jobs[id] != nil {
		return "busy"
	}
	s.jobs[id] = j
	s.limitLocked(j, copyLimit)
	s.signal()
	s.workers.Go(func() { s.prepare(j) })
	return ""
}

// A second browser, a late event for a previous attempt or a repeated
// request cannot claim a transition twice, even while the first is in I/O.
func (s *service) claim(user, id, token, step string) *attempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || user == "" || user != j.user || token != j.state.Attempt || !time.Now().Before(j.deadline) {
		return nil
	}
	switch {
	case step == "copy" && j.state.Phase == "ready":
		j.state.Phase = "starting"
	case step == "install" && j.state.Phase == "uploading":
		j.state.Phase = "checking"
	default:
		return nil
	}
	return j
}

func (s *service) limitLocked(j *attempt, limit time.Duration) {
	if j.timer != nil {
		j.timer.Stop()
	}
	expires := time.Now().Add(limit)
	j.deadline = expires
	j.timer = time.AfterFunc(limit, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.jobs[j.id] != j || j.deadline != expires {
			return
		}
		switch j.state.Phase {
		case "failed":
			s.removeLocked(j)
		case "installing":
			s.failLocked(j, "unverified")
		default:
			s.failLocked(j, "expired")
		}
	})
}

func (s *service) failLocked(j *attempt, code string) {
	j.state.Phase = "failed"
	j.state.Failure = code
	s.limitLocked(j, errorDuration)
	s.signal()
}

func (s *service) fail(j *attempt, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[j.id] == j && j.state.Phase != "failed" {
		s.failLocked(j, code)
	}
}

func (s *service) removeLocked(j *attempt) {
	j.timer.Stop()
	delete(s.jobs, j.id)
	if j.file != "" {
		os.Remove(j.file)
	}
	s.signal()
}

func (s *service) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		s.removeLocked(j)
	}
}

// Reconcile the version on load, after a reconnect and on PCL's device
// events. A command acknowledgement alone never completes an upgrade.
func (s *service) progress(w http.ResponseWriter, r *http.Request) {
	user := routesapi.PrincipalOf(r)
	ctx, cancel := context.WithTimeout(r.Context(), routeBudget)
	defer cancel()
	s.mu.Lock()
	var own []*attempt
	for _, j := range s.jobs {
		if user != "" && user == j.user {
			own = append(own, j)
		}
	}
	s.mu.Unlock()
	out := make(map[string]progress)
	for _, j := range own {
		d, err := s.devices.Get(ctx, deviceapi.GetParams{Principal: user, ID: j.id})
		if err != nil {
			if errors.Is(err, deviceapi.ErrNoDevice) || errors.Is(err, deviceapi.ErrDenied) {
				continue
			}
			http.Error(w, "Printer status unavailable", http.StatusServiceUnavailable)
			return
		}
		if state, show := s.observe(j, d); show {
			out[j.id] = state
		}
	}
	respond(w, http.StatusOK, out)
}

func (s *service) observe(j *attempt, d deviceapi.Device) (progress, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[j.id] != j {
		return progress{}, false
	}
	state := j.state
	if state.Phase == "installing" || state.Failure == "unverified" || state.Failure == "flash" {
		installed, ok := parseVersion(d.Firmware)
		target, _ := parseVersion(j.selection.Target)
		if d.Connected && d.Model == j.selection.Model && ok && installed == target {
			s.removeLocked(j)
			return progress{}, false
		}
		if !d.Connected && state.Phase == "installing" {
			state.Phase = "waiting"
		}
	}
	return state, true
}
