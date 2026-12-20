package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kevinhorst/peek-mcp/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMeta_Update_Origin(t *testing.T) {
	existing := &Origin{CliVersion: "1.0.0"}
	meta := &Meta{SessionId: "s1", Origin: existing}

	// nil other.Origin keeps the existing one
	meta.Update(&Meta{SessionId: "s1"})
	assert.Same(t, existing, meta.Origin)

	// non-nil other.Origin replaces wholesale
	replacement := &Origin{CliVersion: "2.0.0", Originator: "Codex Desktop"}
	meta.Update(&Meta{SessionId: "s1", Origin: replacement})
	assert.Same(t, replacement, meta.Origin)
}

func TestNewLineages(t *testing.T) {
	type testCase struct {
		_id       string
		_expected *Lineage

		id Id
	}

	storeDir := t.TempDir()
	registryDir := t.TempDir()
	writeDesktopRecord(t, storeDir, "local_aaaa0001", `{"cliSessionId":"parent"}`)
	writeDesktopRecord(t, storeDir, "local_aaaa0002", `{"cliSessionId":"child","priorCliSessionIds":["first","second"]}`)
	writeDesktopRecord(t, storeDir, "local_aaaa0003", `{"cliSessionId":"forked","forkedFromSessionId":"local_aaaa0001","spawnedFrom":{"userFork":true,"sideSession":true}}`)
	writeDesktopRecord(t, storeDir, "local_aaaa0004", `{"cliSessionId":"aside","forkedFromSessionId":"local_aaaa0001","spawnedFrom":{"btw":true,"sharedCheckout":true}}`)
	writeDesktopRecord(t, storeDir, "local_aaaa0005", `{"cliSessionId":"started","spawnedFrom":{"sessionId":"local_aaaa0001","taskId":"task","title":"Started"}}`)
	writeDesktopRecord(t, storeDir, "local_aaaa0006", `{"cliSessionId":"orphan","forkedFromSessionId":"local_ffff0000"}`)
	writeDesktopRecord(t, storeDir, "local_aaaa0007", `{"cliSessionId":`)
	writeRegistryFile(t, registryDir, "4242", `{"pid":4242,"sessionId":"child","hostSessionId":"local_aaaa0002"}`)
	writeRegistryFile(t, registryDir, "4343", `{"pid":4343,"sessionId":"terminal"}`)
	store := NewStore(1, events.NewBroker(), AgentClaude)
	store.DesktopStoreDir = storeDir
	store.RegistryDir = registryDir
	lineages := store.Lineages()

	tests := make([]*testCase, 0)

	// root-record
	tests = append(tests, &testCase{
		_id:       "root-record",
		_expected: &Lineage{Kind: lineageRoot, PriorCliIds: []Id{}, SessionId: "local_aaaa0001"},

		id: "parent",
	})

	// rewind-current-id
	tests = append(tests, &testCase{
		_id:       "rewind-current-id",
		_expected: &Lineage{Kind: lineageRewind, ParentCliId: "second", ParentSessionId: "local_aaaa0002", PriorCliIds: []Id{"second", "first"}, SessionId: "local_aaaa0002"},

		id: "child",
	})

	// rewind-prior-id
	tests = append(tests, &testCase{
		_id:       "rewind-prior-id",
		_expected: &Lineage{Kind: lineageRewind, NextCliId: "child", ParentCliId: "first", ParentSessionId: "local_aaaa0002", PriorCliIds: []Id{"first"}, SessionId: "local_aaaa0002"},

		id: "second",
	})

	// rewind-first-id
	tests = append(tests, &testCase{
		_id:       "rewind-first-id",
		_expected: &Lineage{Kind: lineageRewind, NextCliId: "child", ParentSessionId: "local_aaaa0002", PriorCliIds: []Id{}, SessionId: "local_aaaa0002"},

		id: "first",
	})

	// fork
	tests = append(tests, &testCase{
		_id:       "fork",
		_expected: &Lineage{Kind: lineageFork, ParentCliId: "parent", ParentSessionId: "local_aaaa0001", PriorCliIds: []Id{}, SessionId: "local_aaaa0003"},

		id: "forked",
	})

	// side-chat
	tests = append(tests, &testCase{
		_id:       "side-chat",
		_expected: &Lineage{Kind: lineageSidechat, ParentCliId: "parent", ParentSessionId: "local_aaaa0001", PriorCliIds: []Id{}, SessionId: "local_aaaa0004"},

		id: "aside",
	})

	// started
	tests = append(tests, &testCase{
		_id:       "started",
		_expected: &Lineage{Kind: lineageStarted, ParentCliId: "parent", ParentSessionId: "local_aaaa0001", PriorCliIds: []Id{}, SessionId: "local_aaaa0005"},

		id: "started",
	})

	// parent-record-missing-unlinked
	tests = append(tests, &testCase{
		_id:       "parent-record-missing-unlinked",
		_expected: &Lineage{Kind: lineageUnlinked, PriorCliIds: []Id{}, SessionId: "local_aaaa0006"},

		id: "orphan",
	})

	// no-record-no-lineage
	tests = append(tests, &testCase{
		_id:       "no-record-no-lineage",
		_expected: nil,

		id: "terminal",
	})

	// Run tests
	for _, test := range tests {
		t.Run(test._id, func(t *testing.T) {
			assert.Equal(t, test._expected, lineages[test.id])
		})
	}
}

