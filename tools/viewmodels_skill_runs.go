package tools

import (
	"strings"
	"time"

	"github.com/kevinhorst/peek-mcp/index"
	"github.com/kevinhorst/peek-mcp/session"
)

const (
	defaultSkillRuns = 20
	listArgsRunes    = 80
	listTitleRunes   = 60
	detailArgsRunes  = 500

	sidebarIdPrefix      = "local_"
	skillRunsByAgentType = "agent_type"
)

// skillRunRow is one run in the list: enough to pick the comparable run, nothing to cost it.
type skillRunRow struct {
	Agents    int        `json:"agents"`
	Args      string     `json:"args,omitempty"`
	CliId     session.Id `json:"cli_id"`
	Seconds   int        `json:"seconds"`
	SessionId string     `json:"session_id,omitempty"`
	StartedAt time.Time  `json:"started_at"`
	Title     string     `json:"title,omitempty"`
}

func newSkillRunRow(sessionRun *index.SessionRun, lineages map[session.Id]*session.Lineage) *skillRunRow {
	return &skillRunRow{
		Agents:    sessionRun.Run.AgentCount(),
		Args:      truncateRunes(sessionRun.Run.Args, listArgsRunes),
		CliId:     sessionRun.Record.SessionId,
		Seconds:   sessionRun.Run.Seconds,
		SessionId: session.SidebarIdOf(lineages, sessionRun.Record.SessionId),
		StartedAt: sessionRun.Run.StartedAt,
		Title:     truncateRunes(sessionRun.Record.Title, listTitleRunes),
	}
}

// detailSelector names the detail's session: one CLI id, or a Desktop sidebar id and every CLI id its record holds.
type detailSelector struct {
	cliId     session.Id
	sidebarId string
}

// newDetailSelector: cli_id wins; a session_id with the sidebar prefix is a sidebar id, any other a CLI id as callers sent it before cli_id.
func newDetailSelector(cliId string, sessionId string) (detailSelector, bool) {
	switch {
	case cliId != "":
		return detailSelector{cliId: session.Id(cliId)}, true
	case strings.HasPrefix(sessionId, sidebarIdPrefix):
		return detailSelector{sidebarId: sessionId}, true
	case sessionId != "":
		return detailSelector{cliId: session.Id(sessionId)}, true
	}
	return detailSelector{}, false
}

func (d detailSelector) holds(cliId session.Id, lineages map[session.Id]*session.Lineage) bool {
	if d.cliId != "" {
		return cliId == d.cliId
	}
	return session.SidebarIdOf(lineages, cliId) == d.sidebarId
}

type skillRunsResult struct {
	Runs  []*skillRunRow `json:"runs"`
	Total int            `json:"total"`
}

// skillRunsByAgentTypeResult is the per-type summary over every run of the window.
type skillRunsByAgentTypeResult struct {
	AgentTypes []*index.AgentTypeMedian `json:"agent_types"`
	Runs       int                      `json:"runs"`
}

func newSkillRunsByAgentType(runs []*index.SessionRun) *skillRunsByAgentTypeResult {
	return &skillRunsByAgentTypeResult{AgentTypes: index.AgentTypeMedians(runs), Runs: len(runs)}
}

// skillRunsDetail is one session's runs of the skill with every cost field; a sidebar selection names its newest run's CLI id.
type skillRunsDetail struct {
	CliId     session.Id   `json:"cli_id,omitempty"`
	Runs      []*index.Run `json:"runs"`
	SessionId string       `json:"session_id,omitempty"`
	Title     string       `json:"title,omitempty"`
}

func newSkillRunsDetail(sessionRuns []*index.SessionRun, selector detailSelector, lineages map[session.Id]*session.Lineage) *skillRunsDetail {
	detail := &skillRunsDetail{CliId: selector.cliId, Runs: make([]*index.Run, 0), SessionId: selector.sidebarId}
	if selector.cliId != "" {
		detail.SessionId = session.SidebarIdOf(lineages, selector.cliId)
	}
	for _, sessionRun := range sessionRuns {
		if !selector.holds(sessionRun.Record.SessionId, lineages) {
			continue
		}

		run := *sessionRun.Run
		run.Args = truncateRunes(run.Args, detailArgsRunes)
		detail.Runs = append(detail.Runs, &run)
		detail.Title = sessionRun.Record.Title
		if detail.CliId == "" {
			detail.CliId = sessionRun.Record.SessionId
		}
	}
	return detail
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}
