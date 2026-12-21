package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	syncsvc "github.com/verstak/verstak-desktop/internal/core/sync"
	"github.com/verstak/verstak-desktop/internal/core/workspacetree"
)

const oldDeal = "e75a7033-0000-4000-8000-000000000001"
const newDeal = "49173c72-0000-4000-8000-000000000002"
const parentID = "e2a71bbf-0000-4000-8000-000000000003"

func historyOp(n int, kind, action, id, path, from string) syncsvc.Op {
	p := map[string]string{"path": path}
	switch kind {
	case syncsvc.EntityWorkspace:
		p["workspaceId"] = id
	case syncsvc.EntityWorkspaceFolder:
		p["folderId"] = id
	case syncsvc.EntityFile:
		p["content"] = "remote"
	}
	if from != "" {
		p["previousPath"] = from
	}
	body, _ := json.Marshal(p)
	return syncsvc.Op{OpID: fmt.Sprint(n), ServerSequence: n, DeviceID: "other-device", EntityType: kind, OpType: action, EntityID: id, PayloadJSON: string(body)}
}

func profileHistory() []syncsvc.Op {
	return []syncsvc.Op{
		historyOp(5, "file", "create", "Профиль/Notes/qqq.md", "Профиль/Notes/qqq.md", ""),
		historyOp(6, "file", "create", "Профиль/Notes/qqq1.md", "Профиль/Notes/qqq1.md", ""),
		historyOp(7, "file", "delete", "Профиль/Notes/qqq.md", "Профиль/Notes/qqq.md", ""),
		historyOp(8, "workspace-folder", "create", parentID, "Работа", ""),
		historyOp(9, "workspace", "create", newDeal, "Работа/Профиль", ""),
		historyOp(12, "workspace", "trash", oldDeal, "Профиль", ""),
		historyOp(19, "folder", "create", "Работа/Профиль/Notes", "Работа/Профиль/Notes", ""),
	}
}

