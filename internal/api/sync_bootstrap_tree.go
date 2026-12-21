package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	corefiles "github.com/verstak/verstak-desktop/internal/core/files"
	syncsvc "github.com/verstak/verstak-desktop/internal/core/sync"
)

func needsTreeProjection(history []syncsvc.Op) bool {
	for _, op := range history {
		switch op.EntityType {
		case syncsvc.EntityWorkspace, syncsvc.EntityWorkspaceFolder, syncsvc.EntityFolder:
			if op.OpType != syncsvc.OpCreate {
				return true
			}
		}
	}
	return false
}

// A snapshot diff may trash a parent before moving its surviving children
// out. Keep each removed subtree separate so a reused path cannot claim it.
type bootstrapTree map[string]syncsvc.Op

func (tree bootstrapTree) identity(op syncsvc.Op) string {
	for path, entry := range tree {
		if entry.EntityType == op.EntityType && entry.EntityID == op.EntityID {
			return path
		}
	}
	return ""
}

func (tree bootstrapTree) transfer(from, to string, dest bootstrapTree) error {
	if from == "" || strings.HasPrefix(to, from+"/") {
		return fmt.Errorf("invalid subtree move")
	}
	moved := bootstrapTree{}
	for path, entry := range tree {
		if path != from && !strings.HasPrefix(path, from+"/") {
			continue
		}
		if dest != nil {
			target := to + path[len(from):]
			if _, exists := dest[target]; exists {
				return fmt.Errorf("conflict: occupied destination %s", target)
			}
			moved[target] = entry
		}
		delete(tree, path)
	}
	for path, entry := range moved {
		dest[path] = entry
	}
	return nil
}

type initialTreeHistory struct {
	live    bootstrapTree
	removed []bootstrapTree
}

func (h *initialTreeHistory) fold(op syncsvc.Op) error {
	tree := h.live
	var p struct{ Path, Name, WorkspaceID, FolderID, FromPath, ToPath string }
	if err := json.Unmarshal([]byte(op.PayloadJSON), &p); err != nil {
		return err
	}
	if strings.TrimSpace(op.PayloadJSON) == "null" {
		return fmt.Errorf("empty sync payload")
	}
	semantic := op.EntityType == syncsvc.EntityWorkspace || op.EntityType == syncsvc.EntityWorkspaceFolder
	if semantic {
		id := p.FolderID
		if op.EntityType == syncsvc.EntityWorkspace {
			id = p.WorkspaceID
			if p.Path == "" {
				p.Path = p.Name
			}
		}
		if id == "" || id != op.EntityID {
			return fmt.Errorf("workspace identity mismatch")
		}
		// Permanent purge may carry only an identity.
		if op.OpType == syncsvc.OpDelete {
			if tree.identity(op) != "" {
				return fmt.Errorf("conflict: purge of active object")
			}
			for _, archive := range h.removed {
				if path := archive.identity(op); path != "" {
					if err := archive.transfer(path, "", nil); err != nil {
						return err
					}
				}
			}
			return nil
		}
	} else {
		if p.Path == "" {
			p.Path = op.EntityID
		}
		if op.OpType == syncsvc.OpMove {
			p.Path = p.ToPath
		}
	}
	path, err := corefiles.NormalizeRelativeFile(p.Path)
	if err != nil {
		return err
	}
	existing, occupied := tree[path]
	switch op.OpType {
	case syncsvc.OpCreate, syncsvc.OpUpdate:
		if op.OpType == syncsvc.OpUpdate && op.EntityType != syncsvc.EntityFile {
			break
		}
		if occupied {
			if op.EntityType == syncsvc.EntityFolder && existing.EntityType != syncsvc.EntityFile {
				return nil
			}
			sameKind := existing.EntityType == op.EntityType && (!semantic || existing.EntityID == op.EntityID)
			promoteFolder := existing.EntityType == syncsvc.EntityFolder && semantic
			if !sameKind && !promoteFolder {
				return fmt.Errorf("conflict: incompatible entries at %s", path)
			}
		}
		if semantic {
			if other := tree.identity(op); other != "" && other != path {
				return fmt.Errorf("conflict: duplicate identity at %s", other)
			}
		}
		tree[path] = op
		return nil
	case syncsvc.OpDelete:
		if op.EntityType == syncsvc.EntityFile {
			if occupied && existing.EntityType != op.EntityType {
				return fmt.Errorf("conflict: expected file")
			}
			delete(tree, path)
			return nil
		}
		return tree.transfer(path, "", nil)
	case syncsvc.OpTrash:
		if !semantic {
			break
		}
		if actual := tree.identity(op); actual != "" {
			path = actual
		} else if occupied && existing.EntityType != syncsvc.EntityFolder {
			return fmt.Errorf("conflict: trash identity mismatch")
		}
		// Legacy logs may contain children but no create for this Deal.
		archived := bootstrapTree{}
		if err := tree.transfer(path, path, archived); err != nil {
			return err
		}
		if archived[path].EntityType != op.EntityType {
			archived[path] = op
		}
		h.removed = append(h.removed, archived)
		return nil
	case syncsvc.OpMove, syncsvc.OpRename, syncsvc.OpRestore:
		source, from := tree, p.FromPath
		if semantic {
			from = tree.identity(op)
			if from == path {
				return nil
			}
			for i := len(h.removed) - 1; from == "" && i >= 0; i-- {
				if old := h.removed[i].identity(op); old != "" {
					source, from = h.removed[i], old
				}
			}
		} else if op.OpType == syncsvc.OpMove {
			if from == "" {
				from = op.EntityID
			}
		} else {
			break
		}
		if entry, known := source[from]; !known || entry.EntityType != op.EntityType {
			return fmt.Errorf("missing move source for %s", path)
		}
		return source.transfer(from, path, tree)
	}
	return fmt.Errorf("unsupported initial operation %s", op.OpType)
}

