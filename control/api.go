package control

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/kevinhorst/peek-mcp/claude"
	"github.com/kevinhorst/peek-mcp/session"
	"github.com/kevinhorst/peek-mcp/tools"
)

const (
	defaultSessionLimit = 50
	maxSessionLimit     = 200
	defaultDiffSize     = 256 * 1024
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("control: encode failed", "err", err)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, healthzResponse{Ready: s.store.IsReady(), Status: "ok", Version: s.version})
}

func intParam(r *http.Request, name string, fallback int) (int, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func agentParam(r *http.Request) ([]session.Agent, bool) {
	switch agent := r.URL.Query().Get("agent"); agent {
	case "":
		return nil, true
	case string(session.AgentClaude), string(session.AgentCodex):
		return []session.Agent{session.Agent(agent)}, true
	default:
		return nil, false
	}
}

func pageSlice(sessions []*session.Session, offset, limit int) []*session.Session {
	if offset >= len(sessions) {
		return nil
	}
	return sessions[offset:min(offset+limit, len(sessions))]
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	agents, ok := agentParam(r)
	if !ok {
		respondBadRequest("agent must be \"claude\" or \"codex\"", w)
		return
	}
	limit, ok := intParam(r, "limit", defaultSessionLimit)
	if !ok {
		respondBadRequest("limit must be a non-negative integer", w)
		return
	}
	if limit == 0 || limit > maxSessionLimit {
		limit = maxSessionLimit
	}
	offset, ok := intParam(r, "offset", 0)
	if !ok {
		respondBadRequest("offset must be a non-negative integer", w)
		return
	}
	title := strings.ToLower(r.URL.Query().Get("title"))
	project := r.URL.Query().Get("project")

	resp := sessionsResponse{Sessions: make([]sessionSummary, 0)}
	lineages := session.ReadLineages(s.store.DesktopStoreDir, s.store.RegistryDir)
	s.store.WithSessions(agents, func(sessions []*session.Session) {
		filtered := sessions
		if title != "" {
			filtered = make([]*session.Session, 0, len(sessions))
			for _, sess := range sessions {
				if strings.Contains(strings.ToLower(sess.Title), title) {
					filtered = append(filtered, sess)
				}
			}
		}
		if project != "" {
			byProject := make([]*session.Session, 0, len(filtered))
			for _, sess := range filtered {
				if sess.Meta.Project == project {
					byProject = append(byProject, sess)
				}
			}
			filtered = byProject
		}
		resp.Total = len(filtered)
		for _, sess := range pageSlice(filtered, offset, limit) {
			resp.Sessions = append(resp.Sessions, newSessionSummary(sess, lineages[sess.Meta.SessionId]))
		}
	})
	writeJSON(w, resp)
}

func (s *Server) handleSessionDetail(w http.ResponseWriter, r *http.Request) {
	lineages := session.ReadLineages(s.store.DesktopStoreDir, s.store.RegistryDir)
	var detail sessionDetail
	found := s.store.WithSession(session.Id(r.PathValue("id")), func(sess *session.Session) {
		detail = sessionDetail{
			sessionSummary: newSessionSummary(sess, lineages[sess.Meta.SessionId]),
			TotalUsage:     sess.TotalUsage,
			DiffTarget:     sess.DiffTarget,
		}
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	writeJSON(w, detail)
}

func (s *Server) handleTurns(w http.ResponseWriter, r *http.Request) {
	n, ok := intParam(r, "n", tools.DefaultReturnedTurns)
	if !ok {
		respondBadRequest("n must be a non-negative integer", w)
		return
	}
	if n == 0 {
		n = s.depth
	}

	var turns []*session.Turn
	var source *tools.TurnSource
	found := s.store.WithSession(session.Id(r.PathValue("id")), func(sess *session.Session) {
		turns = sess.Turns(n)
		source = tools.NewTurnSource(sess, "", false)
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	writeJSON(w, turnsResponse{Turns: source.Turns(s.loader, turns, n)})
}

func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	var plan planResponse
	found := s.store.WithSession(session.Id(r.PathValue("id")), func(sess *session.Session) {
		plan = planResponse{PlanContent: sess.PlanContent, PlanFilePath: sess.PlanFilePath}
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	if plan.PlanContent == "" && plan.PlanFilePath == "" {
		respondNotFound("no plan for session", w)
		return
	}
	writeJSON(w, plan)
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	s.serveDiff(w, r, func(id session.Id) (diffResponse, bool) {
		content, target, found := s.differ.SessionDiff(r.Context(), id)
		return diffResponse{Diff: content, Target: target}, found
	})
}

func (s *Server) handleUncommittedDiff(w http.ResponseWriter, r *http.Request) {
	s.serveDiff(w, r, func(id session.Id) (diffResponse, bool) {
		content, found := s.differ.UncommittedDiff(r.Context(), id)
		return diffResponse{Diff: content}, found
	})
}

func (s *Server) serveDiff(w http.ResponseWriter, r *http.Request, load func(session.Id) (diffResponse, bool)) {
	size, ok := intParam(r, "size", defaultDiffSize)
	if !ok {
		respondBadRequest("size must be a non-negative integer", w)
		return
	}

	resp, found := load(session.Id(r.PathValue("id")))
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	if size > 0 && len(resp.Diff) > size {
		resp.Diff = tools.UTF8SafeSlice(resp.Diff, size)
		resp.Truncated = true
	}
	writeJSON(w, resp)
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	var usage usageResponse
	found := s.store.WithSession(session.Id(r.PathValue("id")), func(sess *session.Session) {
		usage = usageResponse{TotalUsage: sess.TotalUsage}
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	writeJSON(w, usage)
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	id := session.Id(r.PathValue("id"))
	var agent session.Agent
	var transcriptPath string
	found := s.store.WithSession(id, func(sess *session.Session) {
		agent = sess.Agent
		transcriptPath = sess.FilePath
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	if agent != session.AgentClaude {
		respondNotFound("memory is not available for codex sessions", w)
		return
	}
	if transcriptPath == "" {
		respondNotFound("transcript path unknown", w)
		return
	}
	memory, err := claude.ReadMemory(transcriptPath)
	if err != nil {
		respondNotFound(err.Error(), w)
		return
	}
	writeJSON(w, memory)
}

func (s *Server) handleSubagents(w http.ResponseWriter, r *http.Request) {
	resp := subagentsResponse{Subagents: make([]*tools.SubagentStatView, 0)}
	found := s.store.WithSession(session.Id(r.PathValue("id")), func(sess *session.Session) {
		if views := tools.NewSubagentStatViews(sess); views != nil {
			resp.Subagents = views
		}
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	var resp eventsResponse
	found := s.store.WithSession(session.Id(r.PathValue("id")), func(sess *session.Session) {
		counters := sess.Counters
		counters.Turns = sess.TotalTurns()
		resp = eventsResponse{
			Counters:      counters,
			Events:        tools.NewEventEntries(sess.Events.All()),
			PlanRevisions: len(sess.PlanRevisions),
			Time:          tools.NewSessionTimeView(sess),
			Usage:         *sess.CurrentUsage(),
		}
		if resp.Time != nil {
			resp.Time.Telemetry = tools.NewTelemetryTimeView(sess, s.detector, s.telemetry, s.stateDir)
		}
	})
	if !found {
		respondNotFound("unknown session", w)
		return
	}
	writeJSON(w, resp)
}
