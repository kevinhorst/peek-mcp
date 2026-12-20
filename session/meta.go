package session

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
)

const (
	desktopRecordGlob = "local_*.json"
	lineageFork       = "fork"
	lineageRewind     = "rewind"
	lineageRoot       = "root"
	lineageSidechat   = "sidechat"
	lineageStarted    = "started"
	lineageUnlinked   = "unlinked"
	registryFileGlob  = "*.json"
)

type Meta struct {
	SessionId Id      `json:"session_id,omitempty"`
	CWD       string  `json:"cwd,omitempty"`
	GitBranch string  `json:"git_branch,omitempty"`
	Model     string  `json:"model,omitempty"`
	Project   string  `json:"project,omitempty"`
	Origin    *Origin `json:"origin,omitempty"`
}

// Origin carries client/provenance metadata of the transcript that produced
// the session. Codex fills it from session_meta; Claude fills CliVersion.
type Origin struct {
	AgentNickname  string `json:"agent_nickname,omitempty"`
	CliVersion     string `json:"cli_version,omitempty"`
	CommitHash     string `json:"commit_hash,omitempty"`
	ForkedFromId   string `json:"forked_from_id,omitempty"`
	Originator     string `json:"originator,omitempty"`
	ParentThreadId string `json:"parent_thread_id,omitempty"`
	RepositoryUrl  string `json:"repository_url,omitempty"`
	SourceKind     string `json:"source_kind,omitempty"`
}

func (m *Meta) Update(other *Meta) {
	if other.SessionId != "" {
		m.SessionId = other.SessionId
	}

	if other.CWD != "" {
		m.CWD = other.CWD
	}

	if other.GitBranch != "" {
		m.GitBranch = other.GitBranch
	}

	if other.Model != "" {
		m.Model = other.Model
	}

	if other.Project != "" {
		m.Project = other.Project
	}

	if other.Origin != nil {
		m.Origin = other.Origin
	}
}

// Lineage is a session_list row's lineage block (smine contract C3): CLI ids under *cli_id*, Desktop sidebar ids under *session_id*.
type Lineage struct {
	Kind            string `json:"kind"`
	NextCliId       Id     `json:"next_cli_id,omitempty"`
	ParentCliId     Id     `json:"parent_cli_id,omitempty"`
	ParentSessionId string `json:"parent_session_id,omitempty"`
	PriorCliIds     []Id   `json:"prior_cli_ids"`
	SessionId       string `json:"session_id"`
}

// desktopRecord is the part of a Desktop session record (<store>/<account>/<org>/local_<host>.json) that names a parent.
type desktopRecord struct {
	host string

	CliSessionId        Id                  `json:"cliSessionId"`
	ForkedFromSessionId string              `json:"forkedFromSessionId"`
	PriorCliSessionIds  []Id                `json:"priorCliSessionIds"`
	SpawnedFrom         *desktopSpawnedFrom `json:"spawnedFrom"`
}

// forkKind: a fork the Desktop marks btw is a side chat.
func (r *desktopRecord) forkKind() string {
	if r.SpawnedFrom == nil {
		return lineageFork
	}
	if r.SpawnedFrom.Btw {
		return lineageSidechat
	}
	return lineageFork
}

func (r *desktopRecord) holds(id Id) bool {
	return r.CliSessionId == id || slices.Contains(r.PriorCliSessionIds, id)
}

// lineageOf applies smine's kind rule (D1): a prior id was rewound away; else rewind, fork or side chat, started, root.
func (r *desktopRecord) lineageOf(id Id, byHost map[string]*desktopRecord) *Lineage {
	lineage := &Lineage{Kind: lineageRoot, PriorCliIds: []Id{}, SessionId: r.host}
	if id != r.CliSessionId {
		lineage.Kind = lineageRewind
		lineage.NextCliId = r.CliSessionId
		lineage.PriorCliIds = priorBefore(r.PriorCliSessionIds, id)
		linkRewindParent(lineage)
		return lineage
	}

	startedBy := r.startedBy()
	switch {
	case len(r.PriorCliSessionIds) > 0:
		lineage.Kind = lineageRewind
		lineage.PriorCliIds = reversedIds(r.PriorCliSessionIds)
		linkRewindParent(lineage)
	case r.ForkedFromSessionId != "":
		lineage.Kind = r.forkKind()
		linkParent(lineage, r.ForkedFromSessionId, byHost)
	case startedBy != "":
		lineage.Kind = lineageStarted
		linkParent(lineage, startedBy, byHost)
	}
	return lineage
}

// startedBy is the host id of the session that started this one; empty for a fork, a side chat or a session the user opened.
func (r *desktopRecord) startedBy() string {
	if r.SpawnedFrom == nil {
		return ""
	}
	return r.SpawnedFrom.SessionId
}

// cachedDesktopRecord is a decoded record and the file state it was decoded from.
type cachedDesktopRecord struct {
	modTime time.Time
	record  *desktopRecord
	size    int64
}

func (c *cachedDesktopRecord) isCurrent(info os.FileInfo) bool {
	return c.size == info.Size() && c.modTime.Equal(info.ModTime())
}

// desktopRecordCache keeps the decoded Desktop records; a record is read again only when its file's mtime or size changed.
type desktopRecordCache struct {
	byPath map[string]*cachedDesktopRecord
	mu     sync.Mutex
}

