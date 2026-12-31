package firmware

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

type fleet interface {
	List(context.Context, deviceapi.ListParams) (deviceapi.Page, error)
	Get(context.Context, deviceapi.GetParams) (deviceapi.Device, error)
	Files(context.Context, deviceapi.FilesParams) (deviceapi.Listing, error)
	Send(context.Context, deviceapi.SendParams) (deviceapi.Sent, error)
	Command(context.Context, deviceapi.CommandParams) (deviceapi.Result, error)
}

type service struct {
	cache     *cache
	devices   fleet
	access    accessapi.Access
	subscribe func(context.Context, busapi.SubscribeParams, func(busapi.Window) error) error
	lifetime  context.Context
	workers   sync.WaitGroup
	changed   chan struct{}
	mu        sync.Mutex
	jobs      map[string]*attempt
}

func (s *service) allowed(ctx context.Context, user, action, kind, id string) bool {
	if user == "" {
		return false
	}
	d, err := s.access.Check(ctx, accessapi.CheckParams{Subject: user, Action: action, ObjectType: kind, ObjectID: id})
	return err == nil && d.Allowed
}

func (s *service) list(w http.ResponseWriter, r *http.Request) {
	user := routesapi.PrincipalOf(r)
	ctx, cancel := context.WithTimeout(r.Context(), routeBudget)
	defer cancel()
	out := map[string]update{}
	releases, _ := s.cache.current()
	// An unavailable catalog withdraws existing offers. The worker announces
	// recovery, so browsers need not retry during GitHub's backoff.
	if len(releases) == 0 || !s.allowed(ctx, user, "read_storage", "resource_kind", "storage") {
		respond(w, http.StatusOK, out)
		return
	}
	params := deviceapi.ListParams{Principal: user, Limit: deviceapi.DefaultPageLimit}
	for {
		page, err := s.devices.List(ctx, params)
		if err != nil {
			http.Error(w, "printer list unavailable", 503)
			return
		}
		for _, d := range page.Items {
			if u, _, ok := latest(releases, d.Model, d.Firmware); ok && supported(d) {
				out[d.ID] = u
			}
		}
		params.Offset += len(page.Items)
		if len(page.Items) == 0 || params.Offset >= page.Total {
			break
		}
	}
	respond(w, http.StatusOK, out)
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /updates", s.list)
	mux.HandleFunc("GET /progress", s.progress)
	mux.HandleFunc("POST /upgrade/{id}", s.upgrade)
	mux.HandleFunc("POST /upgrade/{id}/{step}", s.advance)
	return mux
}

// Leave room for the response within PCL's ten-second module call budget.
const routeBudget = 8 * time.Second

func validBody(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}

func (s *service) upgrade(w http.ResponseWriter, r *http.Request) {
	user, id := routesapi.PrincipalOf(r), r.PathValue("id")
	var selection update
	if user == "" || id == "" || !validBody(w, r, &selection) {
		http.Error(w, "Invalid selection", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), routeBudget)
	defer cancel()
	if failure := s.begin(ctx, user, id, selection); failure != "" {
		reject(w, failure)
		return
	}
	respond(w, http.StatusAccepted, struct{}{})
}

func (s *service) advance(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Attempt string `json:"attempt"`
	}
	if !validBody(w, r, &body) || body.Attempt == "" {
		http.Error(w, "Missing upgrade", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), routeBudget)
	defer cancel()
	job := s.claim(routesapi.PrincipalOf(r), r.PathValue("id"), body.Attempt, r.PathValue("step"))
	if job == nil {
		reject(w, "unavailable")
		return
	}
	if r.PathValue("step") == "copy" {
		s.copyToPrinter(ctx, job)
	} else {
		s.install(ctx, job)
	}
	respond(w, http.StatusOK, struct{}{})
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func reject(w http.ResponseWriter, code string) {
	respond(w, http.StatusConflict, map[string]any{"code": code, "status": 409, "title": "Upgrade interrupted"})
}
