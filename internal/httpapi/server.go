package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"notes/internal/mcp"
	"notes/internal/store"
)

const maxBody = 64 << 10 // envelope limit; dump.text itself is capped at 8 KB

type ctxKey int

const clientKey ctxKey = 1

type Server struct {
	store   *store.Store
	mcp     *mcp.Handler
	lim     *limiter
	log     *slog.Logger
	now     func() time.Time
	timeout time.Duration
}

func New(st *store.Store, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		store:   st,
		mcp:     &mcp.Handler{Store: st},
		lim:     newLimiter(1, 20),
		log:     log,
		now:     time.Now,
		timeout: 5 * time.Second,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)

	mux.Handle("POST /mcp", s.auth(http.HandlerFunc(s.mcpHTTP)))
	mux.Handle("GET /mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		http.Error(w, "stateless server: POST only", http.StatusMethodNotAllowed)
	}))

	mux.Handle("POST /v1/recall", s.auth(http.HandlerFunc(s.v1Recall)))
	mux.Handle("POST /v1/dump", s.auth(http.HandlerFunc(s.v1Dump)))
	mux.Handle("POST /v1/fact", s.auth(http.HandlerFunc(s.v1Fact)))
	mux.Handle("POST /v1/project", s.auth(http.HandlerFunc(s.v1Project)))
	mux.Handle("POST /v1/revise", s.auth(http.HandlerFunc(s.v1Revise)))
	mux.Handle("POST /v1/forget", s.auth(http.HandlerFunc(s.v1Forget)))
	mux.Handle("GET /v1/get", s.auth(http.HandlerFunc(s.v1Get)))
	mux.Handle("GET /v1/index", s.auth(http.HandlerFunc(s.v1Index)))

	return s.recover(s.timed(s.logged(mux)))
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(); err != nil {
		http.Error(w, "db: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

func (s *Server) timed(next http.Handler) http.Handler {
	return http.TimeoutHandler(next, s.timeout, `{"error":"timeout"}`)
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic", "path", r.URL.Path, "panic", v)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/healthz" {
			return
		}
		client := ""
		if c, ok := r.Context().Value(clientKey).(*store.Client); ok {
			client = c.ID
		}
		s.log.Info("http", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"ms", time.Since(start).Milliseconds(), "client", client)
	})
}

func client(r *http.Request) *store.Client {
	c, _ := r.Context().Value(clientKey).(*store.Client)
	return c
}

// auth resolves the bearer token. The token is the profile: host,
// default_project and authorship all come from here, not from arguments.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(header, "Bearer ")
		if !ok || token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="notes"`)
			jsonError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		c, err := s.store.Authenticate(token)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="notes", error="invalid_token"`)
			jsonError(w, http.StatusUnauthorized, "invalid token")
			return
		}
		if !s.lim.allow(c.ID) {
			w.Header().Set("Retry-After", "1")
			jsonError(w, http.StatusTooManyRequests, "slow down")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey, c)))
	})
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "read body: "+err.Error())
		return nil, false
	}
	if len(body) > maxBody {
		jsonError(w, http.StatusRequestEntityTooLarge, "body is limited to 64 KB")
		return nil, false
	}
	return body, true
}

func (s *Server) mcpHTTP(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req mcp.Request
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, &mcp.Response{
			JSONRPC: "2.0",
			Error:   &mcp.RPCError{Code: -32700, Message: "parse error: " + err.Error()},
		})
		return
	}
	resp := s.mcp.Handle(r.Context(), client(r), &req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type apiError struct {
	Error string `json:"error"`
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

// writeResult maps store errors onto HTTP without leaking internals.
func writeResult(w http.ResponseWriter, v any, err error) {
	var inv *store.Invalid
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.As(err, &inv):
		jsonError(w, http.StatusBadRequest, inv.Msg)
	case errors.Is(err, store.ErrNotFound):
		jsonError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrConflict):
		jsonError(w, http.StatusConflict, "revision conflict; re-read and retry")
	default:
		jsonError(w, http.StatusInternalServerError, "internal error")
	}
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, ok := readBody(w, r)
	if !ok {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		jsonError(w, http.StatusBadRequest, "json: "+err.Error())
		return false
	}
	return true
}

