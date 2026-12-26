// Package api implements the per-instance HTTP REST API (PLAN 3.9):
// POST/GET /api/v1/reboots, GET/DELETE /api/v1/reboots/{node},
// /livez and /readyz. With a token configured the endpoints require
// "Authorization: Bearer <token>"; without one (TODO 15, optional auth)
// only loopback clients are accepted — reachable via kubectl
// port-forward, never across the cluster (there is no Service).
package api

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/admission"
	"github.com/simplek8s/simplek8s-controller/internal/config"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

// Config configures the API server.
type Config struct {
	Kube *kube.Client
	// PodNamespace is where the controller's pods run (POD_NAMESPACE);
	// used by admission check 3 (controller pod Running on the node).
	PodNamespace string
	// PodSelector identifies the controller's pods by label.
	PodSelector map[string]string
	Now         func() time.Time
	Log         *slog.Logger
	// Features returns the current feature config snapshot (the
	// engine's, or Defaults for standalone tests); admit reads
	// reboots.windows from it (PLAN.md §3.5).
	Features func() config.Config
	// Ready reports engine health for /readyz (PLAN 3.14).
	Ready func() bool
}

// Server is the HTTP API.
type Server struct {
	cfg      Config
	token    string
	admitter *admission.Admitter
}

// New builds the API server. An empty token enables the tokenless mode
// (TODO 15): the auth middleware then accepts loopback clients only.
func New(cfg Config, token string) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Features == nil {
		cfg.Features = config.Defaults
	}
	if cfg.Ready == nil {
		cfg.Ready = func() bool { return true }
	}
	admitter := admission.New(admission.Config{
		Kube:         cfg.Kube,
		PodNamespace: cfg.PodNamespace,
		PodSelector:  cfg.PodSelector,
		Features:     cfg.Features,
		Now:          cfg.Now,
		Log:          cfg.Log,
	})
	return &Server{cfg: cfg, token: token, admitter: admitter}
}

// Handler wires the routes with the auth middleware. /livez and /readyz
// are unauthenticated (kubelet probes carry no token).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", s.livez)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("POST /api/v1/reboots", s.auth(s.postReboots))
	mux.HandleFunc("GET /api/v1/reboots", s.auth(s.listReboots))
	mux.HandleFunc("GET /api/v1/reboots/{node}", s.auth(s.getReboot))
	mux.HandleFunc("DELETE /api/v1/reboots/{node}", s.auth(s.deleteReboot))
	return mux
}

// auth enforces "Authorization: Bearer <token>" (constant-time
// compare). Without a configured token (TODO 15, optional auth) only
// loopback clients are served: kubectl port-forward dials from inside
// the pod network namespace (127.0.0.1), while direct cluster traffic
// to the pod IP carries a non-loopback RemoteAddr and is rejected.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			if !isLoopbackAddr(r.RemoteAddr) {
				writeErr(w, http.StatusForbidden, "Forbidden", "tokenless API accepts loopback clients only")
				return
			}
			next(w, r)
			return
		}
		h := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(h, prefix) {
			writeErr(w, http.StatusUnauthorized, "Unauthorized", "missing bearer token")
			return
		}
		if subtle.ConstantTimeCompare([]byte(h[len(prefix):]), []byte(s.token)) != 1 {
			writeErr(w, http.StatusUnauthorized, "Unauthorized", "invalid token")
			return
		}
		next(w, r)
	}
}

// isLoopbackAddr reports whether an http.Request RemoteAddr ("IP:port")
// is a loopback address. Unparseable values are not loopback.
func isLoopbackAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) livez(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"status": "ok"})
}

func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Ready() {
		writeJSON(w, map[string]any{"status": "ok"})
		return
	}
	writeErr(w, http.StatusServiceUnavailable, "ServiceUnavailable", "engine loop unhealthy")
}

// --- request / response types -------------------------------------------

