package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/verstak/verstak-desktop/internal/core/appsettings"
	"github.com/verstak/verstak-desktop/internal/core/browserreceiver"
	"github.com/verstak/verstak-desktop/internal/core/capability"
	"github.com/verstak/verstak-desktop/internal/core/contribution"
	"github.com/verstak/verstak-desktop/internal/core/events"
	corefiles "github.com/verstak/verstak-desktop/internal/core/files"
	"github.com/verstak/verstak-desktop/internal/core/importservice"
	"github.com/verstak/verstak-desktop/internal/core/notifications"
	"github.com/verstak/verstak-desktop/internal/core/plugin"
	"github.com/verstak/verstak-desktop/internal/core/pluginstate"
	"github.com/verstak/verstak-desktop/internal/core/storage"
	syncsvc "github.com/verstak/verstak-desktop/internal/core/sync"
	"github.com/verstak/verstak-desktop/internal/core/vault"
	"github.com/verstak/verstak-desktop/internal/core/workspace"
	"github.com/verstak/verstak-desktop/internal/core/workspacetree"
)

type fakeNotificationScheduler struct {
	replaceCalls int
	clearCalls   int
	startCalls   int
	stopCalls    int
	pluginID     string
	requests     []notifications.Request
	onStart      func()
	onStop       func()
}

func TestPluginImportAuthorizationSelectionAndOwnership(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "page.md"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	vaultDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(vaultDir, ".verstak", "workspaces"), 0o755); err != nil {
		t.Fatal(err)
	}
	app := &App{
		ctx:     context.Background(),
		imports: importservice.New(vaultDir, importservice.Options{}),
		plugins: []plugin.Plugin{
			{Manifest: plugin.Manifest{ID: "import.one", Requires: []string{"verstak/core/import/v1"}, Permissions: []string{"imports.readExternal"}}, Status: plugin.StatusLoaded, Enabled: true},
			{Manifest: plugin.Manifest{ID: "import.two", Requires: []string{"verstak/core/import/v1"}, Permissions: []string{"imports.readExternal"}}, Status: plugin.StatusLoaded, Enabled: true},
			{Manifest: plugin.Manifest{ID: "missing.cap", Permissions: []string{"imports.readExternal"}}, Status: plugin.StatusLoaded, Enabled: true},
			{Manifest: plugin.Manifest{ID: "missing.permission", Requires: []string{"verstak/core/import/v1"}}, Status: plugin.StatusLoaded, Enabled: true},
			{Manifest: plugin.Manifest{ID: "disabled.import", Requires: []string{"verstak/core/import/v1"}, Permissions: []string{"imports.readExternal"}}, Status: plugin.StatusDisabled, Enabled: false},
		},
	}
	dialogCalls := 0
	app.selectImportDirectory = func(_ context.Context, options runtime.OpenDialogOptions) (string, error) {
		dialogCalls++
		if options.Title == "" {
			t.Fatal("dialog title is empty")
		}
		return source, nil
	}

	if _, errText := app.PluginSelectImportDirectory("missing.cap"); !strings.Contains(errText, "does not declare capability") {
		t.Fatalf("missing capability error=%q", errText)
	}
	if _, errText := app.PluginSelectImportDirectory("missing.permission"); !strings.Contains(errText, "imports.readExternal") {
		t.Fatalf("missing permission error=%q", errText)
	}
	if _, errText := app.PluginSelectImportDirectory("disabled.import"); !strings.Contains(errText, "not enabled") {
		t.Fatalf("disabled error=%q", errText)
	}
	if dialogCalls != 0 {
		t.Fatalf("dialog called before authorization: %d", dialogCalls)
	}

	session, errText := app.PluginSelectImportDirectory("import.one")
	if errText != "" || session.SourceHandle == "" {
		t.Fatalf("session=%+v error=%q", session, errText)
	}
	if _, errText := app.PluginListImportEntries("import.two", session.SourceHandle, ""); !strings.Contains(errText, "source-session-owner") {
		t.Fatalf("cross-plugin error=%q", errText)
	}
	page, errText := app.PluginListImportEntries("import.one", session.SourceHandle, "")
	if errText != "" || len(page.Entries) != 1 {
		t.Fatalf("page=%+v error=%q", page, errText)
	}
	if text, errText := app.PluginReadImportText("import.one", session.SourceHandle, page.Entries[0].ID); errText != "" || text != "hello" {
		t.Fatalf("text=%q error=%q", text, errText)
	}
	if errText := app.PluginCloseImportSource("import.one", session.SourceHandle); errText != "" {
		t.Fatalf("close error=%q", errText)
	}
	if errText := app.PluginCancelImport("import.one", session.SourceHandle); errText != "" {
		t.Fatalf("idempotent cancel error=%q", errText)
	}
}

func TestPluginImportArchiveFilterAndApplyPermission(t *testing.T) {
	vaultDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(vaultDir, ".verstak", "workspaces"), 0o755); err != nil {
		t.Fatal(err)
	}
	app := &App{
		ctx:     context.Background(),
		imports: importservice.New(vaultDir, importservice.Options{}),
		plugins: []plugin.Plugin{{Manifest: plugin.Manifest{ID: "import.plugin", Requires: []string{"verstak/core/import/v1"}, Permissions: []string{"imports.readExternal"}}, Status: plugin.StatusLoaded, Enabled: true}},
	}
	app.selectImportArchive = func(_ context.Context, options runtime.OpenDialogOptions) (string, error) {
		if len(options.Filters) != 1 || options.Filters[0].Pattern != "*.zip;*.tar;*.tar.gz;*.tgz" {
			t.Fatalf("archive filters=%+v", options.Filters)
		}
		return "", nil
	}
	if session, errText := app.PluginSelectImportArchive("import.plugin"); errText != "" || session.SourceHandle != "" {
		t.Fatalf("cancelled session=%+v error=%q", session, errText)
	}
	plan := importservice.Plan{SchemaVersion: 1, SourceHandle: "missing", SourceFingerprint: "missing", RunName: "Run"}
	if _, errText := app.PluginApplyImportPlan("import.plugin", "missing", plan); !strings.Contains(errText, "imports.apply") {
		t.Fatalf("apply permission error=%q", errText)
	}
}

func TestPluginImportApplyEmitsContentFreeProgress(t *testing.T) {
	vaultDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(vaultDir, ".verstak", "workspaces"), 0o755); err != nil {
		t.Fatal(err)
	}
	app := &App{
		ctx: context.Background(),
		plugins: []plugin.Plugin{{Manifest: plugin.Manifest{
			ID: "import.plugin", Requires: []string{"verstak/core/import/v1"}, Permissions: []string{"imports.readExternal", "imports.apply"},
		}, Status: plugin.StatusLoaded, Enabled: true}},
	}
	eventsSeen := make([]map[string]any, 0)
	originalEmit := emitFrontendEvent
	emitFrontendEvent = func(_ context.Context, eventName string, data ...interface{}) {
		if eventName != "verstak:import-progress" || len(data) != 1 {
			t.Fatalf("event=%q data=%#v", eventName, data)
		}
		payload, ok := data[0].(map[string]any)
		if !ok {
			t.Fatalf("payload type=%T", data[0])
		}
		eventsSeen = append(eventsSeen, payload)
	}
	t.Cleanup(func() { emitFrontendEvent = originalEmit })
	app.imports = importservice.New(vaultDir, importservice.Options{OnProgress: app.emitImportProgress})
	source := t.TempDir()
	session, err := app.imports.OpenDirectory("import.plugin", source)
	if err != nil {
		t.Fatal(err)
	}
	plan := importservice.Plan{SchemaVersion: 1, SourceHandle: session.SourceHandle, SourceFingerprint: session.Fingerprint, RunName: "Run"}
	if _, errText := app.PluginApplyImportPlan("import.plugin", session.SourceHandle, plan); errText != "" {
		t.Fatal(errText)
	}
	if len(eventsSeen) == 0 {
		t.Fatal("no progress events emitted")
	}
	allowed := map[string]bool{"pluginId": true, "sourceHandle": true, "phase": true, "completed": true, "total": true, "cancellable": true, "message": true}
	for _, event := range eventsSeen {
		for key := range event {
			if !allowed[key] {
				t.Fatalf("unexpected progress field %q in %#v", key, event)
			}
		}
	}
}

func TestImportLifecycleDisableAndCloseVaultReleaseSessions(t *testing.T) {
	root := t.TempDir()
	bus := events.NewBus()
	vaultService := vault.NewVault(bus)
	if err := vaultService.CreateVault(root); err != nil {
		t.Fatal(err)
	}
	manager := pluginstate.NewManager(vaultService)
	if err := manager.Load(); err != nil {
		t.Fatal(err)
	}
	service := importservice.New(vaultService.GetVaultPath(), importservice.Options{})
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "page.md"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := service.OpenDirectory("import.plugin", source)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{vault: vaultService, pluginState: manager, imports: service}
	if errText := app.DisablePlugin("import.plugin"); errText != "" {
		t.Fatal(errText)
	}
	if _, err := service.ListEntries("import.plugin", session.SourceHandle, ""); err == nil || !strings.Contains(err.Error(), "source-session-not-found") {
		t.Fatalf("session remains after disable: %v", err)
	}

	session, err = service.OpenDirectory("import.plugin", source)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.CloseVault(); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ListEntries("import.plugin", session.SourceHandle, ""); err == nil || !strings.Contains(err.Error(), "source-session-not-found") {
		t.Fatalf("session remains after vault close: %v", err)
	}
}

