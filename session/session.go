package session

import (
	"cmp"
	"errors"
	"maps"
	"math"
	"slices"
	"time"
)

type (
	Id          string
	Agent       string
	TitleSource string
)

const (
	AgentClaude Agent = "claude"
	AgentCodex  Agent = "codex"
)

const (
	TitleSourceCustom  TitleSource = "custom"
	TitleSourceDerived TitleSource = "derived"
	TitleSourceIndex   TitleSource = "index"
)

const EventBufferCapacity = 3000

const EventBufferDenialBudget = 2000

const idleThreshold = 5 * time.Minute

const maxTouchedFiles = 2000

const maxSubagentStats = 300

const AllTurns = math.MaxInt

const maxSkillStats = 200

const StopReasonToolUse = "tool_use"

type Session struct {
	activeRun        *SkillRun
	activeSkills     map[string]*SkillStat
	currentPromptId  string
	planExitSeen     bool
	usageByRequestId map[string]*requestUsage

	Agent           Agent                       `json:"agent"`
	Counters        Counters                    `json:"-"`
	DiffBase        string                      `json:"-"`
	DiffTarget      string                      `json:"diff_target,omitempty"`
	Events          *EventBuffer                `json:"-"`
	FilePath        string                      `json:"-"`
	FilePaths       []string                    `json:"-"`
	HasDiffSnapshot bool                        `json:"-"`
	Idle            time.Duration               `json:"-"`
	LastActive      time.Time                   `json:"last_active"`
	Meta            Meta                        `json:"meta"`
	PlanContent     string                      `json:"-"`
	PlanFilePath    string                      `json:"-"`
	PlanRevisions   []*PlanRevision             `json:"-"`
	SkillRuns       []*SkillRun                 `json:"-"`
	Skills          []*SkillStat                `json:"-"`
	StartedAt       time.Time                   `json:"-"`
	Subagents       map[string]*SubagentStat    `json:"-"`
	Title           string                      `json:"title,omitempty"`
	TitleSource     TitleSource                 `json:"title_source,omitempty"`
	TotalUsage      Usage                       `json:"total_usage"`
	TouchedFiles    map[string]*FileTouchCounts `json:"-"`
	TurnActive      *Turn                       `json:"-"`
	TurnsFinished   *TurnBuffer
}

// countDenial counts a denial as a cancellation or a denial by its kind.
func (s *Session) countDenial(event *Event) {
	payload := event.Permission
	isCancellation := payload != nil && (payload.Kind == DenialKindCancelled || payload.Kind == DenialKindInterrupted)
	if isCancellation {
		s.Counters.PermissionCancellations++
		return
	}
	s.Counters.PermissionDenials++
}

// Denials returns the buffered permission_denied events that carry a
// payload, in arrival order.
func (s *Session) Denials() []*Event {
	var denials []*Event
	for _, event := range s.Events.All() {
		if event.Kind == EventKindPermissionDenied && event.Permission != nil {
			denials = append(denials, event)
		}
	}
	return denials
}

func (s *Session) isAlterationPhase() bool {
	if s.Agent == AgentCodex {
		return len(s.PlanRevisions) >= 1
	}
	return s.planExitSeen
}

// isPlanReplay reports a plan change no newer than the latest recorded revision: a replayed transcript line, not a new edit.
func (s *Session) isPlanReplay(timestamp time.Time) bool {
	isUndated := timestamp.IsZero() || len(s.PlanRevisions) == 0
	if isUndated {
		return false
	}

	latest := s.PlanRevisions[len(s.PlanRevisions)-1]
	return !timestamp.After(latest.Timestamp)
}

func (s *Session) AddEvent(event *Event) {
	s.Events.Push(event)

	switch event.Kind {
	case EventKindModelChanged:
		s.Counters.ModelChanges++
	case EventKindPermissionDenied:
		s.countDenial(event)
	case EventKindPermissionGranted:
		s.Counters.PermissionGrants++
	case EventKindPermissionModeChanged:
		s.Counters.PermissionModeChanges++
	case EventKindPlanModeExit:
		s.planExitSeen = true
	case EventKindPlanRejected:
		s.Counters.PlanRejections++
	case EventKindSkillInvoked:
		s.Counters.SkillsInvoked++
		if event.Skill != nil {
			s.openSkillWindow(event)
			s.openSkillRun(event)
		}
	case EventKindSubagentSpawned:
		s.Counters.SubagentsSpawned++
	case EventKindPlanApproved, EventKindPlanModeEnter, EventKindPlanModeReenter,
		EventKindPlanRevised, EventKindSubagentResult, EventKindTaskCompleted, EventKindUserAnswer:
	}
}