// RebootRequest is the POST /api/v1/reboots body.
type RebootRequest struct {
	Nodes       []string `json:"nodes"`
	Force       bool     `json:"force"`
	RequestedBy string   `json:"requestedBy,omitempty"`
}

// Rejection is one per-node admission failure in the partial response.
type Rejection struct {
	Node   string `json:"node"`
	Code   int    `json:"code"`
	Reason string `json:"reason"`
}

// RebootResponse is the partial admission result (always 202).
type RebootResponse struct {
	Accepted []string    `json:"accepted"`
	Rejected []Rejection `json:"rejected"`
}

// Entry is one node's reboot state as rendered by GET /reboots. The
// lifecycle fields come from the four annotations; Ready comes from
// Node.status (PLAN 3.9).
type Entry struct {
	Node        string   `json:"node"`
	State       string   `json:"state"`
	Since       string   `json:"since,omitempty"`
	Force       bool     `json:"force"`
	By          string   `json:"by,omitempty"`
	BlockedBy   []string `json:"blockedBy,omitempty"`
	Error       string   `json:"error,omitempty"`
	IssuedAt    string   `json:"issuedAt,omitempty"`
	ConfirmedAt string   `json:"confirmedAt,omitempty"`
	Ready       bool     `json:"ready"`
	ParseError  string   `json:"parseError,omitempty"`
}

// --- POST /api/v1/reboots -------------------------------------------------

func (s *Server) postReboots(w http.ResponseWriter, r *http.Request) {
	var req RebootRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "BadRequest", err.Error())
		return
	}
	if len(req.Nodes) == 0 {
		writeErr(w, http.StatusBadRequest, "BadRequest", "nodes is required")
		return
	}
	for _, n := range req.Nodes {
		if n == "" {
			writeErr(w, http.StatusBadRequest, "BadRequest", "empty node name")
			return
		}
	}
	targets := req.Nodes
	if containsStar(req.Nodes) {
		nodes, err := s.cfg.Kube.ListNodes(r.Context())
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "ServiceUnavailable", "API server unreachable")
			return
		}
		targets = nil
		for i := range nodes {
			targets = append(targets, nodes[i].Metadata.Name)
		}
	}
	now := s.cfg.Now()
	resp := RebootResponse{Accepted: []string{}, Rejected: []Rejection{}}
	for _, name := range targets {
		if code, reason := s.admitter.Admit(r.Context(), name, admission.Options{
			Force: req.Force, By: req.RequestedBy, Now: now,
		}); code != 0 {
			resp.Rejected = append(resp.Rejected, Rejection{Node: name, Code: code, Reason: reason})
			continue
		}
		resp.Accepted = append(resp.Accepted, name)
	}
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, resp)
}

func containsStar(nodes []string) bool {
	for _, n := range nodes {
		if n == "*" {
			return true
		}
	}
	return false
}

// --- GET /api/v1/reboots --------------------------------------------------

func (s *Server) listReboots(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.cfg.Kube.ListNodes(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "ServiceUnavailable", "API server unreachable")
		return
	}
	items := []Entry{}
	for i := range nodes {
		if e, ok := entry(&nodes[i]); ok {
			items = append(items, e)
		}
	}
	writeJSON(w, items)
}

func (s *Server) getReboot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("node")
	node, err := s.cfg.Kube.GetNode(r.Context(), name)
	if err != nil {
		if kube.IsNotFound(err) {
			writeErr(w, http.StatusNotFound, "NotFound", "no reboot state for node "+name)
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "ServiceUnavailable", "API server unreachable")
		return
	}
	e, ok := entry(node)
	if !ok {
		writeErr(w, http.StatusNotFound, "NotFound", "no reboot state for node "+name)
		return
	}
	writeJSON(w, e)
}

