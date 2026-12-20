package session

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/kevinhorst/peek-mcp/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newBufferingStore holds four sessions, s0 the least recently active, each with two finished turns and one in progress; s0 also has a subagent's.
func newBufferingStore(t *testing.T) *Store {
	t.Helper()
	store := NewStore(10, events.NewBroker(), AgentClaude)
	start := time.Now().Add(-time.Hour)
	for index := range 4 {
		id := Id(fmt.Sprintf("s%d", index))
		for turn := range 3 {
			store.AddTurnBySessionId(id, AgentClaude, newTextTurn(id, "", start.Add(time.Duration(index)*time.Minute+time.Duration(turn)*time.Second)))
		}
	}
	for turn := range 3 {
		store.AddTurnBySessionId("s0", AgentClaude, newTextTurn("s0", "agent", start.Add(time.Duration(turn)*time.Second)))
	}
	store.MarkReady()
	return store
}

func newTextTurn(id Id, subagentId string, timestamp time.Time) *Turn {
	return &Turn{
		Meta:       &Meta{SessionId: id},
		Role:       RoleUser,
		SubagentId: subagentId,
		Text:       "text",
		Timestamp:  timestamp,
	}
}

func bufferingIds(store *Store) []Id {
	ids := make([]Id, 0)
	for _, session := range store.List() {
		if session.TurnsFinished.Len() > 0 {
			ids = append(ids, session.Meta.SessionId)
		}
	}
	return ids
}

func TestStore_ShedTurns(t *testing.T) {
	store := newBufferingStore(t)
	perTurn := newTextTurn("s0", "", time.Now()).approximateBytes()

	// least-recent-first-and-no-more-than-wanted
	assert.Equal(t, 4*perTurn, store.ShedTurns(1))
	assert.Equal(t, []Id{"s3", "s2", "s1"}, bufferingIds(store))

	// totals-and-turn-in-progress-stay
	shed, ok := store.GetById("s0")
	require.True(t, ok)
	assert.Equal(t, 3, shed.TotalTurns())
	assert.Len(t, shed.Turns(AllTurns), 1)
	assert.Equal(t, 3, shed.SubagentTotalTurns("agent"))
	assert.Zero(t, shed.Subagents["agent"].Turns.Len())

	// wanted-spans-sessions
	assert.Equal(t, 4*perTurn, store.ShedTurns(3*perTurn))
	assert.Equal(t, []Id{"s3"}, bufferingIds(store))

	// ends-with-nothing-left
	assert.Equal(t, 2*perTurn, store.ShedTurns(math.MaxUint64))
	assert.Zero(t, store.ShedTurns(math.MaxUint64))

	// new-turns-buffered-again
	store.AddTurnBySessionId("s0", AgentClaude, newTextTurn("s0", "", time.Now()))
	assert.Equal(t, []Id{"s0"}, bufferingIds(store))
}

func TestMemoryCap_Enforce(t *testing.T) {
	// within-limit-keeps-turns
	store := newBufferingStore(t)
	runtime.GC()
	roomy := NewMemoryCap(math.MaxUint64, store)
	roomy.enforce()
	assert.Len(t, bufferingIds(store), 4)
	assert.False(t, roomy.hasWarned)

	// out-of-reach-drops-everything-and-warns
	tight := NewMemoryCap(1, store)
	tight.enforce()
	assert.Empty(t, bufferingIds(store))
	assert.True(t, tight.hasWarned)

	// refilled-buffers-force-no-loop: each round hands the cap new turns to drop, as live sessions do
	before := readMemoryUsage().gcCycles
	for range 100 {
		store.AddTurnBySessionId("s0", AgentClaude, newTextTurn("s0", "", time.Now()))
		tight.enforce()
	}
	assert.Less(t, readMemoryUsage().gcCycles-before, uint64(10))
}

func TestMemoryUsage_LiveExcess(t *testing.T) {
	usage := memoryUsage{heapGoalBytes: 300, heapLiveBytes: 200, projectedBytes: 330}

	assert.Equal(t, uint64(20), usage.liveExcess(300))
	assert.Zero(t, usage.liveExcess(330))
	assert.Zero(t, usage.liveExcess(400))
}
