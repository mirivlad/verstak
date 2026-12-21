package sync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	corefiles "github.com/verstak/verstak-desktop/internal/core/files"
	"github.com/verstak/verstak-desktop/internal/core/gitservice"
	"github.com/verstak/verstak-desktop/internal/core/workspacetree"
)

const snapshotVersion = 2

// maxOperationFileBytes is an explicit desktop-side safety ceiling. Binary
// content is streamed through the Blob API rather than embedded in operations,
// so it is intentionally higher than the plugin Files API read limit.
const maxOperationFileBytes int64 = 256 * 1024 * 1024

// BlobCachePath is core-private durable staging for a local operation's
// immutable binary content. It remains excluded from ordinary file sync.
func BlobCachePath(vaultRoot, hash string) string {
	return filepath.Join(vaultRoot, ".verstak", "sync", "blobs", hash)
}

// Snapshot is the durable local view of the synchronizable part of a vault.
type Snapshot struct {
	Version               int                          `json:"version"`
	Entries               map[string]SnapshotEntry     `json:"entries"`
	Workspaces            map[string]WorkspaceSnapshot `json:"workspaces,omitempty"`
	TrashedWorkspaces     map[string]WorkspaceSnapshot `json:"trashedWorkspaces,omitempty"`
	Folders               map[string]FolderSnapshot    `json:"folders,omitempty"`
	TrashedFolders        map[string]FolderSnapshot    `json:"trashedFolders,omitempty"`
	WorkspacesInitialized bool                         `json:"workspacesInitialized,omitempty"`
	TreeOrder             json.RawMessage              `json:"treeOrder,omitempty"`
	TreeOrderInitialized  bool                         `json:"treeOrderInitialized,omitempty"`
	Unresolved            map[string]string            `json:"unresolved,omitempty"`
	// ScannedAt is the moment the scan that produced this snapshot began. It is
	// what makes the scanner's stat cache safe: a recorded hash may only be
	// reused for a file whose modification time is strictly older than this,
	// because a file touched during or after the scan could carry a
	// modification time the scan already saw. Empty means "trust nothing",
	// which is what a snapshot written before this field existed gets.
	ScannedAt string `json:"scannedAt,omitempty"`
}

// SnapshotEntry stores only stable filesystem facts needed for reconciliation.
type SnapshotEntry struct {
	Path       string `json:"path"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	ModifiedAt string `json:"modifiedAt"`
	Hash       string `json:"hash,omitempty"`
}

// WorkspaceSnapshot keeps the core-owned identity and creation metadata of a
// workspace. The marker itself remains excluded from normal file sync.
type WorkspaceSnapshot struct {
	WorkspaceID string                   `json:"workspaceId"`
	Path        string                   `json:"path"`
	Metadata    json.RawMessage          `json:"metadata,omitempty"`
	Entries     map[string]SnapshotEntry `json:"entries,omitempty"`
}

// FolderIdentitySnapshot maps a nested folder UUID to its relative path.
type FolderIdentitySnapshot struct {
	FolderID string `json:"folderId"`
	Path     string `json:"path"`
}

// WorkspaceIdentitySnapshot maps a nested workspace UUID to its relative path
// and preserved metadata.
type WorkspaceIdentitySnapshot struct {
	WorkspaceID string          `json:"workspaceId"`
	Path        string          `json:"path"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
}

// FolderSnapshot records an organizational folder identity with enough
// information to restore its full subtree on a clean device.
type FolderSnapshot struct {
	FolderID   string                               `json:"folderId"`
	Path       string                               `json:"path"`
	Name       string                               `json:"name,omitempty"`
	Entries    map[string]SnapshotEntry             `json:"entries,omitempty"`
	Folders    map[string]FolderIdentitySnapshot    `json:"folders,omitempty"`
	Workspaces map[string]WorkspaceIdentitySnapshot `json:"workspaces,omitempty"`
}

type scanJournal struct {
	Snapshot Snapshot `json:"snapshot"`
	Ops      []Op     `json:"ops"`
}

type scannedVault struct {
	ScannedAt            time.Time
	Entries              map[string]SnapshotEntry
	Workspaces           map[string]WorkspaceSnapshot
	Folders              map[string]FolderSnapshot
	TreeOrder            json.RawMessage
	TreeOrderInitialized bool
	TreeOrderInvalid     bool
	Unresolved           map[string]string
}

// LoadSnapshot returns the current durable scanner snapshot. A missing
// snapshot is represented by an empty snapshot, which is useful to callers
// that only need to inspect it.
func (s *Service) LoadSnapshot() (Snapshot, error) {
	snapshot, exists, err := s.loadSnapshot()
	if err != nil {
		return Snapshot{}, err
	}
	if !exists {
		return newSnapshot(), nil
	}
	return snapshot, nil
}

// ScanAndRecord scans the whole synchronizable vault and records exactly the
// detected local changes. On its first run it writes a baseline and deliberately
// produces no operations; bootstrap decides what can safely be published.
//
// This is the general entry point: it makes no assumption about what changed,
// so it is what startup and external-change recovery need. Callers that just
// performed a known write should use ScanPathsAndRecord instead.
func (s *Service) ScanAndRecord() ([]string, error) {
	return s.scanAndRecord(nil)
}

// ScanPathsAndRecord records local changes under the given vault-relative paths
// and their subtrees, leaving the rest of the snapshot untouched.
//
// The application knows which paths it just wrote, so rediscovering that by
// walking every file in the vault is pure waste — and waste that grows with the
// vault. Everything outside the given subtrees is carried over from the
// previous snapshot verbatim.
//
// The result must be indistinguishable from a full scan for any change that
// actually happened inside those paths; TestScopedScanMatchesFullScan holds
// that line. When the caller gives nothing usable to scope by, or when there is
// no previous snapshot to carry forward, this falls back to a full scan rather
// than guessing.
func (s *Service) ScanPathsAndRecord(paths []string) ([]string, error) {
	scope := newScanScope(s.vaultRoot, paths)
	if len(scope) == 0 {
		return s.ScanAndRecord()
	}
	return s.scanAndRecord(scope)
}