// entry renders a node's reboot state; ok=false means the node has no
// reboot-state annotation (not listed). A corrupt state renders with
// ParseError (never a 500, 3.3.3).
func entry(n *kube.Node) (Entry, bool) {
	raw, ok := n.Metadata.Annotations[nodestate.AnnState]
	if !ok || raw == "" {
		return Entry{}, false
	}
	e := Entry{Node: n.Metadata.Name, Ready: n.Ready()}
	st := nodestate.Parse(n.Metadata.Annotations)
	if st.State.ParseError != "" {
		e.ParseError = st.State.ParseError
		return e, true
	}
	e.State = string(st.State.State)
	e.Since = st.State.Since.UTC().Format(time.RFC3339)
	if st.Request != nil && st.Request.Present && st.Request.ParseError == "" {
		e.Force = st.Request.Force
		e.By = st.Request.By
	}
	if st.Status != nil && st.Status.Present && st.Status.ParseError == "" {
		e.BlockedBy = st.Status.BlockedBy
		e.Error = st.Status.Error
	}
	if st.Exec != nil && st.Exec.Present && st.Exec.ParseError == "" {
		e.IssuedAt = st.Exec.IssuedAt.UTC().Format(time.RFC3339)
		if st.Exec.ConfirmedAt != nil {
			e.ConfirmedAt = st.Exec.ConfirmedAt.UTC().Format(time.RFC3339)
		}
	}
	return e, true
}

// --- DELETE /api/v1/reboots/{node} ----------------------------------------

// deleteReboot clears the four annotations (PLAN 3.9). Per-state
// semantics on the FRESH node each attempt; on 409 it re-reads and
// re-evaluates (the state may have moved out of draining).
func (s *Server) deleteReboot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("node")
	ctx := r.Context()
	for attempt := 0; attempt < 3; attempt++ {
		node, err := s.cfg.Kube.GetNode(ctx, name)
		if err != nil {
			if kube.IsNotFound(err) {
				writeErr(w, http.StatusNotFound, "NotFound", "node not found")
				return
			}
			writeErr(w, http.StatusServiceUnavailable, "ServiceUnavailable", "API server unreachable")
			return
		}
		st := nodestate.Parse(node.Metadata.Annotations)
		if st.State == nil || !st.State.Present {
			writeErr(w, http.StatusNotFound, "NotFound", "no reboot state for node "+name)
			return
		}
		var patch map[string]any
		switch {
		case st.State.ParseError != "":
			// Guaranteed escape (3.3.3): uniform clear, no auto-uncordon.
			patch = nodestate.ClearPatch(node.Metadata.ResourceVersion, false)
		case st.State.State == nodestate.Draining:
			writeErr(w, http.StatusConflict, "Conflict", "in-flight drain is not interruptible")
			return
		case st.State.State == nodestate.Rebooting || st.State.State == nodestate.Completed || st.State.State == nodestate.Failed:
			// Passed draining: the controller may have cordoned. Uncordon
			// only when cordonedPrev is KNOWN absent (3.3.2).
			patch = nodestate.ClearPatch(node.Metadata.ResourceVersion, cordonedPrevKnownAbsent(st))
		default: // Requested: the cordon, if any, is the operator's.
			patch = nodestate.ClearPatch(node.Metadata.ResourceVersion, false)
		}
		if err := s.cfg.Kube.PatchNode(ctx, name, patch); err != nil {
			if kube.IsConflict(err) {
				continue
			}
			writeErr(w, http.StatusServiceUnavailable, "ServiceUnavailable", "API server unreachable")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeErr(w, http.StatusConflict, "Conflict", "resourceVersion conflict")
}

// cordonedPrevKnownAbsent reports whether reboot-status.cordonedPrev is
// known to be absent: the status annotation is absent or parseable and
// the field is not set. Unreadable (corrupt) status preserves the cordon.
func cordonedPrevKnownAbsent(st *nodestate.NodeState) bool {
	if st.Status == nil || !st.Status.Present {
		return true
	}
	if st.Status.ParseError != "" {
		return false
	}
	return st.Status.CordonedPrev == nil
}

// --- helpers --------------------------------------------------------------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "status": "Failure", "reason": reason, "message": msg, "code": code,
	})
}
