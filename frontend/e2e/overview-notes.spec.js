import { test, expect } from '@playwright/test';
import { waitForAppReady, setupConsoleCollector } from './helpers.js';

async function overview(page) {
  await page.locator('.wt-label').filter({ hasText: /^Project$/ }).click();
  await page.getByRole('tab', { name: 'Overview', exact: true }).click();
  await expect(page.locator('[data-overview-root]')).toBeVisible();
}

test.beforeEach(async ({ page }) => {
  await page.goto('/');
  await waitForAppReady(page);
  await page.evaluate(() => {
    window.__wailsMock.putVaultFile('Project/Notes/Alpha.md', '# Alpha\n\nFirst note body.');
    window.__wailsMock.putVaultFile('Project/Notes/Beta.md', '# Beta\n\nSecond note body.');
  });
  await page.getByRole('tab', { name: 'Notes', exact: true }).click();
  await overview(page);
});

test('Overview resumes distinct notes, opens the named resource and keeps the summary linked to the list', async ({ page }) => {
  const consoleCollector = setupConsoleCollector(page);
  for (const [title, body] of [['Beta', 'Second note body.'], ['Alpha', 'First note body.']]) {
    const card = page.locator('.overview-continue-item').filter({ has: page.locator('strong', { hasText: new RegExp(`^${title}$`) }) });
    await expect(card).toBeVisible();
    await expect(card.locator('.overview-continue-item-action')).toHaveText('Open');
    await card.click();
    await expect(page.locator('[data-editor-mode]')).toHaveAttribute('data-resource-path', `Project/Notes/${title}.md`);
    await expect(page.locator('[data-preview]')).toContainText(body);
    await overview(page);
  }

  await page.locator('[data-overview-summary="notes"]').click();
  await expect(page.locator('.notes-root')).toContainText('Alpha');
  await expect(page.locator('.notes-root')).toContainText('Beta');
  await expect(page.locator('[data-editor-mode]')).toHaveCount(0);

  await overview(page);
  await page.locator('.overview-resource-row').getByRole('button', { name: 'Open: Overview.md', exact: true }).click();
  await expect(page.locator('[data-editor-mode]')).toHaveAttribute('data-resource-path', 'Project/Notes/Overview.md');
  consoleCollector.assertNoErrors();
});

test('a note deleted after loading Overview leaves a useful error and the remaining Notes list', async ({ page }) => {
  const consoleCollector = setupConsoleCollector(page);
  const card = page.locator('.overview-continue-item').filter({ has: page.locator('strong', { hasText: /^Beta$/ }) });
  await expect(card).toBeVisible();
  await page.evaluate(async () => {
    const [, error] = await window.go.api.App.TrashVaultPath('verstak.notes', 'Project/Notes/Beta.md');
    if (error) throw new Error(error);
  });
  await card.click();
  await expect(page.locator('.notes-root')).toContainText('Could not open the note');
  await expect(page.locator('.notes-root')).toContainText('Alpha');
  await expect(page.locator('[data-editor-mode]')).toHaveCount(0);
  consoleCollector.assertNoErrors();
});

test('Notes follows nested folders and creates inside the selected folder', async ({ page }) => {
  await page.evaluate(() => {
    window.__wailsMock.putVaultFile('Project/Notes/Для книг/Глава.md', '# Текст');
    window.__wailsMock.putVaultFile('Project/Notes/Для книг/Архив/Черновик.markdown', '# Старое');
  });
  await page.getByRole('tab', { name: 'Notes', exact: true }).click();
  const folder = path => page.locator('[data-notes-folder="' + path + '"]');
  const books = 'Project/Notes/Для книг';
  await expect(page.locator('[data-note-title="Черновик"]')).toBeVisible();
  await folder(books).click();
  await expect(page.locator('[data-note-title]')).toHaveCount(1);
  await expect(page.locator('[data-note-title="Глава"]')).toBeVisible();
  await page.locator('.notes-toolbar [data-action=folder]').click();
  await page.locator('[data-notes-folder-input]').fill('Романы');
  await page.locator('[data-notes-folder-input]').press('Enter');
  await expect(folder(books + '/Романы')).toHaveAttribute('aria-current', 'true');
  await page.locator('.notes-toolbar [data-action=create]').click();
  await page.locator('[data-notes-create-input]').fill('Идея');
  await page.locator('[data-notes-create-input]').press('Enter');
  const editor = page.locator('[data-editor-mode]');
  await expect(editor).toHaveAttribute('data-resource-path', books + '/Романы/Идея.md');
  await editor.locator('.cm-content').fill('Изменено в Desktop');
  await page.keyboard.press('Control+s');
  await expect(editor.locator('[data-save-state]')).toHaveText('Saved');
  await overview(page);
  await page.getByRole('tab', { name: 'Notes', exact: true }).click();
  await folder(books + '/Романы').click();
  await expect(page.locator('[data-note-title="Идея"]')).toBeVisible();
});

test('native and DOM mouse navigation reopen the note and restore the nested list', async ({ page }) => {
  await page.evaluate(() => window.__wailsMock.putVaultFile('Project/Notes/Books/Chapter.md', '# Chapter'));
  await page.getByRole('tab', { name: 'Notes', exact: true }).click();
  const books = page.locator('[data-notes-folder="Project/Notes/Books"]');
  await books.click();
  await page.locator('[data-notes-filter]').fill('Chap');
  await page.locator('[data-note-title="Chapter"]').dblclick();
  const editor = page.locator('[data-editor-mode]');
  await expect(editor).toHaveAttribute('data-resource-path', 'Project/Notes/Books/Chapter.md');
  await page.evaluate(() => window.dispatchEvent(new CustomEvent('verstak:navigate-back')));
  await expect(books).toHaveAttribute('aria-current', 'true');
  await expect(page.locator('[data-notes-filter]')).toHaveValue('Chap');
  await page.dispatchEvent('body', 'mousedown', { button: 4, cancelable: true, bubbles: true });
  await expect(editor).toHaveAttribute('data-resource-path', 'Project/Notes/Books/Chapter.md');
  await page.dispatchEvent('body', 'mousedown', { button: 3, cancelable: true, bubbles: true });
  await expect(books).toHaveAttribute('aria-current', 'true');
  await page.evaluate(() => window.dispatchEvent(new CustomEvent('verstak:navigate-forward')));
  await expect(editor).toHaveAttribute('data-resource-path', 'Project/Notes/Books/Chapter.md');
});