func (s *Service) scanAndRecord(scope scanScope) ([]string, error) {
	if err := s.recoverScanJournal(); err != nil {
		return nil, err
	}
	previous, exists, err := s.loadSnapshot()
	if err != nil {
		return nil, err
	}
	if !exists && len(scope) > 0 {
		// Nothing to carry the unscanned remainder over from; the baseline
		// scan has to see everything.
		scope = nil
	}
	current, warnings, err := scanVault(s.vaultRoot, previous, scope)
	if err != nil {
		return nil, err
	}
	next := snapshotFromScan(current, previous, exists)
	if !exists {
		if err := s.saveSnapshot(next); err != nil {
			return nil, err
		}
		return warnings, nil
	}

	ops, next, err := diffSnapshots(previous, next, s.deviceID, s.vaultRoot)
	if err != nil {
		return nil, err
	}
	if len(ops) == 0 {
		if err := s.saveSnapshot(next); err != nil {
			return nil, err
		}
		return warnings, nil
	}
	if err := s.commitScanTransaction(next, ops); err != nil {
		return nil, err
	}
	return warnings, nil
}

// ExcludePublished filters only synthetic bootstrap candidates. After a
// shared history is established, a snapshot can be newer than the copied
// queue. Do not recreate a server-deleted file or roll back a newer ordering
// when the exact snapshot version is already in this vault's history.
// Actual queued edits (including recreations) are never filtered here.
func (initial *Snapshot) ExcludePublished(history []Op) {
	for _, op := range history {
		switch op.EntityType {
		case EntityWorkspaceTreeOrder:
			if initial.TreeOrderInitialized && equalJSON(initial.TreeOrder, []byte(op.PayloadJSON)) {
				initial.TreeOrderInitialized = false
				initial.TreeOrder = nil
			}
		case EntityFile:
			entry, ok := initial.Entries[op.EntityID]
			if !ok || entry.Hash == "" || op.OpType != OpCreate && op.OpType != OpUpdate {
				continue
			}
			var p struct{ Path, ContentHash string }
			if json.Unmarshal([]byte(op.PayloadJSON), &p) == nil && p.Path == op.EntityID && p.ContentHash == entry.Hash {
				delete(initial.Entries, op.EntityID)
			}
		}
	}
}

// RecordBootstrapOps records creates for a pre-pull local snapshot. It is used
// only after a successful initial pull, so an empty new vault never turns into
// remote delete operations. Callers may pass the snapshot captured before the
// pull; remote-only entries added during reconciliation are therefore not
// reflected back to the server as local creates.
func (s *Service) RecordBootstrapOps(initial Snapshot) error {
	if err := s.recoverScanJournal(); err != nil {
		return err
	}
	current, exists, err := s.loadSnapshot()
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("bootstrap requires an initial snapshot")
	}
	ops, _, err := diffSnapshots(newSnapshot(), initial, s.deviceID, s.vaultRoot)
	if err != nil {
		return err
	}
	existing, err := s.GetUnpushedOps()
	if err != nil {
		return err
	}
	existingCreates := make(map[string]bool, len(existing))
	for _, op := range existing {
		if op.OpType == OpCreate {
			existingCreates[op.EntityType+"\x00"+op.EntityID] = true
		}
	}
	filtered := ops[:0]
	for _, op := range ops {
		if op.OpType == OpCreate && existingCreates[op.EntityType+"\x00"+op.EntityID] {
			continue
		}
		filtered = append(filtered, op)
	}
	ops = filtered
	if len(ops) == 0 {
		return nil
	}
	return s.commitScanTransaction(current, ops)
}

// RebaseSnapshot accepts filesystem changes that were applied from a remote
// operation without producing any outgoing operation for them.
func (s *Service) RebaseSnapshot() ([]string, error) {
	if err := s.recoverScanJournal(); err != nil {
		return nil, err
	}
	previous, exists, err := s.loadSnapshot()
	if err != nil {
		return nil, err
	}
	current, warnings, err := scanVault(s.vaultRoot, previous, nil)
	if err != nil {
		return nil, err
	}
	next := snapshotFromScan(current, previous, exists)
	acceptWorkspaceLifecycle(previous, &next)
	if err := s.saveSnapshot(next); err != nil {
		return nil, err
	}
	return warnings, nil
}

func newSnapshot() Snapshot {
	return Snapshot{
		Version:               snapshotVersion,
		Entries:               make(map[string]SnapshotEntry),
		Workspaces:            make(map[string]WorkspaceSnapshot),
		TrashedWorkspaces:     make(map[string]WorkspaceSnapshot),
		Folders:               make(map[string]FolderSnapshot),
		TrashedFolders:        make(map[string]FolderSnapshot),
		WorkspacesInitialized: true,
		Unresolved:            make(map[string]string),
	}
}

