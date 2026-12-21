import { test, expect } from '@playwright/test';
import { waitForAppReady, setupConsoleCollector, resetMockState } from './helpers.js';

// The sync status bar is the one place other than the gear where a user reaches
// settings. It asks for its own settings without naming a panel, and that
// request both failed to open the panel and left the window unable to open
// anything else: every click on another section was undone on the next tick.
test.describe('Settings opened for a plugin', () => {
  let consoleCollector;

  test.beforeEach(async ({ page }) => {
    consoleCollector = setupConsoleCollector(page);
    await resetMockState(page);
    await page.goto('/');
    await waitForAppReady(page);
  });

  test.afterEach(async () => {
    consoleCollector.assertNoErrors();
  });

  test('sync issues open the local editor and require confirmation to publish', async ({ page }) => {
    await page.evaluate(() => {
      window.keepRequests = [];
      window.go.api.App.PluginSyncStatus = () => Promise.resolve([{
        configured: true,
        issues: window.keepRequests.length ? [] : [
          { id: 'one', sequence: 6, path: 'Project/Notes/Overview.md', reason: 'would replace local file', canKeep: true },
          { id: 'two', sequence: 7, path: 'Missing/child.md', reason: 'parent-not-found' }
        ]
      }, '']);
      window.go.api.App.PluginSyncKeepLocal = (_, id) => { window.keepRequests.push(id); return Promise.resolve(''); };
      window.go.api.App.PluginSyncNow = () => Promise.resolve([{}, '']);
    });
    await page.locator('.sync-status-bar').click();
    await page.locator('[data-open-sync-issues]').click();
    const dialog = page.locator('dialog[data-sync-issues]:visible');
    await expect(dialog).toContainText('The parent folder is missing.');
    await expect(dialog.getByRole('button', { name: 'Open in editor' })).toHaveCount(1);
    await dialog.getByRole('button', { name: 'Open in editor' }).click();
    await expect(page.locator('[data-editor-mode]')).toHaveAttribute('data-resource-path', 'Project/Notes/Overview.md');
    await page.locator('.main-content-header .close-btn').click();
    await page.locator('[data-open-sync-issues]').click();
    await dialog.getByRole('button', { name: 'Keep local version' }).click();
    await expect(dialog).toContainText('Replace the remote version');
    expect(await page.evaluate(() => window.keepRequests)).toEqual([]);
    await dialog.getByRole('button', { name: 'Send local file' }).click();
    await expect(dialog).toContainText('No unresolved issues.');
    expect(await page.evaluate(() => window.keepRequests)).toEqual(['one']);
  });

  test('the sync status bar opens sync settings, and the rest of the list still works', async ({ page }) => {
    // Both the click target and the panel are the shipped Sync frontend now.
    // The regression this covers is exactly a plugin calling
    // api.ui.openSettings() with no panel id, so it matters that the call comes
    // from the real plugin through the real API rather than from a hand-written
    // CustomEvent in the mock.
    await page.locator('.sync-status-bar').click();

    const syncSection = page.locator('[data-settings-section="plugin:verstak.sync:verstak.sync.settings"]');
    await expect(syncSection).toBeVisible();
    await expect(syncSection).toHaveAttribute('aria-selected', 'true');
    await expect(page.locator('.sync-settings-surface')).toBeVisible({ timeout: 10000 });

    // The window is not stuck on what was asked for.
    await page.locator('[data-settings-section="general"]').click();
    await expect(page.locator('[data-settings-section="general"]')).toHaveAttribute('aria-selected', 'true');
    await expect(syncSection).toHaveAttribute('aria-selected', 'false');
    await expect(page.locator('.sync-settings-surface')).toHaveCount(0);

    await page.locator('[data-settings-section="diagnostics"]').click();
    await expect(page.locator('[data-settings-collect-diagnostics]')).toBeVisible();
  });

  test('the gear opens settings with every section selectable', async ({ page }) => {
    await page.locator('[data-settings-menu-button]').click();
    await page.locator('[data-settings-section="plugins"]').click();
    await expect(page.locator('[data-settings-open-plugin-manager]')).toBeVisible();
    await page.locator('[data-settings-section="general"]').click();
    await expect(page.locator('[data-settings-section="general"]')).toHaveAttribute('aria-selected', 'true');
  });
});