func pullApplyError(op syncsvc.Op, err error) error {
	return fmt.Errorf("pull apply failed at sequence %d for %s %s (%s): %w", op.ServerSequence, op.EntityType, syncOperationPath(op), op.OpID, err)
}

// Materialize only final live paths, with no local rename, overwrite or
// deletion. Commit the original log and cursor only after all writes succeed.
func (a *App) bootstrapTree(client *syncsvc.Client, history []syncsvc.Op, cursor int, initial syncsvc.Snapshot) (int, int, error) {
	if len(history) == 0 || history[len(history)-1].ServerSequence < cursor {
		return 0, cursor, fmt.Errorf("initial history ends before saved cursor %d", cursor)
	}
	tree := bootstrapTree{}
	state := initialTreeHistory{live: tree}
	var other, batch []syncsvc.Op
	for _, op := range history {
		if op.ServerSequence > cursor {
			batch = append(batch, op)
		}
		switch op.EntityType {
		case syncsvc.EntityWorkspace, syncsvc.EntityWorkspaceFolder, syncsvc.EntityFile, syncsvc.EntityFolder:
			if err := state.fold(op); err != nil {
				return 0, cursor, pullApplyError(op, err)
			}
		default:
			if op.ServerSequence > cursor {
				other = append(other, op)
			}
		}
	}
	paths := make([]string, 0, len(tree))
	for path := range tree {
		paths = append(paths, path)
	}
	sort.Strings(paths) // Every parent precedes its descendants.
	pending, err := a.syncSvc.GetUnpushedOps()
	if err != nil {
		return 0, cursor, err
	}
	// A missing destination may be the result of a queued local removal.
	// Check before writing any remote files.
	for _, path := range paths {
		if len(pending) == 0 {
			break
		}
		if _, ok := initial.Entries[path]; ok {
			continue
		}
		if syncsvc.PendingPath(pending, path) {
			exists, err := a.syncPathExists(path)
			if err != nil {
				return 0, cursor, err
			}
			if !exists {
				return 0, cursor, pullApplyError(tree[path], fmt.Errorf("conflict: unpushed local removal at %s", path))
			}
		}
	}
	defer a.notifySyncChanges(true, true)
	// Save even a partial download before advancing the cursor. Otherwise
	// a retry after a failed blob fetch would enqueue our own downloads.
	applyErr := a.materializeInitialTree(client, tree, paths, other, initial)
	warnings, err := a.syncSvc.RebaseSnapshot()
	if err != nil {
		return 0, cursor, errors.Join(applyErr, fmt.Errorf("rebase initial snapshot: %w", err))
	}
	if applyErr != nil {
		return 0, cursor, applyErr
	}
	if err := a.syncSvc.SetLastWarning(strings.Join(warnings, "\n")); err != nil {
		return 0, cursor, err
	}
	if len(batch) == 0 {
		return 0, cursor, nil
	}
	if err := a.syncSvc.RecordRemoteOps(batch); err != nil {
		return 0, cursor, err
	}
	end := batch[len(batch)-1].ServerSequence
	return len(batch), end, a.syncSvc.SetLastPullSeq(end)
}

func (a *App) materializeInitialTree(client *syncsvc.Client, tree bootstrapTree, paths []string, other []syncsvc.Op, initial syncsvc.Snapshot) error {
	for _, path := range paths {
		op := tree[path]
		// Do not re-encode unchanged content, especially inline binary data.
		if path != syncOperationPath(op) {
			var payload map[string]json.RawMessage
			if err := json.Unmarshal([]byte(op.PayloadJSON), &payload); err != nil {
				return pullApplyError(op, err)
			}
			payload["path"], _ = json.Marshal(path)
			data, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			op.PayloadJSON = string(data)
		}
		// A live update is a create-if-absent for bootstrap. Never let a
		// historical operation overwrite, move or delete a local file.
		op.OpType = syncsvc.OpCreate
		switch op.EntityType {
		case syncsvc.EntityWorkspace:
			delete(initial.Workspaces, op.EntityID)
		case syncsvc.EntityWorkspaceFolder:
			delete(initial.Folders, op.EntityID)
		default:
			op.EntityID = path
		}
		delete(initial.Entries, path)
		if err := a.applyRemoteOpWithClient(client, op, true); err != nil {
			return pullApplyError(op, err)
		}
	}
	for _, op := range other {
		if err := a.applyRemoteOpWithClient(client, op, true); err != nil {
			return pullApplyError(op, err)
		}
	}
	return nil
}