type FileTouchCounts struct {
	Reads  int `json:"reads"`
	Writes int `json:"writes"`
}

func (s *Session) AddFileTouch(touch *FileTouch) {
	s.TouchedFiles = addFileTouch(s.TouchedFiles, touch)
}

func addFileTouch(files map[string]*FileTouchCounts, touch *FileTouch) map[string]*FileTouchCounts {
	if files == nil {
		files = make(map[string]*FileTouchCounts)
	}

	counts, ok := files[touch.Path]
	if !ok {
		if len(files) >= maxTouchedFiles {
			return files
		}
		counts = &FileTouchCounts{}
		files[touch.Path] = counts
	}

	if touch.Write {
		counts.Writes++
		return files
	}
	counts.Reads++
	return files
}

type SkillStat struct {
	AgentId   string    `json:"agent_id,omitempty"`
	Skill     string    `json:"skill"`
	Args      string    `json:"args,omitempty"`
	Model     string    `json:"model,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
	Usage     Usage     `json:"usage"`
}

func (s *Session) HandlePromptBoundary(promptId string, timestamp time.Time) {
	isSameSubmission := promptId != "" && promptId == s.currentPromptId
	s.currentPromptId = promptId
	if isSameSubmission {
		return
	}
	s.CloseSkillWindow(timestamp)
}

func (s *Session) CloseSkillWindow(timestamp time.Time) {
	s.closeSkillWindow("", timestamp)
}

func (s *Session) closeSkillWindow(actor string, timestamp time.Time) {
	stat, ok := s.activeSkills[actor]
	if !ok {
		return
	}
	if stat.EndedAt.IsZero() && !timestamp.IsZero() {
		stat.EndedAt = timestamp
	}
	delete(s.activeSkills, actor)
}

func (s *Session) openSkillWindow(event *Event) {
	s.closeSkillWindow(event.Actor, event.Timestamp)
	if len(s.Skills) >= maxSkillStats {
		return
	}
	if s.activeSkills == nil {
		s.activeSkills = make(map[string]*SkillStat)
	}

	stat := &SkillStat{
		AgentId:   event.Actor,
		Skill:     event.Skill.Skill,
		Args:      event.Skill.Args,
		StartedAt: event.Timestamp,
	}
	s.Skills = append(s.Skills, stat)
	s.activeSkills[event.Actor] = stat
}

// AgentTypeUsage sums the subagents of one agent type and model that a skill run spawned.
type AgentTypeUsage struct {
	AgentType string `json:"agent_type,omitempty"`
	ContextLoad
	Count      int       `json:"count"`
	LastActive time.Time `json:"last_active"`
	Model      string    `json:"model,omitempty"`
	Seconds    int       `json:"seconds"`
	Usage      Usage     `json:"usage"`
}

// add counts one subagent: requests, seconds and usage summed, the peak context the largest of any.
func (u *AgentTypeUsage) add(stat *SubagentStat) {
	u.Count++
	u.PeakContext = max(u.PeakContext, stat.PeakContext)
	u.Requests += stat.Requests
	u.Seconds += int(stat.LastActive.Sub(stat.FirstActive).Seconds())
	u.Usage.Add(&stat.Usage)
	if stat.LastActive.After(u.LastActive) {
		u.LastActive = stat.LastActive
	}
}

type agentTypeKey struct {
	agentType string
	model     string
}

// ContextLoad counts an agent's model requests and the largest context a single request sent.
type ContextLoad struct {
	PeakContext int `json:"peak_context"`
	Requests    int `json:"requests"`
}

func (l *ContextLoad) record(isNewRequest bool, usage *Usage) {
	if isNewRequest {
		l.Requests++
	}
	l.PeakContext = max(l.PeakContext, usage.contextTokens())
}

// SkillRun is one skill invocation at the root: the root's usage from the invocation until the next root invocation.
type SkillRun struct {
	Args string `json:"args,omitempty"`
	ContextLoad
	EndedAt    time.Time `json:"ended_at,omitempty"`
	LastActive time.Time `json:"last_active"`
	Model      string    `json:"model,omitempty"`
	Skill      string    `json:"skill"`
	Source     string    `json:"source,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	Usage      Usage     `json:"usage"`
}

func (s *Session) closeSkillRun(timestamp time.Time) {
	run := s.activeRun
	if run == nil {
		return
	}

	run.EndedAt = timestamp
	if timestamp.IsZero() {
		run.EndedAt = run.LastActive
	}
	s.activeRun = nil
}

