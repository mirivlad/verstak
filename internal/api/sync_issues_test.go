package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	syncsvc "github.com/verstak/verstak-desktop/internal/core/sync"
)

func TestSyncIssuesKeepVersionsUntilExplicitResolution(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "sync.participate", "network.remote"}, "mine")
	if err := app.syncSvc.SetState("https://server.example", "key"); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.SetRemoteVaultID("vault-a"); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(root, "note.md")
	if err := os.WriteFile(name, []byte("private draft"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatal(err)
	}
	q, err := app.syncSvc.LoadIssues()
	if err != nil {
		t.Fatal(err)
	}
	op := historyOp(9, "file", "update", "note.md", "note.md", "")
	if err := app.applyOrDefer(q, nil, op, false, nil); err != nil {
		t.Fatal(err)
	}
	if !blockedBy(q, op) || blockedBy(q, historyOp(10, "file", "update", "other.md", "other.md", "")) {
		t.Fatal("incorrect conflict scope")
	}
	dto, err := app.syncStatus()
	if err != nil || len(dto.Issues) != 1 || !dto.Issues[0].CanKeep || dto.StatusLabel != "issues" {
		t.Fatal("status", dto, err)
	}
	data, _ := json.Marshal(dto.Issues)
	if strings.Contains(string(data), "private draft") || strings.Contains(string(data), "remote") {
		t.Fatal("exposed payload")
	}
	if err := app.syncSvc.SetRemoteVaultID("vault-b"); err != nil {
		t.Fatal(err)
	}
	if other, err := app.syncSvc.LoadIssues(); err != nil || len(other.Items) != 0 {
		t.Fatal("issue crossed vault boundary", err)
	}
	if err := app.syncSvc.SetRemoteVaultID("vault-a"); err != nil {
		t.Fatal(err)
	}
	if err := app.PluginSyncKeepLocal("unknown", op.OpID); err == "" {
		t.Fatal("permission check missing")
	}
	if err := app.PluginSyncKeepLocal("files.plugin", "wrong"); err == "" {
		t.Fatal("accepted incorrect ID")
	}
	if err := os.WriteFile(name, []byte("edited local version"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.PluginSyncKeepLocal("files.plugin", op.OpID); err != "" {
		t.Fatal(err)
	}
	pending, err := app.syncSvc.GetUnpushedOps()
	if err != nil || len(pending) != 1 || !strings.Contains(pending[0].PayloadJSON, "edited local version") {
		t.Fatal("wrong version queued", err, len(pending))
	}
	if issues, err := app.syncSvc.LoadIssues(); err != nil || len(issues.Items) != 0 {
		t.Fatal("resolution not persisted", err)
	}
	expectText(t, app, "note.md", "edited local version")
}

func TestSyncIssuesPreserveDependentChangesAndFailClosedOnAuth(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write"}, "local")
	q, err := app.syncSvc.LoadIssues()
	if err != nil {
		t.Fatal(err)
	}
	first := historyOp(1, "file", "create", "missing/a.md", "missing/a.md", "")
	second := historyOp(2, "file", "update", "missing/a.md", "missing/a.md", "")
	second.PayloadJSON = `{"path":"missing/a.md","content":"after"}`
	for _, op := range []syncsvc.Op{first, second} {
		if err := app.applyOrDefer(q, nil, op, true, make(map[string]string)); err != nil {
			t.Fatal(err)
		}
	}
	if len(q.Items) != 2 || q.Items[1].Reason != "dependency" {
		t.Fatal("lost dependent update")
	}
	if err := deferFile(q, first, false, false, &syncsvc.ServerError{Status: 401, Code: "unauthorized"}); err == nil {
		t.Fatal("auth failure hidden")
	}
	if err := os.Mkdir(filepath.Join(root, "missing"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := app.retryIssues(q, nil); err != nil {
		t.Fatal(err)
	}
	expectText(t, app, "missing/a.md", "after")
	if len(q.Items) != 0 {
		t.Fatal("retry left old issues")
	}
}

func TestDeferredProjectionUsesFinalPath(t *testing.T) {
	op := historyOp(1, "file", "create", "old/a.md", "old/a.md", "")
	projected, err := projectedOperation(op, "new/a.md")
	if err != nil || projected.EntityID != "new/a.md" || syncOperationPath(projected) != "new/a.md" {
		t.Fatal("retry would restore the obsolete path", err)
	}
}