func (s *Service) loadSnapshot() (Snapshot, bool, error) {
	data, err := os.ReadFile(s.snapshotPath())
	if err != nil {
		if os.IsNotExist(err) {
			return Snapshot{}, false, nil
		}
		return Snapshot{}, false, fmt.Errorf("read snapshot: %w", err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return Snapshot{}, false, fmt.Errorf("parse snapshot: %w", err)
	}
	if snapshot.Version != snapshotVersion {
		return Snapshot{}, false, fmt.Errorf("unsupported snapshot version: %d", snapshot.Version)
	}
	if snapshot.Entries == nil {
		snapshot.Entries = make(map[string]SnapshotEntry)
	}
	if snapshot.Workspaces == nil {
		snapshot.Workspaces = make(map[string]WorkspaceSnapshot)
	}
	if snapshot.TrashedWorkspaces == nil {
		snapshot.TrashedWorkspaces = make(map[string]WorkspaceSnapshot)
	}
	if snapshot.Folders == nil {
		snapshot.Folders = make(map[string]FolderSnapshot)
	}
	if snapshot.TrashedFolders == nil {
		snapshot.TrashedFolders = make(map[string]FolderSnapshot)
	}
	if snapshot.Unresolved == nil {
		snapshot.Unresolved = make(map[string]string)
	}
	return snapshot, true, nil
}

func (s *Service) saveSnapshot(snapshot Snapshot) error {
	// Deliberately not indented. This file holds one record per file in the
	// vault and is rewritten after every change; on a vault of any size the
	// indentation costs measurable time and disk on every save, and nobody
	// reads it by hand at that length.
	data, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	return atomicWriteFile(s.snapshotPath(), data, 0o600)
}

func (s *Service) loadScanJournal() (scanJournal, bool, error) {
	data, err := os.ReadFile(s.scanJournalPath())
	if err != nil {
		if os.IsNotExist(err) {
			return scanJournal{}, false, nil
		}
		return scanJournal{}, false, fmt.Errorf("read scan journal: %w", err)
	}
	var journal scanJournal
	if err := json.Unmarshal(data, &journal); err != nil {
		return scanJournal{}, false, fmt.Errorf("parse scan journal: %w", err)
	}
	return journal, true, nil
}

func (s *Service) saveScanJournal(journal scanJournal) error {
	data, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal scan journal: %w", err)
	}
	return atomicWriteFile(s.scanJournalPath(), data, 0o600)
}