// isWithinSkillRun reports whether a timestamp falls from the run's start to the next root invocation; the open run has no end.
func (s *Session) isWithinSkillRun(run *SkillRun, timestamp time.Time) bool {
	if timestamp.Before(run.StartedAt) {
		return false
	}
	if run == s.activeRun {
		return true
	}
	return timestamp.Before(run.EndedAt)
}

// openSkillRun starts a run on a root-level invocation; a subagent's invocation stays inside the run that spawned it.
func (s *Session) openSkillRun(event *Event) {
	if event.Actor != "" {
		return
	}

	s.closeSkillRun(event.Timestamp)
	if len(s.SkillRuns) >= maxSkillStats {
		return
	}

	run := &SkillRun{
		Args:       event.Skill.Args,
		LastActive: event.Timestamp,
		Skill:      event.Skill.Skill,
		Source:     event.Skill.Source,
		StartedAt:  event.Timestamp,
	}
	s.SkillRuns = append(s.SkillRuns, run)
	s.activeRun = run
}

func (s *Session) recordSkillRunTurn(isNewRequest bool, turn *Turn) {
	run := s.activeRun
	if run == nil {
		return
	}

	run.record(isNewRequest, turn.Usage)
	if !turn.Timestamp.IsZero() {
		run.LastActive = turn.Timestamp
	}
	if run.Model == "" {
		run.Model = turn.Meta.Model
	}
}

// SkillRunAgents sums the subagents first active within a skill run, per agent type and model.
func (s *Session) SkillRunAgents(run *SkillRun) []*AgentTypeUsage {
	totalByKey := make(map[agentTypeKey]*AgentTypeUsage)
	for _, stat := range s.Subagents {
		if !s.isWithinSkillRun(run, stat.FirstActive) {
			continue
		}

		key := agentTypeKey{agentType: stat.AgentType, model: stat.Model}
		total, ok := totalByKey[key]
		if !ok {
			total = &AgentTypeUsage{AgentType: stat.AgentType, Model: stat.Model}
			totalByKey[key] = total
		}
		total.add(stat)
	}

	totals := slices.Collect(maps.Values(totalByKey))
	slices.SortFunc(totals, compareAgentTypeUsage)
	return totals
}

type SubagentStat struct {
	AgentType string `json:"agent_type,omitempty"`
	ContextLoad
	Description  string                      `json:"description,omitempty"`
	FilePath     string                      `json:"-"`
	FirstActive  time.Time                   `json:"first_active"`
	LastActive   time.Time                   `json:"last_active"`
	Model        string                      `json:"model,omitempty"`
	TouchedFiles map[string]*FileTouchCounts `json:"-"`
	TurnActive   *Turn                       `json:"-"`
	Turns        *TurnBuffer                 `json:"-"`
	Usage        Usage                       `json:"usage"`
}

func (s *Session) AddSubagentTurn(turn *Turn) {
	if s.Subagents == nil {
		s.Subagents = make(map[string]*SubagentStat)
	}

	stat, ok := s.Subagents[turn.SubagentId]
	if !ok {
		if len(s.Subagents) >= maxSubagentStats {
			return
		}
		stat = &SubagentStat{Turns: NewTurnBuffer(s.TurnsFinished.capacity)}
		s.Subagents[turn.SubagentId] = stat
	}

	applyToolResults(stat.TurnActive, stat.Turns, turn.ToolResults)

	if turn.FilePath != "" && stat.FilePath == "" {
		stat.FilePath = turn.FilePath
	}

	if turn.Role != "" {
		stat.TurnActive = appendTurn(stat.TurnActive, stat.Turns, turn)
	}

	if turn.Meta != nil && turn.Meta.Model != "" {
		stat.Model = turn.Meta.Model
	}

	if !turn.Timestamp.IsZero() {
		if stat.FirstActive.IsZero() {
			stat.FirstActive = turn.Timestamp
		}
		stat.LastActive = turn.Timestamp
	}

	for _, event := range turn.Events {
		if event.Kind == EventKindSubagentSpawned && event.Subagent != nil {
			stat.AgentType = event.Subagent.AgentType
			stat.Description = event.Subagent.Description
		}
	}

	for _, touch := range turn.FileTouches {
		stat.TouchedFiles = addFileTouch(stat.TouchedFiles, touch)
	}

	if turn.Usage == nil || turn.RequestId == "" {
		return
	}
	targets := []*Usage{&stat.Usage}
	if skill, ok := s.activeSkills[turn.SubagentId]; ok {
		targets = append(targets, &skill.Usage)
		skill.EndedAt = turn.Timestamp
		if skill.Model == "" && turn.Meta != nil {
			skill.Model = turn.Meta.Model
		}
	}
	isNewRequest := s.applyRequestUsage(turn.RequestId, turn.Usage, targets)
	stat.record(isNewRequest, turn.Usage)
}

