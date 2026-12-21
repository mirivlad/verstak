import { test, expect } from '@playwright/test';
import { waitForAppReady, setupConsoleCollector, resetMockState } from './helpers.js';

test.describe('Command Palette', () => {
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

  test('opens with keyboard, filters commands, and executes registered frontend handler', async ({ page }) => {
    await page.locator('.sidebar .plugin-item').filter({ hasText: 'Platform Test' }).click();
    await expect(page.locator('.pt-root')).toBeVisible({ timeout: 10000 });

    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');

    const palette = page.locator('.command-palette');
    await expect(palette).toBeVisible();
    await expect(palette.locator('[data-command-id="verstak.platform-test.show-version"]')).toBeVisible();

    await palette.locator('[data-command-palette-input]').fill('version');
    await expect(palette.locator('[data-command-id="verstak.platform-test.show-version"]')).toBeVisible();
    await expect(palette.locator('[data-command-id="verstak.platform-test.run-tests"]')).not.toBeVisible();

    await page.keyboard.press('Enter');

    await expect(palette).not.toBeVisible();
    await expect(page.locator('[data-command-palette-status="success"]')).toContainText('Show Version Info');
    await expect(page.locator('[data-command-palette-status="success"]')).toContainText('handled');
  });

  test('Escape closes the palette without changing current view', async ({ page }) => {
    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');
    await expect(page.locator('.command-palette')).toBeVisible();

    await page.keyboard.press('Escape');

    await expect(page.locator('.command-palette')).not.toBeVisible();
    await expect(page.locator('.workspace-host')).toBeVisible();
  });

  test('shows user workflow commands before diagnostics and opens workspace tools', async ({ page }) => {
    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');

    const palette = page.locator('.command-palette');
    await expect(palette).toBeVisible();
    const items = palette.locator('.command-palette-item');
    await expect(items.nth(0)).toHaveAttribute('data-command-id', 'verstak.shell.open-overview');
    await expect(items.nth(1)).toHaveAttribute('data-command-id', 'verstak.shell.open-files');
    await expect(items.nth(2)).toHaveAttribute('data-command-id', 'verstak.shell.open-browser-inbox');
    await expect(palette.locator('[data-command-id="verstak.shell.open-activity"]')).toHaveCount(0);

    await palette.locator('[data-command-palette-input]').fill('browser');
    await expect(palette.locator('[data-command-id="verstak.shell.open-browser-inbox"]')).toBeVisible();
    await expect(palette.locator('[data-command-id="verstak.platform-test.run-tests"]')).not.toBeVisible();

    await page.keyboard.press('Enter');

    await expect(palette).not.toBeVisible();
    await expect(page.getByRole('tab', { name: 'Browser' })).toHaveAttribute('aria-selected', 'true');
    await expect(page.locator('.browser-inbox-root')).toBeVisible({ timeout: 10000 });
  });

  test('starts file creation workflows from user commands', async ({ page }) => {
    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');

    let palette = page.locator('.command-palette');
    await palette.locator('[data-command-palette-input]').fill('markdown');
    await expect(palette.locator('[data-command-id="verstak.shell.create-markdown"]')).toBeVisible();
    await page.keyboard.press('Enter');

    await expect(palette).not.toBeVisible();
    await expect(page.getByRole('tab', { name: 'Files' })).toHaveAttribute('aria-selected', 'true');
    await expect(page.locator('.files-root')).toBeVisible({ timeout: 10000 });
    await expect(page.locator('[data-files-create-input]')).toBeVisible();

    await page.locator('[data-files-create-input]').fill('Palette Note.md');
    await page.locator('[data-files-create-modal] .files-modal-btn.confirm').click();
    await expect(page.locator('[data-resource-path="Project/Palette Note.md"]')).toBeVisible({ timeout: 10000 });

    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');
    palette = page.locator('.command-palette');
    await palette.locator('[data-command-palette-input]').fill('text file');
    await expect(palette.locator('[data-command-id="verstak.shell.create-text"]')).toBeVisible();
    await page.keyboard.press('Enter');

    await expect(page.locator('[data-files-create-input]')).toBeVisible();
    await page.locator('[data-files-create-input]').fill('Palette Text.txt');
    await page.locator('[data-files-create-modal] .files-modal-btn.confirm').click();
    await expect(page.locator('[data-resource-path="Project/Palette Text.txt"]')).toBeVisible({ timeout: 10000 });
  });

  test('runs sync workflow commands', async ({ page }) => {
    await page.evaluate(async () => {
      const err = await window.go.api.App.PluginSyncConfigure('verstak.sync', 'https://sync.example.test', 'alice', 'secret', '');
      if (err) throw new Error(err);
    });

    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');

    let palette = page.locator('.command-palette');
    await palette.locator('[data-command-palette-input]').fill('sync now');
    await expect(palette.locator('[data-command-id="verstak.shell.sync-now"]')).toBeVisible();
    await page.keyboard.press('Enter');

    await expect(palette).not.toBeVisible();
    await expect(page.locator('[data-command-palette-status="success"]')).toContainText('Sync Now');
    await expect(page.locator('[data-command-palette-status="success"]')).toContainText('handled');

    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');
    palette = page.locator('.command-palette');
    await palette.locator('[data-command-palette-input]').fill('sync settings');
    await expect(palette.locator('[data-command-id="verstak.shell.open-sync-settings"]')).toBeVisible();
    await page.keyboard.press('Enter');

    // Plugin settings now open in the settings window at that plugin's own
    // section, rather than as a modal inside the Plugin Manager.
    await expect(page.locator('[data-settings-window]')).toBeVisible({ timeout: 10000 });
    await expect(page.locator('[data-settings-section^="plugin:verstak.sync:"]'))
      .toHaveAttribute('aria-selected', 'true');
  });

  test('opens the specific persisted sync failure without exposing backend details', async ({ page }) => {
    await page.evaluate(() => {
      const lastError = 'pull apply failed at sequence 6 for file Профиль/Notes/qqq1.md (test-id): parent-not-found: Профиль/Notes';
      window.go.api.App.PluginSyncNow = () => Promise.resolve([{}, lastError]);
      window.go.api.App.PluginSyncStatus = () => Promise.resolve([{ configured: true, lastError }, '']);
    });

    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');
    await page.locator('[data-command-palette-input]').fill('sync now');
    await page.keyboard.press('Enter');

    const settings = page.locator('[data-settings-window]');
    await expect(settings).toContainText('Operation 6 · Профиль/Notes/qqq1.md');
    await expect(settings).toContainText('The parent folder is missing.');
    await expect(settings).not.toContainText('test-id');
  });

  test('keeps technical command failures out of the palette status', async ({ page }) => {
    await page.evaluate(() => {
      window.go.api.App.PluginSyncNow = () => Promise.resolve('[plugin:verstak.sync] sync.now failed: internal service code 42');
    });

    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+K' : 'Control+K');
    const palette = page.locator('.command-palette');
    await palette.locator('[data-command-palette-input]').fill('sync now');
    await page.keyboard.press('Enter');

    const status = page.locator('[data-command-palette-status="error"]');
    await expect(status).toContainText('Could not run Sync Now. Please try again.');
    await expect(status).not.toContainText('[plugin:');
    await expect(status).not.toContainText('sync.now');
  });
});