func (s *Service) recoverScanJournal() error {
	journal, exists, err := s.loadScanJournal()
	if err != nil || !exists {
		return err
	}
	if err := s.recordOps(journal.Ops); err != nil {
		return err
	}
	if err := s.saveSnapshot(journal.Snapshot); err != nil {
		return err
	}
	if err := os.Remove(s.scanJournalPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *Service) commitScanTransaction(snapshot Snapshot, ops []Op) error {
	journal := scanJournal{Snapshot: snapshot, Ops: ops}
	if err := s.saveScanJournal(journal); err != nil {
		return err
	}
	if err := s.recordOps(ops); err != nil {
		return err
	}
	if err := s.saveSnapshot(snapshot); err != nil {
		return err
	}
	if err := os.Remove(s.scanJournalPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// scanScope limits the file walk to a set of vault-relative subtrees. A nil or
// empty scope means the whole vault.
type scanScope []string

// newScanScope normalises caller-supplied paths and returns an empty scope for
// anything it cannot scope by safely, which the callers read as "scan
// everything". Being conservative here is cheap; being wrong is not.
func newScanScope(vaultRoot string, paths []string) scanScope {
	var scope scanScope
	for _, raw := range paths {
		// A leading slash means the vault root here, as it does everywhere else
		// paths cross the plugin boundary.
		rel := strings.Trim(filepath.ToSlash(strings.TrimSpace(raw)), "/")
		if rel == "" || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(filepath.Clean(rel))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(filepath.FromSlash(rel)) {
			return nil
		}
		if excludedFromSync(vaultRoot, rel) {
			// Never part of the snapshot, so it contributes no change. Drop it
			// rather than widening the scan.
			continue
		}
		scope = append(scope, rel)
	}
	if len(scope) == 0 {
		return nil
	}
	// Drop paths already covered by another, so no subtree is walked twice.
	sort.Strings(scope)
	deduped := scope[:0]
	for _, rel := range scope {
		if len(deduped) > 0 && isPathPrefix(deduped[len(deduped)-1], rel) {
			continue
		}
		deduped = append(deduped, rel)
	}
	return deduped
}

// filesystemNow reads the clock the filesystem itself stamps files with, by
// creating one and asking what time it thinks that was.
//
// time.Now cannot be used for this. Filesystems commonly stamp modification
// times from a coarse clock that lags the wall clock and only advances every
// few milliseconds, so a file written moments ago carries a timestamp *earlier*
// than a wall-clock reading taken after it. Comparing the two would declare a
// file safely in the past when it is in fact still inside the current tick —
// which is precisely the window where a same-length rewrite hides.
//
// A zero time means the probe failed; callers read that as "trust no cached
// hash", so a filesystem that will not cooperate merely costs speed.
func filesystemNow(root string) time.Time {
	dir := filepath.Join(root, ".verstak", "sync")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return time.Time{}
	}
	probe, err := os.CreateTemp(dir, ".scan-clock-*")
	if err != nil {
		return time.Time{}
	}
	name := probe.Name()
	defer func() { _ = os.Remove(name) }()
	if err := probe.Close(); err != nil {
		return time.Time{}
	}
	info, err := os.Stat(name)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime().UTC()
}

func (s scanScope) covers(path string) bool {
	for _, root := range s {
		if isPathPrefix(root, path) {
			return true
		}
	}
	return false
}

func scanVault(root string, previous Snapshot, scope scanScope) (scannedVault, []string, error) {
	result := scannedVault{
		// Taken before the walk, never after: anything modified while the walk
		// is in progress must be re-read next time rather than trusted.
		ScannedAt:  filesystemNow(root),
		Entries:    make(map[string]SnapshotEntry),
		Workspaces: make(map[string]WorkspaceSnapshot),
		Folders:    make(map[string]FolderSnapshot),
		Unresolved: make(map[string]string),
	}
	var warnings []string

	// A hash may only be reused for a file whose modification time predates the
	// previous scan. Without a recorded scan time — an older snapshot — nothing
	// is reusable and every file is read.
	cacheHorizon, cacheUsable := time.Time{}, false
	if previous.ScannedAt != "" && !result.ScannedAt.IsZero() {
		if parsed, err := time.Parse(time.RFC3339Nano, previous.ScannedAt); err == nil {
			cacheHorizon, cacheUsable = parsed, true
		}
	}

	// A scoped scan carries everything outside the scope over untouched: it was
	// not written, so re-reading it could only reproduce what is already known.
	walkRoots := []string{root}
	if len(scope) > 0 {
		for path, entry := range previous.Entries {
			if !scope.covers(path) {
				result.Entries[path] = entry
			}
		}
		for path, message := range previous.Unresolved {
			if !scope.covers(path) {
				result.Unresolved[path] = message
				warnings = append(warnings, message)
			}
		}
		walkRoots = walkRoots[:0]
		for _, rel := range scope {
			walkRoots = append(walkRoots, filepath.Join(root, filepath.FromSlash(rel)))
		}
	}

	visit := func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if excludedFromSync(root, rel) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			result.Entries[rel] = SnapshotEntry{
				Path:       rel,
				Type:       EntityFolder,
				ModifiedAt: info.ModTime().UTC().Format(time.RFC3339Nano),
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if info.Size() > maxOperationFileBytes {
			message := fmt.Sprintf("file-too-large: %s (%d bytes exceeds %d bytes)", rel, info.Size(), maxOperationFileBytes)
			result.Unresolved[rel] = message
			warnings = append(warnings, message)
			return nil
		}
		modified := info.ModTime().UTC()
		modifiedAt := modified.Format(time.RFC3339Nano)
		// Re-hashing a file whose size and modification time are both unchanged
		// costs a full read and can only confirm what the snapshot already
		// says. Skipping it is what turns a scan from "read every file in the
		// vault" into "stat every file in the vault".
		//
		// The horizon check is what makes this safe rather than merely fast. A
		// file rewritten to the same length within the same modification-time
		// tick as the scan that recorded it looks untouched to stat alone; by
		// only trusting entries older than the previous scan, that window is
		// closed and such a file is read again. The remaining exposure is an
		// external tool that both restores the original timestamp and keeps the
		// byte count identical, which no ordinary edit does.
		if cached, known := previous.Entries[rel]; known &&
			cacheUsable &&
			cached.Type == EntityFile &&
			cached.Hash != "" &&
			cached.Size == info.Size() &&
			cached.ModifiedAt == modifiedAt &&
			modified.Before(cacheHorizon) {
			cached.Path = rel
			result.Entries[rel] = cached
			return nil
		}
		hash, err := sha256File(path)
		if err != nil {
			return fmt.Errorf("hash %s: %w", rel, err)
		}
		result.Entries[rel] = SnapshotEntry{
			Path:       rel,
			Type:       EntityFile,
			Size:       info.Size(),
			ModifiedAt: modifiedAt,
			Hash:       hash,
		}
		return nil
	}

	// A scoped path may have arrived inside directories that did not exist at
	// the previous scan — pasting into a folder the caller just created, for
	// one. Those directories sit above the walk and would otherwise go
	// unrecorded until some later full scan noticed them. Stat-ing each
	// ancestor costs one call per level and descends into nothing.
	for _, rel := range scope {
		for parent := pathParent(rel); parent != ""; parent = pathParent(parent) {
			info, err := os.Stat(filepath.Join(root, filepath.FromSlash(parent)))
			if err != nil || !info.IsDir() || excludedFromSync(root, parent) {
				break
			}
			result.Entries[parent] = SnapshotEntry{
				Path:       parent,
				Type:       EntityFolder,
				ModifiedAt: info.ModTime().UTC().Format(time.RFC3339Nano),
			}
		}
	}

	for _, walkRoot := range walkRoots {
		if err := filepath.WalkDir(walkRoot, visit); err != nil {
			// A scoped path that no longer exists is the ordinary shape of a
			// delete: its absence is exactly the change being recorded.
			if os.IsNotExist(err) && walkRoot != root {
				continue
			}
			return scannedVault{}, nil, err
		}
	}
	workspaces, folders, workspaceWarnings, err := scanTreeSnapshots(root, previous.Workspaces, previous.Folders)
	if err != nil {
		return scannedVault{}, nil, err
	}
	for workspaceID, workspace := range workspaces {
		result.Workspaces[workspaceID] = workspace
	}
	for folderID, folder := range folders {
		result.Folders[folderID] = folder
	}
	for _, warning := range workspaceWarnings {
		warnings = append(warnings, warning)
		if strings.HasPrefix(warning, "duplicate-workspace-id: ") {
			path := strings.TrimPrefix(warning, "duplicate-workspace-id: ")
			result.Unresolved[path] = warning
			removeEntriesUnder(result.Entries, path)
		}
	}
	treeOrder, initialized, warning, err := scanWorkspaceTreeOrder(root)
	if err != nil {
		return scannedVault{}, nil, err
	}
	result.TreeOrder = treeOrder
	result.TreeOrderInitialized = initialized
	if warning != "" {
		result.TreeOrderInvalid = true
		warnings = append(warnings, warning)
	}
	sort.Strings(warnings)
	return result, warnings, nil
}

func scanWorkspaceTreeOrder(root string) (json.RawMessage, bool, string, error) {
	data, err := os.ReadFile(workspacetree.OrderMetadataPath(root))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, "", nil
		}
		return nil, false, "", fmt.Errorf("read workspace tree order: %w", err)
	}
	state, err := workspacetree.ParseOrderState(data)
	if err != nil {
		return nil, false, "invalid-workspace-tree-order: " + err.Error(), nil
	}
	canonical, err := workspacetree.MarshalOrderState(state)
	if err != nil {
		return nil, false, "", err
	}
	return json.RawMessage(canonical), true, "", nil
}