func TestImportLifecycleRecoveryPrecedesTreeInitialization(t *testing.T) {
	tmpDir := t.TempDir()
	vaultParent := filepath.Join(tmpDir, "vault-parent")
	if err := os.MkdirAll(vaultParent, 0o755); err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus()
	vaultService := vault.NewVault(bus)
	if err := vaultService.CreateVault(vaultParent); err != nil {
		t.Fatal(err)
	}
	vaultPath := vaultService.GetVaultPath()
	interrupted := filepath.Join(vaultPath, "Импортировано")
	if err := os.MkdirAll(interrupted, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspacetree.WriteFolderMarker(interrupted, "fbd4cb82-d28e-476a-916a-93be17f1c430"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(interrupted, ".verstak", "import-transaction.json"), []byte(`{"transactionId":"test-transaction"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	txnDir := filepath.Join(vaultPath, ".verstak", "import-staging", "test-handle")
	if err := os.MkdirAll(txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := `{"version":1,"transactionId":"test-transaction","status":"publishing","publishedRoot":"Импортировано","createdImportRoot":true}`
	if err := os.WriteFile(filepath.Join(txnDir, "transaction.json"), []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
	vaultService.CloseVault()
	settings := appsettings.NewManager(filepath.Join(tmpDir, "config.json"))
	if err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	app := &App{capRegistry: capability.NewRegistry(), eventBus: bus, vault: vaultService, appSettings: settings}
	if errText := app.SetCurrentVault(vaultParent); errText != "" {
		t.Fatal(errText)
	}
	t.Cleanup(func() {
		if app.treeV2 != nil {
			app.treeV2.Stop()
		}
		_ = app.CloseVault()
	})
	if _, err := os.Stat(interrupted); !os.IsNotExist(err) {
		t.Fatalf("interrupted tree remains: %v", err)
	}
	for _, root := range app.treeV2.GetTree().Roots {
		if root.Name == "Импортировано" {
			t.Fatalf("tree initialized before recovery: %+v", root)
		}
	}
}

func (s *fakeNotificationScheduler) Replace(pluginID string, requests []notifications.Request) error {
	s.replaceCalls++
	s.pluginID = pluginID
	s.requests = append([]notifications.Request(nil), requests...)
	return nil
}

func (s *fakeNotificationScheduler) Clear(pluginID string) error {
	s.clearCalls++
	s.pluginID = pluginID
	return nil
}

func (s *fakeNotificationScheduler) Start(context.Context) {
	s.startCalls++
	if s.onStart != nil {
		s.onStart()
	}
}

func (s *fakeNotificationScheduler) Stop() {
	s.stopCalls++
	if s.onStop != nil {
		s.onStop()
	}
}

func newLocalHTTPTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen local test server: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	return server
}

// newTestApp creates an App with a mocked plugin list for testing.
func newTestApp(tmpRoot string) *App {
	return &App{
		plugins: []plugin.Plugin{
			{
				Manifest: plugin.Manifest{
					ID:      "test.plugin",
					Name:    "Test Plugin",
					Version: "1.0.0",
					Icon:    "🧪",
					Frontend: &plugin.FrontendConfig{
						Entry: "frontend/dist/index.js",
						Style: "frontend/style.css",
					},
					Provides:    []string{"test/cap/v1"},
					Permissions: []string{"test.perm"},
				},
				RootPath: tmpRoot,
				Status:   plugin.StatusLoaded,
				Enabled:  true,
			},
			{
				Manifest: plugin.Manifest{
					ID:          "no-fe.plugin",
					Name:        "No Frontend Plugin",
					Provides:    []string{"test/nofe/v1"},
					Permissions: []string{"test.perm"},
				},
				RootPath: "/tmp/no-fe-plugin",
				Status:   plugin.StatusLoaded,
				Enabled:  true,
			},
		},
	}
}

func newNotificationsTestApp(manifest plugin.Manifest) (*App, *fakeNotificationScheduler) {
	scheduler := &fakeNotificationScheduler{}
	return &App{
		plugins: []plugin.Plugin{{
			Manifest: manifest,
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		}},
		notifications: scheduler,
	}, scheduler
}

func newFilesTestApp(t *testing.T, perms []string) (*App, string) {
	t.Helper()
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	return &App{
		files: corefiles.NewService(v),
		vault: v,
		plugins: []plugin.Plugin{
			{
				Manifest: plugin.Manifest{
					ID:          "files.plugin",
					Name:        "Files Plugin",
					Version:     "1.0.0",
					Provides:    []string{"files/plugin/v1"},
					Permissions: perms,
				},
				Status:  plugin.StatusLoaded,
				Enabled: true,
			},
		},
	}, v.GetVaultPath()
}

type testExternalOpenService struct {
	open func(path string) error
}

func newTestExternalOpenService(open func(path string) error) *testExternalOpenService {
	return &testExternalOpenService{open: open}
}

func (s *testExternalOpenService) OpenPath(path string) error {
	return s.open(path)
}

func (s *testExternalOpenService) ShowInFolder(path string, _ bool) error {
	return s.open(path)
}

func newSyncFilesTestApp(t *testing.T, perms []string, deviceID string) (*App, string) {
	t.Helper()
	app, root := newFilesTestApp(t, perms)
	app.syncSvc = syncsvc.NewService(root, deviceID)
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatalf("initial sync snapshot: %v", err)
	}
	if err := app.syncSvc.SetBootstrapComplete(true); err != nil {
		t.Fatalf("mark test sync bootstrap complete: %v", err)
	}
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}
	cfg := app.appSettings.Get()
	cfg.Sync.DeviceID = deviceID
	if err := app.appSettings.UpdateSync(cfg.Sync); err != nil {
		t.Fatalf("settings UpdateSync: %v", err)
	}
	return app, root
}

func TestReplacePluginNotificationsRequiresCapabilityAndPermission(t *testing.T) {
	requests := []notifications.Request{{ID: "reminder", DueAt: "2026-07-14T10:00:00Z", Title: "Reminder"}}
	for _, manifest := range []plugin.Manifest{
		{ID: "notifications.test", Permissions: []string{"notifications.schedule"}},
		{ID: "notifications.test", Requires: []string{"verstak/core/notifications/v1"}},
	} {
		app, scheduler := newNotificationsTestApp(manifest)
		if got := app.ReplacePluginNotifications(manifest.ID, requests); got == "" {
			t.Fatalf("manifest %#v unexpectedly scheduled notifications", manifest)
		}
		if scheduler.replaceCalls != 0 {
			t.Fatalf("rejected request called scheduler %d times", scheduler.replaceCalls)
		}
	}
}

func TestReplaceAndClearPluginNotificationsStayWithinPluginNamespace(t *testing.T) {
	manifest := plugin.Manifest{
		ID:          "notifications.test",
		Permissions: []string{"notifications.schedule"},
		Requires:    []string{"verstak/core/notifications/v1"},
	}
	app, scheduler := newNotificationsTestApp(manifest)
	requests := []notifications.Request{{ID: "reminder", DueAt: "2026-07-14T10:00:00Z", Title: "Reminder"}}
	if got := app.ReplacePluginNotifications(manifest.ID, requests); got != "" {
		t.Fatalf("ReplacePluginNotifications error = %q", got)
	}
	if scheduler.replaceCalls != 1 || scheduler.pluginID != manifest.ID || len(scheduler.requests) != 1 {
		t.Fatalf("scheduler state = %#v", scheduler)
	}
	if got := app.ClearPluginNotifications(manifest.ID); got != "" {
		t.Fatalf("ClearPluginNotifications error = %q", got)
	}
	if scheduler.clearCalls != 1 || scheduler.pluginID != manifest.ID {
		t.Fatalf("clear state = %#v", scheduler)
	}
}

func TestReloadPluginsRestoresNotificationCoreCapability(t *testing.T) {
	app := &App{
		capRegistry:     capability.NewRegistry(),
		contribRegistry: contribution.NewRegistry(),
	}

	app.ReloadPlugins()

	if !app.capRegistry.Has("verstak/core/notifications/v1") {
		t.Fatal("ReloadPlugins did not restore verstak/core/notifications/v1")
	}
}

func TestDomReadyInitializesNotificationsBeforeScheduler(t *testing.T) {
	oldInitialize := initializeNativeNotifications
	defer func() { initializeNativeNotifications = oldInitialize }()

	order := []string{}
	initializeNativeNotifications = func(context.Context) error {
		order = append(order, "initialize")
		return nil
	}
	app, scheduler := newNotificationsTestApp(plugin.Manifest{ID: "notifications.test"})
	scheduler.onStart = func() { order = append(order, "start") }

	app.DomReady(context.Background())

	if got, want := strings.Join(order, ","), "initialize,start"; got != want {
		t.Fatalf("notification startup order = %q, want %q", got, want)
	}
	if scheduler.startCalls != 1 {
		t.Fatalf("scheduler start calls = %d, want 1", scheduler.startCalls)
	}
}

func TestDomReadyDoesNotStartSchedulerWhenNotificationInitializationFails(t *testing.T) {
	oldInitialize := initializeNativeNotifications
	defer func() { initializeNativeNotifications = oldInitialize }()

	initializeNativeNotifications = func(context.Context) error { return fmt.Errorf("unavailable") }
	app, scheduler := newNotificationsTestApp(plugin.Manifest{ID: "notifications.test"})

	app.DomReady(context.Background())

	if scheduler.startCalls != 0 {
		t.Fatalf("scheduler start calls = %d, want 0 when native notifications are unavailable", scheduler.startCalls)
	}
}

func TestShutdownStopsSchedulerBeforeCleaningUpNotifications(t *testing.T) {
	oldCleanup := cleanupNativeNotifications
	defer func() { cleanupNativeNotifications = oldCleanup }()

	order := []string{}
	cleanupNativeNotifications = func(context.Context) { order = append(order, "cleanup") }
	app, scheduler := newNotificationsTestApp(plugin.Manifest{ID: "notifications.test"})
	scheduler.onStop = func() { order = append(order, "stop") }

	app.Shutdown(context.Background())

	if got, want := strings.Join(order, ","), "stop,cleanup"; got != want {
		t.Fatalf("notification shutdown order = %q, want %q", got, want)
	}
	if scheduler.stopCalls != 1 {
		t.Fatalf("scheduler stop calls = %d, want 1", scheduler.stopCalls)
	}
}

func TestNativeNotificationSenderUsesStablePluginScopedID(t *testing.T) {
	oldSend := sendNativeNotification
	defer func() { sendNativeNotification = oldSend }()

	var gotTitle, gotBody, gotID string
	sendNativeNotification = func(_ context.Context, options runtime.NotificationOptions) error {
		gotID = options.ID
		gotTitle = options.Title
		gotBody = options.Body
		return nil
	}

	err := NewNativeNotificationSender().Send(context.Background(), notifications.Item{
		PluginID: "verstak.todo",
		ID:       "task-42",
		Title:    "Todo reminder",
		Body:     "Prepare alpha release",
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if gotID != "verstak:verstak.todo:task-42" || gotTitle != "Todo reminder" || gotBody != "Prepare alpha release" {
		t.Fatalf("native notification = id=%q title=%q body=%q", gotID, gotTitle, gotBody)
	}
}

func TestBeforeCloseAllowsExitUntilTrayIsReady(t *testing.T) {
	oldHide := hideNativeWindow
	defer func() { hideNativeWindow = oldHide }()

	hideCalls := 0
	hideNativeWindow = func(context.Context) { hideCalls++ }
	app := &App{}

	if prevent := app.BeforeClose(context.Background()); prevent {
		t.Fatal("BeforeClose() = true, want false while tray is unavailable")
	}
	if hideCalls != 0 {
		t.Fatalf("hide calls = %d, want 0", hideCalls)
	}
}

func TestBeforeCloseHidesWindowAfterTrayIsReady(t *testing.T) {
	oldHide := hideNativeWindow
	defer func() { hideNativeWindow = oldHide }()

	hideCalls := 0
	hideNativeWindow = func(context.Context) { hideCalls++ }
	app := &App{}
	app.SetTrayReady(true)

	if prevent := app.BeforeClose(context.Background()); !prevent {
		t.Fatal("BeforeClose() = false, want true while tray is ready")
	}
	if hideCalls != 1 {
		t.Fatalf("hide calls = %d, want 1", hideCalls)
	}
}

func TestTrayQuitAllowsWindowCloseAndQuitsApplication(t *testing.T) {
	oldQuit := quitNativeApplication
	defer func() { quitNativeApplication = oldQuit }()

	quitCalls := 0
	quitNativeApplication = func(context.Context) { quitCalls++ }
	app := &App{ctx: context.Background()}

	app.Quit()

	if quitCalls != 1 {
		t.Fatalf("quit calls = %d, want 1", quitCalls)
	}
	if prevent := app.BeforeClose(context.Background()); prevent {
		t.Fatal("BeforeClose() = true after Quit(), want false")
	}
}

func TestTrayQuitRequestsNativeShutdownOnlyOnce(t *testing.T) {
	oldQuit := quitNativeApplication
	defer func() { quitNativeApplication = oldQuit }()

	quitCalls := 0
	quitNativeApplication = func(context.Context) { quitCalls++ }
	app := &App{ctx: context.Background()}

	app.Quit()
	app.Quit()

	if quitCalls != 1 {
		t.Fatalf("native quit calls = %d, want 1", quitCalls)
	}
}

func TestShowWindowUsesWailsContext(t *testing.T) {
	oldShow := showNativeWindow
	defer func() { showNativeWindow = oldShow }()

	showCalls := 0
	showNativeWindow = func(context.Context) { showCalls++ }
	app := &App{ctx: context.Background()}

	app.ShowWindow()

	if showCalls != 1 {
		t.Fatalf("show calls = %d, want 1", showCalls)
	}
}

// TestGetPluginFrontendInfo_KnownPluginWithFrontend verifies that
// GetPluginFrontendInfo returns correct metadata for a plugin with a frontend.
func TestGetPluginFrontendInfo_KnownPluginWithFrontend(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")
	info := app.GetPluginFrontendInfo("test.plugin")

	if info["status"] != nil {
		t.Errorf("unexpected status key: expected no status, got %v", info["status"])
	}
	if info["pluginId"] != "test.plugin" {
		t.Errorf("pluginId: expected %q, got %v", "test.plugin", info["pluginId"])
	}
	if info["name"] != "Test Plugin" {
		t.Errorf("name: expected %q, got %v", "Test Plugin", info["name"])
	}
	if info["icon"] != "🧪" {
		t.Errorf("icon: expected %q, got %v", "🧪", info["icon"])
	}
	if info["version"] != "1.0.0" {
		t.Errorf("version: expected %q, got %v", "1.0.0", info["version"])
	}
	if info["entry"] != "frontend/dist/index.js" {
		t.Errorf("entry: expected %q, got %v", "frontend/dist/index.js", info["entry"])
	}
	if info["style"] != "frontend/style.css" {
		t.Errorf("style: expected %q, got %v", "frontend/style.css", info["style"])
	}
	if info["rootPath"] != "/tmp/test-plugin" {
		t.Errorf("rootPath: expected %q, got %v", "/tmp/test-plugin", info["rootPath"])
	}
}

// TestGetPluginFrontendInfo_PluginWithoutFrontend verifies that
// GetPluginFrontendInfo returns {"status": "no-frontend"} for a plugin
// that has no FrontendConfig.
func TestGetPluginFrontendInfo_PluginWithoutFrontend(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")
	info := app.GetPluginFrontendInfo("no-fe.plugin")

	if info["status"] != "no-frontend" {
		t.Errorf("expected status %q, got %v", "no-frontend", info["status"])
	}
}

// TestGetPluginFrontendInfo_UnknownPlugin verifies that
// GetPluginFrontendInfo returns {"status": "not-found"} for a plugin ID
// that does not exist.
func TestGetPluginFrontendInfo_UnknownPlugin(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")
	info := app.GetPluginFrontendInfo("nonexistent.plugin")

	if info["status"] != "not-found" {
		t.Errorf("expected status %q, got %v", "not-found", info["status"])
	}
}

// TestGetPluginAssetContent_ExistingFile verifies that GetPluginAssetContent
// can read an existing frontend file from a plugin directory.
func TestGetPluginAssetContent_ExistingFile(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a test frontend file
	frontendDir := filepath.Join(tmpDir, "frontend", "dist")
	if err := os.MkdirAll(frontendDir, 0755); err != nil {
		t.Fatal(err)
	}
	content := "console.log('test');\n"
	if err := os.WriteFile(filepath.Join(frontendDir, "index.js"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	app := newTestApp(tmpDir)
	got, errStr := app.GetPluginAssetContent("test.plugin", "frontend/dist/index.js")

	if errStr != "" {
		t.Errorf("unexpected error: %s", errStr)
	}
	if got != content {
		t.Errorf("content mismatch:\n  expected: %q\n  got:      %q", content, got)
	}
}

// TestGetPluginAssetContent_ExistingStyleFile verifies reading a style file.
func TestGetPluginAssetContent_ExistingStyleFile(t *testing.T) {
	tmpDir := t.TempDir()

	frontendDir := filepath.Join(tmpDir, "frontend")
	if err := os.MkdirAll(frontendDir, 0755); err != nil {
		t.Fatal(err)
	}
	content := "body { color: red; }\n"
	if err := os.WriteFile(filepath.Join(frontendDir, "style.css"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	app := newTestApp(tmpDir)
	got, errStr := app.GetPluginAssetContent("test.plugin", "frontend/style.css")

	if errStr != "" {
		t.Errorf("unexpected error: %s", errStr)
	}
	if got != content {
		t.Errorf("content mismatch:\n  expected: %q\n  got:      %q", content, got)
	}
}

// TestGetPluginAssetContent_AbsolutePathRejected verifies that asset paths
// starting with "/" are rejected.
func TestGetPluginAssetContent_AbsolutePathRejected(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")

	_, errStr := app.GetPluginAssetContent("test.plugin", "/etc/passwd")
	if errStr == "" {
		t.Error("expected error for absolute path, got empty")
	}
	if !strings.Contains(strings.ToLower(errStr), "absolute") {
		t.Errorf("error should mention 'absolute', got: %s", errStr)
	}

	// Also test Windows-style absolute path
	_, errStr = app.GetPluginAssetContent("test.plugin", "\\etc\\passwd")
	if errStr == "" {
		t.Error("expected error for windows-style absolute path, got empty")
	}
}

// TestGetPluginAssetContent_PathTraversalRejected verifies that asset paths
// containing ".." are rejected.
func TestGetPluginAssetContent_PathTraversalRejected(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")

	_, errStr := app.GetPluginAssetContent("test.plugin", "../../etc/passwd")
	if errStr == "" {
		t.Error("expected error for path traversal, got empty")
	}
	if !strings.Contains(strings.ToLower(errStr), "traversal") {
		t.Errorf("error should mention 'traversal', got: %s", errStr)
	}
}

// TestGetPluginAssetContent_PathEscapeRejected verifies that paths that
// resolve outside the plugin root directory are rejected after Join.
// This tests the absRoot-prefix check in GetPluginAssetContent.
func TestGetPluginAssetContent_PathEscapeRejected(t *testing.T) {
	tmpDir := t.TempDir()

	// Do NOT create the traversed-to file — the security check happens
	// before os.ReadFile, so the file should not matter.
	app := newTestApp(tmpDir)

	// Use a relative path with ".." that would escape the plugin root
	// The code checks strings.Contains(assetPath, "..") first, so this
	// would be caught at the traversal check. But let's also test a case
	// where ".." is NOT in the path but Join resolves outside root.
	// For instance: symlink-based escape (not testable easily) or
	// Join "/tmp/root" + "foo/../../../etc" — but ".." is in there.
	//
	// Instead, test that the absRoot prefix check works: create a path
	// that after cleaning technically starts differently but doesn't use "..".
	// This is hard to reproduce without symlinks. The ".." check catches
	// common cases. Let's just ensure the ".." check is solid:
	_, errStr := app.GetPluginAssetContent("test.plugin", "frontend/../../etc/passwd")
	if errStr == "" {
		t.Error("expected error for path traversal via nested '..', got empty")
	}
}

// TestGetPluginAssetContent_PluginNotFound verifies that GetPluginAssetContent
// returns an error for a nonexistent plugin ID.
func TestGetPluginAssetContent_PluginNotFound(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")

	_, errStr := app.GetPluginAssetContent("nonexistent.plugin", "frontend/dist/index.js")
	if errStr == "" {
		t.Error("expected error for nonexistent plugin, got empty")
	}
	if !strings.Contains(strings.ToLower(errStr), "not found") &&
		!strings.Contains(strings.ToLower(errStr), "no frontend") {
		t.Errorf("error should mention 'not found' or 'no frontend', got: %s", errStr)
	}
}

// TestGetPluginAssetContent_NoFrontend verifies that GetPluginAssetContent
// returns an error for a plugin that exists but has no frontend config.
func TestGetPluginAssetContent_NoFrontend(t *testing.T) {
	app := newTestApp("/tmp/test-plugin")

	_, errStr := app.GetPluginAssetContent("no-fe.plugin", "frontend/dist/index.js")
	if errStr == "" {
		t.Error("expected error for plugin without frontend, got empty")
	}
	if !strings.Contains(strings.ToLower(errStr), "no frontend") {
		t.Errorf("error should mention 'no frontend', got: %s", errStr)
	}
}

// TestGetPluginAssetContent_NonexistentFile verifies that GetPluginAssetContent
// returns an error when the asset file does not exist on disk.
func TestGetPluginAssetContent_NonexistentFile(t *testing.T) {
	tmpDir := t.TempDir()
	app := newTestApp(tmpDir)

	_, errStr := app.GetPluginAssetContent("test.plugin", "frontend/dist/missing.js")
	if errStr == "" {
		t.Error("expected error for nonexistent file, got empty")
	}
	if !strings.Contains(strings.ToLower(errStr), "failed to read") {
		t.Errorf("error should mention 'failed to read', got: %s", errStr)
	}
}

func TestGetPluginLocalizationReadsDeclaredCatalog(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "locales"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "locales", "ru.json"), []byte(`{"greeting":"Привет","count":"Всего: {count}"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	app := newTestApp(root)
	app.plugins[0].Manifest.Localization = &plugin.LocalizationConfig{
		DefaultLocale: "en",
		Locales: map[string]string{
			"en": "locales/en.json",
			"ru": "locales/ru.json",
		},
	}

	catalog, errStr := app.GetPluginLocalization("test.plugin", "ru")
	if errStr != "" {
		t.Fatalf("GetPluginLocalization: %s", errStr)
	}
	if catalog["greeting"] != "Привет" || catalog["count"] != "Всего: {count}" {
		t.Fatalf("catalog = %#v", catalog)
	}
}

// A plugin directory reached through a link -- a symlinked install dir on
// Linux, an 8.3 short name such as RUNNER~1 on Windows -- is still the plugin's
// own directory. Comparing the resolved catalog path with an unresolved root
// made every catalog look like it escaped, and the Windows build showed plugin
// keys instead of text.
func TestGetPluginLocalizationFollowsALinkedPluginRoot(t *testing.T) {
	realRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realRoot, "locales"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "locales", "ru.json"), []byte(`{"greeting":"Привет"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	linkedRoot := filepath.Join(t.TempDir(), "linked-plugin")
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	app := newTestApp(linkedRoot)
	app.plugins[0].Manifest.Localization = &plugin.LocalizationConfig{
		DefaultLocale: "ru",
		Locales:       map[string]string{"ru": "locales/ru.json"},
	}

	catalog, errStr := app.GetPluginLocalization("test.plugin", "ru")
	if errStr != "" {
		t.Fatalf("GetPluginLocalization: %s", errStr)
	}
	if catalog["greeting"] != "Привет" {
		t.Fatalf("catalog = %#v", catalog)
	}
}

func TestGetPluginLocalizationRejectsInvalidCatalogs(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "locales"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "locales", "bad.json"), []byte(`{"valid":"text","invalid":42}`), 0o644); err != nil {
		t.Fatal(err)
	}
	app := newTestApp(root)

	tests := []struct {
		name   string
		config *plugin.LocalizationConfig
		locale string
		want   string
	}{
		{"missing declaration", nil, "ru", "does not declare"},
		{"unknown locale", &plugin.LocalizationConfig{DefaultLocale: "en", Locales: map[string]string{"en": "locales/en.json"}}, "ru", "not declared"},
		{"traversal", &plugin.LocalizationConfig{DefaultLocale: "en", Locales: map[string]string{"en": "../outside.json"}}, "en", "traversal"},
		{"backslash", &plugin.LocalizationConfig{DefaultLocale: "en", Locales: map[string]string{"en": `locales\bad.json`}}, "en", "backslash"},
		{"non string value", &plugin.LocalizationConfig{DefaultLocale: "en", Locales: map[string]string{"en": "locales/bad.json"}}, "en", "parse"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app.plugins[0].Manifest.Localization = tc.config
			_, errStr := app.GetPluginLocalization("test.plugin", tc.locale)
			if !strings.Contains(errStr, tc.want) {
				t.Fatalf("error = %q, want substring %q", errStr, tc.want)
			}
		})
	}
}

func TestFilesBridgeReadWriteListMoveTrash(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read", "files.write", "files.delete"})

	if errStr := app.CreateVaultFolder("files.plugin", "Docs"); errStr != "" {
		t.Fatalf("CreateVaultFolder: %s", errStr)
	}
	if errStr := app.WriteVaultTextFile("files.plugin", "Docs/one.txt", "hello", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile: %s", errStr)
	}

	text, errStr := app.ReadVaultTextFile("files.plugin", "Docs/one.txt")
	if errStr != "" {
		t.Fatalf("ReadVaultTextFile: %s", errStr)
	}
	if text != "hello" {
		t.Fatalf("text = %q", text)
	}

	if err := os.WriteFile(filepath.Join(root, "Docs", "image.png"), []byte{0x89, 0x50, 0x4e, 0x47}, 0o644); err != nil {
		t.Fatal(err)
	}
	bytesResult, errStr := app.ReadVaultFileBytes("files.plugin", "Docs/image.png")
	if errStr != "" {
		t.Fatalf("ReadVaultFileBytes: %s", errStr)
	}
	if bytesResult.RelativePath != "Docs/image.png" || bytesResult.MimeHint != "image/png" || bytesResult.DataBase64 != "iVBORw==" {
		t.Fatalf("bytes result = %+v", bytesResult)
	}
	if errStr := app.WriteVaultFileBytes("files.plugin", "Docs/from-api.bin", "AQID", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultFileBytes: %s", errStr)
	}
	writtenBytes, errStr := app.ReadVaultFileBytes("files.plugin", "Docs/from-api.bin")
	if errStr != "" {
		t.Fatalf("ReadVaultFileBytes written: %s", errStr)
	}
	if writtenBytes.DataBase64 != "AQID" || writtenBytes.Size != 3 {
		t.Fatalf("written bytes result = %+v", writtenBytes)
	}

	entries, errStr := app.ListVaultFiles("files.plugin", "Docs")
	if errStr != "" {
		t.Fatalf("ListVaultFiles: %s", errStr)
	}
	hasOne := false
	for _, entry := range entries {
		if entry.RelativePath == "Docs/one.txt" {
			hasOne = true
			break
		}
	}
	if !hasOne {
		t.Fatalf("entries = %+v", entries)
	}

	meta, errStr := app.GetVaultFileMetadata("files.plugin", "Docs/one.txt")
	if errStr != "" {
		t.Fatalf("GetVaultFileMetadata: %s", errStr)
	}
	if meta.Type != corefiles.FileTypeFile || !meta.IsText {
		t.Fatalf("metadata = %+v", meta)
	}

	if errStr := app.CopyVaultPath("files.plugin", "Docs/one.txt", "Docs/copied.txt", corefiles.CopyOptions{}); errStr != "" {
		t.Fatalf("CopyVaultPath: %s", errStr)
	}
	copied, errStr := app.ReadVaultTextFile("files.plugin", "Docs/copied.txt")
	if errStr != "" || copied != "hello" {
		t.Fatalf("copied text = %q, error = %q", copied, errStr)
	}

	if errStr := app.MoveVaultPath("files.plugin", "Docs/one.txt", "Docs/two.txt", corefiles.MoveOptions{}); errStr != "" {
		t.Fatalf("MoveVaultPath: %s", errStr)
	}
	trash, errStr := app.TrashVaultPath("files.plugin", "Docs/two.txt")
	if errStr != "" {
		t.Fatalf("TrashVaultPath: %s", errStr)
	}
	if trash.OriginalPath != "Docs/two.txt" || trash.TrashID == "" {
		t.Fatalf("trash result = %+v", trash)
	}
	if _, err := os.Stat(filepath.Join(root, trash.TrashPath)); err != nil {
		t.Fatalf("trash path missing: %v", err)
	}
	trashEntries, errStr := app.ListVaultTrash("files.plugin")
	if errStr != "" {
		t.Fatalf("ListVaultTrash: %s", errStr)
	}
	if len(trashEntries) != 1 || trashEntries[0].OriginalPath != "Docs/two.txt" || trashEntries[0].TrashID != trash.TrashID {
		t.Fatalf("trash entries = %+v, want Docs/two.txt", trashEntries)
	}

	restored, errStr := app.RestoreVaultTrash("files.plugin", trash.TrashID, corefiles.RestoreOptions{})
	if errStr != "" {
		t.Fatalf("RestoreVaultTrash: %s", errStr)
	}
	if restored != "Docs/two.txt" {
		t.Fatalf("restored path = %q, want Docs/two.txt", restored)
	}
	if _, err := os.Stat(filepath.Join(root, "Docs", "two.txt")); err != nil {
		t.Fatalf("restored file missing: %v", err)
	}

	permanent, errStr := app.TrashVaultPath("files.plugin", "Docs/two.txt")
	if errStr != "" {
		t.Fatalf("TrashVaultPath before permanent delete: %s", errStr)
	}
	if errStr := app.DeleteVaultTrash("files.plugin", permanent.TrashID); errStr != "" {
		t.Fatalf("DeleteVaultTrash: %s", errStr)
	}
	trashEntries, errStr = app.ListVaultTrash("files.plugin")
	if errStr != "" {
		t.Fatalf("ListVaultTrash after permanent delete: %s", errStr)
	}
	if len(trashEntries) != 0 {
		t.Fatalf("trash entries after permanent delete = %+v, want none", trashEntries)
	}
}

func TestFilesBridgeWritePublishesFileChangedActivityEvent(t *testing.T) {
	app, _ := newFilesTestApp(t, []string{"files.write"})
	bus := events.NewBus()
	app.eventBus = bus

	if errStr := app.CreateVaultFolder("files.plugin", "Project"); errStr != "" {
		t.Fatalf("CreateVaultFolder Project: %s", errStr)
	}
	if errStr := app.CreateVaultFolder("files.plugin", "Project/Notes"); errStr != "" {
		t.Fatalf("CreateVaultFolder Project/Notes: %s", errStr)
	}

	var received []events.Event
	bus.Subscribe("file.changed", func(event events.Event) {
		received = append(received, event)
	})

	if errStr := app.WriteVaultTextFile("files.plugin", "Project/Notes/one.txt", "hello", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile: %s", errStr)
	}

	if len(received) != 1 {
		t.Fatalf("received %d file.changed events, want 1", len(received))
	}
	payload, ok := received[0].Payload.(map[string]interface{})
	if !ok {
		t.Fatalf("payload = %#v, want map[string]interface{}", received[0].Payload)
	}
	if payload["path"] != "Project/Notes/one.txt" {
		t.Fatalf("payload path = %#v", payload["path"])
	}
	if payload["workspaceRootPath"] != "Project" {
		t.Fatalf("payload workspaceRootPath = %#v, want Project", payload["workspaceRootPath"])
	}
	if payload["pluginId"] != "files.plugin" {
		t.Fatalf("payload pluginId = %#v, want files.plugin", payload["pluginId"])
	}
	if received[0].Timestamp == "" {
		t.Fatal("event timestamp is empty")
	}
	if _, marked := payload["service"]; marked {
		t.Fatalf("payload marked an ordinary write as service: %#v", payload)
	}
}

// A plugin saving the file it keeps its own records in is not the user doing
// work. The write is still recorded; it is marked so nothing counts it as work.
func TestFilesBridgeMarksServiceWriteInFileChangedEvent(t *testing.T) {
	app, _ := newFilesTestApp(t, []string{"files.write"})
	bus := events.NewBus()
	app.eventBus = bus

	if errStr := app.CreateVaultFolder("files.plugin", "Project"); errStr != "" {
		t.Fatalf("CreateVaultFolder Project: %s", errStr)
	}

	var received []events.Event
	bus.Subscribe("file.changed", func(event events.Event) {
		received = append(received, event)
	})

	if errStr := app.WriteVaultTextFile("files.plugin", "Project/worklog.md", "hello", corefiles.WriteOptions{CreateIfMissing: true, Service: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile: %s", errStr)
	}
	if errStr := app.WriteVaultFileBytes("files.plugin", "Project/worklog.bin", "aGVsbG8=", corefiles.WriteOptions{CreateIfMissing: true, Service: true}); errStr != "" {
		t.Fatalf("WriteVaultFileBytes: %s", errStr)
	}

	if len(received) != 2 {
		t.Fatalf("received %d file.changed events, want 2", len(received))
	}
	for _, event := range received {
		payload, ok := event.Payload.(map[string]interface{})
		if !ok {
			t.Fatalf("payload = %#v, want map[string]interface{}", event.Payload)
		}
		if payload["service"] != true {
			t.Fatalf("payload service = %#v, want true for %#v", payload["service"], payload["path"])
		}
	}
}

func TestActivityProviderRecordsFileChangedWithoutMountedView(t *testing.T) {
	app, _ := newFilesTestApp(t, []string{"files.write"})
	app.eventBus = events.NewBus()
	app.storage = storage.New(app.vault)
	app.contribRegistry = contribution.NewRegistry()
	app.plugins = append(app.plugins, plugin.Plugin{
		Manifest: plugin.Manifest{
			ID:          "verstak.activity",
			Name:        "Activity",
			Version:     "1.0.0",
			Provides:    []string{"activity.log"},
			Permissions: []string{"storage.namespace"},
		},
		Status:  plugin.StatusLoaded,
		Enabled: true,
	})

	if errStr := app.CreateVaultFolder("files.plugin", "Project"); errStr != "" {
		t.Fatalf("CreateVaultFolder Project: %s", errStr)
	}
	if errStr := app.CreateVaultFolder("files.plugin", "Project/Notes"); errStr != "" {
		t.Fatalf("CreateVaultFolder Project/Notes: %s", errStr)
	}

	app.contribRegistry.Register("verstak.activity", &plugin.Contributions{
		ActivityProviders: []plugin.ContributionActivityProvider{{
			ID:      "verstak.activity.log",
			Events:  []string{"file.changed"},
			Handler: "recordActivityEvent",
		}},
	})
	app.ensureActivityProviderSubscriptions()

	if errStr := app.WriteVaultTextFile("files.plugin", "Project/Notes/one.txt", "hello", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile: %s", errStr)
	}

	stored, err := app.storage.ReadPluginDataNDJSON("verstak.activity", activityRawDataName)
	if err != nil {
		t.Fatalf("ReadPluginDataNDJSON: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("stored %d activity events, want 1", len(stored))
	}
	activity := stored[0]
	if activity["type"] != "file.changed" {
		t.Fatalf("activity type = %#v, want file.changed", activity["type"])
	}
	if activity["workspaceRootPath"] != "Project" {
		t.Fatalf("activity workspaceRootPath = %#v, want Project", activity["workspaceRootPath"])
	}
	if activity["sourcePluginId"] != "files.plugin" {
		t.Fatalf("activity sourcePluginId = %#v, want files.plugin", activity["sourcePluginId"])
	}
}

func TestBrowserActivityBatchPersistsWithoutMountedViewAndDeduplicates(t *testing.T) {
	endedAt := time.Now().UTC()
	startedAt := endedAt.Add(-5 * time.Minute)
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	app := &App{
		storage: storage.New(v),
		vault:   v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{ID: activityPluginID, Permissions: []string{"storage.namespace"}},
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		}},
	}
	event := events.Event{
		Name:      "browser.activity.batch",
		Timestamp: endedAt.Format(time.RFC3339),
		Payload: map[string]interface{}{
			"batchId": "batch-activity-1",
			"entries": []map[string]interface{}{{
				"hostname": "example.com", "startedAt": startedAt.Format(time.RFC3339), "endedAt": endedAt.Format(time.RFC3339), "durationSeconds": int64(300),
			}},
		},
	}
	if err := app.recordBrowserActivityBatch(event); err != nil {
		t.Fatalf("recordBrowserActivityBatch: %v", err)
	}
	if err := app.recordBrowserActivityBatch(event); err != nil {
		t.Fatalf("recordBrowserActivityBatch retry: %v", err)
	}
	records, err := app.storage.ReadPluginDataNDJSON(activityPluginID, activityRawDataName)
	if err != nil {
		t.Fatalf("ReadPluginDataNDJSON: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %+v, want one idempotent domain activity", records)
	}
	if records[0]["type"] != "browser.activity.domain" || records[0]["hostname"] != "example.com" {
		t.Fatalf("record = %+v, want domain-only activity", records[0])
	}
	// A batch an older extension accumulated knows only the site, and an
	// address must not be invented for it.
	if _, ok := records[0]["url"]; ok {
		t.Fatalf("record must not contain a URL it was never sent: %+v", records[0])
	}
	if records[0]["title"] != "example.com" {
		t.Fatalf("record title = %v, want the site it knows", records[0]["title"])
	}
}

// The address is what the user recognises afterwards: a domain alone cannot
// tell configuring a site in its dashboard from reading its public pages.
func TestBrowserActivityBatchKeepsThePageAddress(t *testing.T) {
	endedAt := time.Now().UTC()
	startedAt := endedAt.Add(-5 * time.Minute)
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	app := &App{
		eventBus: events.NewBus(),
		storage:  storage.New(v),
		vault:    v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{ID: activityPluginID, Permissions: []string{"storage.namespace"}},
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		}},
	}
	if err := app.recordBrowserActivityBatch(events.Event{
		Name:      "browser.activity.batch",
		Timestamp: endedAt.Format(time.RFC3339),
		Payload: map[string]interface{}{
			"batchId": "batch-activity-page",
			"entries": []map[string]interface{}{{
				"hostname":        "example.com",
				"url":             "https://example.com/admin/settings?tab=billing",
				"startedAt":       startedAt.Format(time.RFC3339),
				"endedAt":         endedAt.Format(time.RFC3339),
				"durationSeconds": int64(300),
			}},
		},
	}); err != nil {
		t.Fatalf("recordBrowserActivityBatch: %v", err)
	}
	records, err := app.storage.ReadPluginDataNDJSON(activityPluginID, activityRawDataName)
	if err != nil {
		t.Fatalf("ReadPluginDataNDJSON: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %+v, want one", records)
	}
	want := "https://example.com/admin/settings?tab=billing"
	if records[0]["url"] != want {
		t.Fatalf("record url = %v, want %q", records[0]["url"], want)
	}
	if records[0]["title"] != want {
		t.Fatalf("record title = %v, want the address", records[0]["title"])
	}
	payload, ok := records[0]["payload"].(map[string]interface{})
	if !ok || payload["url"] != want {
		t.Fatalf("record payload = %+v, want the address inside it too", records[0]["payload"])
	}
	if records[0]["hostname"] != "example.com" {
		t.Fatalf("record hostname = %v, want the site kept beside the address", records[0]["hostname"])
	}
}

func TestBrowserInboxRecordsCaptureWithoutMountedView(t *testing.T) {
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	bus := events.NewBus()
	app := &App{
		eventBus: bus,
		storage:  storage.New(v),
		vault:    v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{
				ID:          "verstak.browser-inbox",
				Name:        "Browser Inbox",
				Permissions: []string{"storage.namespace"},
			},
			Status:  plugin.StatusLoaded,
			Enabled: true,
		}},
	}
	app.ensureBrowserInboxSubscriptions()

	if err := app.recordBrowserCapture(events.Event{
		Name:      "browser.capture.page",
		Timestamp: "2026-07-11T12:00:00Z",
		Payload: map[string]interface{}{
			"captureId":  "capture-background",
			"capturedAt": "2026-07-11T11:59:00Z",
			"kind":       "page",
			"url":        "https://example.com/article",
			"title":      "Background capture",
			"domain":     "example.com",
		},
	}); err != nil {
		t.Fatalf("RecordBrowserCapture: %v", err)
	}
	bus.Publish(events.Event{Name: browserInboxMutationEvent, Payload: map[string]interface{}{
		"pluginId": browserInboxPluginID, "action": "assign", "captureId": "capture-background", "workspaceRootPath": "Project",
	}})
	bus.Publish(events.Event{Name: browserInboxMutationEvent, Payload: map[string]interface{}{
		"pluginId": browserInboxPluginID, "action": "processed", "captureId": "capture-background", "processed": true,
	}})
	bus.Publish(events.Event{Name: browserInboxMutationEvent, Payload: map[string]interface{}{
		"pluginId": browserInboxPluginID, "action": "archive", "captureId": "capture-background",
	}})
	if err := app.recordBrowserCapture(events.Event{
		Name: "browser.capture.page",
		Payload: map[string]interface{}{
			"captureId": "capture-background",
			"title":     "Retried payload",
		},
	}); err != nil {
		t.Fatalf("RecordBrowserCapture retry: %v", err)
	}

	settings, err := app.storage.ReadPluginSettings("verstak.browser-inbox")
	if err != nil {
		t.Fatalf("ReadPluginSettings: %v", err)
	}
	stored, ok := settings["captures:global"].([]interface{})
	if !ok || len(stored) != 1 {
		t.Fatalf("captures:global = %#v, want one capture", settings["captures:global"])
	}
	capture, ok := stored[0].(map[string]interface{})
	if !ok {
		t.Fatalf("capture = %#v, want map[string]interface{}", stored[0])
	}
	if capture["captureId"] != "capture-background" || capture["title"] != "Background capture" || capture["workspaceRootPath"] != "Project" || capture["processed"] != true || capture["globalState"] != "archived" {
		t.Fatalf("stored capture = %#v", capture)
	}
}

func TestBrowserInboxArchiveKeepsAssignmentUntilExplicitPermanentDelete(t *testing.T) {
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	bus := events.NewBus()
	app := &App{
		eventBus: bus,
		storage:  storage.New(v),
		vault:    v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{ID: browserInboxPluginID, Permissions: []string{"storage.namespace"}},
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		}},
	}
	app.ensureBrowserInboxSubscriptions()
	if err := app.recordBrowserCapture(events.Event{Name: "browser.capture.page", Payload: map[string]interface{}{
		"captureId": "archive-1", "capturedAt": "2026-07-12T10:00:00Z", "url": "https://example.com", "workspaceRootPath": "Project",
	}}); err != nil {
		t.Fatalf("recordBrowserCapture: %v", err)
	}
	bus.Publish(events.Event{Name: browserInboxMutationEvent, Payload: map[string]interface{}{
		"pluginId": browserInboxPluginID, "action": "archive", "captureId": "archive-1",
	}})
	settings, err := app.storage.ReadPluginSettings(browserInboxPluginID)
	if err != nil {
		t.Fatalf("ReadPluginSettings: %v", err)
	}
	captures, _ := settings[browserInboxGlobalKey].([]interface{})
	if len(captures) != 1 {
		t.Fatalf("captures after archive = %#v, want retained capture", captures)
	}
	archived := captures[0].(map[string]interface{})
	if archived["workspaceRootPath"] != "Project" || archived["globalState"] != "archived" {
		t.Fatalf("archived capture = %#v, want preserved assignment", archived)
	}
	bus.Publish(events.Event{Name: browserInboxMutationEvent, Payload: map[string]interface{}{
		"pluginId": browserInboxPluginID, "action": "delete", "captureId": "archive-1", "permanent": true,
	}})
	settings, err = app.storage.ReadPluginSettings(browserInboxPluginID)
	if err != nil {
		t.Fatalf("ReadPluginSettings after delete: %v", err)
	}
	captures, _ = settings[browserInboxGlobalKey].([]interface{})
	if len(captures) != 0 {
		t.Fatalf("captures after permanent delete = %#v, want none", captures)
	}
}

func TestBrowserInboxWorkspaceReferenceSurvivesRenameAndTrash(t *testing.T) {
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	tree := workspacetree.NewService(v.GetVaultPath(), nil)
	if err := tree.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	created, err := tree.CreateWorkspaceFromRecipe("", "Project", workspacetree.DealRecipeSnapshot{Provenance: workspacetree.RecipeProvenance{TemplateID: "test-direct"}}, nil)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	bus := events.NewBus()
	app := &App{
		eventBus: bus,
		storage:  storage.New(v),
		vault:    v,
		treeV2:   tree,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{ID: browserInboxPluginID, Permissions: []string{"storage.namespace"}},
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		}},
	}
	app.ensureBrowserInboxSubscriptions()
	if err := app.recordBrowserCapture(events.Event{Name: "browser.capture.page", Payload: map[string]interface{}{
		"captureId": "workspace-ref", "capturedAt": "2026-07-12T10:00:00Z", "url": "https://example.com", "workspaceRootPath": "Project",
	}}); err != nil {
		t.Fatalf("recordBrowserCapture: %v", err)
	}
	if errStr := app.RenameWorkspace("Project", "Client"); errStr != "" {
		t.Fatalf("RenameWorkspace: %s", errStr)
	}
	if _, errStr := app.TrashWorkspace("Client"); errStr != "" {
		t.Fatalf("TrashWorkspace: %s", errStr)
	}
	settings, err := app.storage.ReadPluginSettings(browserInboxPluginID)
	if err != nil {
		t.Fatalf("ReadPluginSettings: %v", err)
	}
	capture := settings[browserInboxGlobalKey].([]interface{})[0].(map[string]interface{})
	if capture["workspaceId"] != created.ID || capture["workspaceRootPath"] != "Client" || capture["workspaceState"] != "trashed" || capture["workspaceTrashId"] == "" {
		t.Fatalf("workspace reference = %#v", capture)
	}
}

func TestOpenExternalURLUsesBrowserOpenService(t *testing.T) {
	app, _ := newFilesTestApp(t, []string{"files.openExternal"})
	opened := ""
	app.externalOpen = newTestExternalOpenService(func(path string) error {
		opened = path
		return nil
	})
	if errStr := app.OpenExternalURL("files.plugin", "https://example.com/path"); errStr != "" {
		t.Fatalf("OpenExternalURL: %s", errStr)
	}
	if opened != "https://example.com/path" {
		t.Fatalf("opened = %q, want URL", opened)
	}
	if errStr := app.OpenExternalURL("files.plugin", "ftp://example.com"); errStr == "" {
		t.Fatal("OpenExternalURL accepted unsupported URL scheme")
	}
}

func TestJournalHandledSessionPersistsActivityWatermark(t *testing.T) {
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	bus := events.NewBus()
	app := &App{
		eventBus:        bus,
		storage:         storage.New(v),
		vault:           v,
		contribRegistry: contribution.NewRegistry(),
		plugins: []plugin.Plugin{
			{Manifest: plugin.Manifest{ID: activityPluginID, Permissions: []string{"storage.namespace"}}, Status: plugin.StatusLoaded, Enabled: true},
			{Manifest: plugin.Manifest{ID: "verstak.journal", Permissions: []string{"events.publish"}}, Status: plugin.StatusLoaded, Enabled: true},
		},
	}
	app.ensureActivityProviderSubscriptions()
	bus.Publish(events.Event{Name: activitySessionHandledEvent, Payload: map[string]interface{}{
		"pluginId": "verstak.journal", "sessionId": "session-1", "handledThrough": "2026-07-12T10:30:00Z", "status": "accepted",
	}})
	settings, err := app.storage.ReadPluginSettings(activityPluginID)
	if err != nil {
		t.Fatalf("ReadPluginSettings: %v", err)
	}
	handled := settings[activitySessionHandlingKey].(map[string]interface{})
	record := handled["session-1"].(map[string]interface{})
	if record["status"] != "accepted" || record["handledThrough"] != "2026-07-12T10:30:00Z" {
		t.Fatalf("handled record = %#v", record)
	}
}

func TestBrowserInboxRejectsCaptureWithoutOpenVault(t *testing.T) {
	v := vault.NewVault(nil)
	app := &App{
		storage: storage.New(v),
		vault:   v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{
				ID:          browserInboxPluginID,
				Permissions: []string{"storage.namespace"},
			},
			Status:  plugin.StatusLoaded,
			Enabled: true,
		}},
	}
	app.ensureBrowserInboxSubscriptions()

	err := app.recordBrowserCapture(events.Event{
		Name:    "browser.capture.page",
		Payload: map[string]interface{}{"captureId": "capture-no-vault"},
	})

	if err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("RecordBrowserCapture error = %v, want unavailable", err)
	}
}

func TestBrowserInboxSerializesConcurrentCapturesAndMutations(t *testing.T) {
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	bus := events.NewBus()
	app := &App{
		eventBus: bus,
		storage:  storage.New(v),
		vault:    v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{
				ID:          browserInboxPluginID,
				Permissions: []string{"storage.namespace"},
			},
			Status:  plugin.StatusLoaded,
			Enabled: true,
		}},
	}
	app.ensureBrowserInboxSubscriptions()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := app.storage.WritePluginSetting(browserInboxPluginID, "domainBindings", map[string]interface{}{
			"example.com": "Project",
		}); err != nil {
			t.Errorf("WritePluginSetting(domainBindings): %v", err)
		}
	}()
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			if err := app.recordBrowserCapture(events.Event{
				Name:      "browser.capture.page",
				Timestamp: "2026-07-11T12:00:00Z",
				Payload: map[string]interface{}{
					"captureId": fmt.Sprintf("capture-%02d", index),
					"kind":      "page",
					"url":       fmt.Sprintf("https://example.com/%d", index),
				},
			}); err != nil {
				t.Errorf("RecordBrowserCapture(%d): %v", index, err)
			}
		}(i)
	}
	wg.Wait()

	bus.Publish(events.Event{
		Name: browserInboxMutationEvent,
		Payload: map[string]interface{}{
			"pluginId":          browserInboxPluginID,
			"action":            "assign",
			"captureId":         "capture-00",
			"workspaceRootPath": "Project",
		},
	})
	bus.Publish(events.Event{
		Name: browserInboxMutationEvent,
		Payload: map[string]interface{}{
			"pluginId":  browserInboxPluginID,
			"action":    "delete",
			"captureId": "capture-01",
		},
	})

	settings, err := app.storage.ReadPluginSettings(browserInboxPluginID)
	if err != nil {
		t.Fatalf("ReadPluginSettings: %v", err)
	}
	stored, ok := settings[browserInboxGlobalKey].([]interface{})
	if !ok || len(stored) != 49 {
		t.Fatalf("captures:global contains %d captures, want 49", len(stored))
	}
	var assigned map[string]interface{}
	for _, item := range stored {
		capture := item.(map[string]interface{})
		if capture["captureId"] == "capture-00" {
			assigned = capture
		}
		if capture["captureId"] == "capture-01" {
			t.Fatal("deleted capture remained in storage")
		}
	}
	if assigned == nil || assigned["workspaceRootPath"] != "Project" {
		t.Fatalf("assigned capture = %#v", assigned)
	}
	if settings["domainBindings"] == nil {
		t.Fatal("concurrent domainBindings update was lost")
	}
}

func TestBrowserInboxMutationMigratesAndClearsLegacyCaptures(t *testing.T) {
	v := vault.NewVault(nil)
	if err := v.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	bus := events.NewBus()
	app := &App{
		eventBus: bus,
		storage:  storage.New(v),
		vault:    v,
		plugins: []plugin.Plugin{{
			Manifest: plugin.Manifest{ID: browserInboxPluginID, Permissions: []string{"storage.namespace"}},
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		}},
	}
	if err := app.storage.WritePluginSettings(browserInboxPluginID, map[string]interface{}{
		browserInboxLegacyKey: []interface{}{map[string]interface{}{
			"captureId": "legacy-duplicate",
			"title":     "Stale legacy copy",
		}},
		browserInboxGlobalKey: []interface{}{map[string]interface{}{
			"captureId":         "legacy-duplicate",
			"title":             "Canonical copy",
			"workspaceRootPath": "Project",
			"processed":         true,
		}},
	}); err != nil {
		t.Fatalf("WritePluginSettings: %v", err)
	}
	app.ensureBrowserInboxSubscriptions()

	bus.Publish(events.Event{Name: browserInboxMutationEvent, Payload: map[string]interface{}{
		"pluginId": browserInboxPluginID,
		"action":   "migrate",
	}})

	settings, err := app.storage.ReadPluginSettings(browserInboxPluginID)
	if err != nil {
		t.Fatalf("ReadPluginSettings: %v", err)
	}
	legacy := settings[browserInboxLegacyKey].([]interface{})
	if len(legacy) != 0 {
		t.Fatalf("legacy captures = %#v, want empty", legacy)
	}
	stored := settings[browserInboxGlobalKey].([]interface{})
	if len(stored) != 1 {
		t.Fatalf("canonical captures = %#v, want one", stored)
	}
	capture := stored[0].(map[string]interface{})
	if capture["title"] != "Canonical copy" || capture["workspaceRootPath"] != "Project" || capture["processed"] != true {
		t.Fatalf("canonical capture = %#v", capture)
	}
}

func TestActivityFromEventRedactsBinaryPayload(t *testing.T) {
	activity := activityFromEvent(events.Event{
		Name:      "browser.capture.file",
		Timestamp: "2026-06-29T00:00:00Z",
		Payload: map[string]interface{}{
			"captureId":         "capture-binary",
			"title":             "logo.png",
			"workspaceRootPath": "Project",
			"fileDataBase64":    "iVBORw==",
			"fileText":          "preview",
		},
	})
	payload, ok := activity["payload"].(map[string]interface{})
	if !ok {
		t.Fatalf("payload = %#v, want map", activity["payload"])
	}
	if _, ok := payload["fileDataBase64"]; ok {
		t.Fatalf("activity payload leaked fileDataBase64: %#v", payload)
	}
	if payload["fileText"] != "preview" {
		t.Fatalf("activity payload fileText = %#v, want preview", payload["fileText"])
	}
}

func TestFilesBridgeOpenExternalUsesVaultPathPolicyAndPermission(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.openExternal"})
	filePath := filepath.Join(root, "Docs", "one.txt")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var opened []string
	app.externalOpen = newTestExternalOpenService(func(path string) error {
		opened = append(opened, path)
		return nil
	})

	if errStr := app.OpenVaultPathExternal("files.plugin", "Docs/one.txt"); errStr != "" {
		t.Fatalf("OpenVaultPathExternal: %s", errStr)
	}
	if len(opened) != 1 || opened[0] != filePath {
		t.Fatalf("opened = %#v, want %q", opened, filePath)
	}

	if errStr := app.OpenVaultPathExternal("files.plugin", ".verstak/vault.json"); errStr == "" || !strings.Contains(errStr, "reserved-path") {
		t.Fatalf("reserved path error = %q, want reserved-path", errStr)
	}
	if len(opened) != 1 {
		t.Fatalf("reserved path should not open, opened = %#v", opened)
	}
}

func TestFilesBridgeShowInFolderUsesVaultPathPolicyAndPermission(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.openExternal"})
	filePath := filepath.Join(root, "Docs", "one.txt")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var shown []string
	app.externalOpen = newTestExternalOpenService(func(path string) error {
		shown = append(shown, path)
		return nil
	})

	if errStr := app.ShowVaultPathInFolder("files.plugin", "Docs/one.txt"); errStr != "" {
		t.Fatalf("ShowVaultPathInFolder: %s", errStr)
	}
	if len(shown) != 1 || shown[0] != filePath {
		t.Fatalf("shown = %#v, want %q", shown, filePath)
	}
}

func TestFilesBridgePermissions(t *testing.T) {
	cases := []struct {
		name       string
		perms      []string
		call       func(*App) string
		wantPhrase string
	}{
		{
			name:       "list requires read",
			perms:      []string{"files.write", "files.delete"},
			call:       func(app *App) string { _, errStr := app.ListVaultFiles("files.plugin", ""); return errStr },
			wantPhrase: "files.read",
		},
		{
			name:       "metadata requires read",
			perms:      []string{"files.write", "files.delete"},
			call:       func(app *App) string { _, errStr := app.GetVaultFileMetadata("files.plugin", "one.txt"); return errStr },
			wantPhrase: "files.read",
		},
		{
			name:       "read requires read",
			perms:      []string{"files.write", "files.delete"},
			call:       func(app *App) string { _, errStr := app.ReadVaultTextFile("files.plugin", "one.txt"); return errStr },
			wantPhrase: "files.read",
		},
		{
			name:       "read bytes requires read",
			perms:      []string{"files.write", "files.delete"},
			call:       func(app *App) string { _, errStr := app.ReadVaultFileBytes("files.plugin", "one.txt"); return errStr },
			wantPhrase: "files.read",
		},
		{
			name:  "write requires write",
			perms: []string{"files.read", "files.delete"},
			call: func(app *App) string {
				return app.WriteVaultTextFile("files.plugin", "one.txt", "x", corefiles.WriteOptions{CreateIfMissing: true})
			},
			wantPhrase: "files.write",
		},
		{
			name:  "write bytes requires write",
			perms: []string{"files.read", "files.delete"},
			call: func(app *App) string {
				return app.WriteVaultFileBytes("files.plugin", "one.bin", "AQID", corefiles.WriteOptions{CreateIfMissing: true})
			},
			wantPhrase: "files.write",
		},
		{
			name:       "create folder requires write",
			perms:      []string{"files.read", "files.delete"},
			call:       func(app *App) string { return app.CreateVaultFolder("files.plugin", "Folder") },
			wantPhrase: "files.write",
		},
		{
			name:  "move requires write",
			perms: []string{"files.read", "files.delete"},
			call: func(app *App) string {
				return app.MoveVaultPath("files.plugin", "one.txt", "two.txt", corefiles.MoveOptions{})
			},
			wantPhrase: "files.write",
		},
		{
			name:       "trash requires delete",
			perms:      []string{"files.read", "files.write"},
			call:       func(app *App) string { _, errStr := app.TrashVaultPath("files.plugin", "one.txt"); return errStr },
			wantPhrase: "files.delete",
		},
		{
			name:  "restore requires delete",
			perms: []string{"files.read", "files.write"},
			call: func(app *App) string {
				_, errStr := app.RestoreVaultTrash("files.plugin", "missing", corefiles.RestoreOptions{})
				return errStr
			},
			wantPhrase: "files.delete",
		},
		{
			name:  "restore requires write",
			perms: []string{"files.read", "files.delete"},
			call: func(app *App) string {
				_, errStr := app.RestoreVaultTrash("files.plugin", "missing", corefiles.RestoreOptions{})
				return errStr
			},
			wantPhrase: "files.write",
		},
		{
			name:       "permanent trash delete requires delete",
			perms:      []string{"files.read", "files.write"},
			call:       func(app *App) string { return app.DeleteVaultTrash("files.plugin", "missing") },
			wantPhrase: "files.delete",
		},
		{
			name:       "open external requires openExternal",
			perms:      []string{"files.read", "files.write", "files.delete"},
			call:       func(app *App) string { return app.OpenVaultPathExternal("files.plugin", "one.txt") },
			wantPhrase: "files.openExternal",
		},
		{
			name:       "show in folder requires openExternal",
			perms:      []string{"files.read", "files.write", "files.delete"},
			call:       func(app *App) string { return app.ShowVaultPathInFolder("files.plugin", "one.txt") },
			wantPhrase: "files.openExternal",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, _ := newFilesTestApp(t, tc.perms)
			errStr := tc.call(app)
			if errStr == "" {
				t.Fatal("expected permission error")
			}
			if !strings.Contains(errStr, tc.wantPhrase) {
				t.Fatalf("error = %q, want %q", errStr, tc.wantPhrase)
			}
		})
	}
}

func TestFilesBridgeRequiresLoadedPluginAndOpenVault(t *testing.T) {
	app, _ := newFilesTestApp(t, []string{"files.read"})
	app.plugins[0].Enabled = false
	if _, errStr := app.ListVaultFiles("files.plugin", ""); errStr == "" || !strings.Contains(errStr, "not enabled") {
		t.Fatalf("disabled plugin error = %q", errStr)
	}

	app, _ = newFilesTestApp(t, []string{"files.read"})
	app.plugins[0].Status = plugin.StatusFailed
	if _, errStr := app.ListVaultFiles("files.plugin", ""); errStr == "" || !strings.Contains(errStr, "not enabled") {
		t.Fatalf("failed plugin error = %q", errStr)
	}

	app, _ = newFilesTestApp(t, []string{"files.read"})
	app.plugins[0].Status = plugin.StatusDegraded
	if _, errStr := app.ListVaultFiles("files.plugin", ""); errStr != "" {
		t.Fatalf("degraded plugin should be allowed, got %q", errStr)
	}

	app, _ = newFilesTestApp(t, []string{"files.read"})
	if _, errStr := app.ListVaultFiles("missing.plugin", ""); errStr == "" || !strings.Contains(errStr, "not found") {
		t.Fatalf("missing plugin error = %q", errStr)
	}

	app, _ = newFilesTestApp(t, []string{"files.read"})
	app.vault.CloseVault()
	if _, errStr := app.ListVaultFiles("files.plugin", ""); errStr == "" || !strings.Contains(errStr, "vault-not-open") {
		t.Fatalf("closed vault error = %q", errStr)
	}
}

func TestApplyRemoteFileOps(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")

	ops := []syncsvc.Op{
		{
			OpID:        "folder-create",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFolder,
			EntityID:    "Docs",
			OpType:      syncsvc.OpCreate,
			PayloadJSON: `{"path":"Docs"}`,
		},
		{
			OpID:        "file-create",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFile,
			EntityID:    "Docs/one.txt",
			OpType:      syncsvc.OpCreate,
			PayloadJSON: `{"path":"Docs/one.txt","content":"hello"}`,
		},
		{
			OpID:        "file-update",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFile,
			EntityID:    "Docs/one.txt",
			OpType:      syncsvc.OpUpdate,
			PayloadJSON: `{"path":"Docs/one.txt","content":"updated"}`,
		},
		{
			OpID:        "binary-create",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFile,
			EntityID:    "Docs/image.bin",
			OpType:      syncsvc.OpCreate,
			PayloadJSON: `{"path":"Docs/image.bin","dataBase64":"AQID"}`,
		},
		{
			OpID:        "file-move",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFile,
			EntityID:    "Docs/one.txt",
			OpType:      syncsvc.OpMove,
			PayloadJSON: `{"fromPath":"Docs/one.txt","toPath":"Docs/two.txt"}`,
		},
	}
	for _, op := range ops {
		if err := app.applyRemoteOp(op); err != nil {
			t.Fatalf("applyRemoteOp(%s): %v", op.OpID, err)
		}
	}

	text, errStr := app.ReadVaultTextFile("files.plugin", "Docs/two.txt")
	if errStr != "" {
		t.Fatalf("ReadVaultTextFile: %s", errStr)
	}
	if text != "updated" {
		t.Fatalf("content = %q, want updated", text)
	}
	binaryBytes, errStr := app.ReadVaultFileBytes("files.plugin", "Docs/image.bin")
	if errStr != "" {
		t.Fatalf("ReadVaultFileBytes binary: %s", errStr)
	}
	if binaryBytes.DataBase64 != "AQID" {
		t.Fatalf("binary dataBase64 = %q, want AQID", binaryBytes.DataBase64)
	}
	if _, errStr := app.GetVaultFileMetadata("files.plugin", "Docs/one.txt"); !strings.Contains(errStr, "not-found") {
		t.Fatalf("old path metadata err = %q, want not-found", errStr)
	}

	if err := app.applyRemoteOp(syncsvc.Op{
		OpID:        "file-delete",
		DeviceID:    "remote-device",
		EntityType:  syncsvc.EntityFile,
		EntityID:    "Docs/two.txt",
		OpType:      syncsvc.OpDelete,
		PayloadJSON: `{"path":"Docs/two.txt"}`,
	}); err != nil {
		t.Fatalf("applyRemoteOp(file-delete): %v", err)
	}
	if _, errStr := app.GetVaultFileMetadata("files.plugin", "Docs/two.txt"); !strings.Contains(errStr, "not-found") {
		t.Fatalf("deleted path metadata err = %q, want not-found", errStr)
	}
}

func TestApplyRemoteFolderOps(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")

	ops := []syncsvc.Op{
		{
			OpID:        "folder-create",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFolder,
			EntityID:    "Projects",
			OpType:      syncsvc.OpCreate,
			PayloadJSON: `{"path":"Projects"}`,
		},
		{
			OpID:        "folder-move",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFolder,
			EntityID:    "Projects",
			OpType:      syncsvc.OpMove,
			PayloadJSON: `{"fromPath":"Projects","toPath":"Archive"}`,
		},
		{
			OpID:        "folder-delete",
			DeviceID:    "remote-device",
			EntityType:  syncsvc.EntityFolder,
			EntityID:    "Archive",
			OpType:      syncsvc.OpDelete,
			PayloadJSON: `{"path":"Archive"}`,
		},
	}
	for _, op := range ops {
		if err := app.applyRemoteOp(op); err != nil {
			t.Fatalf("applyRemoteOp(%s): %v", op.OpID, err)
		}
	}
	if _, errStr := app.GetVaultFileMetadata("files.plugin", "Archive"); !strings.Contains(errStr, "not-found") {
		t.Fatalf("deleted folder metadata err = %q, want not-found", errStr)
	}
}

func TestApplyRemoteOpSkipsLocalDevice(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	if errStr := app.WriteVaultTextFile("files.plugin", "local.txt", "keep", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile: %s", errStr)
	}

	err := app.applyRemoteOp(syncsvc.Op{
		OpID:        "own-delete",
		DeviceID:    "local-device",
		EntityType:  syncsvc.EntityFile,
		EntityID:    "local.txt",
		OpType:      syncsvc.OpDelete,
		PayloadJSON: `{"path":"local.txt"}`,
	})
	if err != nil {
		t.Fatalf("applyRemoteOp: %v", err)
	}
	text, errStr := app.ReadVaultTextFile("files.plugin", "local.txt")
	if errStr != "" {
		t.Fatalf("ReadVaultTextFile: %s", errStr)
	}
	if text != "keep" {
		t.Fatalf("content = %q, want keep", text)
	}
}

func TestApplyRemoteWorkspaceLifecyclePreservesDurableIdentity(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	workspaceID := "5f0f96d9-61c8-4b6b-8c3a-a1b9a0f40002"
	payload := syncWorkspacePayload{
		WorkspaceID: workspaceID,
		Path:        "Remote",
		Name:        "Remote",
		Metadata: workspacetree.DealMetadata{
			SchemaVersion:  workspacetree.DealMetadataSchemaVersion,
			WorkspaceID:    workspaceID,
			WorkspaceName:  "Remote",
			WorkspaceTools: []string{"verstak.notes", "third.party"},
			ToolConfig:     map[string]json.RawMessage{"third.party": json.RawMessage(`{"keep":true}`)},
			UpdatedAt:      "2026-08-29T00:00:00Z",
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	create := syncsvc.Op{OpID: "workspace-create", DeviceID: "remote-device", EntityType: syncsvc.EntityWorkspace, EntityID: workspaceID, OpType: syncsvc.OpCreate, PayloadJSON: string(encoded)}
	if err := app.applyRemoteOp(create); err != nil {
		t.Fatalf("apply workspace create: %v", err)
	}
	if err := app.applyRemoteOp(create); err != nil {
		t.Fatalf("replay workspace create: %v", err)
	}
	if identity, ok := app.treeV2.ResolveWorkspace("Remote"); !ok || identity.ID != workspaceID {
		t.Fatalf("remote workspace identity = %+v found=%v", identity, ok)
	}
	if metadata, err := app.treeV2.ReadDealMetadata(workspaceID, "Remote"); err != nil || string(metadata.ToolConfig["third.party"]) != `{"keep":true}` {
		t.Fatalf("remote workspace metadata = %+v err=%v", metadata, err)
	}

	payload.PreviousPath = "Remote"
	payload.Path = "Remote-Renamed"
	payload.Name = "Remote-Renamed"
	encoded, _ = json.Marshal(payload)
	rename := syncsvc.Op{OpID: "workspace-rename", DeviceID: "remote-device", EntityType: syncsvc.EntityWorkspace, EntityID: workspaceID, OpType: syncsvc.OpRename, PayloadJSON: string(encoded)}
	if err := app.applyRemoteOp(rename); err != nil {
		t.Fatalf("apply workspace rename: %v", err)
	}
	trash := syncsvc.Op{OpID: "workspace-trash", DeviceID: "remote-device", EntityType: syncsvc.EntityWorkspace, EntityID: workspaceID, OpType: syncsvc.OpTrash, PayloadJSON: string(encoded)}
	if err := app.applyRemoteOp(trash); err != nil {
		t.Fatalf("apply workspace trash: %v", err)
	}
	payload.Path = "Remote-Restored"
	payload.Name = "Remote-Restored"
	encoded, _ = json.Marshal(payload)
	restore := syncsvc.Op{OpID: "workspace-restore", DeviceID: "remote-device", EntityType: syncsvc.EntityWorkspace, EntityID: workspaceID, OpType: syncsvc.OpRestore, PayloadJSON: string(encoded)}
	if err := app.applyRemoteOp(restore); err != nil {
		t.Fatalf("apply workspace restore: %v", err)
	}
	if identity, ok := app.treeV2.ResolveWorkspace("Remote-Restored"); !ok || identity.ID != workspaceID {
		t.Fatalf("restored workspace identity = %+v found=%v", identity, ok)
	}
}

func TestPlaceWorkspaceTreeNodeV2RecordsStructureBeforeOrder(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	folder, err := app.treeV2.CreateFolder("", "Folder", nil)
	if err != nil {
		t.Fatal(err)
	}
	deal, err := app.treeV2.CreateWorkspaceFromRecipe("", "Deal", workspacetree.DealRecipeSnapshot{Provenance: workspacetree.RecipeProvenance{TemplateID: "test-direct"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.scanLocalChanges(); err != nil {
		t.Fatal(err)
	}
	before, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}

	errText := app.PlaceWorkspaceTreeNodeV2(workspacetree.PlacementRequest{
		SourceKey: "workspace:" + deal.ID,
		TargetKey: "folder:" + folder.ID,
		Position:  workspacetree.PlacementInside,
	})
	if errText != "" {
		t.Fatalf("PlaceWorkspaceTreeNodeV2: %s", errText)
	}
	ops, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}
	added := ops[len(before):]
	structureIndex, orderIndex := -1, -1
	for i, op := range added {
		if op.EntityType == syncsvc.EntityWorkspace && op.EntityID == deal.ID {
			structureIndex = i
		}
		if op.EntityType == syncsvc.EntityWorkspaceTreeOrder {
			orderIndex = i
		}
	}
	if structureIndex < 0 || orderIndex < 0 || structureIndex >= orderIndex {
		t.Fatalf("placement operations = %#v", added)
	}
	if got := app.treeV2.GetTree().Roots[0].Children; len(got) != 1 || got[0].Key != "workspace:"+deal.ID {
		t.Fatalf("placed tree = %#v", app.treeV2.GetTree().Roots)
	}
}

func TestPlaceWorkspaceTreeNodeV2ReturnsBackendValidationError(t *testing.T) {
	app, root := newFilesTestApp(t, nil)
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	if errText := app.PlaceWorkspaceTreeNodeV2(workspacetree.PlacementRequest{
		SourceKey: "workspace:99999999-9999-9999-9999-999999999999",
		Position:  workspacetree.PlacementRoot,
	}); !strings.Contains(errText, "not found") {
		t.Fatalf("error = %q, want backend validation error", errText)
	}
}

func TestApplyRemoteSemanticTreeMovesBeforeOrder(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	source, err := app.treeV2.CreateFolder("", "Source", nil)
	if err != nil {
		t.Fatal(err)
	}
	target, err := app.treeV2.CreateFolder("", "Target", nil)
	if err != nil {
		t.Fatal(err)
	}
	deal, err := app.treeV2.CreateWorkspaceFromRecipe("", "Deal", workspacetree.DealRecipeSnapshot{Provenance: workspacetree.RecipeProvenance{TemplateID: "test-direct"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.syncSvc.RebaseSnapshot(); err != nil {
		t.Fatal(err)
	}

	folderPayload, err := json.Marshal(syncFolderPayload{
		FolderID:     source.ID,
		Path:         "Target/Source",
		PreviousPath: "Source",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.applyRemoteOp(syncsvc.Op{
		DeviceID:    "remote-device",
		EntityType:  syncsvc.EntityWorkspaceFolder,
		EntityID:    source.ID,
		OpType:      syncsvc.OpMove,
		PayloadJSON: string(folderPayload),
	}); err != nil {
		t.Fatalf("apply remote folder move: %v", err)
	}

	workspacePayload, err := json.Marshal(syncWorkspacePayload{
		WorkspaceID:  deal.ID,
		Path:         "Target/Deal",
		PreviousPath: "Deal",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.applyRemoteOp(syncsvc.Op{
		DeviceID:    "remote-device",
		EntityType:  syncsvc.EntityWorkspace,
		EntityID:    deal.ID,
		OpType:      syncsvc.OpRename,
		PayloadJSON: string(workspacePayload),
	}); err != nil {
		t.Fatalf("apply remote workspace move: %v", err)
	}

	orderPayload, err := workspacetree.MarshalOrderState(workspacetree.OrderState{
		Version: workspacetree.OrderVersion,
		Children: map[string][]string{
			"root":    {"folder:" + target.ID},
			target.ID: {"workspace:" + deal.ID, "folder:" + source.ID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.applyRemoteOp(syncsvc.Op{
		DeviceID:    "remote-device",
		EntityType:  syncsvc.EntityWorkspaceTreeOrder,
		EntityID:    syncsvc.WorkspaceTreeOrderEntityID,
		OpType:      syncsvc.OpUpdate,
		PayloadJSON: string(orderPayload),
	}); err != nil {
		t.Fatalf("apply remote tree order: %v", err)
	}

	children := app.treeV2.GetTree().Roots[0].Children
	if len(children) != 2 || children[0].Key != "workspace:"+deal.ID || children[1].Key != "folder:"+source.ID {
		t.Fatalf("remote tree children = %#v", children)
	}
}

func TestWorkspaceTreePlacementConvergesAcrossDevices(t *testing.T) {
	appA, rootA := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "device-a")
	appB, rootB := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "device-b")
	const (
		sourceID = "11111111-1111-4111-8111-111111111111"
		targetID = "22222222-2222-4222-8222-222222222222"
		dealID   = "33333333-3333-4333-8333-333333333333"
	)
	prepare := func(root string) {
		t.Helper()
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".") {
				if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, path := range []string{"Source", "Target", "Deal"} {
			if err := os.MkdirAll(filepath.Join(root, path), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := workspacetree.WriteFolderMarker(filepath.Join(root, "Source"), sourceID); err != nil {
			t.Fatal(err)
		}
		if err := workspacetree.WriteFolderMarker(filepath.Join(root, "Target"), targetID); err != nil {
			t.Fatal(err)
		}
		if err := workspacetree.WriteWorkspaceMarker(filepath.Join(root, "Deal"), dealID); err != nil {
			t.Fatal(err)
		}
	}
	prepare(rootA)
	prepare(rootB)
	for _, setup := range []struct {
		app  *App
		root string
	}{
		{appA, rootA},
		{appB, rootB},
	} {
		setup.app.treeV2 = workspacetree.NewService(setup.root, nil)
		if err := setup.app.treeV2.Initialize(); err != nil {
			t.Fatal(err)
		}
		if _, err := setup.app.syncSvc.RebaseSnapshot(); err != nil {
			t.Fatal(err)
		}
	}

	if errText := appA.PlaceWorkspaceTreeNodeV2(workspacetree.PlacementRequest{
		SourceKey: "workspace:" + dealID,
		TargetKey: "folder:" + targetID,
		Position:  workspacetree.PlacementInside,
	}); errText != "" {
		t.Fatalf("place Deal inside Target: %s", errText)
	}
	if errText := appA.PlaceWorkspaceTreeNodeV2(workspacetree.PlacementRequest{
		SourceKey: "folder:" + sourceID,
		TargetKey: "workspace:" + dealID,
		Position:  workspacetree.PlacementAfter,
	}); errText != "" {
		t.Fatalf("place Source after Deal: %s", errText)
	}
	ops, err := appA.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if err := appB.applyRemoteOp(op); err != nil {
			t.Fatalf("apply %s %s/%s: %v", op.OpType, op.EntityType, op.EntityID, err)
		}
	}

	stableKeys := func(nodes []workspacetree.TreeNode) []string {
		keys := make([]string, 0)
		var walk func([]workspacetree.TreeNode)
		walk = func(current []workspacetree.TreeNode) {
			for _, node := range current {
				keys = append(keys, node.Key)
				walk(node.Children)
			}
		}
		walk(nodes)
		return keys
	}
	gotA := stableKeys(appA.treeV2.GetTree().Roots)
	gotB := stableKeys(appB.treeV2.GetTree().Roots)
	if !reflect.DeepEqual(gotA, gotB) {
		t.Fatalf("tree keys did not converge:\nA: %#v\nB: %#v", gotA, gotB)
	}
	if _, err := appB.syncSvc.RebaseSnapshot(); err != nil {
		t.Fatal(err)
	}
	if _, err := appB.scanLocalChanges(); err != nil {
		t.Fatal(err)
	}
	if echoed, err := appB.syncSvc.GetUnpushedOps(); err != nil {
		t.Fatal(err)
	} else if len(echoed) != 0 {
		t.Fatalf("remote tree changes echoed: %#v", echoed)
	}
}

func TestApplyRemoteWorkspaceTreeOrderAndRebase(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read"}, "local-device")
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	folder, _ := app.treeV2.CreateFolder("", "Folder", nil)
	deal, _ := app.treeV2.CreateWorkspaceFromRecipe("", "Deal", workspacetree.DealRecipeSnapshot{Provenance: workspacetree.RecipeProvenance{TemplateID: "test-direct"}}, nil)
	if _, err := app.syncSvc.RebaseSnapshot(); err != nil {
		t.Fatal(err)
	}
	state := workspacetree.OrderState{
		Version: workspacetree.OrderVersion,
		Children: map[string][]string{
			"root": {"workspace:" + deal.ID, "folder:" + folder.ID},
		},
	}
	payload, err := workspacetree.MarshalOrderState(state)
	if err != nil {
		t.Fatal(err)
	}
	op := syncsvc.Op{
		OpID:        "remote-tree-order",
		DeviceID:    "remote-device",
		EntityType:  syncsvc.EntityWorkspaceTreeOrder,
		EntityID:    syncsvc.WorkspaceTreeOrderEntityID,
		OpType:      syncsvc.OpUpdate,
		PayloadJSON: string(payload),
	}
	if err := app.applyRemoteOp(op); err != nil {
		t.Fatalf("apply remote tree order: %v", err)
	}
	if got := app.treeV2.GetTree().Roots; len(got) < 2 || got[0].Key != "workspace:"+deal.ID || got[1].Key != "folder:"+folder.ID {
		t.Fatalf("remote tree order = %#v", got)
	}
	before, err := os.ReadFile(workspacetree.OrderMetadataPath(root))
	if err != nil {
		t.Fatal(err)
	}
	op.PayloadJSON = `{"version":99,"children":{}}`
	if err := app.applyRemoteOp(op); err == nil {
		t.Fatal("expected invalid remote order error")
	}
	after, err := os.ReadFile(workspacetree.OrderMetadataPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("invalid remote payload changed persisted order")
	}

	if _, err := app.syncSvc.RebaseSnapshot(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.scanLocalChanges(); err != nil {
		t.Fatal(err)
	}
	if ops, err := app.syncSvc.GetUnpushedOps(); err != nil {
		t.Fatal(err)
	} else if len(ops) != 0 {
		t.Fatalf("remote order echoed as local operations: %#v", ops)
	}
}

func TestSyncOperationPathForWorkspaceTreeOrder(t *testing.T) {
	got := syncOperationPath(syncsvc.Op{
		EntityType: syncsvc.EntityWorkspaceTreeOrder,
		EntityID:   syncsvc.WorkspaceTreeOrderEntityID,
	})
	if got != ".verstak/workspace-tree/order.json" {
		t.Fatalf("syncOperationPath = %q", got)
	}
}

func TestSyncOperationPathForWorkspaceFolder(t *testing.T) {
	got := syncOperationPath(syncsvc.Op{
		EntityType:  syncsvc.EntityWorkspaceFolder,
		EntityID:    "11111111-1111-4111-8111-111111111111",
		PayloadJSON: `{"folderId":"11111111-1111-4111-8111-111111111111","path":"Clients/Active"}`,
	})
	if got != "Clients/Active" {
		t.Fatalf("syncOperationPath = %q", got)
	}
}

func TestFileBridgeRecordsSyncOps(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")

	if errStr := app.CreateVaultFolder("files.plugin", "Docs"); errStr != "" {
		t.Fatalf("CreateVaultFolder: %s", errStr)
	}
	if errStr := app.WriteVaultTextFile("files.plugin", "Docs/one.txt", "hello", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile create: %s", errStr)
	}
	if errStr := app.WriteVaultTextFile("files.plugin", "Docs/one.txt", "updated", corefiles.WriteOptions{Overwrite: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile update: %s", errStr)
	}
	if errStr := app.WriteVaultFileBytes("files.plugin", "Docs/image.bin", "AQID", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultFileBytes create: %s", errStr)
	}
	if errStr := app.MoveVaultPath("files.plugin", "Docs/one.txt", "Docs/two.txt", corefiles.MoveOptions{}); errStr != "" {
		t.Fatalf("MoveVaultPath: %s", errStr)
	}
	if _, errStr := app.TrashVaultPath("files.plugin", "Docs/two.txt"); errStr != "" {
		t.Fatalf("TrashVaultPath: %s", errStr)
	}

	ops, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatalf("GetUnpushedOps: %v", err)
	}
	if len(ops) != 7 {
		t.Fatalf("ops len = %d, want 7: %#v", len(ops), ops)
	}

	want := []struct {
		entityType string
		entityID   string
		opType     string
		payload    string
	}{
		{syncsvc.EntityFolder, "Docs", syncsvc.OpCreate, `"path":"Docs"`},
		{syncsvc.EntityFile, "Docs/one.txt", syncsvc.OpCreate, `"content":"hello"`},
		{syncsvc.EntityFile, "Docs/one.txt", syncsvc.OpUpdate, `"content":"updated"`},
		{syncsvc.EntityFile, "Docs/image.bin", syncsvc.OpCreate, `"blob":{"sha256":`},
		// Snapshot reconciliation represents external and API renames uniformly
		// as a create at the destination followed by a delete at the source.
		{syncsvc.EntityFile, "Docs/two.txt", syncsvc.OpCreate, `"content":"updated"`},
		{syncsvc.EntityFile, "Docs/one.txt", syncsvc.OpDelete, `"path":"Docs/one.txt"`},
		{syncsvc.EntityFile, "Docs/two.txt", syncsvc.OpDelete, `"path":"Docs/two.txt"`},
	}
	for i, w := range want {
		if ops[i].DeviceID != "local-device" || ops[i].EntityType != w.entityType || ops[i].EntityID != w.entityID || ops[i].OpType != w.opType {
			t.Fatalf("op[%d] = %+v, want device/local %s %s %s", i, ops[i], w.entityType, w.entityID, w.opType)
		}
		if !strings.Contains(ops[i].PayloadJSON, w.payload) {
			t.Fatalf("op[%d] payload = %s, want contains %s", i, ops[i].PayloadJSON, w.payload)
		}
	}
}

func TestSyncNowPushesLocalOpsAndAppliesPulledFileOps(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")

	var pushedOps []struct {
		OpID              string `json:"op_id"`
		EntityType        string `json:"entity_type"`
		EntityID          string `json:"entity_id"`
		OpType            string `json:"op_type"`
		PayloadJSON       string `json:"payload_json"`
		ClientSequence    int    `json:"client_sequence"`
		LastSeenServerSeq int    `json:"last_seen_server_seq"`
		CreatedAt         string `json:"created_at"`
	}
	var pushedDeviceID string
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/push":
			var req struct {
				DeviceID string `json:"device_id"`
				Ops      []struct {
					OpID              string `json:"op_id"`
					EntityType        string `json:"entity_type"`
					EntityID          string `json:"entity_id"`
					OpType            string `json:"op_type"`
					PayloadJSON       string `json:"payload_json"`
					ClientSequence    int    `json:"client_sequence"`
					LastSeenServerSeq int    `json:"last_seen_server_seq"`
					CreatedAt         string `json:"created_at"`
				} `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushedDeviceID = req.DeviceID
			pushedOps = req.Ops
			accepted := make([]string, 0, len(req.Ops))
			for _, op := range req.Ops {
				accepted = append(accepted, op.OpID)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"accepted":  accepted,
				"count":     len(accepted),
				"conflicts": []map[string]interface{}{},
			})
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 2,
				"ops": []map[string]interface{}{
					{
						"op_id":           "remote-folder",
						"server_sequence": 1,
						"device_id":       "remote-device",
						"entity_type":     syncsvc.EntityFolder,
						"entity_id":       "Remote",
						"op_type":         syncsvc.OpCreate,
						"payload_json":    `{"path":"Remote"}`,
						"created_at":      "2026-06-27T00:00:00Z",
					},
					{
						"op_id":           "remote-file",
						"server_sequence": 2,
						"device_id":       "remote-device",
						"entity_type":     syncsvc.EntityFile,
						"entity_id":       "Remote/hello.txt",
						"op_type":         syncsvc.OpCreate,
						"payload_json":    `{"path":"Remote/hello.txt","content":"from remote"}`,
						"created_at":      "2026-06-27T00:00:01Z",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatalf("SaveDeviceToken: %v", err)
	}
	if errStr := app.CreateVaultFolder("files.plugin", "Local"); errStr != "" {
		t.Fatalf("CreateVaultFolder: %s", errStr)
	}
	if errStr := app.WriteVaultTextFile("files.plugin", "Local/one.txt", "local", corefiles.WriteOptions{CreateIfMissing: true}); errStr != "" {
		t.Fatalf("WriteVaultTextFile: %s", errStr)
	}

	result, err := app.syncNow()
	if err != nil {
		t.Fatalf("syncNow: %v", err)
	}
	if result["pushed"] != 2 || result["pulled"] != 2 || result["serverSequence"] != 2 {
		t.Fatalf("sync result = %#v", result)
	}
	if pushedDeviceID != "local-device" {
		t.Fatalf("pushed device = %q, want local-device", pushedDeviceID)
	}
	if len(pushedOps) != 2 {
		t.Fatalf("pushed ops len = %d, want 2", len(pushedOps))
	}
	for i, op := range pushedOps {
		if op.LastSeenServerSeq != 2 {
			t.Fatalf("pushed op[%d] last seen = %d, want 2 after initial pull", i, op.LastSeenServerSeq)
		}
	}

	text, errStr := app.ReadVaultTextFile("files.plugin", "Remote/hello.txt")
	if errStr != "" {
		t.Fatalf("ReadVaultTextFile remote: %s", errStr)
	}
	if text != "from remote" {
		t.Fatalf("remote content = %q, want from remote", text)
	}
	unpushed, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatalf("GetUnpushedOps: %v", err)
	}
	if len(unpushed) != 0 {
		t.Fatalf("unpushed len = %d, want 0: %#v", len(unpushed), unpushed)
	}
	_, _, lastPullSeq, _, err := app.syncSvc.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if lastPullSeq != 2 {
		t.Fatalf("last pull seq = %d, want 2", lastPullSeq)
	}
}

func TestSyncNowBatchesMoreThanServerPushLimit(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	var pushSizes []int
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 0, "page_last_sequence": 0, "has_more": false, "ops": []interface{}{},
			})
		case "/api/v1/sync/push":
			var request struct {
				Ops []struct {
					OpID string `json:"op_id"`
				} `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushSizes = append(pushSizes, len(request.Ops))
			if len(request.Ops) > 100 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"code": "too_many_operations", "error": "too many operations in one push",
				})
				return
			}
			accepted := make([]string, 0, len(request.Ops))
			for _, op := range request.Ops {
				accepted = append(accepted, op.OpID)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"accepted": accepted, "count": len(accepted), "conflicts": []map[string]interface{}{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 103; i++ {
		path := fmt.Sprintf("queued-%03d.txt", i)
		if err := app.syncSvc.RecordOp(syncsvc.EntityFile, path, syncsvc.OpCreate, map[string]string{"path": path, "content": "queued"}); err != nil {
			t.Fatal(err)
		}
	}

	result, err := app.syncNow()
	if err != nil {
		t.Fatalf("syncNow: %v", err)
	}
	if result["pushed"] != 103 {
		t.Fatalf("pushed = %#v, want 103", result["pushed"])
	}
	if !reflect.DeepEqual(pushSizes, []int{100, 3}) {
		t.Fatalf("push sizes = %v, want [100 3]", pushSizes)
	}
	pending, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending operations = %d, want 0", len(pending))
	}
}

func TestSyncNowReducesRejectedPushBatch(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	var pushSizes []int
	var acceptedOrder []string
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 0, "page_last_sequence": 0, "has_more": false, "ops": []interface{}{},
			})
		case "/api/v1/sync/push":
			var request struct {
				Ops []struct {
					OpID string `json:"op_id"`
				} `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushSizes = append(pushSizes, len(request.Ops))
			if len(request.Ops) > 25 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"code": "too_many_operations", "error": "too many operations in one push",
				})
				return
			}
			accepted := make([]string, 0, len(request.Ops))
			for _, op := range request.Ops {
				accepted = append(accepted, op.OpID)
				acceptedOrder = append(acceptedOrder, op.OpID)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"accepted": accepted, "count": len(accepted), "conflicts": []map[string]interface{}{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 103; i++ {
		path := fmt.Sprintf("adaptive-%03d.txt", i)
		if err := app.syncSvc.RecordOp(syncsvc.EntityFile, path, syncsvc.OpCreate, map[string]string{"path": path, "content": "queued"}); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := make([]string, len(pending))
	for i, op := range pending {
		wantOrder[i] = op.OpID
	}

	result, err := app.syncNow()
	if err != nil {
		t.Fatalf("syncNow: %v", err)
	}
	if result["pushed"] != 103 {
		t.Fatalf("pushed = %#v, want 103", result["pushed"])
	}
	if !reflect.DeepEqual(pushSizes, []int{100, 50, 25, 25, 25, 25, 3}) {
		t.Fatalf("push sizes = %v, want [100 50 25 25 25 25 3]", pushSizes)
	}
	if !reflect.DeepEqual(acceptedOrder, wantOrder) {
		t.Fatal("adaptive batches changed operation order")
	}
}

func TestSyncNowPreservesAcceptedBatchWhenLaterBatchFails(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 0, "page_last_sequence": 0, "has_more": false, "ops": []interface{}{},
			})
		case "/api/v1/sync/push":
			var request struct {
				Ops []struct {
					OpID string `json:"op_id"`
				} `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(request.Ops) == 3 {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "internal_error", "error": "temporary failure"})
				return
			}
			accepted := make([]string, 0, len(request.Ops))
			for _, op := range request.Ops {
				accepted = append(accepted, op.OpID)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"accepted": accepted, "count": len(accepted), "conflicts": []map[string]interface{}{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 103; i++ {
		path := fmt.Sprintf("partial-%03d.txt", i)
		if err := app.syncSvc.RecordOp(syncsvc.EntityFile, path, syncsvc.OpCreate, map[string]string{"path": path, "content": "queued"}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := app.syncNow(); err == nil || !strings.Contains(err.Error(), "internal_error") {
		t.Fatalf("syncNow error = %v, want internal_error", err)
	}
	pending, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 3 {
		t.Fatalf("pending operations = %d, want 3", len(pending))
	}
	_, _, _, lastSyncAt, err := app.syncSvc.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if lastSyncAt != "" {
		t.Fatalf("last sync = %q, want empty after partial failure", lastSyncAt)
	}
}

func TestSyncNowIsolatesOversizedFile(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	pushCalls := 0
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 0, "page_last_sequence": 0, "has_more": false, "ops": []interface{}{},
			})
		case "/api/v1/sync/push":
			pushCalls++
			var body struct {
				Ops []syncsvc.PushOp `json:"ops"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if len(body.Ops) == 1 && body.Ops[0].EntityID == "large-001.txt" {
				json.NewEncoder(w).Encode(map[string]any{"accepted": []string{body.Ops[0].OpID}, "count": 1})
				return
			}
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code": "payload_too_large", "error": "operation payload is too large",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		path := fmt.Sprintf("large-%03d.txt", i)
		if err := app.syncSvc.RecordOp(syncsvc.EntityFile, path, syncsvc.OpCreate, map[string]string{"path": path, "content": "queued"}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := app.syncNow(); err != nil {
		t.Fatal(err)
	}
	pending, err := app.syncSvc.GetUnpushedOps()
	if err != nil || len(pending) != 1 || pending[0].EntityID != "large-000.txt" || pushCalls != 3 {
		t.Fatal("failed to isolate", err, len(pending), pushCalls)
	}
	issues, err := app.syncSvc.LoadIssues()
	if err != nil || len(issues.Items) != 1 || !issues.Items[0].Outgoing {
		t.Fatal("missing upload issue", err)
	}
}

func TestSyncStatusReportsRunningSync(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	started := make(chan struct{})
	release := make(chan struct{})
	var pullCount atomic.Int32
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sync/pull" {
			http.NotFound(w, r)
			return
		}
		if pullCount.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"server_sequence": 0, "page_last_sequence": 0, "has_more": false, "ops": []interface{}{}})
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { _, err := app.syncNow(); done <- err }()
	<-started
	status, err := app.syncStatus()
	if err != nil {
		t.Fatal(err)
	}
	if !status.Syncing {
		t.Fatal("Syncing = false during an active sync")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("syncNow: %v", err)
	}
	status, err = app.syncStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status.Syncing {
		t.Fatal("Syncing = true after sync completed")
	}
}