func (s *Server) v1Recall(w http.ResponseWriter, r *http.Request) {
	var a struct {
		Query   string `json:"query"`
		Type    string `json:"type"`
		Project string `json:"project"`
		State   string `json:"state"`
		Since   string `json:"since"`
		Until   string `json:"until"`
		K       int    `json:"k"`
		Budget  int    `json:"budget"`
	}
	if !decode(w, r, &a) {
		return
	}
	since, err := store.ParseSince(a.Since, s.now())
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	until, err := store.ParseUntil(a.Until)
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	c := client(r)
	res, err := s.store.Recall(store.RecallQuery{
		Query: a.Query, Type: a.Type, Project: a.Project, Status: a.State, Since: since, Until: until,
		K: a.K, Budget: a.Budget, ClientID: c.ID, DefaultProject: c.DefaultProject,
	})
	if err == nil {
		w.Header().Set("X-Notes-Context", res.Context)
	}
	writeResult(w, res, err)
}

func (s *Server) v1Dump(w http.ResponseWriter, r *http.Request) {
	var a struct {
		Text    string `json:"text"`
		Project string `json:"project"`
	}
	if !decode(w, r, &a) {
		return
	}
	c := client(r)
	if a.Project == "" {
		a.Project = c.DefaultProject
	}
	id, err := s.store.Dump(a.Text, a.Project, c.ID)
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"capture": id})
}

func (s *Server) v1Fact(w http.ResponseWriter, r *http.Request) {
	var a struct {
		Subject string `json:"subject"`
		Text    string `json:"text"`
		Project string `json:"project"`
		Rank    int    `json:"rank"`
	}
	if !decode(w, r, &a) {
		return
	}
	c := client(r)
	if a.Project == "" {
		a.Project = c.DefaultProject
	}
	res, err := s.store.RememberFact(a.Subject, a.Text, a.Project, a.Rank, c.ID)
	writeResult(w, res, err)
}

func (s *Server) v1Project(w http.ResponseWriter, r *http.Request) {
	var a struct {
		Project string `json:"project"`
		Key     string `json:"key"`
		Value   string `json:"value"`
	}
	if !decode(w, r, &a) {
		return
	}
	c := client(r)
	if a.Project == "" {
		a.Project = c.DefaultProject
	}
	rec, changed, err := s.store.ProjectSet(a.Project, a.Key, a.Value, c.ID)
	writeResult(w, map[string]any{"record": rec, "changed": changed}, err)
}

func (s *Server) v1Revise(w http.ResponseWriter, r *http.Request) {
	var a struct {
		ID     string          `json:"id"`
		Rev    int             `json:"rev"`
		Patch  json.RawMessage `json:"patch"`
		Reason string          `json:"reason"`
	}
	if !decode(w, r, &a) {
		return
	}
	rec, err := s.store.Revise(a.ID, a.Rev, a.Patch, a.Reason, client(r).ID)
	writeResult(w, rec, err)
}

func (s *Server) v1Forget(w http.ResponseWriter, r *http.Request) {
	var a struct {
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	if !decode(w, r, &a) {
		return
	}
	rec, err := s.store.Forget(a.ID, a.Reason, client(r).ID)
	writeResult(w, rec, err)
}

func (s *Server) v1Get(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		jsonError(w, http.StatusBadRequest, "id is required")
		return
	}
	fromOrd, _ := strconv.Atoi(r.URL.Query().Get("from_ord"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	view, err := s.store.GetRange(id, r.URL.Query().Get("expand") == "true", fromOrd, limit)
	writeResult(w, view, err)
}

func (s *Server) v1Index(w http.ResponseWriter, r *http.Request) {
	idx, err := s.store.Index()
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(idx))
}

// limiter is a per-client token bucket. Numbers are a guess until the
// client-days metric says otherwise; 60/min is far above one agent's pace.
type limiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	clients map[string]*bucket
	now     func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(rate, burst float64) *limiter {
	return &limiter{rate: rate, burst: burst, clients: map[string]*bucket{}, now: time.Now}
}

func (l *limiter) allow(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.clients[id]
	if !ok {
		b = &bucket{tokens: l.burst, last: now}
		l.clients[id] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