func scanTreeSnapshots(root string, preferredWS map[string]WorkspaceSnapshot, preferredF map[string]FolderSnapshot) (map[string]WorkspaceSnapshot, map[string]FolderSnapshot, []string, error) {
	wsCandidates := make(map[string][]WorkspaceSnapshot)
	fCandidates := make(map[string][]FolderSnapshot)
	var warnings []string

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path == root {
			return nil
		}
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if excludedFromSync(root, rel) {
			return filepath.SkipDir
		}

		// Check for workspace marker.
		wsMarkerPath := filepath.Join(path, ".verstak", "workspace.json")
		if data, err := os.ReadFile(wsMarkerPath); err == nil {
			var marker struct {
				WorkspaceID string `json:"workspaceId"`
			}
			if json.Unmarshal(data, &marker) != nil || !isValidUUID(marker.WorkspaceID) {
				warnings = append(warnings, "invalid-workspace-id: "+rel)
				return filepath.SkipDir
			}
			wsCandidates[marker.WorkspaceID] = append(wsCandidates[marker.WorkspaceID], WorkspaceSnapshot{
				WorkspaceID: marker.WorkspaceID,
				Path:        rel,
			})
			return filepath.SkipDir // Stop at workspace.
		}

		// Check for folder marker.
		fMarkerPath := filepath.Join(path, ".verstak", "folder.json")
		if data, err := os.ReadFile(fMarkerPath); err == nil {
			var marker struct {
				FolderID string `json:"folderId"`
			}
			if json.Unmarshal(data, &marker) != nil || !isValidUUID(marker.FolderID) {
				warnings = append(warnings, "invalid-folder-id: "+rel)
				return nil
			}
			fCandidates[marker.FolderID] = append(fCandidates[marker.FolderID], FolderSnapshot{
				FolderID: marker.FolderID,
				Path:     rel,
				Name:     filepath.Base(filepath.FromSlash(rel)),
			})
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}

	// Resolve workspaces.
	workspaces := make(map[string]WorkspaceSnapshot, len(wsCandidates))
	for wsID, choices := range wsCandidates {
		sort.Slice(choices, func(i, j int) bool { return choices[i].Path < choices[j].Path })
		selected := choices[0]
		if old, ok := preferredWS[wsID]; ok {
			for _, c := range choices {
				if c.Path == old.Path {
					selected = c
					break
				}
			}
		}
		workspaces[wsID] = selected
		for _, c := range choices {
			if c.Path != selected.Path {
				warnings = append(warnings, "duplicate-workspace-id: "+c.Path)
			}
		}
	}

	// Resolve folders.
	folders := make(map[string]FolderSnapshot, len(fCandidates))
	for fID, choices := range fCandidates {
		sort.Slice(choices, func(i, j int) bool { return choices[i].Path < choices[j].Path })
		selected := choices[0]
		if old, ok := preferredF[fID]; ok {
			for _, c := range choices {
				if c.Path == old.Path {
					selected = c
					break
				}
			}
		}
		folders[fID] = selected
		for _, c := range choices {
			if c.Path != selected.Path {
				warnings = append(warnings, "duplicate-folder-id: "+c.Path)
			}
		}
	}

	return workspaces, folders, warnings, nil
}

func isValidUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

func readWorkspaceMetadataSnapshot(root, name string) (json.RawMessage, error) {
	path := filepath.Join(root, ".verstak", "workspaces", name, "metadata.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workspace metadata %s: %w", name, err)
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("invalid workspace metadata: %s", name)
	}
	return json.RawMessage(append([]byte(nil), data...)), nil
}

func excludedFromSync(vaultRoot, rel string) bool {
	if gitservice.IsManagedCheckoutPath(vaultRoot, rel) {
		return true
	}
	rel = filepath.ToSlash(rel)
	for _, segment := range strings.Split(rel, "/") {
		if strings.EqualFold(segment, ".verstak") || strings.EqualFold(segment, ".git") {
			return true
		}
	}
	base := filepath.Base(rel)
	return strings.HasPrefix(base, ".verstak-write-") || strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".swp") || strings.HasSuffix(base, "~")
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func snapshotFromScan(current scannedVault, previous Snapshot, previousExists bool) Snapshot {
	next := newSnapshot()
	if !current.ScannedAt.IsZero() {
		next.ScannedAt = current.ScannedAt.Format(time.RFC3339Nano)
	}
	for path, entry := range current.Entries {
		next.Entries[path] = entry
	}
	for workspaceID, workspace := range current.Workspaces {
		next.Workspaces[workspaceID] = workspace
	}
	for folderID, folder := range current.Folders {
		folder.Folders = make(map[string]FolderIdentitySnapshot)
		folder.Workspaces = make(map[string]WorkspaceIdentitySnapshot)
		next.Folders[folderID] = folder
	}
	if current.TreeOrderInvalid && previousExists {
		next.TreeOrder = append(json.RawMessage(nil), previous.TreeOrder...)
		next.TreeOrderInitialized = previous.TreeOrderInitialized
	} else {
		next.TreeOrder = append(json.RawMessage(nil), current.TreeOrder...)
		next.TreeOrderInitialized = current.TreeOrderInitialized
	}
	// Populate nested identity maps: each folder contains all folders/workspaces
	// whose paths are prefixed by this folder's path.
	for folderID, folder := range next.Folders {
		for childFID, childF := range current.Folders {
			if childFID != folderID && isPathPrefix(folder.Path, childF.Path) {
				suffix := strings.TrimPrefix(childF.Path, folder.Path+"/")
				folder.Folders[childFID] = FolderIdentitySnapshot{
					FolderID: childFID,
					Path:     suffix,
				}
			}
		}
		for childWSID, childWS := range current.Workspaces {
			if isPathPrefix(folder.Path, childWS.Path) {
				suffix := strings.TrimPrefix(childWS.Path, folder.Path+"/")
				folder.Workspaces[childWSID] = WorkspaceIdentitySnapshot{
					WorkspaceID: childWSID,
					Path:        suffix,
				}
			}
		}
	}
	for workspaceID, workspace := range previous.TrashedWorkspaces {
		next.TrashedWorkspaces[workspaceID] = workspace
	}
	for folderID, folder := range previous.TrashedFolders {
		next.TrashedFolders[folderID] = folder
	}
	for path, message := range current.Unresolved {
		next.Unresolved[path] = message
		copyEntriesUnder(next.Entries, previous.Entries, path)
	}
	if !previousExists {
		return next
	}
	for path, message := range previous.Unresolved {
		if _, supported := current.Entries[path]; supported {
			continue
		}
		if _, stillUnsupported := current.Unresolved[path]; stillUnsupported {
			continue
		}
		next.Unresolved[path] = "unresolved sync file disappeared before it could be synchronized: " + message
		copyEntriesUnder(next.Entries, previous.Entries, path)
	}
	return next
}

