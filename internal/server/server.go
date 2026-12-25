// Package server is the module's HTTP face: health, the hub's /hub/v1 endpoints and the MCP tools. Every door but
// health checks the hub's signed identity before anything is routed (family-hub docs/CONTRACT.md); the person is
// only ever the identity's own sub, so a person reaches only their own Telegram.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/telegram/internal/core"
)

const (
	// maxPerson bounds a person id in the path.
	maxPerson = 256
	// maxSetupBody bounds a setup PUT: three values, a sealed one about 600 bytes.
	maxSetupBody = 64 << 10
)

// Config is what the handler needs.
type Config struct {
	Service  *core.Service
	Verifier *contract.Verifier
	Log      *zap.Logger
	Version  string
}

type server struct {
	svc     *core.Service
	log     *zap.Logger
	version string
	usage   *usageCache
}

// New returns the module's HTTP handler.
func New(cfg Config) http.Handler {
	s := &server{svc: cfg.Service, log: cfg.Log, version: cfg.Version,
		usage: &usageCache{src: cfg.Service, now: time.Now}}
	if s.log == nil {
		s.log = zap.NewNop()
	}
	v := cfg.Verifier
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)

	// Stateless: a tool runs with the context of its own request, so its caller is that request's identity.
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcpServer() },
		&mcp.StreamableHTTPOptions{Stateless: true})
	mux.Handle("/mcp", v.Middleware(contract.ScopeMCP)(mcpHandler))

	mux.Handle("GET "+contract.PathStatus, v.Middleware(contract.ScopeStatus)(http.HandlerFunc(s.status)))
	setup := v.Middleware(contract.ScopeSetup)(http.HandlerFunc(s.setup))
	mux.Handle("GET "+contract.PathSetup, setup)
	mux.Handle("PUT "+contract.PathSetup, setup)
	mux.Handle("DELETE "+contract.PathAccount, v.Middleware(contract.ScopeDelete)(http.HandlerFunc(s.deleteAccount)))
	mux.Handle("DELETE "+contract.PathPerson, v.Middleware(contract.ScopeDelete)(http.HandlerFunc(s.deletePerson)))
	mux.Handle("GET "+contract.PathUsage, v.Middleware(contract.ScopeUsage)(http.HandlerFunc(s.serveUsage)))
	return mux
}

// caller is the verified person of the request; false when the identity names no account or person.
func caller(ctx context.Context) (core.Caller, bool) {
	c, ok := contract.ClaimsFromContext(ctx)
	if !ok || c.Account == "" || c.Subject == "" {
		return core.Caller{}, false
	}
	return core.Caller{Acc: c.Account, Sub: c.Subject}, true
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.svc.Healthy(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok"))
}

// status answers for the person who looks: their own connection.
func (s *server) status(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(r.Context())
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	writeJSON(w, http.StatusOK, s.svc.Status(r.Context(), c))
}

// setup is the person's own login: GET shows the step, PUT runs it (core.Service.Put).
func (s *server) setup(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(r.Context())
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	var (
		st  contract.SetupState
		err error
	)
	if r.Method == http.MethodPut {
		var req contract.SetupRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSetupBody))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
			return
		}
		st, err = s.svc.Put(r.Context(), c, req.Values)
	} else {
		st, err = s.svc.SetupState(r.Context(), c)
	}
	switch {
	case errors.Is(err, core.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
	case err != nil:
		s.log.Error("a setup request failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
	default:
		writeJSON(w, http.StatusOK, st)
	}
}

func (s *server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	c, _ := contract.ClaimsFromContext(r.Context())
	if c.Account == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := s.svc.DeleteAccount(r.Context(), c.Account); err != nil {
		s.log.Error("an account could not be deleted", zap.Error(err))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.log.Info("account deleted")
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) deletePerson(w http.ResponseWriter, r *http.Request) {
	c, _ := contract.ClaimsFromContext(r.Context())
	person := r.PathValue("person")
	// The hub names the person being erased in sub too (family-hub docs/CONTRACT.md, "Person delete").
	if c.Account == "" || person == "" || len(person) > maxPerson || !utf8.ValidString(person) || person != c.Subject {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := s.svc.DeletePerson(r.Context(), c.Account, person); err != nil {
		s.log.Error("a person could not be deleted", zap.Error(err))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.log.Info("person deleted")
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
