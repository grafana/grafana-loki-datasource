import { expect, test } from '@grafana/plugin-e2e';
import { type Locator, type Page } from '@playwright/test';

import { isCloudRun, resolveDataSourceUid } from './env';

function exploreUrl(dataSourceUid: string, expr: string, editorMode = 'code'): string {
  const panes = JSON.stringify({
    a: {
      datasource: dataSourceUid,
      queries: [
        {
          refId: 'A',
          expr,
          queryType: 'range',
          editorMode,
          datasource: { type: 'loki', uid: dataSourceUid },
        },
      ],
      range: { from: 'now-3h', to: 'now' },
    },
  });
  return `/explore?orgId=1&schemaVersion=1&panes=${encodeURIComponent(panes)}`;
}

async function navigateToExplore(page: Page, expr: string, editorMode = 'code') {
  await page.goto(exploreUrl(await resolveDataSourceUid(page), expr, editorMode));
}

async function rightEdgeOf(locator: Locator): Promise<number> {
  const box = await locator.boundingBox();
  if (!box) {
    throw new Error('Expected the element to be visible');
  }
  return box.x + box.width;
}

test.describe('Query editor', () => {
  test.describe.configure({ mode: 'serial' });

  test.describe('rendering', () => {
    test('smoke: renders Builder and Code mode options', { tag: '@plugins' }, async ({ page }) => {
      await navigateToExplore(page, '');

      await expect(page.getByRole('radio', { name: 'Builder' })).toBeVisible();
      await expect(page.getByRole('radio', { name: 'Code' })).toBeVisible();
    });

    test('Code mode shows the LogQL editor', async ({ page }) => {
      await navigateToExplore(page, '', 'code');

      await expect(page.getByRole('radio', { name: 'Code' })).toBeChecked();
      await expect(
        page.getByRole('textbox', { name: 'Editor content;Press Alt+F1 for Accessibility Options.' })
      ).toBeVisible();
    });

    test('Builder mode shows Label filters UI', async ({ page }) => {
      await navigateToExplore(page, '', 'builder');

      await expect(page.getByRole('radio', { name: 'Builder' })).toBeChecked();
      await expect(page.getByText('Label filters')).toBeVisible();
      // The label selector combobox has aria-describedby="Select label" (not aria-label),
      // so we assert the label text is visible rather than querying by name.
      await expect(page.getByText('Select label')).toBeVisible();
    });
  });

  test.describe('Code mode', () => {
    test('can type a LogQL expression into the editor', async ({ page }) => {
      await navigateToExplore(page, '', 'code');

      await expect(page.getByRole('radio', { name: 'Code' })).toBeChecked();

      const editor = page.getByRole('textbox', {
        name: 'Editor content;Press Alt+F1 for Accessibility Options.',
      });
      await editor.click();
      await page.keyboard.press('ControlOrMeta+a');
      await page.keyboard.type('{job="e2e-test"}');

      await expect(editor).toHaveValue('{job="e2e-test"}');
    });

    test('switching from Builder to Code preserves mode after confirmation', async ({ page }) => {
      await navigateToExplore(page, '', 'builder');
      await expect(page.getByRole('radio', { name: 'Builder' })).toBeChecked();

      await page.getByRole('radio', { name: 'Code' }).click();

      // Handle optional "Cannot convert" confirmation dialog
      const continueBtn = page.getByRole('button', { name: 'Continue' });
      if (await continueBtn.isVisible({ timeout: 1000 }).catch(() => false)) {
        await continueBtn.click();
      }

      await expect(page.getByRole('radio', { name: 'Code' })).toBeChecked();
    });

    test('keeps the autocomplete popup inside the viewport while loading and after', async ({ page }) => {
      const viewportWidth = 1280;
      await page.setViewportSize({ width: viewportWidth, height: 800 });
      await page.route('**/api/ds/query**', async (route) => {
        if (route.request().postData()?.includes('loki-data-samples')) {
          await new Promise((resolve) => setTimeout(resolve, 2000));
        }
        await route.continue();
      });
      await navigateToExplore(page, 'sum(count_over_time({job="e2e-test"} | logfmt [5m])) by (app, lev)');

      await page.getByRole('textbox', { name: 'Editor content;Press Alt+F1 for Accessibility Options.' }).click();
      await page.keyboard.press('End');
      await page.keyboard.press('ArrowLeft');
      await page.keyboard.press('Control+Space');

      const popup = page.locator('.monaco-editor .suggest-widget.visible');
      await expect(popup).toContainText('Loading', { useInnerText: true });
      expect(await rightEdgeOf(popup)).toBeLessThanOrEqual(viewportWidth);

      await expect(popup).not.toContainText('Loading', { useInnerText: true });
      expect(await rightEdgeOf(popup)).toBeLessThanOrEqual(viewportWidth);
    });
  });

  test.describe('Builder mode', () => {
    test('shows line filter input for filtering log content', async ({ page }) => {
      await navigateToExplore(page, '', 'builder');

      await expect(page.getByRole('radio', { name: 'Builder' })).toBeChecked();
      await expect(page.getByText('Label filters')).toBeVisible();
      await expect(page.getByRole('textbox', { name: 'Find log lines that contains this text' })).toBeVisible();
    });
  });
});

test.describe('Query editor with fixture data', () => {
  test.describe.configure({ mode: 'serial' });
  test.beforeEach(() => {
    test.skip(isCloudRun, 'These queries depend on data seeded into the local Loki container.');
  });

  test('Code mode: log stream query returns results', async ({ page }) => {
    const responsePromise = page.waitForResponse(
      async (resp) => {
        if (!resp.url().includes('/api/ds/query')) {
          return false;
        }
        try {
          const body = await resp.json();
          return body?.results?.A !== undefined;
        } catch {
          return false;
        }
      },
      { timeout: 15000 }
    );

    await navigateToExplore(page, '{job="e2e-test"}');
    const response = await responsePromise;
    expect(response.status()).toBe(200);
    const body = await response.json();
    expect(body.results.A.frames).toBeDefined();
  });

  test('Code mode: filtered query by level returns results', async ({ page }) => {
    const responsePromise = page.waitForResponse(
      async (resp) => {
        if (!resp.url().includes('/api/ds/query')) {
          return false;
        }
        try {
          const body = await resp.json();
          return body?.results?.A !== undefined;
        } catch {
          return false;
        }
      },
      { timeout: 15000 }
    );

    await navigateToExplore(page, '{job="e2e-test", level="error"}');
    const response = await responsePromise;
    expect(response.status()).toBe(200);
    const body = await response.json();
    expect(body.results.A.frames).toBeDefined();
  });

  test('Code mode: metric query (rate) returns results', async ({ page }) => {
    const responsePromise = page.waitForResponse(
      async (resp) => {
        if (!resp.url().includes('/api/ds/query')) {
          return false;
        }
        try {
          const body = await resp.json();
          return body?.results?.A !== undefined;
        } catch {
          return false;
        }
      },
      { timeout: 15000 }
    );

    await navigateToExplore(page, 'rate({job="e2e-test"}[5m])');
    const response = await responsePromise;
    expect(response.status()).toBe(200);
    const body = await response.json();
    expect(body.results.A.frames).toBeDefined();
  });
});