// load stats before it reads, so a write in between shows as a change on the next call.
func (c *desktopRecordCache) load(path string) (*cachedDesktopRecord, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.Wrap(err, "desktopRecordCache.load: Failed to stat")
	}

	if cached, ok := c.byPath[path]; ok && cached.isCurrent(info) {
		return cached, nil
	}

	record, err := readDesktopRecord(path)
	if err != nil {
		return nil, err
	}
	return &cachedDesktopRecord{modTime: info.ModTime(), record: record, size: info.Size()}, nil
}

// records lists the store's current records and forgets removed ones; a record it cannot read or decode is skipped: the Desktop may be writing it.
func (c *desktopRecordCache) records(desktopStoreDir string) []*desktopRecord {
	c.mu.Lock()
	defer c.mu.Unlock()

	paths, err := filepath.Glob(filepath.Join(desktopStoreDir, "*", "*", desktopRecordGlob))
	if err != nil {
		slog.Warn("desktopRecordCache.records: Invalid store pattern", "dir", desktopStoreDir, "err", err)
		return nil
	}

	byPath := make(map[string]*cachedDesktopRecord, len(paths))
	records := make([]*desktopRecord, 0, len(paths))
	for _, path := range paths {
		cached, err := c.load(path)
		if err != nil {
			slog.Warn("desktopRecordCache.records: Skipping record", "path", path, "err", err)
			continue
		}

		byPath[path] = cached
		records = append(records, cached.record)
	}
	c.byPath = byPath
	return records
}

type desktopSpawnedFrom struct {
	Btw       bool   `json:"btw"`
	SessionId string `json:"sessionId"`
}

// registryEntry is the part of a CLI pid file (<claude home>/sessions/<pid>.json) that names the Desktop record.
type registryEntry struct {
	HostSessionId string `json:"hostSessionId"`
	SessionId     Id     `json:"sessionId"`
}

// linkParent names the parent record's current CLI id and its sidebar id; a parent record the store does not hold leaves the session unlinked.
func linkParent(lineage *Lineage, parentHost string, byHost map[string]*desktopRecord) {
	parent, ok := byHost[parentHost]
	if !ok {
		lineage.Kind = lineageUnlinked
		return
	}
	lineage.ParentCliId = parent.CliSessionId
	lineage.ParentSessionId = parent.host
}

// linkRewindParent names the newest prior CLI id in the same sidebar session; the first id of a record has none.
func linkRewindParent(lineage *Lineage) {
	lineage.ParentSessionId = lineage.SessionId
	if len(lineage.PriorCliIds) > 0 {
		lineage.ParentCliId = lineage.PriorCliIds[0]
	}
}

// priorBefore lists the ids rewound before the given prior id, newest first.
func priorBefore(prior []Id, id Id) []Id {
	before := make([]Id, 0, len(prior))
	for _, priorId := range prior {
		if priorId == id {
			break
		}
		before = append(before, priorId)
	}
	return reversedIds(before)
}

func readDesktopRecord(path string) (*desktopRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Wrap(err, "readDesktopRecord: Failed to read")
	}

	record := &desktopRecord{}
	err = json.Unmarshal(raw, record)
	if err != nil {
		return nil, errors.Wrap(err, "readDesktopRecord: Failed to decode")
	}
	record.host = strings.TrimSuffix(filepath.Base(path), ".json")
	return record, nil
}

// readRegistryHosts maps each running CLI id to the host id its pid file names; a pid file without one names nothing.
func readRegistryHosts(registryDir string) map[Id]string {
	hosts := map[Id]string{}
	if registryDir == "" {
		return hosts
	}

	paths, err := filepath.Glob(filepath.Join(registryDir, registryFileGlob))
	if err != nil {
		return hosts
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		entry := registryEntry{}
		err = json.Unmarshal(raw, &entry)
		if err != nil {
			continue
		}
		if entry.HostSessionId != "" {
			hosts[entry.SessionId] = entry.HostSessionId
		}
	}
	return hosts
}

func reversedIds(ids []Id) []Id {
	reversed := make([]Id, 0, len(ids))
	for index := len(ids) - 1; index >= 0; index-- {
		reversed = append(reversed, ids[index])
	}
	return reversed
}

// SidebarIdOf is the Desktop sidebar id of the record holding the CLI id; empty when no record holds it.
func SidebarIdOf(lineages map[Id]*Lineage, id Id) string {
	lineage, ok := lineages[id]
	if !ok {
		return ""
	}
	return lineage.SessionId
}

// newLineages maps every CLI id a Desktop record holds, current or prior, to its lineage; a running session's pid file names its record first.
func newLineages(hosts map[Id]string, records []*desktopRecord) map[Id]*Lineage {
	lineages := map[Id]*Lineage{}
	byHost := make(map[string]*desktopRecord, len(records))
	for _, record := range records {
		byHost[record.host] = record
	}
	for _, record := range records {
		lineages[record.CliSessionId] = record.lineageOf(record.CliSessionId, byHost)
		for _, prior := range record.PriorCliSessionIds {
			lineages[prior] = record.lineageOf(prior, byHost)
		}
	}

	for id, host := range hosts {
		record, ok := byHost[host]
		isNamed := ok && record.holds(id)
		if isNamed {
			lineages[id] = record.lineageOf(id, byHost)
		}
	}
	return lineages
}