type requestUsage struct {
	counted Usage
	targets []*Usage
}

// applyRequestUsage replaces a request's earlier chunk usage on its targets and reports whether the request is new.
func (s *Session) applyRequestUsage(requestId string, usage *Usage, targets []*Usage) bool {
	if s.usageByRequestId == nil {
		s.usageByRequestId = make(map[string]*requestUsage)
	}
	previous, isCounted := s.usageByRequestId[requestId]
	if isCounted {
		for _, target := range previous.targets {
			target.Sub(&previous.counted)
		}
	}
	for _, target := range targets {
		target.Add(usage)
	}
	s.usageByRequestId[requestId] = &requestUsage{counted: *usage, targets: targets}
	return !isCounted
}

func (s *Session) AddTurn(nextTurn *Turn) {
	// always update meta info
	s.Meta.Update(nextTurn.Meta)

	if !nextTurn.Timestamp.IsZero() {
		if s.StartedAt.IsZero() {
			s.StartedAt = nextTurn.Timestamp
		}
		if gap := nextTurn.Timestamp.Sub(s.LastActive); !s.LastActive.IsZero() && gap >= idleThreshold {
			s.Idle += gap
		}
		s.LastActive = nextTurn.Timestamp
	}

	if nextTurn.Usage != nil && nextTurn.RequestId != "" {
		targets := []*Usage{&s.TotalUsage}
		if skill, ok := s.activeSkills[""]; ok {
			targets = append(targets, &skill.Usage)
			skill.EndedAt = nextTurn.Timestamp
			if skill.Model == "" {
				skill.Model = nextTurn.Meta.Model
			}
		}
		if s.activeRun != nil {
			targets = append(targets, &s.activeRun.Usage)
		}
		isNewRequest := s.applyRequestUsage(nextTurn.RequestId, nextTurn.Usage, targets)
		s.recordSkillRunTurn(isNewRequest, nextTurn)
	}

	if nextTurn.StopReason != "" && nextTurn.StopReason != StopReasonToolUse {
		s.CloseSkillWindow(nextTurn.Timestamp)
	}

	s.TurnActive = appendTurn(s.TurnActive, s.TurnsFinished, nextTurn)
}

// appendTurn merges streaming chunks of the same request into the active turn
// and pushes the finished turn to the buffer when a new request begins.
func appendTurn(active *Turn, buffer *TurnBuffer, next *Turn) *Turn {
	if active == nil {
		return next
	}

	if next.RequestId != "" && active.RequestId == next.RequestId {
		merged := *next
		merged.Text = active.Text + next.Text
		merged.Thinking = active.Thinking + next.Thinking
		merged.ToolCalls = slices.Concat(active.ToolCalls, next.ToolCalls)
		return &merged
	}

	hasContent := active.Text != "" || active.Thinking != "" || len(active.ToolCalls) > 0
	if hasContent {
		buffer.Push(active)
	}

	return next
}

func applyToolResults(active *Turn, finished *TurnBuffer, results []*ToolResult) {
	for _, result := range results {
		call := findToolCall(active, finished, result.ToolUseId)
		if call == nil {
			continue
		}

		call.IsError = result.IsError
	}
}

func (s *Session) CurrentUsage() *Usage {
	total := s.TotalUsage
	return &total
}

// AddFilePath records a transcript file that fed the session, in first-seen order, so a reload replays the same files.
func (s *Session) AddFilePath(path string) {
	if path == "" || slices.Contains(s.FilePaths, path) {
		return
	}

	if s.FilePath == "" {
		s.FilePath = path
	}
	s.FilePaths = append(s.FilePaths, path)
}

// DropFinishedTurns empties the turn buffers of the session and its subagents and returns about how many bytes they held; the turns in progress stay.
func (s *Session) DropFinishedTurns() uint64 {
	dropped := s.TurnsFinished.Drop()
	for _, stat := range s.Subagents {
		dropped += stat.Turns.Drop()
	}
	return dropped
}

// HasDiff reports whether a diff can be served: computed on request in the working tree, or read from the persisted snapshot.
func (s *Session) HasDiff() bool {
	return s.Meta.CWD != "" || s.HasDiffSnapshot
}