func TestResumeInitialTreeHistory(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write"}, "local")
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.treeV2.CreateFolderFromSync("Работа", parentID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := app.treeV2.CreateWorkspaceFromSync("Работа/Профиль", newDeal, workspacetree.DealMetadata{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "Работа/Профиль/Notes"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "local.md"), []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatal(err)
	}
	before, err := app.syncSvc.GetUnpushedOps()
	if err != nil || len(before) == 0 {
		t.Fatal("missing queue", err)
	}
	for i := len(before); i < 712; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("pending-%d.md", i)), []byte("pending"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatal(err)
	}
	before, err = app.syncSvc.GetUnpushedOps()
	if err != nil || len(before) != 712 {
		t.Fatal("unexpected pending count", len(before), err)
	}
	remote := profileHistory()
	accepted := map[string]bool{}
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			var req syncsvc.PullRequest
			json.NewDecoder(r.Body).Decode(&req)
			last := req.SinceSequence
			var page []syncsvc.Op
			for _, op := range remote {
				if op.ServerSequence > last && len(page) < 2 {
					page = append(page, op)
					last = op.ServerSequence
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"ops": page, "page_last_sequence": last, "server_sequence": 19, "has_more": last < 19})
		case "/api/v1/sync/push":
			var req struct {
				Ops []syncsvc.PushOp `json:"ops"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			ids := []string{}
			for _, op := range req.Ops {
				accepted[op.OpID] = true
				ids = append(ids, op.OpID)
			}
			json.NewEncoder(w).Encode(map[string]any{"accepted": ids, "count": len(ids)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, "key"); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.SetBootstrapComplete(false); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.SetLastPullSeq(5); err != nil {
		t.Fatal(err)
	}
	if _, err := app.syncNow(); err != nil {
		t.Fatal(err)
	}
	assertLastPullSequence(t, app.syncSvc, 19)
	for _, op := range before {
		if !accepted[op.OpID] {
			t.Fatal("pending operation lost", op.OpID)
		}
	}
	expectText(t, app, "local.md", "mine")
	if _, err := os.Stat(filepath.Join(root, "Профиль")); !os.IsNotExist(err) {
		t.Fatal("resurrected trashed Deal", err)
	}
	if files, err := os.ReadDir(filepath.Join(root, "Работа/Профиль/Notes")); err != nil || len(files) != 0 {
		t.Fatal("wrong Deal modified", err)
	}
	if _, err := app.syncNow(); err != nil {
		t.Fatal(err)
	}
}

func TestBootstrapMoveOutOfTrashedParentAndRestore(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write"}, "local")
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	history := append(profileHistory(),
		historyOp(20, "file", "create", "Работа/Профиль/Notes/a.md", "Работа/Профиль/Notes/a.md", ""),
		historyOp(21, "workspace-folder", "trash", parentID, "Работа", ""),
		historyOp(22, "workspace", "rename", newDeal, "Книги", "Работа/Профиль"),
		historyOp(23, "workspace", "trash", newDeal, "Книги", ""),
		historyOp(24, "workspace", "restore", newDeal, "Чтение", ""),
	)
	for _, cursor := range []int{0, 24} {
		_, end, err := app.bootstrapTree(nil, history, cursor, syncsvc.Snapshot{})
		if err != nil || end != 24 {
			t.Fatal(end, err)
		}
		expectText(t, app, "Чтение/Notes/a.md", "remote")
		if _, err := os.Stat(filepath.Join(root, "Работа")); !os.IsNotExist(err) {
			t.Fatal("obsolete parent created", err)
		}
	}
}

func TestBootstrapProjectionPreservesLocalEditsAndCursor(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write"}, "local")
	if err := os.WriteFile(filepath.Join(root, "b.md"), []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.SetLastPullSeq(5); err != nil {
		t.Fatal(err)
	}
	history := []syncsvc.Op{
		historyOp(5, "workspace", "trash", oldDeal, "Профиль", ""),
		historyOp(6, "file", "create", "a.md", "a.md", ""),
		historyOp(7, "file", "update", "b.md", "b.md", ""),
	}
	for i := 0; i < 2; i++ {
		initial, err := app.syncSvc.LoadSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := app.bootstrapTree(nil, history, 5, initial); err == nil || !strings.Contains(err.Error(), "conflict:") {
			t.Fatalf("expected conflict: %v", err)
		}
		assertLastPullSequence(t, app.syncSvc, 5)
		expectText(t, app, "b.md", "mine")
		if _, err := app.syncSvc.ScanAndRecord(); err != nil {
			t.Fatal(err)
		}
		pending, err := app.syncSvc.GetUnpushedOps()
		if err != nil || len(pending) != 1 || pending[0].EntityID != "b.md" {
			t.Fatalf("changed pending operations: %v, %v", pending, err)
		}
	}
}

func TestPendingParentCreateDoesNotProtectUneditedChild(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write"}, "local")
	if err := os.Mkdir(filepath.Join(root, "Notes"), 0755); err != nil {
		t.Fatal(err)
	}
	const path = "Notes/a.md"
	if err := os.WriteFile(filepath.Join(root, path), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.RecordOp("workspace-folder", parentID, "create", map[string]string{"path": "Notes"}); err != nil {
		t.Fatal(err)
	}
	op := historyOp(1, "file", "update", path, path, "")
	if err := app.applyRemoteOp(op); err != nil {
		t.Fatal(err)
	}
	expectText(t, app, path, "remote")
	if err := os.WriteFile(filepath.Join(root, path), []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.RecordOp("file", path, "update", map[string]string{"path": path, "content": "mine"}); err != nil {
		t.Fatal(err)
	}
	if err := app.applyRemoteOp(op); err == nil || !strings.Contains(err.Error(), "unpushed") {
		t.Fatal("unprotected edit", err)
	}
	expectText(t, app, path, "mine")
}

func TestBootstrapDoesNotRestoreQueuedLocalDeletion(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write"}, "local")
	if err := app.syncSvc.RecordOp("file", "gone.md", "delete", map[string]string{"path": "gone.md"}); err != nil {
		t.Fatal(err)
	}
	history := append(profileHistory(), historyOp(20, "file", "create", "gone.md", "gone.md", ""))
	if _, _, err := app.bootstrapTree(nil, history, 0, syncsvc.Snapshot{}); err == nil || !strings.Contains(err.Error(), "unpushed local removal") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "gone.md")); !os.IsNotExist(err) {
		t.Fatal("undid a deletion", err)
	}
	assertLastPullSequence(t, app.syncSvc, 0)
}

func TestBootstrapRejectsAmbiguousIdentity(t *testing.T) {
	state := initialTreeHistory{live: bootstrapTree{}}
	if err := state.fold(historyOp(1, "workspace", "create", newDeal, "Профиль", "")); err != nil {
		t.Fatal(err)
	}
	if err := state.fold(historyOp(2, "workspace", "trash", oldDeal, "Профиль", "")); err == nil {
		t.Fatal("deleted an unrelated Deal")
	}
	if state.live["Профиль"].EntityID != newDeal {
		t.Fatal("lost original Deal")
	}
}