func diffSnapshots(previous, next Snapshot, deviceID, vaultRoot string) ([]Op, Snapshot, error) {
	folderOps, err := diffFolderSnapshots(&previous, &next, deviceID)
	if err != nil {
		return nil, next, err
	}
	workspaceOps, err := diffWorkspaceSnapshots(&previous, &next, deviceID)
	if err != nil {
		return nil, next, err
	}
	semanticOps := append(folderOps, workspaceOps...)
	orderOps, err := diffWorkspaceTreeOrder(previous, next, deviceID)
	if err != nil {
		return nil, next, err
	}

	// Collect paths owned by trashed folders (subtree owners).
	trashedPaths := make(map[string]bool)
	for folderID, oldFolder := range previous.Folders {
		if _, active := next.Folders[folderID]; !active {
			trashedPaths[oldFolder.Path] = true
		}
	}
	var createsOrUpdates []Op
	var deletes []Op
	for path, entry := range next.Entries {
		old, existed := previous.Entries[path]
		if existed && entriesEqual(old, entry) {
			continue
		}
		if unresolvedPath(next.Unresolved, path) {
			continue
		}
		opType := OpCreate
		if existed {
			opType = OpUpdate
		}
		payload, err := payloadForEntry(vaultRoot, entry)
		if err != nil {
			return nil, next, err
		}
		createsOrUpdates = append(createsOrUpdates, newSnapshotOp(deviceID, entry.Type, path, opType, payload))
	}
	for path, old := range previous.Entries {
		if _, exists := next.Entries[path]; exists {
			continue
		}
		if unresolvedPath(previous.Unresolved, path) {
			continue
		}
		// Skip entries under trashed folders (subtree owner handles them).
		underTrashed := false
		for tp := range trashedPaths {
			if isPathPrefix(tp, path) {
				underTrashed = true
				break
			}
		}
		if underTrashed {
			continue
		}
		deletes = append(deletes, newSnapshotOp(deviceID, old.Type, path, OpDelete, map[string]string{"path": path}))
	}
	sort.Slice(createsOrUpdates, func(i, j int) bool {
		left, right := createsOrUpdates[i], createsOrUpdates[j]
		leftDepth, rightDepth := pathDepth(left.EntityID), pathDepth(right.EntityID)
		if leftDepth != rightDepth {
			return leftDepth < rightDepth
		}
		if left.EntityType != right.EntityType {
			return left.EntityType == EntityFolder
		}
		return left.EntityID < right.EntityID
	})
	sort.Slice(deletes, func(i, j int) bool {
		left, right := deletes[i], deletes[j]
		leftDepth, rightDepth := pathDepth(left.EntityID), pathDepth(right.EntityID)
		if leftDepth != rightDepth {
			return leftDepth > rightDepth
		}
		if left.EntityType != right.EntityType {
			return left.EntityType == EntityFile
		}
		return left.EntityID < right.EntityID
	})
	ops := append(semanticOps, orderOps...)
	ops = append(ops, createsOrUpdates...)
	ops = append(ops, deletes...)
	return ops, next, nil
}

func diffWorkspaceTreeOrder(previous, next Snapshot, deviceID string) ([]Op, error) {
	if !previous.TreeOrderInitialized && !next.TreeOrderInitialized {
		return nil, nil
	}
	if previous.TreeOrderInitialized == next.TreeOrderInitialized && equalJSON(previous.TreeOrder, next.TreeOrder) {
		return nil, nil
	}
	payload := next.TreeOrder
	if !next.TreeOrderInitialized {
		empty, err := workspacetree.MarshalOrderState(workspacetree.OrderState{
			Version:  workspacetree.OrderVersion,
			Children: map[string][]string{},
		})
		if err != nil {
			return nil, err
		}
		payload = json.RawMessage(empty)
	}
	return []Op{newSnapshotOp(
		deviceID,
		EntityWorkspaceTreeOrder,
		WorkspaceTreeOrderEntityID,
		OpUpdate,
		payload,
	)}, nil
}

func equalJSON(left, right []byte) bool {
	var compactLeft, compactRight bytes.Buffer
	if json.Compact(&compactLeft, left) != nil || json.Compact(&compactRight, right) != nil {
		return bytes.Equal(left, right)
	}
	return bytes.Equal(compactLeft.Bytes(), compactRight.Bytes())
}

