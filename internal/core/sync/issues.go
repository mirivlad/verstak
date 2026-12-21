package sync

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Deferred operations must survive a restart and must never cross vault or
// server boundaries. Only the local sync engine can read their payloads.
type Deferred struct {
	Op       Op     `json:"op"`
	Reason   string `json:"reason"`
	Initial  bool   `json:"initial,omitempty"`
	Outgoing bool   `json:"outgoing,omitempty"`
}

type Issues struct {
	path  string
	Items []Deferred
}

func (s *Service) LoadIssues() (*Issues, error) {
	st, err := s.loadState()
	if err != nil {
		return nil, err
	}
	scope := sha256.Sum256([]byte(strings.TrimRight(st.ServerURL, "/") + "\x00" + st.RemoteVaultID))
	q := &Issues{path: filepath.Join(s.syncDir(), fmt.Sprintf("issues-%x.json", scope))}
	data, err := os.ReadFile(q.path)
	if os.IsNotExist(err) {
		return q, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &q.Items); err != nil {
		return nil, fmt.Errorf("read sync issues: %w", err)
	}
	return q, nil
}

func (q *Issues) Save() error {
	b, err := json.Marshal(q.Items)
	if err != nil {
		return err
	}
	return atomicWriteFile(q.path, b, 0600)
}

func (q *Issues) Add(item Deferred) error {
	for i, old := range q.Items {
		if old.Op.OpID == item.Op.OpID && old.Outgoing == item.Outgoing {
			q.Items[i] = item
			return q.Save()
		}
	}
	q.Items = append(q.Items, item)
	return q.Save()
}

// QueueCurrentFile takes the same verified snapshot as the scanner. No
// editor content or path supplied by a plugin is accepted here.
func (s *Service) QueueCurrentFile(path string, issue Deferred) error {
	snap, err := s.LoadSnapshot()
	if err != nil {
		return err
	}
	entry, ok := snap.Entries[path]
	if !ok || entry.Type != EntityFile || entry.Path != path || unresolvedPath(snap.Unresolved, path) {
		return fmt.Errorf("unavailable local file")
	}
	payload, err := payloadForEntry(s.vaultRoot, entry)
	if err != nil {
		return err
	}
	ops, err := s.loadOps()
	if err != nil {
		return err
	}
	action := OpUpdate
	if issue.Outgoing {
		action = issue.Op.OpType
	}
	replacement := newSnapshotOp(s.deviceID, EntityFile, path, action, payload)
	// Keep every previous version in the journal. Only supersede writes
	// for this exact path on explicit confirmation, never a move or delete.
	found := !issue.Outgoing
	for i, op := range ops {
		if op.PushedAt != nil || op.SupersededBy != "" || op.EntityType != EntityFile || op.EntityID != path {
			continue
		}
		if op.OpType != OpCreate && op.OpType != OpUpdate {
			return fmt.Errorf("conflict: pending file move or removal")
		}
		if op.OpID == issue.Op.OpID {
			found = true
		}
		if op.OpType == OpCreate {
			replacement.OpType = OpCreate
		}
		ops[i].SupersededBy = replacement.OpID
	}
	if !found {
		return fmt.Errorf("upload no longer pending")
	}
	return s.saveOps(append(ops, replacement))
}