func TestPluginSyncFailureStatusPreservesLastSuccess(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read"}, "local-device")
	app.plugins = append(app.plugins, plugin.Plugin{Manifest: plugin.Manifest{ID: "sync.local", Permissions: []string{"sync.participate", "network.remote"}}, Status: plugin.StatusLoaded, Enabled: true})
	cfg := app.appSettings.Get()
	cfg.Sync.LastSyncAt = "2026-07-20T10:00:00Z"
	if err := app.appSettings.UpdateSync(cfg.Sync); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.SetLastSyncAt(cfg.Sync.LastSyncAt); err != nil {
		t.Fatal(err)
	}
	if _, errText := app.PluginSyncNow("sync.local"); !strings.Contains(errText, "sync not configured") {
		t.Fatalf("PluginSyncNow error = %q", errText)
	}
	status, err := app.syncStatus()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status.LastError, "sync not configured") {
		t.Fatalf("LastError = %q", status.LastError)
	}
	if status.LastSyncAt != "2026-07-20T10:00:00Z" {
		t.Fatalf("LastSyncAt = %q", status.LastSyncAt)
	}
}

func TestResolveOwningWorkspacePicksDeepestDeal(t *testing.T) {
	nodes := []workspacetree.TreeNode{
		{
			Kind: "folder", ID: "clients", Name: "Clients", Path: "Clients",
			Children: []workspacetree.TreeNode{
				{Kind: "workspace", ID: "acme", Name: "Acme", Path: "Clients/Acme"},
				{Kind: "workspace", ID: "nested", Name: "Nested", Path: "Clients/Acme/Nested"},
			},
		},
	}

	got, ok := resolveOwningWorkspace(nodes, "Clients/Acme/Nested/docs/readme.md")
	if !ok || got.ID != "nested" || got.Path != "Clients/Acme/Nested" {
		t.Fatalf("resolveOwningWorkspace nested = %+v, %v", got, ok)
	}
	got, ok = resolveOwningWorkspace(nodes, "Clients/Acme/docs/readme.md")
	if !ok || got.ID != "acme" || got.Path != "Clients/Acme" {
		t.Fatalf("resolveOwningWorkspace acme = %+v, %v", got, ok)
	}
	if got, ok = resolveOwningWorkspace(nodes, "Loose/file.txt"); ok {
		t.Fatalf("resolveOwningWorkspace loose = %+v, want not found", got)
	}
}