func TestDesktopRecordCache(t *testing.T) {
	storeDir := t.TempDir()
	path := filepath.Join(storeDir, "account", "org", "local_aaaa0001.json")
	cache := &desktopRecordCache{}

	writeDesktopRecord(t, storeDir, "local_aaaa0001", `{"cliSessionId":"first"}`)
	first := cache.records(storeDir)
	require.Len(t, first, 1)

	// unchanged-file-reused
	unchanged := cache.records(storeDir)
	require.Len(t, unchanged, 1)
	assert.Same(t, first[0], unchanged[0])

	// same-size-new-mtime-read-again
	writeDesktopRecord(t, storeDir, "local_aaaa0001", `{"cliSessionId":"other"}`)
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, later, later))
	changed := cache.records(storeDir)
	require.Len(t, changed, 1)
	assert.Equal(t, Id("other"), changed[0].CliSessionId)

	// half-written-skipped-then-read
	writeDesktopRecord(t, storeDir, "local_aaaa0001", `{"cliSessionId":`)
	assert.Empty(t, cache.records(storeDir))
	writeDesktopRecord(t, storeDir, "local_aaaa0001", `{"cliSessionId":"complete"}`)
	complete := cache.records(storeDir)
	require.Len(t, complete, 1)
	assert.Equal(t, Id("complete"), complete[0].CliSessionId)

	// removed-file-forgotten
	require.NoError(t, os.Remove(path))
	assert.Empty(t, cache.records(storeDir))
	assert.Empty(t, cache.byPath)
}

func TestStore_Lineages_NoStoreDir(t *testing.T) {
	store := NewStore(1, events.NewBroker(), AgentClaude)
	assert.Empty(t, store.Lineages())
}

func TestStore_Lineages(t *testing.T) {
	store := NewStore(1, events.NewBroker(), AgentClaude, AgentCodex)
	store.DesktopStoreDir = t.TempDir()
	writeDesktopRecord(t, store.DesktopStoreDir, "local_aaaa0001", `{"cliSessionId":"claude-session"}`)

	assert.Contains(t, store.Lineages(), Id("claude-session"))
	assert.Contains(t, store.Lineages(AgentClaude), Id("claude-session"))
	assert.Empty(t, store.Lineages(AgentCodex))
}

// writeDesktopRecord lays a record out the way the Desktop's store does: <store>/<account>/<org>/<host id>.json.
func writeDesktopRecord(t *testing.T, storeDir, hostId, content string) {
	t.Helper()
	recordDir := filepath.Join(storeDir, "account", "org")
	require.NoError(t, os.MkdirAll(recordDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(recordDir, hostId+".json"), []byte(content), 0o644))
}

func writeRegistryFile(t *testing.T, registryDir, pid, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(registryDir, pid+".json"), []byte(content), 0o644))
}