func diffFolderSnapshots(previous, next *Snapshot, deviceID string) ([]Op, error) {
	var ops []Op
	if !previous.WorkspacesInitialized {
		return ops, nil
	}
	// Detected deleted folders.
	for folderID, oldFolder := range previous.Folders {
		if _, active := next.Folders[folderID]; !active {
			// Moved to trash.
			next.TrashedFolders[folderID] = oldFolder
			ops = append(ops, newFolderSnapshotOp(deviceID, folderID, OpTrash, oldFolder, ""))
		}
	}
	// Detected new/restored folders.
	for folderID, currentFolder := range next.Folders {
		if oldFolder, wasActive := previous.Folders[folderID]; wasActive {
			if currentFolder.Path != oldFolder.Path {
				opType := OpMove
				if filepath.Base(filepath.FromSlash(currentFolder.Path)) != filepath.Base(filepath.FromSlash(oldFolder.Path)) {
					opType = OpRename
				}
				ops = append(ops, newFolderSnapshotOp(deviceID, folderID, opType, currentFolder, oldFolder.Path))
			}
			continue
		}
		if _, wasTrashed := previous.TrashedFolders[folderID]; wasTrashed {
			ops = append(ops, newFolderSnapshotOp(deviceID, folderID, OpRestore, currentFolder, ""))
			delete(next.TrashedFolders, folderID)
			continue
		}
		ops = append(ops, newFolderSnapshotOp(deviceID, folderID, OpCreate, currentFolder, ""))
	}
	// Permanently purged.
	for folderID := range previous.TrashedFolders {
		if _, stillTrashed := next.TrashedFolders[folderID]; !stillTrashed {
			ops = append(ops, newFolderSnapshotOp(deviceID, folderID, OpDelete, FolderSnapshot{FolderID: folderID}, ""))
		}
	}
	sort.Slice(ops, func(i, j int) bool {
		return pathDepth(ops[i].EntityID) < pathDepth(ops[j].EntityID)
	})
	return ops, nil
}

func newFolderSnapshotOp(deviceID, folderID, opType string, folder FolderSnapshot, previousPath string) Op {
	payload, _ := json.Marshal(map[string]interface{}{
		"folderId":     folderID,
		"path":         folder.Path,
		"previousPath": previousPath,
	})
	return newSnapshotOp(deviceID, EntityWorkspaceFolder, folderID, opType, json.RawMessage(payload))
}

func diffWorkspaceSnapshots(previous, next *Snapshot, deviceID string) ([]Op, error) {
	var ops []Op
	if !previous.WorkspacesInitialized {
		return ops, nil
	}
	// Collect trashed folder paths so we skip child workspaces.
	trashedFolderPaths := make(map[string]bool)
	for folderID, oldFolder := range previous.Folders {
		if _, active := next.Folders[folderID]; !active {
			trashedFolderPaths[oldFolder.Path] = true
		}
	}
	for workspaceID, oldWorkspace := range previous.Workspaces {
		currentWorkspace, active := next.Workspaces[workspaceID]
		if active {
			if currentWorkspace.Path != oldWorkspace.Path {
				ops = append(ops, newWorkspaceSnapshotOp(deviceID, workspaceID, OpRename, currentWorkspace, oldWorkspace.Path))
				remapEntriesPrefix(previous.Entries, oldWorkspace.Path, currentWorkspace.Path)
			}
			continue
		}
		// Skip workspace trash if it's inside a trashed folder (subtree owner).
		insideTrashedFolder := false
		for fp := range trashedFolderPaths {
			if isPathPrefix(fp, oldWorkspace.Path) {
				insideTrashedFolder = true
				break
			}
		}
		if insideTrashedFolder {
			continue
		}
		ops = append(ops, newWorkspaceSnapshotOp(deviceID, workspaceID, OpTrash, oldWorkspace, ""))
		oldWorkspace.Entries = entriesUnder(previous.Entries, oldWorkspace.Path)
		removeEntriesUnder(previous.Entries, oldWorkspace.Path)
		next.TrashedWorkspaces[workspaceID] = oldWorkspace
	}
	for workspaceID, currentWorkspace := range next.Workspaces {
		if _, alreadyActive := previous.Workspaces[workspaceID]; alreadyActive {
			continue
		}
		if trashedWorkspace, wasTrashed := previous.TrashedWorkspaces[workspaceID]; wasTrashed {
			ops = append(ops, newWorkspaceSnapshotOp(deviceID, workspaceID, OpRestore, currentWorkspace, ""))
			copyRemappedEntries(previous.Entries, trashedWorkspace.Entries, trashedWorkspace.Path, currentWorkspace.Path)
			delete(next.TrashedWorkspaces, workspaceID)
			continue
		}
		ops = append(ops, newWorkspaceSnapshotOp(deviceID, workspaceID, OpCreate, currentWorkspace, ""))
		// The semantic create owns the directory. Keep it in the saved
		// snapshot, otherwise the next scan emits a spurious folder create.
		if entry, ok := next.Entries[currentWorkspace.Path]; ok {
			previous.Entries[currentWorkspace.Path] = entry
		}
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].OpType != ops[j].OpType {
			return workspaceOpOrder(ops[i].OpType) < workspaceOpOrder(ops[j].OpType)
		}
		return ops[i].EntityID < ops[j].EntityID
	})
	return ops, nil
}

func workspaceOpOrder(opType string) int {
	switch opType {
	case OpCreate:
		return 0
	case OpRename:
		return 1
	case OpRestore:
		return 2
	case OpTrash:
		return 3
	default:
		return 4
	}
}