func (s *Session) HasNewTitle(title string, source TitleSource) bool {
	if title == "" {
		return false
	}

	if titleSourceRank(source) < titleSourceRank(s.TitleSource) {
		return false
	}

	return s.Title != title
}

// TotalTurns is the total conversational turn count of the session, counted at
// parse time — unlike the ring-capped TurnsFinished buffer it never loses old turns.
func (s *Session) TotalTurns() int {
	return scopeTotal(s.TurnActive, s.TurnsFinished.Pushed())
}

func (s *Session) TotalTurnsWithToolCalls() int {
	return scopeTotal(s.TurnActive, s.TurnsFinished.PushedWithToolCalls())
}

func (s *Session) Turns(number int) []*Turn {
	return lastTurns(s.TurnActive, s.TurnsFinished.conversational, number)
}

func (s *Session) TurnsWithToolCalls(number int) []*Turn {
	return lastTurns(s.TurnActive, s.TurnsFinished.items, number)
}

// SubagentTotalTurns is 0 for an unknown agent id; callers resolve the id
// through SubagentTurns first.
func (s *Session) SubagentTotalTurns(agentId string) int {
	stat, ok := s.Subagents[agentId]
	if !ok {
		return 0
	}

	return scopeTotal(stat.TurnActive, stat.Turns.Pushed())
}

func (s *Session) SubagentTotalTurnsWithToolCalls(agentId string) int {
	stat, ok := s.Subagents[agentId]
	if !ok {
		return 0
	}

	return scopeTotal(stat.TurnActive, stat.Turns.PushedWithToolCalls())
}

func (s *Session) SubagentTurns(agentId string, number int) ([]*Turn, bool) {
	stat, ok := s.Subagents[agentId]
	if !ok {
		return nil, false
	}

	return lastTurns(stat.TurnActive, stat.Turns.conversational, number), true
}

func (s *Session) SubagentTurnsWithToolCalls(agentId string, number int) ([]*Turn, bool) {
	stat, ok := s.Subagents[agentId]
	if !ok {
		return nil, false
	}

	return lastTurns(stat.TurnActive, stat.Turns.items, number), true
}

// lastTurns appends the in-progress turn last, so number never cuts it.
func lastTurns(active *Turn, finished []*Turn, number int) []*Turn {
	turns := slices.Clone(finished)
	if active != nil {
		turns = append(turns, active)
	}
	if number < len(turns) {
		turns = turns[len(turns)-number:]
	}
	return turns
}

// findToolCall scans newest first: a result almost always answers the
// active or the previous turn.
func findToolCall(active *Turn, finished *TurnBuffer, toolUseId string) *ToolCall {
	if call := active.toolCallById(toolUseId); call != nil {
		return call
	}

	for index := len(finished.items) - 1; index >= 0; index-- {
		if call := finished.items[index].toolCallById(toolUseId); call != nil {
			return call
		}
	}
	return nil
}

// scopeTotal counts what a read of the whole scope returns: every finished
// push, ring-evicted ones included, plus the in-progress turn.
func scopeTotal(active *Turn, pushed int) int {
	if active == nil {
		return pushed
	}
	return pushed + 1
}

func (s *Session) SubagentIds() []string {
	ids := slices.Collect(maps.Keys(s.Subagents))
	slices.Sort(ids)
	return ids
}

func (s *Session) Validate() error {
	if s == nil {
		return errors.New("Session.Validate: called on nil")
	}

	if s.Meta.SessionId == "" {
		return errors.New("Session.Validate: id must not be empty")
	}

	if s.Agent != AgentClaude && s.Agent != AgentCodex {
		return errors.New("Session.Validate: agent must be \"claude\" or \"codex\"")
	}

	if s.LastActive.IsZero() {
		return errors.New("Session.Validate: last_active must not be zero")
	}

	if s.TurnsFinished == nil {
		return errors.New("Session.Validate: turns must not be nil")
	}

	if s.Events == nil {
		return errors.New("Session.Validate: events must not be nil")
	}

	return nil
}

func compareAgentTypeUsage(left, right *AgentTypeUsage) int {
	return cmp.Or(
		cmp.Compare(left.AgentType, right.AgentType),
		cmp.Compare(left.Model, right.Model),
	)
}

func titleSourceRank(source TitleSource) int {
	switch source {
	case TitleSourceCustom:
		return 2
	case TitleSourceIndex:
		return 1
	case TitleSourceDerived:
		return 0
	}
	return 0
}