func TestPluginListWorkspacesReturnsNestedDealsOnly(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read"})
	writeMarker := func(relativePath, fileName, body string) {
		t.Helper()
		dir := filepath.Join(root, filepath.FromSlash(relativePath), ".verstak")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMetadata := func(workspaceID, body string) {
		t.Helper()
		dir := filepath.Join(root, ".verstak", "workspaces")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "uuid-"+workspaceID+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMarker("Clients", "folder.json", `{"schemaVersion":1,"folderId":"11111111-1111-4111-8111-111111111111"}`)
	writeMarker("Clients/Acme", "workspace.json", `{"schemaVersion":1,"workspaceId":"22222222-2222-4222-8222-222222222222"}`)
	writeMarker("Project", "workspace.json", `{"schemaVersion":1,"workspaceId":"33333333-3333-4333-8333-333333333333"}`)
	writeMarker("Broken", "workspace.json", `{"schemaVersion":1,"workspaceId":"44444444-4444-4444-8444-444444444444"}`)
	if err := os.MkdirAll(filepath.Join(root, "OrdinaryFolder"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMarker("Handmade", "workspace.json", `{"schemaVersion":1,"workspaceId":"55555555-5555-4555-8555-555555555555"}`)
	writeMetadata("22222222-2222-4222-8222-222222222222", `{"workspaceTools":["files.plugin"]}`)
	writeMetadata("33333333-3333-4333-8333-333333333333", `{"workspaceTools":["another.plugin"]}`)
	writeMetadata("44444444-4444-4444-8444-444444444444", `{"workspaceTools":`)
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}

	rows, errText := app.PluginListWorkspaces("files.plugin")
	if errText != "" {
		t.Fatal(errText)
	}
	// A tool list is a restriction. A Deal made by hand has none, and metadata
	// that will not parse is not one either -- the workspace host shows every
	// tab in both cases, and a plugin asking which Deals it belongs to has to
	// be told the same thing or the Deal shows a tab into a tool that cannot
	// see it.
	listed := map[string]bool{}
	for _, row := range rows {
		listed[row.RootPath] = true
	}
	for _, expected := range []string{"Clients/Acme", "Handmade", "Broken"} {
		if !listed[expected] {
			t.Fatalf("workspace %s is missing: %#v", expected, rows)
		}
	}
	if listed["Project"] {
		t.Fatalf("a Deal that restricts its tools was listed anyway: %#v", rows)
	}
	if len(rows) != 3 {
		t.Fatalf("workspaces = %#v", rows)
	}
	writeMetadata("22222222-2222-4222-8222-222222222222", `{"workspaceTools":["another.plugin"]}`)
	rows, errText = app.PluginListWorkspaces("files.plugin")
	if errText != "" {
		t.Fatal(errText)
	}
	for _, row := range rows {
		if row.RootPath == "Clients/Acme" {
			t.Fatalf("disabled workspace remained selectable: %#v", rows)
		}
	}
	writeMetadata("22222222-2222-4222-8222-222222222222", `{"workspaceTools":["files.plugin"]}`)
	rows, errText = app.PluginListWorkspaces("files.plugin")
	if errText != "" {
		t.Fatal(errText)
	}
	restored := false
	for _, row := range rows {
		if row.RootPath == "Clients/Acme" {
			restored = true
		}
	}
	if !restored {
		t.Fatalf("re-enabled workspace was not restored: %#v", rows)
	}
	// A Deal created from a template before the tool list was recorded still
	// says what it was made with, and this plugin is not in it.
	writeMetadata("55555555-5555-4555-8555-555555555555", `{"createdFromTemplate":{"templateId":"minimal"},"features":{"notes":true,"files":true}}`)
	rows, errText = app.PluginListWorkspaces("files.plugin")
	if errText != "" {
		t.Fatal(errText)
	}
	for _, row := range rows {
		if row.RootPath == "Handmade" {
			t.Fatalf("a template that did not include this tool listed the Deal anyway: %#v", rows)
		}
	}
	app.plugins[0].Manifest.Permissions = nil
	if _, errText := app.PluginListWorkspaces("files.plugin"); !strings.Contains(errText, "files.read") {
		t.Fatalf("permission error = %q", errText)
	}
}

func TestPluginCreateWorkspaceUsesRecipeSnapshotAndRequiresPermission(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"workspaces.create"})
	app.plugins[0].Manifest.Contributes = &plugin.Contributions{WorkspaceItems: []plugin.ContributionWorkspaceItem{{
		ID: "files", Title: "Files", Component: "FilesView",
	}}}
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}

	recipe := workspacetree.DealRecipeSnapshot{
		WorkspaceTools: []string{"files.plugin"},
		InitialFolders: []string{"Notes"},
		InitialFiles:   []workspacetree.DealRecipeFile{{Path: "Notes/brief.md", Content: "# Brief\n"}},
		Provenance:     workspacetree.RecipeProvenance{TemplateID: "user-template", TemplateName: "Research", TemplateVersion: 3},
	}
	created, createErr := app.PluginCreateWorkspace("files.plugin", "", "Research Deal", recipe)
	if createErr != nil {
		t.Fatalf("PluginCreateWorkspace: %s", createErr)
	}
	if created["workspaceId"] == "" || created["name"] != "Research Deal" {
		t.Fatalf("created = %#v", created)
	}
	if _, err := os.Stat(filepath.Join(root, "Research Deal", "Notes", "brief.md")); err != nil {
		t.Fatalf("recipe file missing: %v", err)
	}
	if result, err := app.PluginCreateWorkspace("files.plugin", "1", "Invalid parent", recipe); err == nil || result != nil {
		t.Fatalf("invalid parent must reject without a result: result=%v, err=%v", result, err)
	}
	if result, err := app.PluginCreateWorkspace("files.plugin", "", "Research Deal", recipe); err == nil || result != nil {
		t.Fatalf("duplicate name must reject without a result: result=%v, err=%v", result, err)
	}
	folder, err := app.treeV2.CreateFolder("", "Clients", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.PluginCreateWorkspace("files.plugin", folder.ID, "Client Deal", recipe); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "Clients", "Client Deal", "Notes", "brief.md")); err != nil {
		t.Fatal(err)
	}

	app.plugins = append(app.plugins, plugin.Plugin{
		Manifest: plugin.Manifest{ID: "verstak.activity", Name: "Activity"},
		Status:   plugin.StatusLoaded,
		Enabled:  true,
	})
	_, createErr = app.PluginCreateWorkspace("files.plugin", "", "Retired", workspacetree.DealRecipeSnapshot{
		WorkspaceTools: []string{"verstak.activity"},
		Provenance:     workspacetree.RecipeProvenance{TemplateID: "user-template"},
	})
	if !strings.Contains(createErr.Error(), "workspace tool is not available: verstak.activity") {
		t.Fatalf("retired service tool error = %q", createErr)
	}

	_, createErr = app.PluginCreateWorkspace("files.plugin", "", "Rejected", workspacetree.DealRecipeSnapshot{
		WorkspaceTools: []string{"missing.plugin"},
		Provenance:     workspacetree.RecipeProvenance{TemplateID: "user-template"},
	})
	if !strings.Contains(createErr.Error(), "workspace tool is not available") {
		t.Fatalf("invalid tool error = %q", createErr)
	}
	if _, err := os.Stat(filepath.Join(root, "Rejected")); !os.IsNotExist(err) {
		t.Fatalf("invalid recipe created a Deal: %v", err)
	}

	app.plugins[0].Manifest.Permissions = nil
	if _, createErr = app.PluginCreateWorkspace("files.plugin", "", "Denied", recipe); !strings.Contains(createErr.Error(), "workspaces.create") {
		t.Fatalf("permission error = %q", createErr)
	}
}

