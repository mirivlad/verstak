package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	corefiles "github.com/verstak/verstak-desktop/internal/core/files"
	syncsvc "github.com/verstak/verstak-desktop/internal/core/sync"
)

// Only expose the relative path and a known reason, never the payload,
// server response, credentials, or an absolute filesystem error.
type SyncIssueDTO struct {
	ID       string `json:"id"`
	Sequence int    `json:"sequence"`
	Path     string `json:"path"`
	Reason   string `json:"reason"`
	Outgoing bool   `json:"outgoing"`
	CanKeep  bool   `json:"canKeep"`
}

func fileIssueReason(err error) string {
	var server *syncsvc.ServerError
	var network net.Error
	switch {
	case errors.As(err, &server):
		switch server.Code {
		case "blob_not_found", "blob_too_large", "payload_too_large", "blob_not_owned":
			return "sync-server:" + server.Code
		}
		return ""
	case errors.As(err, &network):
		return ""
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrNotExist):
		return "not-found"
	}
	for _, reason := range []string{"parent-not-found", "unpushed local", "would replace local file", "conflict:", "not-found", "invalid-path", "invalid remote base64", "invalid blob", "blob hash", "blob size", "not-a-file", "not-a-folder", "already-exists"} {
		if strings.Contains(err.Error(), reason) {
			return reason
		}
	}
	return ""
}

func issuePaths(op syncsvc.Op) []string {
	paths := []string{syncOperationPath(op)}
	if op.OpType == syncsvc.OpMove || op.OpType == syncsvc.OpRename {
		var p struct{ FromPath, ToPath, PreviousPath string }
		if json.Unmarshal([]byte(op.PayloadJSON), &p) == nil {
			for _, path := range []string{p.FromPath, p.ToPath, p.PreviousPath} {
				if path != "" {
					paths = append(paths, path)
				}
			}
		}
	}
	return paths
}

func blockedBy(q *syncsvc.Issues, op syncsvc.Op) bool {
	if len(q.Items) == 0 {
		return false
	}
	for _, path := range issuePaths(op) {
		for _, item := range q.Items {
			for _, other := range issuePaths(item.Op) {
				if path == other || strings.HasPrefix(path, other+"/") || strings.HasPrefix(other, path+"/") {
					// A parent directory create may unblock a missing child.
					if op.OpType == syncsvc.OpCreate && op.EntityType != syncsvc.EntityFile && strings.HasPrefix(other, path+"/") {
						continue
					}
					return true
				}
			}
		}
	}
	return false
}

// Only file-scoped failures may advance the cursor. Persist the original
// operation first. Network, authentication, journal and storage failures stop
// the run, as do malformed structural operations.
func deferFile(q *syncsvc.Issues, op syncsvc.Op, initial, outgoing bool, err error) error {
	reason := fileIssueReason(err)
	if q == nil || reason == "" || op.OpID == "" || op.EntityType != syncsvc.EntityFile && op.EntityType != syncsvc.EntityFolder {
		return err
	}
	return q.Add(syncsvc.Deferred{Op: op, Reason: reason, Initial: initial, Outgoing: outgoing})
}

func (a *App) applyOrDefer(q *syncsvc.Issues, client *syncsvc.Client, op syncsvc.Op, initial bool, created map[string]string) error {
	if op.DeviceID != "" && op.DeviceID == a.localSyncDeviceID() {
		return nil
	}
	if q != nil && blockedBy(q, op) {
		for _, held := range q.Items {
			if held.Op.OpID == op.OpID {
				return nil
			}
		}
		return q.Add(syncsvc.Deferred{Op: op, Reason: "dependency", Initial: initial})
	}
	if err := a.applyPulledOp(client, op, initial, created); err != nil {
		return deferFile(q, op, initial, false, err)
	}
	return nil
}

func (a *App) retryIssues(q *syncsvc.Issues, client *syncsvc.Client) error {
	if len(q.Items) == 0 {
		return nil
	}
	old := q.Items
	q.Items = nil
	changed := false
	created := make(map[string]string)
	for _, item := range old {
		// Uploads stay in the local journal and are retried by the push phase.
		if item.Outgoing {
			continue
		}
		if blockedBy(q, item.Op) {
			q.Items = append(q.Items, item)
			continue
		}
		if item.Reason == "unpushed local" && item.Initial {
			path := syncOperationPath(item.Op)
			pending, err := a.syncSvc.HasUnpushedPath(path)
			if err != nil {
				return err
			}
			if pending {
				q.Items = append(q.Items, item)
				continue
			}
		}
		if err := a.applyPulledOp(client, item.Op, item.Initial, created); err != nil {
			reason := fileIssueReason(err)
			if reason == "" {
				return pullApplyError(item.Op, err)
			}
			item.Reason = reason
			q.Items = append(q.Items, item)
			continue
		}
		changed = true
	}
	if changed {
		if _, err := a.syncSvc.RebaseSnapshot(); err != nil {
			return err
		}
		a.notifySyncChanges(true, true)
	}
	return q.Save()
}

func issueList(q *syncsvc.Issues) []SyncIssueDTO {
	items := make([]SyncIssueDTO, 0, len(q.Items))
	for _, item := range q.Items {
		items = append(items, issueDTO(item))
	}
	return items
}

func issueDTO(item syncsvc.Deferred) SyncIssueDTO {
	op := item.Op
	path, err := corefiles.NormalizeRelativeFile(syncOperationPath(op))
	if err != nil {
		path = ""
	}
	canKeep := item.Reason != "dependency" && path != "" && op.EntityType == syncsvc.EntityFile && (op.OpType == syncsvc.OpCreate || op.OpType == syncsvc.OpUpdate)
	return SyncIssueDTO{ID: op.OpID, Sequence: op.ServerSequence, Path: path, Reason: item.Reason, Outgoing: item.Outgoing, CanKeep: canKeep}
}

// PluginSyncKeepLocal explicitly chooses the current local file over the
// listed remote version. Other operations on that path remain protected.
func (a *App) PluginSyncKeepLocal(pluginID, id string) string {
	if err := a.requirePluginSyncAccess(pluginID, true); err != nil {
		return err.Error()
	}
	if _, err := a.requirePluginAccess(pluginID, "files.write"); err != nil {
		return err.Error()
	}
	a.syncRunMu.Lock()
	defer a.syncRunMu.Unlock()
	if a.syncSvc == nil || a.requireVault() != nil {
		return "sync not configured"
	}
	q, err := a.syncSvc.LoadIssues()
	if err != nil {
		return err.Error()
	}
	for i, deferred := range q.Items {
		if deferred.Op.OpID != id {
			continue
		}
		item := issueDTO(deferred)
		if !item.CanKeep {
			continue
		}
		if _, err := a.scanLocalChangesLocked(); err != nil {
			return err.Error()
		}
		if err := a.syncSvc.QueueCurrentFile(item.Path, deferred); err != nil {
			return err.Error()
		}
		q.Items = append(q.Items[:i], q.Items[i+1:]...)
		if err := q.Save(); err != nil {
			return err.Error()
		}
		return ""
	}
	return fmt.Sprintf("sync issue not found: %s", id)
}