type snapshotWorkspacePayload struct {
	WorkspaceID  string          `json:"workspaceId"`
	Path         string          `json:"path"`
	PreviousPath string          `json:"previousPath,omitempty"`
	Name         string          `json:"name"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
}

func newWorkspaceSnapshotOp(deviceID, workspaceID, opType string, workspace WorkspaceSnapshot, previousPath string) Op {
	payload, _ := json.Marshal(snapshotWorkspacePayload{
		WorkspaceID:  workspaceID,
		Path:         workspace.Path,
		PreviousPath: previousPath,
		Name:         workspace.Path,
		Metadata:     workspace.Metadata,
	})
	return newSnapshotOp(deviceID, EntityWorkspace, workspaceID, opType, json.RawMessage(payload))
}

func acceptWorkspaceLifecycle(previous Snapshot, next *Snapshot) {
	for workspaceID, oldWorkspace := range previous.Workspaces {
		if _, stillActive := next.Workspaces[workspaceID]; !stillActive {
			oldWorkspace.Entries = entriesUnder(previous.Entries, oldWorkspace.Path)
			next.TrashedWorkspaces[workspaceID] = oldWorkspace
		}
	}
	for workspaceID := range next.Workspaces {
		delete(next.TrashedWorkspaces, workspaceID)
	}
	// Permanently purged.
	for workspaceID := range previous.TrashedWorkspaces {
		if _, stillTrashed := next.TrashedWorkspaces[workspaceID]; !stillTrashed {
			// Purge is not explicitly diffed here; handled by trashed list disappearing.
			_ = workspaceID
		}
	}
}

func unresolvedPath(unresolved map[string]string, path string) bool {
	for unresolvedPath := range unresolved {
		if path == unresolvedPath || strings.HasPrefix(path, unresolvedPath+"/") {
			return true
		}
	}
	return false
}

func copyEntriesUnder(destination, source map[string]SnapshotEntry, root string) {
	for path, entry := range source {
		if path == root || strings.HasPrefix(path, root+"/") {
			destination[path] = entry
		}
	}
}

func removeEntriesUnder(entries map[string]SnapshotEntry, root string) {
	for path := range entries {
		if path == root || strings.HasPrefix(path, root+"/") {
			delete(entries, path)
		}
	}
}

func remapEntriesPrefix(entries map[string]SnapshotEntry, oldPrefix, newPrefix string) {
	type remappedEntry struct {
		oldPath string
		entry   SnapshotEntry
	}
	var remapped []remappedEntry
	for path, entry := range entries {
		if path != oldPrefix && !strings.HasPrefix(path, oldPrefix+"/") {
			continue
		}
		suffix := strings.TrimPrefix(path, oldPrefix)
		entry.Path = newPrefix + suffix
		remapped = append(remapped, remappedEntry{oldPath: path, entry: entry})
	}
	for _, item := range remapped {
		delete(entries, item.oldPath)
		entries[item.entry.Path] = item.entry
	}
}

func entriesUnder(entries map[string]SnapshotEntry, root string) map[string]SnapshotEntry {
	result := make(map[string]SnapshotEntry)
	copyEntriesUnder(result, entries, root)
	return result
}

func copyRemappedEntries(destination, source map[string]SnapshotEntry, oldPrefix, newPrefix string) {
	for path, entry := range source {
		if path != oldPrefix && !strings.HasPrefix(path, oldPrefix+"/") {
			continue
		}
		suffix := strings.TrimPrefix(path, oldPrefix)
		entry.Path = newPrefix + suffix
		destination[entry.Path] = entry
	}
}

func entriesEqual(left, right SnapshotEntry) bool {
	return left.Type == right.Type && left.Size == right.Size && left.Hash == right.Hash
}

func payloadForEntry(vaultRoot string, entry SnapshotEntry) (map[string]interface{}, error) {
	payload := map[string]interface{}{"path": entry.Path, "contentHash": entry.Hash}
	if entry.Type == EntityFolder {
		return payload, nil
	}
	path := filepath.Join(vaultRoot, filepath.FromSlash(entry.Path))
	if hash, err := sha256File(path); err != nil {
		return nil, err
	} else if hash != entry.Hash {
		return nil, fmt.Errorf("file changed during scan: %s", entry.Path)
	}
	if entry.Size > corefiles.MaxTextFileBytes {
		if err := cacheBlob(path, BlobCachePath(vaultRoot, entry.Hash), entry.Hash); err != nil {
			return nil, err
		}
		payload["blob"] = map[string]interface{}{"sha256": entry.Hash, "size": entry.Size}
		return payload, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if isSyncText(data) {
		payload["content"] = string(data)
		return payload, nil
	}
	if err := cacheBlob(path, BlobCachePath(vaultRoot, entry.Hash), entry.Hash); err != nil {
		return nil, err
	}
	payload["blob"] = map[string]interface{}{"sha256": entry.Hash, "size": entry.Size}
	return payload, nil
}

func cacheBlob(source, destination, wantHash string) error {
	if info, err := os.Lstat(destination); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("blob cache target is not a regular file")
		}
		if hash, err := sha256File(destination); err == nil && hash == wantHash {
			return nil
		}
		if err := os.Remove(destination); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o750); err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".blob-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, hash), in); err != nil {
		_ = tmp.Close()
		return err
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != wantHash {
		_ = tmp.Close()
		return fmt.Errorf("file changed during blob staging")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destination); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func newSnapshotOp(deviceID, entityType, entityID, opType string, payload interface{}) Op {
	data, _ := json.Marshal(payload)
	id := uuid.NewString()
	return Op{
		ID:          id,
		OpID:        id,
		DeviceID:    deviceID,
		EntityType:  entityType,
		EntityID:    entityID,
		OpType:      opType,
		PayloadJSON: string(data),
		CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func isPathPrefix(prefix, target string) bool {
	if prefix == target {
		return true
	}
	return len(target) > len(prefix) && target[:len(prefix)] == prefix && target[len(prefix)] == '/'
}

// pathParent returns the containing directory of a vault-relative path, or an
// empty string when the path already sits at the vault root.
func pathParent(path string) string {
	index := strings.LastIndex(path, "/")
	if index <= 0 {
		return ""
	}
	return path[:index]
}

func pathDepth(path string) int {
	if path == "" {
		return 0
	}
	return strings.Count(path, "/") + 1
}

func isSyncText(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	for _, r := range string(data) {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}