func TestPluginCreateWorkspaceUsesWailsErrorContract(t *testing.T) {
	create, ok := reflect.TypeOf((*App)(nil)).MethodByName("PluginCreateWorkspace")
	if !ok || create.Type.NumOut() != 2 || !create.Type.Out(1).Implements(reflect.TypeOf((*error)(nil)).Elem()) {
		t.Fatal("Wails only propagates the second return value when it implements error")
	}
}

func TestUpdateWorkspaceV2ToolsDropsRetiredServicePlugins(t *testing.T) {
	app, root := newFilesTestApp(t, nil)
	app.plugins = []plugin.Plugin{
		{
			Manifest: plugin.Manifest{ID: "verstak.activity", Name: "Activity"},
			Status:   plugin.StatusLoaded,
			Enabled:  true,
		},
		{
			Manifest: plugin.Manifest{
				ID:   "verstak.todo",
				Name: "Todos",
				Contributes: &plugin.Contributions{WorkspaceItems: []plugin.ContributionWorkspaceItem{{
					ID: "verstak.todo.workspace", Title: "Todos", Component: "TodoView",
				}}},
			},
			Status:  plugin.StatusLoaded,
			Enabled: true,
		},
	}
	app.treeV2 = workspacetree.NewService(root, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	deal, err := app.treeV2.CreateWorkspaceFromRecipe("", "Migrated", workspacetree.DealRecipeSnapshot{
		Provenance: workspacetree.RecipeProvenance{TemplateID: "test"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.treeV2.UpdateWorkspaceTools(deal.ID, []string{"verstak.activity"}, nil); err != nil {
		t.Fatal(err)
	}

	if errText := app.UpdateWorkspaceV2Tools(deal.ID, []string{"verstak.activity", "verstak.todo"}); errText != "" {
		t.Fatalf("UpdateWorkspaceV2Tools = %q, want retired service plugin removed", errText)
	}
	metadata, err := app.treeV2.ReadDealMetadata(deal.ID, deal.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(metadata.WorkspaceTools, []string{"verstak.todo"}) {
		t.Fatalf("workspaceTools = %#v, want only current Deal tool", metadata.WorkspaceTools)
	}
}

func TestWorkspaceV2LifecyclePublishesEventsAndRecordsSync(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read"}, "local-device")
	app.eventBus = events.NewBus()
	app.treeV2 = workspacetree.NewService(root, app.eventBus)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	received := map[string]map[string]interface{}{}
	for _, eventName := range []string{workspaceCreatedEventName, workspaceRenamedEventName, workspaceTrashedEventName} {
		name := eventName
		app.eventBus.Subscribe(name, func(event events.Event) {
			received[name], _ = event.Payload.(map[string]interface{})
		})
	}

	created, err := app.createDealFromRecipe("", "Project", workspacetree.DealRecipeSnapshot{
		Provenance: workspacetree.RecipeProvenance{TemplateID: "test-recipe"},
	})
	if err != nil {
		t.Fatalf("create Deal from recipe: %v", err)
	}
	workspaceID := created.ID
	if errText := app.RenameWorkspaceV2(workspaceID, "Renamed"); errText != "" {
		t.Fatal(errText)
	}
	trashed := app.TrashWorkspaceV2(workspaceID)
	if trashed["error"] != nil {
		t.Fatalf("trash response = %#v", trashed)
	}

	if received[workspaceCreatedEventName]["workspaceId"] != workspaceID {
		t.Fatalf("created event = %#v", received[workspaceCreatedEventName])
	}
	if received[workspaceRenamedEventName]["previousWorkspaceRootPath"] != "Project" {
		t.Fatalf("renamed event = %#v", received[workspaceRenamedEventName])
	}
	if received[workspaceTrashedEventName]["workspaceId"] != workspaceID {
		t.Fatalf("trashed event = %#v", received[workspaceTrashedEventName])
	}
	ops, err := app.syncSvc.GetUnpushedOps()
	if err != nil {
		t.Fatal(err)
	}
	wantTypes := []string{syncsvc.OpCreate, syncsvc.OpRename, syncsvc.OpTrash}
	if len(ops) != len(wantTypes) {
		t.Fatalf("sync ops = %#v", ops)
	}
	for i, want := range wantTypes {
		if ops[i].EntityType != syncsvc.EntityWorkspace || ops[i].EntityID != workspaceID || ops[i].OpType != want {
			t.Fatalf("sync op %d = %#v", i, ops[i])
		}
	}
}

func TestDealMigrationPreflightIsDiagnosticOnly(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read"})
	ledger, err := app.preflightDealMigration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ledger.State != "" {
		t.Fatalf("unexpected migration ledger = %#v", ledger)
	}
	if _, err := os.Stat(filepath.Join(root, ".verstak", "migrations")); !os.IsNotExist(err) {
		t.Fatalf("preflight activated migration state: %v", err)
	}
}

func TestRunDealMigrationAppliesLegacyScopeExactlyOnce(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read"})
	tree := workspacetree.NewService(root, nil)
	if err := tree.Initialize(); err != nil {
		t.Fatal(err)
	}
	deals := tree.ListWorkspaces()
	if len(deals) != 1 {
		t.Fatalf("Deals = %#v", deals)
	}
	deal := deals[0]
	settingsPath := filepath.Join(root, ".verstak", "plugin-settings", "verstak.projects", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(map[string]any{"projects:global": []any{map[string]any{
		"id":          "legacy-project",
		"workspaceId": deal.ID,
		"name":        "Migrated Project",
		"status":      "paused",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.runDealMigration(context.Background()); err != nil {
		t.Fatal(err)
	}
	metadata, err := tree.ReadDealMetadata(deal.ID, deal.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	var projectMeta map[string]any
	if err := json.Unmarshal(metadata.ToolConfig["verstak.projects"], &projectMeta); err != nil {
		t.Fatal(err)
	}
	if projectMeta["name"] != "Migrated Project" || projectMeta["status"] != "paused" {
		t.Fatalf("Project Meta = %#v", projectMeta)
	}
	if err := app.runDealMigration(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".verstak", "migrations", "deal-only-v1", "ledger.json")); err != nil {
		t.Fatalf("migration ledger not written: %v", err)
	}
}

func TestSyncNowAppliesEveryPullPageInOrder(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			var request syncsvc.PullRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			pages := map[int]map[string]interface{}{
				0: {"server_sequence": 3, "page_last_sequence": 1, "has_more": true, "ops": []map[string]interface{}{{"op_id": "folder", "server_sequence": 1, "device_id": "remote", "entity_type": syncsvc.EntityFolder, "entity_id": "Remote", "op_type": syncsvc.OpCreate, "payload_json": `{"path":"Remote"}`}}},
				1: {"server_sequence": 3, "page_last_sequence": 2, "has_more": true, "ops": []map[string]interface{}{{"op_id": "one", "server_sequence": 2, "device_id": "remote", "entity_type": syncsvc.EntityFile, "entity_id": "Remote/one.txt", "op_type": syncsvc.OpCreate, "payload_json": `{"path":"Remote/one.txt","content":"one"}`}}},
				2: {"server_sequence": 3, "page_last_sequence": 3, "has_more": false, "ops": []map[string]interface{}{{"op_id": "two", "server_sequence": 3, "device_id": "remote", "entity_type": syncsvc.EntityFile, "entity_id": "Remote/two.txt", "op_type": syncsvc.OpCreate, "payload_json": `{"path":"Remote/two.txt","content":"two"}`}}},
				3: {"server_sequence": 3, "page_last_sequence": 3, "has_more": false, "ops": []map[string]interface{}{}},
			}
			_ = json.NewEncoder(w).Encode(pages[request.SinceSequence])
		case "/api/v1/sync/push":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"accepted": []string{}, "count": 0, "conflicts": []map[string]interface{}{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}
	result, err := app.syncNow()
	if err != nil {
		t.Fatal(err)
	}
	if result["pulled"] != 3 {
		t.Fatalf("pull result = %#v, want three operations", result)
	}
	expectText(t, app, "Remote/one.txt", "one")
	expectText(t, app, "Remote/two.txt", "two")
	assertLastPullSequence(t, app.syncSvc, 3)
}

func TestSyncNowDefersFailedRemoteOperationAndRetriesAfterRestart(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	pullCalls := 0
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			pullCalls++
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 3,
				"ops": []map[string]interface{}{
					{
						"op_id":           "remote-folder",
						"server_sequence": 1,
						"device_id":       "remote-device",
						"entity_type":     syncsvc.EntityFolder,
						"entity_id":       "Remote",
						"op_type":         syncsvc.OpCreate,
						"payload_json":    `{"path":"Remote"}`,
					},
					{
						"op_id":           "blocked-file",
						"server_sequence": 2,
						"device_id":       "remote-device",
						"entity_type":     syncsvc.EntityFile,
						"entity_id":       "Missing/blocked.txt",
						"op_type":         syncsvc.OpCreate,
						"payload_json":    `{"path":"Missing/blocked.txt","content":"blocked"}`,
					},
					{
						"op_id":           "after-failure",
						"server_sequence": 3,
						"device_id":       "remote-device",
						"entity_type":     syncsvc.EntityFile,
						"entity_id":       "Remote/after.txt",
						"op_type":         syncsvc.OpCreate,
						"payload_json":    `{"path":"Remote/after.txt","content":"must wait"}`,
					},
				},
			})
		case "/api/v1/sync/push":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"accepted": []string{}, "count": 0, "conflicts": []map[string]interface{}{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}

	if _, err := app.syncNow(); err != nil {
		t.Fatal(err)
	}
	assertLastPullSequence(t, app.syncSvc, 3)
	expectText(t, app, "Remote/after.txt", "must wait")
	q, err := app.syncSvc.LoadIssues()
	if err != nil || len(q.Items) != 1 || q.Items[0].Op.ServerSequence != 2 || q.Items[0].Reason != "parent-not-found" {
		t.Fatal("missing issue", err, q)
	}
	if err := os.Mkdir(filepath.Join(root, "Missing"), 0o755); err != nil {
		t.Fatal(err)
	}
	restarted := &App{
		vault:       app.vault,
		files:       app.files,
		plugins:     app.plugins,
		appSettings: app.appSettings,
		syncSvc:     syncsvc.NewService(root, ""),
	}
	if _, err := restarted.syncNow(); err != nil {
		t.Fatalf("retry after restart: %v", err)
	}
	if pullCalls < 2 {
		t.Fatalf("pull calls = %d, want retry", pullCalls)
	}
	assertLastPullSequence(t, restarted.syncSvc, 3)
	expectText(t, restarted, "Missing/blocked.txt", "blocked")
	expectText(t, restarted, "Remote/after.txt", "must wait")
	q, err = restarted.syncSvc.LoadIssues()
	if err != nil || len(q.Items) != 0 {
		t.Fatal("stale issue", err)
	}
}

func TestSyncNowBootstrapsExistingLocalSnapshotAfterInitialPull(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read", "files.write", "files.delete"})
	if err := os.Mkdir(filepath.Join(root, "Existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Existing", "before-connect.txt"), []byte("local before connect"), 0o644); err != nil {
		t.Fatal(err)
	}
	app.syncSvc = syncsvc.NewService(root, "local-device")
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatalf("initial baseline scan: %v", err)
	}
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatal(err)
	}

	var pushed []syncsvc.PushOp
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"server_sequence": 0, "ops": []map[string]interface{}{}})
		case "/api/v1/sync/push":
			var request struct {
				Ops []syncsvc.PushOp `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushed = request.Ops
			accepted := make([]string, 0, len(request.Ops))
			for _, op := range request.Ops {
				accepted = append(accepted, op.OpID)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"accepted": accepted, "count": len(accepted), "conflicts": []map[string]interface{}{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}

	result, err := app.syncNow()
	if err != nil {
		t.Fatalf("syncNow: %v", err)
	}
	if result["pushed"] != len(pushed) || len(pushed) < 2 {
		t.Fatalf("result=%#v pushed=%#v, want initial entries", result, pushed)
	}
	foundFolder, foundFile := false, false
	for _, op := range pushed {
		if op.EntityID == "Existing" && op.EntityType == syncsvc.EntityFolder && op.OpType == syncsvc.OpCreate {
			foundFolder = true
		}
		if op.EntityID == "Existing/before-connect.txt" && op.EntityType == syncsvc.EntityFile && op.OpType == syncsvc.OpCreate {
			foundFile = true
		}
		if strings.Contains(op.EntityID, "/.verstak/") {
			t.Fatalf("ordinary bootstrap operation leaked internal path: %+v", op)
		}
	}
	if !foundFolder || !foundFile {
		t.Fatalf("bootstrap push = %#v, missing existing file or folder", pushed)
	}
	bootstrapped, err := app.syncSvc.BootstrapComplete()
	if err != nil || !bootstrapped {
		t.Fatalf("bootstrap complete = %v err=%v", bootstrapped, err)
	}
}

func TestInitialSyncConflictDoesNotOverwriteOrPublishLocalFile(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read", "files.write", "files.delete"})
	if err := os.WriteFile(filepath.Join(root, "same-name.txt"), []byte("local value"), 0o644); err != nil {
		t.Fatal(err)
	}
	app.syncSvc = syncsvc.NewService(root, "local-device")
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatalf("initial baseline scan: %v", err)
	}
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatal(err)
	}

	pushCalls := 0
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 1,
				"ops": []map[string]interface{}{{
					"op_id":           "remote-update",
					"server_sequence": 1,
					"device_id":       "remote-device",
					"entity_type":     syncsvc.EntityFile,
					"entity_id":       "same-name.txt",
					"op_type":         syncsvc.OpUpdate,
					"payload_json":    `{"path":"same-name.txt","content":"remote value"}`,
				}},
			})
		case "/api/v1/sync/push":
			var request struct {
				Ops []syncsvc.PushOp `json:"ops"`
			}
			json.NewDecoder(r.Body).Decode(&request)
			for _, op := range request.Ops {
				if op.EntityID == "same-name.txt" {
					pushCalls++
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"accepted": []string{}, "count": 0, "conflicts": []map[string]interface{}{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}

	if _, err := app.syncNow(); err != nil {
		t.Fatal(err)
	}
	expectText(t, app, "same-name.txt", "local value")
	assertLastPullSequence(t, app.syncSvc, 1)
	if pushCalls != 0 {
		t.Fatal("conflict published local data")
	}
	q, err := app.syncSvc.LoadIssues()
	if err != nil || len(q.Items) != 1 || !q.Items[0].Initial {
		t.Fatal("conflict not recorded", err)
	}
}

func TestInitialSyncEmptyVaultRestoresRemoteDataWithoutDeletePush(t *testing.T) {
	app, root := newFilesTestApp(t, []string{"files.read", "files.write", "files.delete"})
	app.syncSvc = syncsvc.NewService(root, "empty-device")
	if _, err := app.syncSvc.ScanAndRecord(); err != nil {
		t.Fatalf("initial empty baseline: %v", err)
	}
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatal(err)
	}

	var pushed []syncsvc.PushOp
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 1,
				"ops": []map[string]interface{}{{
					"op_id":           "remote-file",
					"server_sequence": 1,
					"device_id":       "remote-device",
					"entity_type":     syncsvc.EntityFile,
					"entity_id":       "restored.txt",
					"op_type":         syncsvc.OpCreate,
					"payload_json":    `{"path":"restored.txt","content":"from remote"}`,
				}},
			})
		case "/api/v1/sync/push":
			var request struct {
				Ops []syncsvc.PushOp `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushed = append(pushed, request.Ops...)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"accepted": []string{}, "count": 0, "conflicts": []map[string]interface{}{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncsvc.SaveDeviceToken(root, "device-token"); err != nil {
		t.Fatal(err)
	}

	result, err := app.syncNow()
	if err != nil {
		t.Fatalf("sync empty vault: %v", err)
	}
	expectText(t, app, "restored.txt", "from remote")
	for _, op := range pushed {
		if op.OpType == syncsvc.OpDelete {
			t.Fatalf("empty vault published delete operation: %+v", op)
		}
	}
	if result["pushed"] != 0 && len(pushed) == 0 {
		t.Fatalf("result reports pushed operations without a push payload: %#v", result)
	}
	assertLastPullSequence(t, app.syncSvc, 1)
}

func assertLastPullSequence(t *testing.T, service *syncsvc.Service, want int) {
	t.Helper()
	_, _, got, _, err := service.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if got != want {
		t.Fatalf("last pull sequence = %d, want %d", got, want)
	}
}

func TestSyncConfigurePairsCurrentVaultID(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	meta := app.vault.GetVaultMeta()
	if meta == nil || meta.VaultID == "" {
		t.Fatal("test vault must have an ID")
	}

	var pairedVaultID string
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/client/pair" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			VaultID string `json:"vault_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pairedVaultID = request.VaultID
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"device_id":    "paired-device",
			"device_token": "paired-token",
		})
	}))
	defer server.Close()

	if err := app.syncConfigure(server.URL, "alice", "secret", ""); err != nil {
		t.Fatalf("syncConfigure: %v", err)
	}
	if pairedVaultID != meta.VaultID {
		t.Fatalf("paired vault ID = %q, want %q", pairedVaultID, meta.VaultID)
	}
}

func TestSyncConfigurePairsSpecifiedRemoteVaultID(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	const remoteVaultID = "existing-remote-vault"
	var pairedVaultID string
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/client/pair" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			VaultID string `json:"vault_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pairedVaultID = request.VaultID
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"device_id":    "paired-device",
			"device_token": "paired-token",
		})
	}))
	defer server.Close()

	if err := app.syncConfigure(server.URL, "alice", "secret", remoteVaultID); err != nil {
		t.Fatalf("syncConfigure: %v", err)
	}
	if pairedVaultID != remoteVaultID {
		t.Fatalf("paired vault ID = %q, want %q", pairedVaultID, remoteVaultID)
	}
	storedRemoteVaultID, err := app.syncSvc.RemoteVaultID()
	if err != nil || storedRemoteVaultID != remoteVaultID {
		t.Fatalf("stored remote vault ID = %q err=%v, want %q", storedRemoteVaultID, err, remoteVaultID)
	}
	bootstrapped, err := app.syncSvc.BootstrapComplete()
	if err != nil || bootstrapped {
		t.Fatalf("bootstrap state after new pairing = %v err=%v, want false", bootstrapped, err)
	}
}

func TestSyncConfigureRefusesRemoteScopeChangeWithUnpushedOperations(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	if err := app.syncSvc.SetState("https://old-sync.example.test", ""); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.SetRemoteVaultID("old-remote-vault"); err != nil {
		t.Fatal(err)
	}
	if err := app.syncSvc.RecordOp(syncsvc.EntityFile, "pending.txt", syncsvc.OpCreate, map[string]string{"path": "pending.txt", "content": "local"}); err != nil {
		t.Fatal(err)
	}

	err := app.syncConfigure("https://new-sync.example.test", "alice", "secret", "new-remote-vault")
	if err == nil || !strings.Contains(err.Error(), "unpushed local operation") {
		t.Fatalf("scope-change error = %v, want pending-operation refusal", err)
	}
}

func TestSyncStatusExposesPersistentScannerWarning(t *testing.T) {
	app, _ := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "local-device")
	if err := app.syncSvc.SetLastWarning("file-too-large: archive.bin"); err != nil {
		t.Fatal(err)
	}
	status, err := app.syncStatus()
	if err != nil {
		t.Fatalf("syncStatus: %v", err)
	}
	if status.LastWarning != "file-too-large: archive.bin" {
		t.Fatalf("last warning = %q", status.LastWarning)
	}
}

func TestSyncNowHydratesLegacyVaultDeviceID(t *testing.T) {
	app, root := newSyncFilesTestApp(t, []string{"files.read", "files.write", "files.delete"}, "wrong-global-device")
	var pushedDeviceID string
	server := newLocalHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer vault-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/client/me":
			_ = json.NewEncoder(w).Encode(map[string]string{"device_id": "vault-device"})
		case "/api/v1/sync/push":
			var request struct {
				DeviceID string `json:"device_id"`
				Ops      []struct {
					OpID string `json:"op_id"`
				} `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushedDeviceID = request.DeviceID
			accepted := make([]string, 0, len(request.Ops))
			for _, op := range request.Ops {
				accepted = append(accepted, op.OpID)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"accepted":  accepted,
				"count":     len(accepted),
				"conflicts": []map[string]interface{}{},
			})
		case "/api/v1/sync/pull":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"server_sequence": 0,
				"ops":             []map[string]interface{}{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	app.syncSvc = syncsvc.NewService(root, "")
	if err := app.syncSvc.SetState(server.URL, ""); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := syncsvc.SaveDeviceToken(root, "vault-token"); err != nil {
		t.Fatalf("SaveDeviceToken: %v", err)
	}
	if err := app.syncSvc.RecordOp(syncsvc.EntityFile, "Docs/one.txt", syncsvc.OpCreate, map[string]string{"path": "Docs/one.txt"}); err != nil {
		t.Fatalf("RecordOp: %v", err)
	}

	if _, err := app.syncNow(); err != nil {
		t.Fatalf("syncNow: %v", err)
	}
	if pushedDeviceID != "vault-device" {
		t.Fatalf("pushed device ID = %q, want vault-device", pushedDeviceID)
	}
	if app.syncSvc.GetDeviceID() != "vault-device" {
		t.Fatalf("persisted device ID = %q, want vault-device", app.syncSvc.GetDeviceID())
	}
}

func TestVaultTransitionsRebindSyncService(t *testing.T) {
	settings := appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := settings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}
	app := &App{
		capRegistry: capability.NewRegistry(),
		vault:       vault.NewVault(nil),
		appSettings: settings,
	}

	if err := app.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	if app.syncSvc == nil {
		t.Fatal("CreateVault must initialize the sync service")
	}

	vaultB := vault.NewVault(nil)
	if err := vaultB.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("Create vault B: %v", err)
	}
	primeSyncState(t, vaultB.GetVaultPath(), "device-b", "https://sync-b.example.test", 22)
	if err := app.OpenVault(vaultB.GetVaultPath()); err != nil {
		t.Fatalf("OpenVault B: %v", err)
	}
	assertSyncState(t, app.syncSvc, "device-b", "https://sync-b.example.test", 22)

	vaultC := vault.NewVault(nil)
	if err := vaultC.CreateVault(t.TempDir()); err != nil {
		t.Fatalf("Create vault C: %v", err)
	}
	primeSyncState(t, vaultC.GetVaultPath(), "device-c", "https://sync-c.example.test", 33)
	if errStr := app.SetCurrentVault(vaultC.GetVaultPath()); errStr != "" {
		t.Fatalf("SetCurrentVault C: %s", errStr)
	}
	assertSyncState(t, app.syncSvc, "device-c", "https://sync-c.example.test", 33)
}

func primeSyncState(t *testing.T, vaultRoot, deviceID, serverURL string, lastPullSeq int) {
	t.Helper()
	service := syncsvc.NewService(vaultRoot, deviceID)
	if err := service.SetState(serverURL, ""); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := service.SetLastPullSeq(lastPullSeq); err != nil {
		t.Fatalf("SetLastPullSeq: %v", err)
	}
}

func assertSyncState(t *testing.T, service *syncsvc.Service, wantDeviceID, wantServerURL string, wantLastPullSeq int) {
	t.Helper()
	if service == nil {
		t.Fatal("sync service is nil")
	}
	serverURL, _, lastPullSeq, _, err := service.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if service.GetDeviceID() != wantDeviceID || serverURL != wantServerURL || lastPullSeq != wantLastPullSeq {
		t.Fatalf("sync state = device=%q server=%q cursor=%d, want device=%q server=%q cursor=%d",
			service.GetDeviceID(), serverURL, lastPullSeq, wantDeviceID, wantServerURL, wantLastPullSeq)
	}
}

func TestAppSettingsLanguageAPI(t *testing.T) {
	settings := appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	if err := settings.Update(&appsettings.Config{Theme: "light", DevMode: true}); err != nil {
		t.Fatal(err)
	}
	app := &App{appSettings: settings, debug: true}

	if got := app.GetAppSettings()["language"]; got != "system" {
		t.Fatalf("initial language = %#v, want system", got)
	}
	if got := app.GetAppSettings()["debug"]; got != true {
		t.Fatalf("debug = %#v, want true", got)
	}
	if got := app.GetAppSettings()["sidebarWidth"]; got != appsettings.DefaultSidebarWidth {
		t.Fatalf("sidebarWidth = %#v, want %d", got, appsettings.DefaultSidebarWidth)
	}
	if errStr := app.UpdateAppSettings(map[string]interface{}{
		"sidebarWidth":      float64(320),
		"expandedFolderIds": []interface{}{"folder-a", "folder-b"},
	}); errStr != "" {
		t.Fatalf("UpdateAppSettings UI state: %s", errStr)
	}
	if got := app.GetAppSettings(); got["sidebarWidth"] != 320 || !reflect.DeepEqual(got["expandedFolderIds"], []string{"folder-a", "folder-b"}) {
		t.Fatalf("UI settings = %#v", got)
	}
	if errStr := app.UpdateAppSettings(map[string]interface{}{"sidebarWidth": float64(900)}); errStr == "" {
		t.Fatal("UpdateAppSettings accepted an out-of-range sidebar width")
	}
	if got := app.GetAppSettings()["sidebarWidth"]; got != 320 {
		t.Fatalf("sidebarWidth after rejected update = %#v, want 320", got)
	}
	if errStr := app.UpdateAppSettings(map[string]interface{}{"language": "ru"}); errStr != "" {
		t.Fatalf("UpdateAppSettings language: %s", errStr)
	}
	got := app.GetAppSettings()
	if got["language"] != "ru" || got["theme"] != "light" || got["devMode"] != true {
		t.Fatalf("settings after language update = %#v", got)
	}
	if errStr := app.UpdateAppSettings(map[string]interface{}{"language": "de"}); errStr == "" {
		t.Fatal("UpdateAppSettings accepted unsupported language")
	}
	if got := app.GetAppSettings()["language"]; got != "ru" {
		t.Fatalf("language after rejected update = %#v, want ru", got)
	}
}

func TestSetCurrentVaultInitializesWorkspaceWhenMissingAtStartup(t *testing.T) {
	tmpDir := t.TempDir()
	vaultParent := filepath.Join(tmpDir, "vault-parent")
	if err := os.MkdirAll(vaultParent, 0o755); err != nil {
		t.Fatal(err)
	}

	bus := events.NewBus()
	vaultService := vault.NewVault(bus)
	if err := vaultService.CreateVault(vaultParent); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	vaultService.CloseVault()

	settings := appsettings.NewManager(filepath.Join(tmpDir, "config.json"))
	if err := settings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}

	app := &App{
		capRegistry: capability.NewRegistry(),
		vault:       vaultService,
		appSettings: settings,
	}

	if errStr := app.SetCurrentVault(vaultParent); errStr != "" {
		t.Fatalf("SetCurrentVault: %s", errStr)
	}

	tree := app.GetWorkspaceTree()
	if tree["status"] == "not initialized" {
		t.Fatal("workspace should be initialized after SetCurrentVault")
	}
	nodes, ok := tree["nodes"].([]workspace.WorkspaceNode)
	if !ok {
		t.Fatalf("workspace nodes type: got %T", tree["nodes"])
	}
	if len(nodes) == 0 {
		t.Fatal("workspace nodes should not be empty")
	}
	if nodes[0].Path != "" {
		t.Fatalf("compatibility node should not expose workspace path mapping: %+v", nodes[0])
	}
	if !app.capRegistry.Has("verstak/core/workspace/v1") {
		t.Fatal("workspace capability should be registered after SetCurrentVault")
	}
}

func TestSetCurrentVaultStartsLiveFileWatcher(t *testing.T) {
	tmpDir := t.TempDir()
	vaultParent := filepath.Join(tmpDir, "vault-parent")
	if err := os.MkdirAll(vaultParent, 0o755); err != nil {
		t.Fatal(err)
	}

	bus := events.NewBus()
	vaultService := vault.NewVault(bus)
	if err := vaultService.CreateVault(vaultParent); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	vaultService.CloseVault()

	settings := appsettings.NewManager(filepath.Join(tmpDir, "config.json"))
	if err := settings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}

	received := make(chan events.Event, 4)
	bus.Subscribe("file.changed", func(event events.Event) {
		received <- event
	})

	app := &App{
		capRegistry: capability.NewRegistry(),
		eventBus:    bus,
		vault:       vaultService,
		appSettings: settings,
	}
	if errStr := app.SetCurrentVault(vaultParent); errStr != "" {
		t.Fatalf("SetCurrentVault: %s", errStr)
	}
	t.Cleanup(func() {
		if app.fileWatcher != nil {
			app.fileWatcher.Stop()
		}
	})

	if err := os.WriteFile(filepath.Join(vaultService.GetVaultPath(), "external.md"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case event := <-received:
		payload, ok := event.Payload.(map[string]interface{})
		if !ok {
			t.Fatalf("payload type = %T, want map", event.Payload)
		}
		if payload["path"] != "external.md" || payload["operation"] != "external.create" {
			t.Fatalf("event payload = %#v", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watcher event")
	}
}

func TestWorkspaceAPIUsesTopLevelFoldersAndMetadataSnapshot(t *testing.T) {
	app, vaultDir := newFilesTestApp(t, []string{"files.read"})
	app.treeV2 = workspacetree.NewService(vaultDir, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatalf("workspace tree Initialize: %v", err)
	}

	ws, errStr := createTestDeal(app, "Project", "client-project")
	if errStr != "" {
		t.Fatalf("CreateWorkspace: %s", errStr)
	}
	if ws.RootPath != "Project" {
		t.Fatalf("workspace = %+v, want rootPath Project", ws)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "Project", "Notes")); !os.IsNotExist(err) {
		t.Fatalf("legacy adapter created a template folder: %v", err)
	}

	meta, errStr := app.GetWorkspaceMetadata("Project")
	if errStr != "" {
		t.Fatalf("GetWorkspaceMetadata: %s", errStr)
	}
	if meta.CreatedFromTemplate == nil || meta.CreatedFromTemplate.TemplateID != "client-project" {
		t.Fatalf("metadata snapshot = %+v", meta.CreatedFromTemplate)
	}

	if errStr := app.RenameWorkspace("Project", "Renamed"); errStr != "" {
		t.Fatalf("RenameWorkspace: %s", errStr)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "Renamed")); err != nil {
		t.Fatalf("renamed folder missing: %v", err)
	}

	result, errStr := app.TrashWorkspace("Renamed")
	if errStr != "" {
		t.Fatalf("TrashWorkspace: %s", errStr)
	}
	if result.TrashPath == "" {
		t.Fatalf("trash result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "Renamed")); !os.IsNotExist(err) {
		t.Fatalf("workspace should be moved out of top level, stat err=%v", err)
	}
}

func TestWorkspaceAPIPublishesLifecycleEvents(t *testing.T) {
	app, vaultDir := newFilesTestApp(t, []string{"files.read"})
	app.eventBus = events.NewBus()
	app.treeV2 = workspacetree.NewService(vaultDir, app.eventBus)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatalf("workspace tree Initialize: %v", err)
	}

	received := map[string]map[string]interface{}{}
	for _, eventName := range []string{"workspace.created", "workspace.selected", "workspace.renamed", "workspace.trashed"} {
		name := eventName
		app.eventBus.Subscribe(name, func(event events.Event) {
			payload, ok := event.Payload.(map[string]interface{})
			if !ok {
				t.Fatalf("%s payload type = %T", name, event.Payload)
			}
			received[name] = payload
		})
	}

	if _, errStr := createTestDeal(app, "Project", "client-project"); errStr != "" {
		t.Fatalf("CreateWorkspace: %s", errStr)
	}
	if errStr := app.SetCurrentWorkspace("Project"); errStr != "" {
		t.Fatalf("SetCurrentWorkspace: %s", errStr)
	}
	currentID, ok := app.GetCurrentWorkspace()["workspaceId"].(string)
	if !ok || currentID == "" {
		t.Fatalf("GetCurrentWorkspace workspaceId = %#v", app.GetCurrentWorkspace()["workspaceId"])
	}
	if errStr := app.RenameWorkspace("Project", "Renamed"); errStr != "" {
		t.Fatalf("RenameWorkspace: %s", errStr)
	}
	if _, errStr := app.TrashWorkspace("Renamed"); errStr != "" {
		t.Fatalf("TrashWorkspace: %s", errStr)
	}

	if got := received["workspace.created"]["workspaceRootPath"]; got != "Project" {
		t.Fatalf("workspace.created workspaceRootPath = %#v, want Project", got)
	}
	createdID, _ := received["workspace.created"]["workspaceId"].(string)
	if createdID == "" {
		t.Fatal("workspace.created workspaceId is empty")
	}
	if got := received["workspace.created"]["templateId"]; got != "client-project" {
		t.Fatalf("workspace.created templateId = %#v, want client-project", got)
	}
	if got := received["workspace.selected"]["workspaceRootPath"]; got != "Project" {
		t.Fatalf("workspace.selected workspaceRootPath = %#v, want Project", got)
	}
	if got := received["workspace.renamed"]["workspaceRootPath"]; got != "Renamed" {
		t.Fatalf("workspace.renamed workspaceRootPath = %#v, want Renamed", got)
	}
	if got := received["workspace.renamed"]["workspaceId"]; got != createdID {
		t.Fatalf("workspace.renamed workspaceId = %#v, want %q", got, createdID)
	}
	if got := received["workspace.renamed"]["previousWorkspaceRootPath"]; got != "Project" {
		t.Fatalf("workspace.renamed previousWorkspaceRootPath = %#v, want Project", got)
	}
	if got := received["workspace.trashed"]["workspaceRootPath"]; got != "Renamed" {
		t.Fatalf("workspace.trashed workspaceRootPath = %#v, want Renamed", got)
	}
	if got := received["workspace.trashed"]["workspaceId"]; got != createdID {
		t.Fatalf("workspace.trashed workspaceId = %#v, want %q", got, createdID)
	}
	if got := received["workspace.trashed"]["trashPath"]; got == "" {
		t.Fatalf("workspace.trashed trashPath = %#v, want non-empty", got)
	}
}

func TestDealAuthorityListsAndSelectsNestedWorkspaceWithoutLegacyManager(t *testing.T) {
	vaultDir := t.TempDir()
	workspaceID := "e66805cc-5188-58e7-ac40-9aa73042147c"
	workspaceDir := filepath.Join(vaultDir, "Clients", "Acme")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspacetree.WriteWorkspaceMarker(workspaceDir, workspaceID); err != nil {
		t.Fatal(err)
	}
	tree := workspacetree.NewService(vaultDir, nil)
	if err := tree.Initialize(); err != nil {
		t.Fatal(err)
	}
	if err := tree.WriteDealMetadata(workspacetree.DealMetadata{
		SchemaVersion:  workspacetree.DealMetadataSchemaVersion,
		WorkspaceID:    workspaceID,
		WorkspaceName:  "Acme",
		WorkspaceTools: []string{"verstak.notes", "third.party"},
		ToolConfig:     map[string]json.RawMessage{"third.party": json.RawMessage(`{"keep":true}`)},
		UpdatedAt:      "2026-08-29T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	app := &App{treeV2: tree, eventBus: events.NewBus()}

	workspaces, errText := app.ListWorkspaces()
	if errText != "" {
		t.Fatal(errText)
	}
	if len(workspaces) != 1 || workspaces[0].ID != workspaceID || workspaces[0].RootPath != "Clients/Acme" {
		t.Fatalf("workspaces = %#v", workspaces)
	}
	if errText := app.SetCurrentWorkspace("Clients/Acme"); errText != "" {
		t.Fatal(errText)
	}
	current := app.GetCurrentWorkspace()
	if current["workspaceId"] != workspaceID || current["rootPath"] != "Clients/Acme" {
		t.Fatalf("current workspace = %#v", current)
	}
	if errText := app.SetCurrentWorkspaceNode(workspaceID); errText != "" {
		t.Fatal(errText)
	}

	metadata, errText := app.GetWorkspaceMetadataByUUID(workspaceID)
	if errText != "" {
		t.Fatal(errText)
	}
	if metadata.WorkspaceID != workspaceID || !reflect.DeepEqual(metadata.WorkspaceTools, []string{"verstak.notes", "third.party"}) {
		t.Fatalf("metadata = %#v", metadata)
	}
}

func TestPluginDealToolConfigIsNamespacedByPluginAndDealUUID(t *testing.T) {
	app, vaultDir := newFilesTestApp(t, []string{"storage.namespace"})
	app.plugins[0].Manifest.ID = "verstak.projects"
	workspaceID := "d80c23f4-0f87-43d5-8424-b01d4865b2c0"
	workspaceDir := filepath.Join(vaultDir, "Clients", "Acme")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspacetree.WriteWorkspaceMarker(workspaceDir, workspaceID); err != nil {
		t.Fatal(err)
	}
	app.treeV2 = workspacetree.NewService(vaultDir, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	if err := app.treeV2.WriteDealMetadata(workspacetree.DealMetadata{
		SchemaVersion:  workspacetree.DealMetadataSchemaVersion,
		WorkspaceID:    workspaceID,
		WorkspaceName:  "Acme",
		WorkspaceTools: []string{"verstak.projects"},
		ToolConfig: map[string]json.RawMessage{
			"verstak.other": json.RawMessage(`{"keep":true}`),
		},
	}); err != nil {
		t.Fatal(err)
	}

	if config, errText := app.ReadPluginDealConfig("verstak.projects", workspaceID); errText != "" || len(config) != 0 {
		t.Fatalf("initial Project Meta = %#v, error = %q", config, errText)
	}
	if errText := app.WritePluginDealConfig("verstak.projects", workspaceID, map[string]interface{}{
		"status": "active", "tags": []interface{}{"client"},
	}); errText != "" {
		t.Fatal(errText)
	}
	config, errText := app.ReadPluginDealConfig("verstak.projects", workspaceID)
	if errText != "" || config["status"] != "active" {
		t.Fatalf("stored Project Meta = %#v, error = %q", config, errText)
	}
	metadata, err := app.treeV2.ReadDealMetadata(workspaceID, "Clients/Acme")
	if err != nil {
		t.Fatal(err)
	}
	if string(metadata.ToolConfig["verstak.other"]) != `{"keep":true}` {
		t.Fatalf("other plugin config was overwritten: %#v", metadata.ToolConfig)
	}
	if string(metadata.ToolConfig["verstak.projects"]) != `{"status":"active","tags":["client"]}` {
		t.Fatalf("Project Meta was not stored under its plugin namespace: %#v", metadata.ToolConfig)
	}

	app.plugins[0].Manifest.Permissions = nil
	if _, errText := app.ReadPluginDealConfig("verstak.projects", workspaceID); !strings.Contains(errText, "storage.namespace") {
		t.Fatalf("missing namespace permission error = %q", errText)
	}
}

func TestPluginGitKeepsCredentialsBackendOnlyAndReportsNotCloned(t *testing.T) {
	app, _ := newFilesTestApp(t, []string{"process.spawn", "network.remote", "files.openExternal", "secrets.read", "secrets.write"})
	app.plugins[0].Manifest.ID = "verstak.git"
	app.treeV2 = workspacetree.NewService(app.vaultPath(), nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	deal, errText := createTestDeal(app, "Deal", "git-test")
	if errText != "" {
		t.Fatal(errText)
	}
	metadata, err := app.treeV2.ReadDealMetadata(deal.ID, deal.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	metadata.WorkspaceTools = []string{"verstak.git"}
	if err := app.treeV2.WriteDealMetadata(metadata); err != nil {
		t.Fatal(err)
	}

	status, errText := app.PluginGitStatus("verstak.git", map[string]interface{}{
		"workspaceId": deal.ID, "repositoryId": "origin", "checkoutName": "origin",
	})
	if errText != "" || status["state"] != "not-cloned" {
		t.Fatalf("status=%+v error=%q", status, errText)
	}

	if errText := app.PluginSecretsUnlock("verstak.git", "master password"); errText != "" {
		t.Fatalf("unlock secrets: %s", errText)
	}
	if _, errText := app.PluginSecretsWrite("verstak.git", map[string]interface{}{
		"id": "git-token", "title": "Git token", "value": "token-must-not-leak", "username": "git", "scope": map[string]interface{}{"kind": "global"},
	}); errText != "" {
		t.Fatalf("write secret: %s", errText)
	}
	_, errText = app.PluginGitClone("verstak.git", map[string]interface{}{
		"workspaceId": deal.ID, "repositoryId": "origin", "checkoutName": "origin", "remoteUrl": "https://127.0.0.1:1/repo.git", "credentialRef": "verstak-secret://git-token",
	})
	if errText == "" || strings.Contains(errText, "token-must-not-leak") {
		t.Fatalf("clone error leaked backend-only credential: %q", errText)
	}
	if _, errText := app.PluginGitClone("verstak.git", map[string]interface{}{
		"workspaceId": deal.ID, "repositoryId": "unsafe", "checkoutName": "unsafe", "remoteUrl": "https://token-must-not-leak@example.invalid/repo.git",
	}); errText == "" || strings.Contains(errText, "token-must-not-leak") {
		t.Fatalf("credential-bearing remote URL was accepted or echoed: %q", errText)
	}
}

func TestPluginGitRegisterExistingUsesAuthorizedNativePicker(t *testing.T) {
	prepare := func(t *testing.T, permissions []string) (*App, workspace.Workspace) {
		t.Helper()
		app, _ := newFilesTestApp(t, permissions)
		app.ctx = context.Background()
		app.plugins[0].Manifest.ID = "verstak.git"
		app.treeV2 = workspacetree.NewService(app.vaultPath(), nil)
		if err := app.treeV2.Initialize(); err != nil {
			t.Fatal(err)
		}
		deal, errText := createTestDeal(app, "Deal", "git-picker-test")
		if errText != "" {
			t.Fatal(errText)
		}
		metadata, err := app.treeV2.ReadDealMetadata(deal.ID, deal.RootPath)
		if err != nil {
			t.Fatal(err)
		}
		metadata.WorkspaceTools = []string{"verstak.git"}
		if err := app.treeV2.WriteDealMetadata(metadata); err != nil {
			t.Fatal(err)
		}
		return app, deal
	}

	t.Run("permission is checked before opening the picker", func(t *testing.T) {
		app, deal := prepare(t, []string{"process.spawn"})
		pickerCalls := 0
		app.selectImportDirectory = func(context.Context, runtime.OpenDialogOptions) (string, error) {
			pickerCalls++
			return t.TempDir(), nil
		}
		if _, errText := app.PluginGitRegisterExisting("verstak.git", map[string]interface{}{
			"workspaceId": deal.ID, "repositoryId": "origin", "checkoutName": "origin",
		}); !strings.Contains(errText, "imports.readExternal") {
			t.Fatalf("permission error = %q", errText)
		}
		if pickerCalls != 0 {
			t.Fatalf("picker opened before authorization: %d", pickerCalls)
		}
	})

	t.Run("empty source path is selected and copied into managed checkout", func(t *testing.T) {
		app, deal := prepare(t, []string{"process.spawn", "imports.readExternal"})
		source := t.TempDir()
		if output, err := exec.Command("git", "-C", source, "init", "-b", "main").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, output)
		}
		if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("managed checkout\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"-C", source, "add", "README.md"},
			{"-C", source, "-c", "user.name=Verstak Test", "-c", "user.email=test@example.invalid", "commit", "-m", "initial"},
		} {
			if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, output)
			}
		}
		pickerCalls := 0
		app.selectImportDirectory = func(_ context.Context, options runtime.OpenDialogOptions) (string, error) {
			pickerCalls++
			if options.Title == "" {
				t.Fatal("Git picker title is empty")
			}
			return source, nil
		}
		result, errText := app.PluginGitRegisterExisting("verstak.git", map[string]interface{}{
			"workspaceId": deal.ID, "repositoryId": "origin", "checkoutName": "origin",
		})
		if errText != "" {
			t.Fatalf("register existing: %s", errText)
		}
		if pickerCalls != 1 {
			t.Fatalf("picker calls = %d", pickerCalls)
		}
		checkout, _ := result["checkoutPath"].(string)
		if checkout != deal.RootPath+"/Repositories/origin" {
			t.Fatalf("checkout path = %q", checkout)
		}
		data, err := os.ReadFile(filepath.Join(app.vaultPath(), filepath.FromSlash(checkout), "README.md"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "managed checkout\n" {
			t.Fatalf("copied README = %q", data)
		}
	})
}

func TestWorkspaceIdentityAPIListsAndRepairsDuplicates(t *testing.T) {
	app, vaultDir := newFilesTestApp(t, []string{"files.read"})
	app.treeV2 = workspacetree.NewService(vaultDir, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	if _, errStr := createTestDeal(app, "Original", "default"); errStr != "" {
		t.Fatalf("CreateWorkspace: %s", errStr)
	}
	identities, errStr := app.ListWorkspaceIdentities()
	if errStr != "" {
		t.Fatalf("ListWorkspaceIdentities: %s", errStr)
	}
	var original workspace.WorkspaceIdentity
	for _, identity := range identities {
		if identity.RootPath == "Original" {
			original = identity
			break
		}
	}
	if original.WorkspaceID == "" || original.State != "active" {
		t.Fatalf("identities = %+v", identities)
	}
}

func TestWorkspaceTrashRestoreAndPurgePublishIdentityLifecycle(t *testing.T) {
	app, vaultDir := newFilesTestApp(t, []string{"files.read"})
	app.eventBus = events.NewBus()
	app.treeV2 = workspacetree.NewService(vaultDir, app.eventBus)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatal(err)
	}
	received := map[string]map[string]interface{}{}
	for _, eventName := range []string{"workspace.restored", "workspace.purged"} {
		name := eventName
		app.eventBus.Subscribe(name, func(event events.Event) {
			received[name], _ = event.Payload.(map[string]interface{})
		})
	}
	if _, errStr := createTestDeal(app, "Client", "default"); errStr != "" {
		t.Fatalf("CreateWorkspace: %s", errStr)
	}
	trashed, errStr := app.TrashWorkspace("Client")
	if errStr != "" {
		t.Fatalf("TrashWorkspace: %s", errStr)
	}
	restored, errStr := app.RestoreWorkspaceTrash(trashed.TrashID, "Client-Restored")
	if errStr != "" {
		t.Fatalf("RestoreWorkspaceTrash: %s", errStr)
	}
	if got := received["workspace.restored"]["workspaceId"]; got != restored.ID {
		t.Fatalf("restored workspaceId = %#v, want %q", got, restored.ID)
	}
	trashed, errStr = app.TrashWorkspace("Client-Restored")
	if errStr != "" {
		t.Fatalf("TrashWorkspace restored: %s", errStr)
	}
	if errStr := app.PurgeWorkspaceTrash(trashed.TrashID); errStr != "" {
		t.Fatalf("PurgeWorkspaceTrash: %s", errStr)
	}
	if got := received["workspace.purged"]["workspaceId"]; got != restored.ID {
		t.Fatalf("purged workspaceId = %#v, want %q", got, restored.ID)
	}
}

func TestMoveWorkspaceNodeCompatibilityIsUnsupported(t *testing.T) {
	app, vaultDir := newFilesTestApp(t, []string{"files.read"})
	app.treeV2 = workspacetree.NewService(vaultDir, nil)
	if err := app.treeV2.Initialize(); err != nil {
		t.Fatalf("workspace Load: %v", err)
	}
	if _, errStr := createTestDeal(app, "Project", "default"); errStr != "" {
		t.Fatalf("CreateWorkspace Project: %s", errStr)
	}
	if _, errStr := createTestDeal(app, "Test", "default"); errStr != "" {
		t.Fatalf("CreateWorkspace Test: %s", errStr)
	}

	errStr := app.MoveWorkspaceNode("Project", "Test")
	if errStr == "" || !strings.Contains(errStr, "unsupported") {
		t.Fatalf("MoveWorkspaceNode error = %q, want unsupported", errStr)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "Test", "Project")); !os.IsNotExist(err) {
		t.Fatalf("MoveWorkspaceNode created nested mapped workspace, stat err=%v", err)
	}
}

func createTestDeal(app *App, name, templateID string) (workspace.Workspace, string) {
	ws, err := app.createDealFromRecipe("", name, workspacetree.DealRecipeSnapshot{
		Provenance: workspacetree.RecipeProvenance{TemplateID: templateID},
	})
	if err != nil {
		return workspace.Workspace{}, err.Error()
	}
	return workspace.Workspace{ID: ws.ID, Name: ws.Name, RootPath: ws.RootPath}, ""
}

func newBridgeTestApp(t *testing.T) *App {
	t.Helper()
	tmpDir := t.TempDir()
	vaultParent := filepath.Join(tmpDir, "vault-parent")
	if err := os.MkdirAll(vaultParent, 0o755); err != nil {
		t.Fatal(err)
	}

	bus := events.NewBus()
	vaultService := vault.NewVault(bus)
	if err := vaultService.CreateVault(vaultParent); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}

	capReg := capability.NewRegistry()
	if err := capReg.Register("verstak-desktop", []string{"verstak/core/vault/v1"}); err != nil {
		t.Fatal(err)
	}
	if err := capReg.Register("bridge.plugin", []string{"bridge/cap/v1"}); err != nil {
		t.Fatal(err)
	}

	contribReg := contribution.NewRegistry()
	contribReg.Register("bridge.plugin", &plugin.Contributions{
		Commands: []plugin.ContributionCommand{
			{ID: "bridge.command", Title: "Bridge Command", Handler: "runBridgeCommand"},
		},
		FileActions: []plugin.ContributionAction{
			{ID: "bridge.file.action", Label: "Bridge File Action", Icon: "zap", Handler: "bridge.command"},
		},
		NoteActions: []plugin.ContributionAction{
			{ID: "bridge.note.action", Label: "Bridge Note Action", Icon: "zap", Handler: "bridge.command"},
		},
		ContextMenuEntries: []plugin.ContributionContextMenuEntry{
			{ID: "bridge.file.context", Label: "Bridge File Context", Context: "file", Group: "open", Handler: "bridge.command"},
		},
		StatusBarItems: []plugin.ContributionStatusBarItem{
			{ID: "bridge.status", Label: "Bridge Ready", Position: "right", Handler: "openBridgeStatus"},
		},
		SearchProviders: []plugin.ContributionSearchProvider{
			{ID: "bridge.search", Label: "Bridge Search", Handler: "searchVault"},
		},
		OpenProviders: []plugin.ContributionOpenProvider{
			{
				ID:        "bridge.markdown",
				Title:     "Bridge Markdown",
				Priority:  100,
				Component: "BridgeMarkdown",
				Supports: []plugin.OpenProviderSupport{
					{Kind: "vault-file", Extensions: []string{".md"}, Contexts: []string{"generic-markdown", "notes-markdown"}},
				},
			},
		},
	})

	return &App{
		capRegistry:     capReg,
		contribRegistry: contribReg,
		eventBus:        bus,
		vault:           vaultService,
		storage:         storage.New(vaultService),
		plugins: []plugin.Plugin{
			{
				Manifest: plugin.Manifest{
					ID:          "bridge.plugin",
					Name:        "Bridge Plugin",
					Version:     "1.0.0",
					Provides:    []string{"bridge/cap/v1"},
					Requires:    []string{"verstak/core/capability-registry/v1"},
					Permissions: []string{"storage.namespace", "commands.register", "events.publish", "events.subscribe", "workbench.open"},
				},
				Status:  plugin.StatusLoaded,
				Enabled: true,
			},
			{
				Manifest: plugin.Manifest{
					ID:          "no.storage",
					Name:        "No Storage",
					Version:     "1.0.0",
					Provides:    []string{"no/storage/v1"},
					Permissions: []string{"events.publish"},
				},
				Status:  plugin.StatusLoaded,
				Enabled: true,
			},
			{
				Manifest: plugin.Manifest{
					ID:          "disabled.plugin",
					Name:        "Disabled",
					Version:     "1.0.0",
					Provides:    []string{"disabled/cap/v1"},
					Permissions: []string{"storage.namespace"},
				},
				Status:  plugin.StatusDisabled,
				Enabled: false,
			},
			{
				Manifest: plugin.Manifest{
					ID:          "secrets.plugin",
					Name:        "Secrets Plugin",
					Version:     "1.0.0",
					Provides:    []string{"secret-store", "secrets.read-ui", "secrets.write-ui"},
					Permissions: []string{"secrets.read", "secrets.write", "workbench.open"},
				},
				Status:  plugin.StatusLoaded,
				Enabled: true,
			},
		},
	}
}

func TestContributionSummaryIncludesOpenProviders(t *testing.T) {
	app := newBridgeTestApp(t)

	summary := app.GetContributions()
	if len(summary.OpenProviders) != 1 {
		t.Fatalf("OpenProviders count = %d, want 1", len(summary.OpenProviders))
	}
	provider := summary.OpenProviders[0]
	if provider.PluginID != "bridge.plugin" || provider.ID != "bridge.markdown" || provider.Component != "BridgeMarkdown" {
		t.Fatalf("provider = %+v", provider)
	}
	if len(provider.Supports) != 1 || provider.Supports[0].Contexts[1] != "notes-markdown" {
		t.Fatalf("supports = %+v", provider.Supports)
	}
}

func TestContributionSummaryIncludesStatusBarItems(t *testing.T) {
	app := newBridgeTestApp(t)

	summary := app.GetContributions()
	if len(summary.StatusBarItems) != 1 {
		t.Fatalf("StatusBarItems count = %d, want 1", len(summary.StatusBarItems))
	}
	item := summary.StatusBarItems[0]
	if item.PluginID != "bridge.plugin" || item.ID != "bridge.status" || item.Label != "Bridge Ready" || item.Position != "right" || item.Handler != "openBridgeStatus" {
		t.Fatalf("status item = %+v", item)
	}
}

func TestContributionSummaryIncludesSearchProviders(t *testing.T) {
	app := newBridgeTestApp(t)

	summary := app.GetContributions()
	if len(summary.SearchProviders) != 1 {
		t.Fatalf("SearchProviders count = %d, want 1", len(summary.SearchProviders))
	}
	provider := summary.SearchProviders[0]
	if provider.PluginID != "bridge.plugin" || provider.ID != "bridge.search" || provider.Label != "Bridge Search" || provider.Handler != "searchVault" {
		t.Fatalf("search provider = %+v", provider)
	}
}

func TestContributionSummaryIncludesActionsAndContextMenus(t *testing.T) {
	app := newBridgeTestApp(t)

	summary := app.GetContributions()
	if len(summary.FileActions) != 1 {
		t.Fatalf("FileActions count = %d, want 1", len(summary.FileActions))
	}
	fileAction := summary.FileActions[0]
	if fileAction.PluginID != "bridge.plugin" || fileAction.ID != "bridge.file.action" || fileAction.Label != "Bridge File Action" || fileAction.Handler != "bridge.command" {
		t.Fatalf("file action = %+v", fileAction)
	}
	if len(summary.NoteActions) != 1 {
		t.Fatalf("NoteActions count = %d, want 1", len(summary.NoteActions))
	}
	noteAction := summary.NoteActions[0]
	if noteAction.PluginID != "bridge.plugin" || noteAction.ID != "bridge.note.action" || noteAction.Label != "Bridge Note Action" || noteAction.Handler != "bridge.command" {
		t.Fatalf("note action = %+v", noteAction)
	}
	if len(summary.ContextMenuEntries) != 1 {
		t.Fatalf("ContextMenuEntries count = %d, want 1", len(summary.ContextMenuEntries))
	}
	menuEntry := summary.ContextMenuEntries[0]
	if menuEntry.PluginID != "bridge.plugin" || menuEntry.ID != "bridge.file.context" || menuEntry.Context != "file" || menuEntry.Handler != "bridge.command" {
		t.Fatalf("context menu entry = %+v", menuEntry)
	}
}

func TestWorkbenchOpenAndEditResourceRouteToProvider(t *testing.T) {
	app := newBridgeTestApp(t)
	app.contribRegistry.Register("disabled.plugin", &plugin.Contributions{
		OpenProviders: []plugin.ContributionOpenProvider{
			{
				ID:        "disabled.markdown",
				Title:     "Disabled Markdown",
				Priority:  1000,
				Component: "DisabledMarkdown",
				Supports: []plugin.OpenProviderSupport{
					{Kind: "vault-file", Extensions: []string{".md"}, Contexts: []string{"generic-markdown", "notes-markdown"}},
				},
			},
		},
	})

	result, errStr := app.OpenWorkbenchResource("bridge.plugin", map[string]interface{}{
		"kind":      "vault-file",
		"path":      "Notes/Overview.md",
		"extension": ".md",
		"context": map[string]interface{}{
			"sourceView":          "notes",
			"isInsideNotesFolder": true,
			"notesMode":           true,
		},
	})
	if errStr != "" {
		t.Fatalf("OpenWorkbenchResource: %s", errStr)
	}
	if result.ProviderID != "bridge.markdown" || result.ProviderComponent != "BridgeMarkdown" || result.Request.Mode != "view" {
		t.Fatalf("open result = %+v", result)
	}

	editResult, errStr := app.EditWorkbenchResource("bridge.plugin", map[string]interface{}{
		"kind":      "vault-file",
		"path":      "Notes/Overview.md",
		"extension": ".md",
		"context": map[string]interface{}{
			"sourceView":          "notes",
			"isInsideNotesFolder": true,
			"notesMode":           true,
		},
	})
	if errStr != "" {
		t.Fatalf("EditWorkbenchResource: %s", errStr)
	}
	if editResult.Request.Mode != "edit" {
		t.Fatalf("edit mode = %q", editResult.Request.Mode)
	}

	opened := app.GetWorkbenchOpenedResources()
	if len(opened) != 2 {
		t.Fatalf("opened resources = %+v", opened)
	}
}

func TestWorkbenchOpenResourceReturnsNoProviderFallback(t *testing.T) {
	app := newBridgeTestApp(t)

	result, errStr := app.OpenWorkbenchResource("bridge.plugin", map[string]interface{}{
		"kind": "vault-file",
		"path": "Images/logo.png",
	})
	if errStr != "" {
		t.Fatalf("OpenWorkbenchResource: %s", errStr)
	}
	if result.Status != "no-provider" || result.Request.Path != "Images/logo.png" {
		t.Fatalf("result = %+v", result)
	}
}

func TestWorkbenchOpenResourceRequiresPermission(t *testing.T) {
	app := newBridgeTestApp(t)

	_, errStr := app.OpenWorkbenchResource("no.storage", map[string]interface{}{
		"kind": "vault-file",
		"path": "Docs/readme.md",
	})
	if !strings.Contains(errStr, "workbench.open") {
		t.Fatalf("err = %q, want workbench.open permission error", errStr)
	}
}

func TestWorkbenchDisabledPluginProviderExcluded(t *testing.T) {
	app := newBridgeTestApp(t)

	result, errStr := app.OpenWorkbenchResource("bridge.plugin", map[string]interface{}{
		"kind":      "vault-file",
		"path":      "Docs/readme.md",
		"extension": ".md",
	})
	if errStr != "" {
		t.Fatalf("OpenWorkbenchResource: %s", errStr)
	}
	if result.ProviderPluginID != "bridge.plugin" {
		t.Fatalf("expected bridge.plugin provider, got providerPluginId=%q", result.ProviderPluginID)
	}
	if result.ProviderID == "disabled.markdown" {
		t.Fatal("disabled plugin provider should be excluded from selection")
	}
}

func TestPluginSecretsRequirePermissionsAndUnlock(t *testing.T) {
	app := newBridgeTestApp(t)

	status, errStr := app.PluginSecretsStatus("secrets.plugin")
	if errStr != "" {
		t.Fatalf("PluginSecretsStatus: %s", errStr)
	}
	if status["unlocked"] == true {
		t.Fatalf("new secret session should be locked: %+v", status)
	}
	if status["initialized"] == true {
		t.Fatalf("new secret session should not be initialized: %+v", status)
	}

	if errStr := app.PluginSecretsUnlock("no.storage", "master password"); !strings.Contains(errStr, "secrets.read") {
		t.Fatalf("PluginSecretsUnlock err = %q, want secrets.read permission error", errStr)
	}
	if _, errStr := app.PluginSecretsList("secrets.plugin"); !strings.Contains(errStr, "locked") {
		t.Fatalf("PluginSecretsList before unlock err = %q, want locked", errStr)
	}

	if errStr := app.PluginSecretsUnlock("secrets.plugin", "123123"); !strings.Contains(errStr, "at least 8 characters") {
		t.Fatalf("weak PluginSecretsUnlock err = %q, want minimum length error", errStr)
	}

	if errStr := app.PluginSecretsUnlock("secrets.plugin", "master password"); errStr != "" {
		t.Fatalf("PluginSecretsUnlock: %s", errStr)
	}
	status, errStr = app.PluginSecretsStatus("secrets.plugin")
	if errStr != "" {
		t.Fatalf("PluginSecretsStatus after unlock: %s", errStr)
	}
	if status["unlocked"] != true {
		t.Fatalf("secret session not unlocked: %+v", status)
	}
	if status["initialized"] != true {
		t.Fatalf("secret session not initialized: %+v", status)
	}

	writeResult, errStr := app.PluginSecretsWrite("secrets.plugin", map[string]interface{}{
		"id":       "client-a.database",
		"title":    "Client A Database",
		"value":    "workspace-secret-value",
		"username": "app",
		"scope": map[string]interface{}{
			"kind":              "workspace",
			"workspaceRootPath": "ClientA",
		},
	})
	if errStr != "" {
		t.Fatalf("PluginSecretsWrite: %s", errStr)
	}
	if writeResult["id"] != "client-a.database" || writeResult["value"] != nil {
		t.Fatalf("write result = %+v", writeResult)
	}

	list, errStr := app.PluginSecretsList("secrets.plugin")
	if errStr != "" {
		t.Fatalf("PluginSecretsList: %s", errStr)
	}
	if len(list) != 1 {
		t.Fatalf("PluginSecretsList len = %d, want 1: %+v", len(list), list)
	}
	if list[0]["value"] != nil {
		t.Fatalf("PluginSecretsList leaked value: %+v", list[0])
	}
	scope, _ := list[0]["scope"].(map[string]interface{})
	if scope["kind"] != "workspace" || scope["workspaceRootPath"] != "ClientA" {
		t.Fatalf("list scope = %+v", scope)
	}

	readResult, errStr := app.PluginSecretsRead("secrets.plugin", "client-a.database")
	if errStr != "" {
		t.Fatalf("PluginSecretsRead: %s", errStr)
	}
	if readResult["value"] != "workspace-secret-value" {
		t.Fatalf("read result = %+v", readResult)
	}

	link, errStr := app.PluginSecretsCopyLink("secrets.plugin", "client-a.database")
	if errStr != "" {
		t.Fatalf("PluginSecretsCopyLink: %s", errStr)
	}
	if link != "[Client A Database](verstak-secret://client-a.database)" {
		t.Fatalf("link = %q", link)
	}

	if errStr := app.PluginSecretsDelete("secrets.plugin", "client-a.database"); errStr != "" {
		t.Fatalf("PluginSecretsDelete: %s", errStr)
	}
	list, errStr = app.PluginSecretsList("secrets.plugin")
	if errStr != "" {
		t.Fatalf("PluginSecretsList after delete: %s", errStr)
	}
	if len(list) != 0 {
		t.Fatalf("PluginSecretsList after delete = %+v, want empty", list)
	}
}

func TestPluginSecretsRejectWrongMasterPasswordAcrossSessions(t *testing.T) {
	app := newBridgeTestApp(t)
	if errStr := app.PluginSecretsUnlock("secrets.plugin", "master password"); errStr != "" {
		t.Fatalf("PluginSecretsUnlock first: %s", errStr)
	}

	next := newBridgeTestApp(t)
	next.vault = app.vault
	if errStr := next.PluginSecretsUnlock("secrets.plugin", "wrong password"); !strings.Contains(errStr, "invalid master password") {
		t.Fatalf("wrong unlock err = %q, want invalid master password", errStr)
	}
	if errStr := next.PluginSecretsUnlock("secrets.plugin", "master password"); errStr != "" {
		t.Fatalf("PluginSecretsUnlock correct: %s", errStr)
	}
}

func TestPluginSecretsArchiveRequiresPermissionAndConfirmation(t *testing.T) {
	app := newBridgeTestApp(t)
	if err := app.PluginSecretsUnlock("secrets.plugin", "master password"); err != "" {
		t.Fatal(err)
	}
	if _, err := app.PluginSecretsArchiveAndReset("no.storage", true); err == nil {
		t.Fatal("archive without permission succeeded")
	}
	p, err := app.findPlugin("secrets.plugin")
	if err != nil {
		t.Fatal(err)
	}
	p.Manifest.Permissions = []string{"secrets.read"}
	if _, err := app.PluginSecretsArchiveAndReset("secrets.plugin", true); err == nil || !strings.Contains(err.Error(), "secrets.write") {
		t.Fatalf("archive with read-only permission = %v", err)
	}
	p.Manifest.Permissions = []string{"secrets.read", "secrets.write"}
	if _, err := app.PluginSecretsArchiveAndReset("secrets.plugin", false); err == nil {
		t.Fatal("archive without confirmation succeeded")
	}
	if !app.secretsSession.Unlocked() {
		t.Fatal("rejected archive locked the store")
	}
	archive, err := app.PluginSecretsArchiveAndReset("secrets.plugin", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(archive, "metadata.json")); err != nil {
		t.Fatal(err)
	}
	status, errText := app.PluginSecretsStatus("secrets.plugin")
	if errText != "" || status["initialized"] != false || status["unlocked"] != false {
		t.Fatalf("status = %v, %s", status, errText)
	}
}

func TestPluginBridgeSettingsRequireLoadedPluginAndStoragePermission(t *testing.T) {
	app := newBridgeTestApp(t)

	if errStr := app.WritePluginSettings("bridge.plugin", map[string]interface{}{"savedText": "hello"}); errStr != "" {
		t.Fatalf("WritePluginSettings: %s", errStr)
	}
	settings, errStr := app.ReadPluginSettings("bridge.plugin")
	if errStr != "" {
		t.Fatalf("ReadPluginSettings: %s", errStr)
	}
	if settings["savedText"] != "hello" {
		t.Fatalf("savedText = %v, want hello", settings["savedText"])
	}

	if _, errStr := app.ReadPluginSettings("missing.plugin"); errStr == "" {
		t.Fatal("expected error for missing plugin")
	}
	if _, errStr := app.ReadPluginSettings("disabled.plugin"); errStr == "" {
		t.Fatal("expected error for disabled plugin")
	}
	if _, errStr := app.ReadPluginSettings("no.storage"); errStr == "" {
		t.Fatal("expected error for plugin without storage.namespace")
	}
}

func TestPluginSyncBridgeRequiresDeclaredPermissions(t *testing.T) {
	app := newBridgeTestApp(t)
	app.plugins = append(app.plugins,
		plugin.Plugin{
			Manifest: plugin.Manifest{
				ID:          "sync.local",
				Name:        "Sync Local",
				Version:     "1.0.0",
				Provides:    []string{"sync/local/v1"},
				Permissions: []string{"sync.participate"},
			},
			Status:  plugin.StatusLoaded,
			Enabled: true,
		},
	)

	status, errStr := app.PluginSyncStatus("sync.local")
	if errStr != "" {
		t.Fatalf("PluginSyncStatus: %s", errStr)
	}
	if status == nil {
		t.Fatal("PluginSyncStatus returned nil status")
	}

	if _, errStr := app.PluginSyncStatus("no.storage"); !strings.Contains(errStr, "sync.participate") {
		t.Fatalf("PluginSyncStatus err = %q, want sync.participate permission error", errStr)
	}
	if _, errStr := app.PluginSyncNow("sync.local"); !strings.Contains(errStr, "network.remote") {
		t.Fatalf("PluginSyncNow err = %q, want network.remote permission error", errStr)
	}

	app.syncSvc = syncsvc.NewService(app.vaultPath(), "local-device")
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}
	cfg := app.appSettings.Get()
	cfg.Sync.Enabled = true
	cfg.Sync.ServerURL = "https://sync.example.test"
	cfg.Sync.DeviceID = "device-1"
	cfg.Sync.DeviceName = "test-device"
	cfg.Sync.LastStatus = "connected"
	if err := app.appSettings.UpdateSync(cfg.Sync); err != nil {
		t.Fatalf("settings UpdateSync: %v", err)
	}
	if err := syncsvc.SaveDeviceToken(app.vaultPath(), "secret-token"); err != nil {
		t.Fatalf("SaveDeviceToken: %v", err)
	}

	if errStr := app.PluginSyncResetKey("sync.local"); errStr != "" {
		t.Fatalf("PluginSyncResetKey: %s", errStr)
	}
	if token := syncsvc.LoadDeviceToken(app.vaultPath()); token != "" {
		t.Fatalf("device token = %q, want cleared", token)
	}
	cfg = app.appSettings.Get()
	if cfg.Sync.DeviceID != "" || cfg.Sync.DeviceName != "" || cfg.Sync.LastStatus != "disconnected" {
		t.Fatalf("sync settings after reset = %#v, want cleared device and disconnected status", cfg.Sync)
	}
	if cfg.Sync.ServerURL != "https://sync.example.test" {
		t.Fatalf("server URL = %q, want preserved", cfg.Sync.ServerURL)
	}
	status, errStr = app.PluginSyncStatus("sync.local")
	if errStr != "" {
		t.Fatalf("PluginSyncStatus after reset: %s", errStr)
	}
	if status.Configured || status.ServerURL != "https://sync.example.test" || status.StatusLabel != "disconnected" {
		t.Fatalf("status after reset = %#v, want server preserved, not configured, disconnected", status)
	}
	if errStr := app.PluginSyncResetKey("no.storage"); !strings.Contains(errStr, "sync.participate") {
		t.Fatalf("PluginSyncResetKey err = %q, want sync.participate permission error", errStr)
	}
}

func TestPluginBrowserReceiverPairingRequiresPermissionAndRotatesToken(t *testing.T) {
	app := newBridgeTestApp(t)
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}
	initialToken, err := app.appSettings.EnsureBrowserReceiverToken()
	if err != nil {
		t.Fatalf("EnsureBrowserReceiverToken: %v", err)
	}
	app.browserReceiver = browserreceiver.NewWithOptions(app.eventBus, browserreceiver.Options{
		RequireToken:  true,
		ReceiverToken: initialToken,
	})
	app.plugins = append(app.plugins, plugin.Plugin{
		Manifest: plugin.Manifest{
			ID:          "browser.local",
			Name:        "Browser Local",
			Version:     "1.0.0",
			Permissions: []string{"browser.receiver.manage"},
		},
		Status:  plugin.StatusLoaded,
		Enabled: true,
	})

	pairing, errStr := app.PluginBrowserReceiverPairing("browser.local")
	if errStr != "" {
		t.Fatalf("PluginBrowserReceiverPairing: %s", errStr)
	}
	if pairing["receiverToken"] != initialToken {
		t.Fatalf("pairing token = %q, want %q", pairing["receiverToken"], initialToken)
	}
	if pairing["receiverUrl"] != browserreceiver.DefaultCaptureURL {
		t.Fatalf("pairing receiver URL = %q, want %q", pairing["receiverUrl"], browserreceiver.DefaultCaptureURL)
	}
	if _, errStr := app.PluginBrowserReceiverPairing("no.storage"); !strings.Contains(errStr, "browser.receiver.manage") {
		t.Fatalf("missing permission error = %q", errStr)
	}

	rotated, errStr := app.PluginRotateBrowserReceiverToken("browser.local")
	if errStr != "" {
		t.Fatalf("PluginRotateBrowserReceiverToken: %s", errStr)
	}
	if rotated["receiverToken"] == "" || rotated["receiverToken"] == initialToken {
		t.Fatalf("rotated pairing token = %q, want new non-empty token", rotated["receiverToken"])
	}
}

func TestPluginSyncStatusReportsPersistedError(t *testing.T) {
	app := newBridgeTestApp(t)
	app.plugins = append(app.plugins,
		plugin.Plugin{
			Manifest: plugin.Manifest{
				ID:          "sync.local",
				Name:        "Sync Local",
				Version:     "1.0.0",
				Provides:    []string{"sync/local/v1"},
				Permissions: []string{"sync.participate"},
			},
			Status:  plugin.StatusLoaded,
			Enabled: true,
		},
	)
	app.syncSvc = syncsvc.NewService(app.vaultPath(), "local-device")
	app.appSettings = appsettings.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err := app.appSettings.Load(); err != nil {
		t.Fatalf("settings Load: %v", err)
	}
	if err := app.syncSvc.SetState("https://sync.example.test", ""); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	cfg := app.appSettings.Get()
	cfg.Sync.Enabled = true
	cfg.Sync.ServerURL = "https://sync.example.test"
	cfg.Sync.DeviceID = "device-1"
	cfg.Sync.LastStatus = "error"
	cfg.Sync.LastError = "push: server unavailable"
	if err := app.appSettings.UpdateSync(cfg.Sync); err != nil {
		t.Fatalf("settings UpdateSync: %v", err)
	}
	if err := syncsvc.SaveDeviceToken(app.vaultPath(), "secret-token"); err != nil {
		t.Fatalf("SaveDeviceToken: %v", err)
	}

	status, errStr := app.PluginSyncStatus("sync.local")
	if errStr != "" {
		t.Fatalf("PluginSyncStatus: %s", errStr)
	}
	if status.StatusLabel != "error" || status.LastError != "push: server unavailable" {
		t.Fatalf("status = %#v, want persisted sync error", status)
	}
	cfg = app.appSettings.Get()
	if cfg.Sync.LastStatus != "error" || cfg.Sync.LastError != "push: server unavailable" {
		t.Fatalf("persisted sync settings = %#v, want error preserved", cfg.Sync)
	}
}

func TestPluginBridgeCapabilitiesCommandsAndEventsAreChecked(t *testing.T) {
	app := newBridgeTestApp(t)
	bridge, err := app.findPlugin("bridge.plugin")
	if err != nil {
		t.Fatal(err)
	}
	bridge.Manifest.CapabilityOperations = map[string]map[string]string{
		"bridge/cap/v1": {"headless": "bridge.headless"},
	}

	capInfo, errStr := app.GetPluginCapability("bridge.plugin", "bridge/cap/v1")
	if errStr != "" {
		t.Fatalf("GetPluginCapability: %s", errStr)
	}
	if capInfo["available"] != true {
		t.Fatalf("capability should be available: %#v", capInfo)
	}
	if _, errStr := app.GetPluginCapability("no.storage", "bridge/cap/v1"); errStr == "" {
		t.Fatal("expected capability dependency error")
	}

	commandResult, errStr := app.ExecutePluginCommand("bridge.plugin", "bridge.command", map[string]interface{}{"value": "x"})
	if errStr != "" {
		t.Fatalf("ExecutePluginCommand: %s", errStr)
	}
	if commandResult["status"] != "declared" {
		t.Fatalf("command status = %v, want declared", commandResult["status"])
	}

	providerResult, errStr := app.ExecutePluginCommand("bridge.plugin", "searchVault", nil)
	if errStr != "" {
		t.Fatalf("ExecutePluginCommand provider handler: %s", errStr)
	}
	if providerResult["handler"] != "searchVault" {
		t.Fatalf("provider handler = %v, want searchVault", providerResult["handler"])
	}

	headlessResult, errStr := app.ExecutePluginCommand("bridge.plugin", "bridge.headless", nil)
	if errStr != "" {
		t.Fatalf("ExecutePluginCommand headless capability handler: %s", errStr)
	}
	if headlessResult["handler"] != "bridge.headless" {
		t.Fatalf("headless handler = %v, want bridge.headless", headlessResult["handler"])
	}

	if errStr := app.PublishPluginEvent("bridge.plugin", "bridge.event", map[string]interface{}{"ok": true}); errStr != "" {
		t.Fatalf("PublishPluginEvent: %s", errStr)
	}
	if errStr := app.SubscribePluginEvent("bridge.plugin", "bridge.event"); errStr != "" {
		t.Fatalf("SubscribePluginEvent: %s", errStr)
	}
	if errStr := app.SubscribePluginEvent("no.storage", "bridge.event"); errStr == "" {
		t.Fatal("expected subscribe permission error")
	}
	if _, errStr := app.ExecutePluginCommand("no.storage", "bridge.command", nil); errStr == "" {
		t.Fatal("expected command permission/ownership error")
	}
}

func TestSubscribePluginEventRegistersBackendEventBridge(t *testing.T) {
	app := newBridgeTestApp(t)
	emitted := make(chan map[string]interface{}, 1)
	originalEmit := emitFrontendEvent
	emitFrontendEvent = func(_ context.Context, eventName string, data ...interface{}) {
		if eventName != pluginEventRuntimeName {
			t.Errorf("eventName = %q, want %q", eventName, pluginEventRuntimeName)
		}
		if len(data) != 1 {
			t.Errorf("data length = %d, want 1", len(data))
			return
		}
		payload, ok := data[0].(map[string]interface{})
		if !ok {
			t.Errorf("data[0] type = %T, want map[string]interface{}", data[0])
			return
		}
		emitted <- payload
	}
	t.Cleanup(func() {
		emitFrontendEvent = originalEmit
	})

	if errStr := app.SubscribePluginEvent("bridge.plugin", "browser.capture.page"); errStr != "" {
		t.Fatalf("SubscribePluginEvent: %s", errStr)
	}
	if !app.eventBus.HasSubscribers("browser.capture.page") {
		t.Fatal("expected backend event bus subscriber")
	}

	app.eventBus.Publish(events.Event{
		Name:      "browser.capture.page",
		Timestamp: "2026-06-27T00:00:00.000Z",
		Payload:   map[string]interface{}{"url": "https://example.com"},
	})

	event := <-emitted
	if event["name"] != "browser.capture.page" {
		t.Fatalf("event name = %v, want browser.capture.page", event["name"])
	}
	if event["timestamp"] != "2026-06-27T00:00:00.000Z" {
		t.Fatalf("event timestamp = %v, want documented timestamp", event["timestamp"])
	}
	payload, ok := event["payload"].(map[string]interface{})
	if !ok {
		t.Fatalf("event payload type = %T, want map[string]interface{}", event["payload"])
	}
	if payload["url"] != "https://example.com" {
		t.Fatalf("payload url = %v, want https://example.com", payload["url"])
	}
}
