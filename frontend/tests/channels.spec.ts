import { test, expect, type Locator, type Page } from '@playwright/test'
import { gotoAndEnsureAuth, waitForGraphQLOperation } from './auth.utils'
import bundledCatalog from '../src/features/models/data/providers.json' with { type: 'json' }
import type { ProviderModel } from '../src/features/models/data/providers.schema'

const catalogModels = {
  openai: { models: [
    { id: 'catalog-old', release_date: '2020-01-01', type: 'chat' },
    { id: 'catalog-new-b', release_date: '2030-01-01' },
    { id: 'catalog-undated', release_date: 'unknown' },
    { id: 'catalog-new-a', release_date: '2030-01-01', type: 'chat' },
  ] },
  google: { models: [{ id: 'catalog-gemini', release_date: '2030-02-01' }] },
  zai: { models: [
    { id: 'catalog-undated', release_date: 'unknown' },
    { id: 'catalog-glm', release_date: '2030-03-01' },
    { id: 'catalog-new-b', release_date: '2030-04-01' },
    { id: 'catalog-new-a', release_date: '2030-04-01' },
  ] },
  opencode_go: { models: [{ id: 'catalog-opencode', release_date: '2030-04-01' }] },
}

// Exercise the dialog's real mutations, but terminate all online model operations at the fixture.
async function recordModelRequests(page: Page, fetchIDs: () => string[] | Promise<string[]> = () => []) {
  const operations: string[] = []
  await page.route('**/admin/graphql', async (route) => {
    const { operationName, variables } = route.request().postDataJSON()
    if (operationName !== 'FetchModels' && operationName !== 'SyncChannelModels') return route.fallback()
    operations.push(operationName)
    const data = operationName === 'FetchModels'
      ? { fetchModels: { models: (await fetchIDs()).map((id) => ({ id })), error: null } }
      : { syncChannelModels: { channelID: variables.channelID, supportedModels: [] } }
    await route.fulfill({ json: { data } })
  })
  return operations
}

async function expectLocalShortlist(section: Locator) {
  await expect(section.getByTestId('channel-fetch-models')).toHaveCount(0)
  await expect(section.getByTestId('quick-models-catalog')).toHaveCount(0)
  await expect(section).not.toContainText(/flagship or recent|旗舰或近期|catalog\s*:|目录来源|bundled fallback|内置兜底|updated\s+\d|更新于|2030-05-01T00:00:00Z/i)
}

async function expectNoShortlist(dialog: Locator) {
  for (const id of ['quick-models', 'quick-models-empty', 'add-selected-models-button']) {
    await expect(dialog.getByTestId(id)).toHaveCount(0)
  }
  await expect(dialog.getByText(/^(Quick Add Models|快速添加模型)$/)).toHaveCount(0)
}

async function expectAlignedModelFields(dialog: Locator) {
  // A full-width label box can still paint its text at the wrong edge.
  const textLeft = (loc: Locator) => loc.evaluate(el => {
    const range = document.createRange()
    range.selectNodeContents(el)
    return range.getBoundingClientRect().left
  })
  const box = (loc: Locator) => loc.evaluate(el => {
    const r = el.getBoundingClientRect()
    return { left: r.left, right: r.right, centerY: r.top + r.height / 2 }
  })
  const labelX = await textLeft(dialog.getByText('Base URL', { exact: true }))
  const column = await box(dialog.getByTestId('channel-base-url-input'))
  for (const label of [/^(原生请求兼容|Native request compatibility)$/, /^(支持的模型|Models)$/, /^(快速添加模型|Quick Add Models)$/]) {
    expect(Math.abs(await textLeft(dialog.getByText(label, { exact: true })) - labelX)).toBeLessThanOrEqual(1)
  }
  const manual = await box(dialog.getByPlaceholder(/^(Model ID|模型 ID)$/))
  const quick = await box(dialog.getByTestId('quick-models').getByRole('button').first())
  const model = await box(dialog.getByTestId('default-test-model-select'))
  const batch = await box(dialog.getByRole('button', { name: /^(批量添加|Batch Add)$/ }))
  for (const control of [manual, quick, model, await box(dialog.getByTestId('channel-native-request-compatibility'))]) {
    expect(Math.abs(control.left - column.left)).toBeLessThanOrEqual(1)
  }
  expect(Math.abs(batch.centerY - manual.centerY)).toBeLessThanOrEqual(1)
  expect(Math.abs(batch.right - column.right)).toBeLessThanOrEqual(1)
  expect(Math.abs(model.right - column.right)).toBeLessThanOrEqual(1)
  expect(await dialog.evaluate(el => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1)
  expect(await dialog.evaluate(el => [el.scrollLeft, el.scrollTop])).toEqual([0, 0])
}

test.describe('Admin Channels Management', () => {
  test.beforeEach(async ({ page }) => {
    // Increase timeout for authentication
    test.setTimeout(60000)
    await page.route('**/admin/graphql', async (route) => {
      const payload = route.request().postDataJSON()
      if (!payload?.query?.includes('query ProvidersCatalog')) return route.fallback()
      expect(payload.variables).toEqual({ filtered: false })
      await route.fulfill({ json: { data: { providersCatalog: {
        data: { providers: catalogModels }, source: 'upstream', fetchedAt: '2030-05-01T00:00:00Z', filtered: false,
      } } } })
    })
    await gotoAndEnsureAuth(page, '/channels')

    // Wait for page to fully load and channels table to appear
    await page.waitForTimeout(2000)
    
    // Wait for the channels table to be visible (indicates page is loaded)
    const channelsTable = page.locator('[data-testid="channels-table"]')
    await channelsTable.waitFor({ state: 'visible', timeout: 15000 })
  })

  test('Quick Add suggests a few flagships without fetching or removing configured models', async ({ page }) => {
    const operations = await recordModelRequests(page)
    await page.getByTestId('add-channel-button').click()
    const dialog = page.getByRole('dialog')
    const quickModels = dialog.getByTestId('quick-models')
    const badges = quickModels.locator('[data-testid^="quick-model-"]')
    const addSelected = dialog.getByTestId('add-selected-models-button')
    await expect(badges).toHaveText(['gpt-6.2-sol', 'gpt-6.2-astra'])
    await expectLocalShortlist(quickModels)
    await expect(dialog.getByTestId('channel-fetch-models')).toHaveCount(0)
    await expect(addSelected).toBeDisabled()
    const sol = quickModels.getByRole('button', { name: 'gpt-6.2-sol', exact: true })
    await sol.click()
    await expect(sol).toHaveAttribute('aria-pressed', 'true')
    await sol.click()
    await expect(addSelected).toBeDisabled()
    await sol.click()
    await addSelected.click()
    await expect(sol).toHaveAttribute('aria-pressed', 'false')
    await expectAlignedModelFields(dialog)
    // Adding an already configured suggestion must neither duplicate nor remove it.
    await sol.click()
    await addSelected.click()
    // A catalog ID omitted from the shortlist and a private upstream ID remain valid inputs.
    const input = dialog.getByPlaceholder(/^(Model ID|模型 ID)$/)
    for (const id of ['catalog-old', 'custom/Model-ID']) {
      await input.fill(id)
      await input.press('Enter')
    }
    await quickModels.getByTestId('quick-model-gpt-6.2-astra').click()

    for (const [provider, ids] of [
      ['anthropic', ['claude-opus-5-5', 'claude-fable-5-2']],
      ['gemini', ['gemini-4-neon', 'gemini-4-carbon']],
      ['zhipu', ['catalog-new-a', 'catalog-new-b', 'catalog-glm']],
      ['opencode_go', ['catalog-opencode']],
    ] as const) {
      await dialog.getByTestId(`provider-${provider}`).click()
      await expect(badges).toHaveText([...ids])
      await expect(addSelected).toBeDisabled()
      await expectLocalShortlist(quickModels)
      await quickModels.getByTestId(`quick-model-${ids[0]}`).click()
    }

    await dialog.getByTestId('provider-commandcode').click()
    await expectNoShortlist(dialog)
    await input.fill('manual/no-shortlist')
    await input.press('Enter')
    await dialog.getByTestId('default-test-model-select').click()
    await expect(page.getByRole('option')).toHaveText(['gpt-6.2-sol', 'catalog-old', 'custom/Model-ID', 'manual/no-shortlist'])
    expect(operations).toEqual([])
  })

  test('Quick Add uses bundled Bailian and Doubao catalogs without removing manual models', async ({ page }, testInfo) => {
    const operations = await recordModelRequests(page)
    await page.route('**/admin/graphql', async (route) => {
      const query = route.request().postDataJSON()?.query ?? ''
      if (!query.includes('query ProvidersCatalog')) return route.fallback()
      return route.fulfill({ json: { data: { providersCatalog: {
        data: bundledCatalog, source: 'fallback', fetchedAt: null, filtered: false,
      } } } })
    })
    await page.getByTestId('add-channel-button').click()
    const dialog = page.getByRole('dialog')
    const quickModels = dialog.getByTestId('quick-models')
    const badges = quickModels.locator('[data-testid^="quick-model-"]')
    const addSelected = dialog.getByTestId('add-selected-models-button')
    const input = dialog.getByPlaceholder(/^(Model ID|模型 ID)$/)
    for (const id of ['legacy/manual-model', 'qwen-max']) {
      await input.fill(id)
      await input.press('Enter')
    }
    const selected = ['legacy/manual-model', 'qwen-max']
    for (const [provider, catalog] of [
      ['bailian', bundledCatalog.providers.alibaba],
      ['doubao', bundledCatalog.providers.bytedance],
    ] as const) {
      const models: readonly ProviderModel[] = catalog.models
      const ids = [...new Set(models
        .filter((model) => (!model.type || model.type === 'chat') && model.experimental !== true &&
          (!model.modalities?.input || model.modalities.input.includes('text')) &&
          (!model.modalities?.output || model.modalities.output.includes('text')))
        .toSorted((a, b) => (Date.parse(b.release_date || '') || 0) - (Date.parse(a.release_date || '') || 0) ||
          (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))
        .map((model) => model.id))].slice(0, 3)
      expect(ids).toHaveLength(3)
      await dialog.getByTestId(`provider-${provider}`).click()
      await expect(badges).toHaveText([...ids])
      await expectLocalShortlist(quickModels)
      await quickModels.scrollIntoViewIfNeeded()
      await dialog.screenshot({ path: testInfo.outputPath(`quick-add-${provider}.png`), animations: 'disabled' })
      await expect(addSelected).toBeDisabled()
      await quickModels.getByRole('button', { name: ids[0], exact: true }).click()
      await addSelected.click()
      selected.push(ids[0])
      await dialog.getByTestId('api-format-select').click()
      await page.getByRole('option', { name: 'Anthropic (Messages)', exact: true }).click()
      await expect(badges).toHaveText([...ids])
      // Re-adding the same provider's model must not create duplicates.
      await quickModels.getByRole('button', { name: ids[0], exact: true }).click()
      await addSelected.click()
    }
    await dialog.getByTestId('provider-commandcode').click()
    await expectNoShortlist(dialog)
    await dialog.getByTestId('default-test-model-select').click()
    await expect(page.getByRole('option')).toHaveText(selected)
    expect(operations).toEqual([])
  })

  test('Quick Add ignores a fetched model response after switching provider away and back', async ({ page }) => {
    const { promise: fetchGate, resolve: releaseFetch } = Promise.withResolvers<void>()
    let replyID = 'stale-upstream-model'
    const operations = await recordModelRequests(page, async () => {
      await fetchGate
      return [replyID]
    })
    await page.getByTestId('add-channel-button').click()
    const dialog = page.getByRole('dialog')
    const quickModels = dialog.getByTestId('quick-models')
    const fetchButton = dialog.getByTestId('channel-fetch-models')
    const panelTitle = dialog.getByRole('heading', { name: /^(Fetched Models|已获取的模型)$/, includeHidden: true })
    const endpoint = 'https://models-fixture.invalid/v1'
    await dialog.getByTestId('channel-base-url-input').fill(endpoint)
    await expect(fetchButton).toHaveCount(0)
    await dialog.getByTestId('channel-api-key-input').fill('sk-local-test')
    await expect(fetchButton).toBeEnabled()
    await expectLocalShortlist(quickModels)
    await expect(panelTitle).toHaveCount(0)
    expect(operations).toEqual([])
    const [request] = await Promise.all([
      page.waitForRequest((r) => r.url().endsWith('/admin/graphql') && r.postDataJSON()?.operationName === 'FetchModels'),
      fetchButton.click(),
    ])
    try {
      expect(request.postDataJSON().variables).toEqual({ input: { channelType: 'openai', baseURL: endpoint, apiKey: 'sk-local-test' } })
      await dialog.getByTestId('provider-gemini').click()
      // The retained Chat format uses Google's own catalog, not OpenAI's recommendations.
      await expect(dialog.getByTestId('quick-model-catalog-gemini')).toBeVisible()
      await dialog.getByTestId('api-format-select').click()
      await page.getByRole('option', { name: 'Gemini (Contents)' }).click()
      await expect(dialog.getByTestId('quick-model-gemini-4-neon')).toBeVisible()
      await dialog.getByTestId('provider-openai').click()
      await dialog.getByTestId('channel-base-url-input').fill(endpoint)
      await expect(fetchButton).toBeDisabled() // Still waiting for the explicitly started request.
    } finally {
      releaseFetch()
    }
    await expect(fetchButton).toBeEnabled()
    await expect(panelTitle).toHaveCount(0)
    await expect(dialog.getByTestId('quick-model-gpt-6.2-sol')).toBeVisible()
    await expect(dialog.getByText('stale-upstream-model', { exact: true })).toHaveCount(0)
    await expect(dialog.getByTestId('add-selected-models-button')).toBeDisabled()
    expect(operations).toEqual(['FetchModels'])

    replyID = 'current-upstream-model'
    await fetchButton.click()
    await expect(panelTitle).toBeVisible()
    await expect(dialog.getByText(replyID, { exact: true })).toBeVisible()
    await expect(quickModels.getByText(replyID, { exact: true })).toHaveCount(0)
    await expect(dialog.getByText('stale-upstream-model', { exact: true })).toHaveCount(0)
    expect(operations).toEqual(['FetchModels', 'FetchModels'])
  })

  test('can create, edit, and archive a channel', async ({ page }) => {
    const uniqueSuffix = Date.now().toString().slice(-6)
    const name = `pw-test-Channel ${uniqueSuffix}`
    const baseURL = `https://api.test-${uniqueSuffix}.example.com`

    // Step 1: Create a new channel
    // Wait for the add button to appear (requires write_channels permission)
    const createButton = page.getByTestId('add-channel-button')
    await expect(createButton).toBeVisible({ timeout: 10000 })
    await createButton.click()

    const createDialog = page.getByRole('dialog')
    await expect(createDialog).toBeVisible()
    await expect(createDialog).toContainText(/创建|Create/i)

    // Fill in channel details
    await createDialog.getByTestId('channel-name-input').fill(name)

    // Select provider (OpenAI) - use data-testid for reliable selection
    const openaiProviderRadio = createDialog.getByTestId('provider-openai')
    await openaiProviderRadio.click()

    // Fill in base URL
    await createDialog.getByTestId('channel-base-url-input').fill(baseURL)

    // Fill in API Key
    const apiKeyInput = createDialog.getByTestId('channel-api-key-input')
    await apiKeyInput.fill('  sk-test-key-' + uniqueSuffix + '  ')
    await createDialog.getByTestId('channel-name-input').click()
    await expect(createDialog.getByTestId('channel-name-input')).toBeFocused()

    // Add at least one supported model (required to enable Create button)
    // Choose a flagship even when the controlled catalog only contains older entries.
    const modelBadge = createDialog.getByTestId('quick-model-gpt-6.2-sol')
    await expect(modelBadge).toBeVisible({ timeout: 5000 })
    await modelBadge.click()
    // Wait for selection state to update
    await page.waitForTimeout(300)

    // Click "Add Selected" button to add the selected models
    const addSelectedButton = createDialog.getByTestId('add-selected-models-button')
    await expect(addSelectedButton).toBeEnabled({ timeout: 5000 })
    await addSelectedButton.click()
    await page.waitForTimeout(500)

    // Select Default Test Model (required field)
    const defaultTestModelSelect = createDialog.getByTestId('default-test-model-select')
    if ((await defaultTestModelSelect.count()) > 0) {
      await defaultTestModelSelect.click()
      // Select the model added to this channel.
      const firstOption = page.getByRole('option').first()
      await firstOption.click()
      await page.waitForTimeout(300)
    }

    // Submit the form
    await Promise.all([
      waitForGraphQLOperation(page, 'CreateChannel'),
      createDialog.getByTestId('channel-submit-button').click(),
    ])

    // Wait for dialog to close
    await expect(createDialog).not.toBeVisible({ timeout: 10000 })

    // Verify channel appears in the table
    await page.waitForTimeout(1000)
    const channelsTable = page.locator('[data-testid="channels-table"]')

    // New channels are created with 'disabled' status by default.
    // If an active status filter excludes disabled channels (e.g. "Enabled" is pre-selected),
    // clear the filter so the new channel is visible.
    const statusBtn = page
      .locator('button')
      .filter({ hasText: /Status|状态/i })
      .and(page.locator('[aria-haspopup="dialog"]'))
      .first()
    const statusBtnText = await statusBtn.textContent()
    if (statusBtnText && /Enabled|启用/i.test(statusBtnText) && !/Disabled|禁用/i.test(statusBtnText)) {
      await statusBtn.click()
      await page.waitForTimeout(500)
      const disabledOpt = page
        .getByRole('option', { name: /Disabled|禁用/i })
        .or(page.locator('[role="option"]').filter({ hasText: /Disabled|禁用/i }))
      if ((await disabledOpt.count()) > 0) {
        await disabledOpt.first().click()
        await page.waitForTimeout(500)
      }
      await page.keyboard.press('Escape')
      await page.waitForTimeout(500)
    }

    const channelRow = channelsTable.locator('tbody tr').filter({ hasText: name })
    await expect(channelRow).toBeVisible()
    const statusSwitch = channelRow.locator('[data-testid="channel-status-switch"]')
    await expect(statusSwitch).toBeVisible()
    await expect(statusSwitch).not.toBeChecked()

    // Step 2: Edit the channel (click the dedicated edit button in the actions cell)
    const editButton = channelRow.locator('td:last-child button').first()
    await editButton.click()

    const editDialog = page.getByRole('dialog', { name: /编辑|Edit Channel/i })
    await expect(editDialog).toBeVisible()
    await expect(editDialog).toContainText(/编辑|Edit Channel/i)

    // Update the name
    const updatedName = `${name} - Updated`
    const nameInput = editDialog.getByTestId('channel-name-input')
    await nameInput.clear()
    await nameInput.fill(updatedName)

    await Promise.all([
      waitForGraphQLOperation(page, 'UpdateChannel'),
      editDialog.getByRole('button', { name: /Edit|编辑|保存|Save|更新|Update/i }).click(),
    ])

    // Wait for dialog to close
    await expect(editDialog).not.toBeVisible({ timeout: 10000 })

    // Wait for table to update
    await page.waitForTimeout(1000)

    // Re-locate the channel row with updated name
    const updatedChannelRow = channelsTable.locator('tbody tr').filter({ hasText: updatedName })
    await expect(updatedChannelRow).toBeVisible()
    await expect(updatedChannelRow).toContainText(updatedName)

    // Step 3: Archive the channel
    const archiveActionsTrigger = updatedChannelRow.locator('[data-testid="row-actions"]')
    await archiveActionsTrigger.click()
    const archiveMenu = page.getByRole('menu')
    await expect(archiveMenu).toBeVisible()
    await archiveMenu.getByRole('menuitem', { name: /归档|Archive/i }).click()

    const archiveDialog = page.getByRole('alertdialog').or(page.getByRole('dialog'))
    await expect(archiveDialog).toBeVisible()
    await expect(archiveDialog).toContainText(/归档|Archive/i)

    // Wait for dialog to stabilize
    await page.waitForTimeout(500)

    // Click the confirm button - it's the last button (first is Cancel)
    const archiveButton = archiveDialog.getByRole('button', { name: /归档|Archive/i }).last()
    await Promise.all([waitForGraphQLOperation(page, 'UpdateChannelStatus'), archiveButton.click()])

    // Wait for dialog to close before proceeding
    await expect(archiveDialog).not.toBeVisible({ timeout: 10000 })

    // Wait for table to update (archived channels are hidden by default)
    await page.waitForTimeout(1000)

    // Archived channels are excluded from the default view, so we need to apply the status filter
    // Click on Status filter button (in the toolbar, not the table header)
    // The filter uses a Popover, not a DropdownMenu
    const statusFilterButton = page
      .locator('button')
      .filter({ hasText: /Status|状态/i })
      .and(page.locator('[aria-haspopup="dialog"]'))
      .first()
    await statusFilterButton.click()

    // Wait for popover to open
    await page.waitForTimeout(500)

    // Select Archived filter - it's a CommandItem, not a menuitemcheckbox
    // Use a more flexible selector
    const archivedFilter = page
      .getByRole('option', { name: /Archived|已归档/i })
      .or(page.locator('[role="option"]').filter({ hasText: /Archived|已归档/i }))
    await expect(archivedFilter).toBeVisible({ timeout: 5000 })
    await archivedFilter.click()

    // Wait for filter to apply
    await page.waitForTimeout(1000)

    // Now verify the archived channel appears - switch should be disabled for archived channels
    const archivedChannelRow = channelsTable.locator('tbody tr').filter({ hasText: updatedName })
    await expect(archivedChannelRow).toBeVisible()
    const archivedSwitch = archivedChannelRow.locator('[data-testid="channel-status-switch"]')
    await expect(archivedSwitch).toBeDisabled()

    // Archived channels have their switch disabled — no Enable action in the menu.
    // The test verifies archive was successful (switch disabled) above.
  })

  test('preserves a third-party Codex base URL when creating a channel', async ({ page }) => {
    const uniqueSuffix = Date.now().toString().slice(-6)
    const name = `pw-test-CodexChannel-${uniqueSuffix}`
    const baseURL = `https://codex-${uniqueSuffix}.example.com/v1`

    await page.getByTestId('add-channel-button').click()

    const createDialog = page.getByRole('dialog')
    await createDialog.getByTestId('provider-codex').click()
    await createDialog.getByRole('tab', { name: /Third Party|第三方/i }).click()
    await createDialog.getByTestId('channel-name-input').fill(name)
    await createDialog.getByTestId('channel-base-url-input').fill(baseURL)
    await createDialog.getByTestId('channel-api-key-input').fill(`sk-test-key-${uniqueSuffix}`)

    // This URL test does not depend on whether Codex has a catalog entry.
    const modelInput = createDialog.getByPlaceholder(/^(Model ID|模型 ID)$/)
    await modelInput.fill('gpt-5.2')
    await modelInput.press('Enter')

    const defaultTestModelSelect = createDialog.getByTestId('default-test-model-select')
    await expect(defaultTestModelSelect).toBeVisible({ timeout: 5000 })
    await defaultTestModelSelect.click()
    await page.getByRole('option', { name: 'gpt-5.2' }).click()

    const createRequest = page.waitForRequest((request) => {
      if (!request.url().includes('/admin/graphql') || request.method() !== 'POST') return false
      return request.postDataJSON()?.operationName === 'CreateChannel'
    })

    await Promise.all([
      createRequest,
      waitForGraphQLOperation(page, 'CreateChannel'),
      createDialog.getByTestId('channel-submit-button').click(),
    ])

    const payload = (await createRequest).postDataJSON() as { variables: { input: { baseURL: string } } }
    expect(payload.variables.input.baseURL).toBe(baseURL)
  })

  test('can test a channel', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(1000)

    // Find the first enabled channel with a test button
    const testButton = page.getByRole('button', { name: /Test|测试/i }).first()

    // Check if test button exists
    const testButtonCount = await testButton.count()
    if (testButtonCount === 0) {
      test.skip()
      return
    }

    await expect(testButton).toBeVisible()

    // Click test button
    await Promise.all([waitForGraphQLOperation(page, 'TestChannel'), testButton.click()])

    // Wait for toast notification (success or error)
    await page.waitForTimeout(2000)
  })

  test('can search channels by name', async ({ page }) => {
    const uniqueSuffix = Date.now().toString().slice(-6)
    const searchTerm = `pw-test-SearchChannel${uniqueSuffix}`

    // Create a channel with a unique name for searching
    const createButton = page.getByTestId('add-channel-button')
    await expect(createButton).toBeVisible({ timeout: 10000 })
    await createButton.click()

    const createDialog = page.getByRole('dialog')
    await createDialog.getByTestId('channel-name-input').fill(searchTerm)

    // Select provider - use data-testid for reliable selection
    const openaiProviderRadio = createDialog.getByTestId('provider-openai')
    await openaiProviderRadio.click()

    await createDialog.getByTestId('channel-base-url-input').fill('https://api.openai.com/v1')
    await createDialog.getByTestId('channel-api-key-input').fill('sk-test-key-' + uniqueSuffix)

    // Add at least one supported model (required to enable Create button)
    // Wait for model badge to appear and click it
    const modelBadge = createDialog.getByTestId('quick-model-gpt-6.2-sol')
    await expect(modelBadge).toBeVisible({ timeout: 5000 })
    await modelBadge.click()
    await page.waitForTimeout(300)
    
    const addSelectedButton = createDialog.getByTestId('add-selected-models-button')
    await expect(addSelectedButton).toBeEnabled({ timeout: 5000 })
    await addSelectedButton.click()
    await page.waitForTimeout(500)

    // Select Default Test Model (required field)
    const defaultTestModelSelect = createDialog.getByTestId('default-test-model-select')
    await expect(defaultTestModelSelect).toBeVisible({ timeout: 5000 })
    await defaultTestModelSelect.click()
    const firstOption = page.getByRole('option').first()
    await firstOption.click()
    await page.waitForTimeout(300)

    await Promise.all([
      waitForGraphQLOperation(page, 'CreateChannel'),
      createDialog.getByTestId('channel-submit-button').click(),
    ])

    // Wait for dialog to close
    await expect(createDialog).not.toBeVisible({ timeout: 10000 })

    // Wait for the table to update
    await page.waitForTimeout(1000)

    // Newly created channels are disabled by default.
    // If an active status filter excludes disabled channels, include them.
    const statusBtn = page
      .locator('button')
      .filter({ hasText: /Status|状态/i })
      .and(page.locator('[aria-haspopup="dialog"]'))
      .first()
    const statusBtnText = await statusBtn.textContent()
    if (statusBtnText && /Enabled|启用/i.test(statusBtnText) && !/Disabled|禁用/i.test(statusBtnText)) {
      await statusBtn.click()
      await page.waitForTimeout(500)
      const disabledOpt = page
        .getByRole('option', { name: /Disabled|禁用/i })
        .or(page.locator('[role="option"]').filter({ hasText: /Disabled|禁用/i }))
      if ((await disabledOpt.count()) > 0) {
        await disabledOpt.first().click()
        await page.waitForTimeout(500)
      }
      await page.keyboard.press('Escape')
      await page.waitForTimeout(500)
    }

    // Use the search filter
    const searchInput = page
      .locator('input[placeholder*="搜索"], input[placeholder*="Search"], input[type="search"]')
      .first()
    await searchInput.fill(searchTerm)

    // Wait for debounce and API call
    await page.waitForTimeout(1000)

    // Verify the searched channel appears
    const searchedRow = page.locator('tbody tr').filter({ hasText: searchTerm })
    await expect(searchedRow).toBeVisible()
  })

  test('can filter channels by type', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(1000)

    // Look for type filter button/dropdown
    const typeFilterButton = page
      .getByRole('button', { name: /Type|类型/i })
      .or(page.locator('button').filter({ hasText: /Type|类型/i }))

    const typeFilterCount = await typeFilterButton.count()
    if (typeFilterCount === 0) {
      test.skip()
      return
    }

    await typeFilterButton.first().click()

    // Wait for filter menu
    await page.waitForTimeout(500)

    // Select OpenAI filter - it's a CommandItem with role="option"
    const openaiFilter = page
      .getByRole('option', { name: /OpenAI/i })
      .or(page.locator('[role="option"]').filter({ hasText: /OpenAI/i }))

    const openaiFilterCount = await openaiFilter.count()
    if (openaiFilterCount > 0) {
      await openaiFilter.first().click()

      // Wait for filter to apply
      await page.waitForTimeout(1000)

      // Verify filtered results
      const rows = page.locator('tbody tr')
      const rowCount = await rows.count()

      if (rowCount > 0) {
        // Check that visible rows contain OpenAI type
        const firstRow = rows.first()
        await expect(firstRow).toContainText(/OpenAI/i)
      }
    }
  })

  test('can filter channels by status', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(1000)

    // Look for status filter button/dropdown
    // The button text may include the selected filter value (e.g. "Status Enabled"),
    // so we match on the base text "Status" or "状态"
    const statusFilterButton = page
      .locator('button')
      .filter({ hasText: /Status|状态/i })
      .and(page.locator('[aria-haspopup="dialog"]'))
      .first()

    const statusFilterCount = await statusFilterButton.count()
    if (statusFilterCount === 0) {
      test.skip()
      return
    }

    await statusFilterButton.click()

    // Wait for filter menu
    await page.waitForTimeout(500)

    // "Enabled" may already be pre-selected as the default filter, so clicking it
    // would deselect it instead of applying it. Use "Disabled" to test filtering,
    // which is not pre-selected.
    const disabledFilter = page
      .getByRole('option', { name: /Disabled|禁用/i })
      .or(page.locator('[role="option"]').filter({ hasText: /Disabled|禁用/i }))

    const disabledFilterCount = await disabledFilter.count()
    if (disabledFilterCount > 0) {
      await disabledFilter.first().click()

      // Wait for filter to apply
      await page.waitForTimeout(1000)

      // Verify filtered results - disabled channels have unchecked switches
      const rows = page.locator('tbody tr')
      const rowCount = await rows.count()

      // Skip assertion if no disabled channels exist after filtering
      if (rowCount === 0) {
        return
      }

      const firstRow = rows.first()
      const statusSwitch = firstRow.locator('[data-testid="channel-status-switch"]')
      await expect(statusSwitch).toBeVisible({ timeout: 5000 })
      await expect(statusSwitch).not.toBeChecked({ timeout: 5000 })
    }
  })

  test('validates required fields when creating a channel', async ({ page }) => {
    // Wait for the page to be ready
    await page.waitForTimeout(1000)

    const createButton = page.getByTestId('add-channel-button')

    // Check if button exists (user may not have permission)
    const buttonCount = await createButton.count()
    if (buttonCount === 0) {
      test.skip()
      return
    }

    await expect(createButton).toBeVisible()
    await createButton.click()

    const createDialog = page.getByRole('dialog')
    await expect(createDialog).toBeVisible()

    // Verify that the Create button is disabled when required fields are empty
    const submitButton = createDialog.getByTestId('channel-submit-button')
    await expect(submitButton).toBeDisabled()

    // Fill in name but leave other required fields empty
    const nameInput = createDialog.getByTestId('channel-name-input')
    await nameInput.fill('Test Channel')

    // Button should still be disabled (missing type, base URL, API key, and models)
    await expect(submitButton).toBeDisabled()

    // Verify validation message for supported models
    await expect(createDialog).toContainText(/Please add at least one supported model|请至少添加一个支持的模型/i)
  })

  test('can navigate between pages', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(1000)

    // Look for pagination controls
    const pagination = page
      .locator('[data-testid="pagination"]')
      .or(page.locator('nav').filter({ hasText: /页|Page|Previous|Next/i }))

    // Check if pagination exists
    const paginationCount = await pagination.count()
    if (paginationCount === 0) {
      test.skip()
      return
    }

    // Check if Next button exists and is enabled
    const nextButton = pagination.getByRole('button', { name: /下一页|Next/i })
    const nextButtonCount = await nextButton.count()

    if (nextButtonCount === 0) {
      test.skip()
      return
    }

    // Only test pagination if there are multiple pages
    const isEnabled = await nextButton.isEnabled().catch(() => false)
    if (isEnabled) {
      const firstPageContent = await page.locator('tbody tr').first().textContent()

      await nextButton.click()
      await page.waitForTimeout(1000)

      const secondPageContent = await page.locator('tbody tr').first().textContent()

      // Content should be different on the second page
      expect(firstPageContent).not.toBe(secondPageContent)

      // Go back to previous page
      const prevButton = pagination.getByRole('button', { name: /上一页|Previous/i })
      await expect(prevButton).toBeEnabled()
      await prevButton.click()
      await page.waitForTimeout(1000)
    } else {
      test.skip()
    }
  })

  test('can open model mapping dialog', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(2000)

    // Find the first channel row
    const channelsTable = page.locator('[data-testid="channels-table"]')
    const firstRow = channelsTable.locator('tbody tr').first()
    const rowCount = await channelsTable.locator('tbody tr').count()

    if (rowCount === 0) {
      test.skip()
      return
    }

    await expect(firstRow).toBeVisible()

    // Click actions menu
    const actionsTrigger = firstRow.locator('[data-testid="row-actions"]')

    // Check if actions button exists (user may not have permission)
    const actionsCount = await actionsTrigger.count()
    if (actionsCount === 0) {
      test.skip()
      return
    }

    await actionsTrigger.click()

    const menu = page.getByRole('menu')
    await expect(menu).toBeVisible()

    // Look for model mapping option - uses i18n key channels.dialogs.settings.modelMapping.title
    const modelMappingOption = menu.getByRole('menuitem', {
      name: /模型映射|Model Mapping|模型别名|Model Alias/i,
    })
    const modelMappingCount = await modelMappingOption.count()

    if (modelMappingCount > 0) {
      await modelMappingOption.click()

      // Verify model mapping dialog opens
      const modelMappingDialog = page.getByRole('dialog')
      await expect(modelMappingDialog).toBeVisible()
      await expect(modelMappingDialog).toContainText(/模型映射|Model Mapping|模型别名|Model Alias/i)

      const aliasPicker = modelMappingDialog.getByTestId('model-mapping-alias-picker')
      const aliasInput = modelMappingDialog.getByTestId('model-mapping-alias-input')
      const manual = page.getByTestId('model-mapping-alias-manual-option')
      const list = page.getByRole('listbox')
      const targetPicker = modelMappingDialog.getByRole('combobox').filter({ hasText: /渠道支持的模型|Channel-Supported Model/ })
      const width = (locator: Locator) => locator.evaluate(el => parseFloat(getComputedStyle(el).width))
      const aliasWidth = await width(aliasPicker)
      expect(Math.abs(await width(targetPicker) - aliasWidth)).toBeLessThanOrEqual(1)
      await aliasPicker.click()
      await expect.poll(async () => Math.abs(await width(list) - aliasWidth)).toBeLessThanOrEqual(1)
      await manual.click()
      await aliasInput.fill('custom/manual-alias')
      await modelMappingDialog.getByTestId('model-mapping-alias-select-toggle').click()
      await expect(aliasPicker).toHaveText('custom/manual-alias')
      await aliasPicker.click()
      const option = list.getByRole('option').last()
      const name = await option.innerText()
      await option.click()
      await aliasPicker.click()
      await manual.click()
      await expect(aliasInput).toHaveValue(name)
    }
  })

  test('can open override parameters dialog', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(2000)

    // Find the first channel row
    const channelsTable = page.locator('[data-testid="channels-table"]')
    const firstRow = channelsTable.locator('tbody tr').first()
    const rowCount = await channelsTable.locator('tbody tr').count()

    if (rowCount === 0) {
      test.skip()
      return
    }

    await expect(firstRow).toBeVisible()

    // Click actions menu
    const actionsTrigger = firstRow.locator('[data-testid="row-actions"]')

    // Check if actions button exists (user may not have permission)
    const actionsCount = await actionsTrigger.count()
    if (actionsCount === 0) {
      test.skip()
      return
    }

    await actionsTrigger.click()

    const menu = page.getByRole('menu')
    await expect(menu).toBeVisible()

    // Look for override settings option - uses i18n key channels.dialogs.settings.overrides.action
    const overrideParametersOption = menu.getByRole('menuitem', {
      name: /Overrides|覆盖设置/i,
    })
    const overrideParametersCount = await overrideParametersOption.count()

    if (overrideParametersCount > 0) {
      await overrideParametersOption.click()

      // Verify override settings dialog opens
      const overrideParametersDialog = page.getByRole('dialog')
      await expect(overrideParametersDialog).toBeVisible()
      await expect(overrideParametersDialog).toContainText(/Override Settings|覆盖配置|覆盖设置/i)
    }
  })

  test('can bulk import channels', async ({ page }) => {
    // Look for bulk import button
    const bulkImportButton = page.getByRole('button', { name: /Bulk Import|批量导入/i })

    const bulkImportCount = await bulkImportButton.count()
    if (bulkImportCount === 0) {
      test.skip()
      return
    }

    await bulkImportButton.click()

    // Verify bulk import dialog opens
    const bulkImportDialog = page.getByRole('dialog')
    await expect(bulkImportDialog).toBeVisible()
    await expect(bulkImportDialog).toContainText(/Bulk Import|批量导入/i)

    // Close the dialog - use .first() to avoid strict mode violation
    const closeButton = bulkImportDialog.getByRole('button', { name: /取消|Cancel/i }).first()
    if ((await closeButton.count()) > 0) {
      await closeButton.click()
    } else {
      await page.keyboard.press('Escape')
    }
  })

  test('can configure model mappings in model mapping dialog', async ({ page }) => {
    // Wait for table to load
    await page.waitForTimeout(2000)

    const uniqueSuffix = Date.now().toString().slice(-6)
    const aliasName = `pw-alias-${uniqueSuffix}`

    // Find the first channel row
    const channelsTable = page.locator('[data-testid="channels-table"]')
    const firstRow = channelsTable.locator('tbody tr').first()
    const rowCount = await channelsTable.locator('tbody tr').count()

    if (rowCount === 0) {
      test.skip()
      return
    }

    await expect(firstRow).toBeVisible()

    // Click actions menu
    const actionsTrigger = firstRow.locator('[data-testid="row-actions"]')

    // Check if actions button exists (user may not have permission)
    const actionsCount = await actionsTrigger.count()
    if (actionsCount === 0) {
      test.skip()
      return
    }

    await actionsTrigger.click()

    const menu = page.getByRole('menu')
    await expect(menu).toBeVisible()

    // Look for model mapping option
    const modelMappingOption = menu.getByRole('menuitem', { name: /模型映射|Model Mapping|模型别名|Model Alias/i })
    const modelMappingCount = await modelMappingOption.count()

    if (modelMappingCount === 0) {
      test.skip()
      return
    }

    await modelMappingOption.click()

    // Verify model mapping dialog opens
    const settingsDialog = page.getByRole('dialog')
    await expect(settingsDialog).toBeVisible()
    await expect(settingsDialog).toContainText(/模型映射|Model Mapping|模型别名|Model Alias/i)

    // Look for model mapping section
    const mappingSection = settingsDialog.getByRole('heading', {
      name: /Model Mapping|模型映射|Model Alias|模型别名/i,
    })
    const mappingSectionCount = await mappingSection.count()

    if (mappingSectionCount === 0) {
      test.skip()
      return
    }

    // Add a model mapping
    const originalInput = settingsDialog.getByPlaceholder(/Original Model Name|原模型名称|Alias Name|别名/i)
    
    // Fill original model name
    await originalInput.fill(aliasName)
    await page.waitForTimeout(500)

    // Find and click the target model select (it's a Select component)
    const targetSelectTrigger = settingsDialog.locator('[role="combobox"]').last()
    await targetSelectTrigger.click()
    
    // Wait for dropdown to open
    await page.waitForTimeout(500)
    
    // Select first available option
    const firstOption = page.getByRole('option').first()
    await firstOption.click()
    await page.waitForTimeout(500)

    // Click add button
    const addButton = settingsDialog.getByTestId('add-model-mapping-button')
    await addButton.click()
    
    // Wait for the mapping to be added
    await page.waitForTimeout(1000)

    // Verify mapping appears in the list - look for the text in a border container
    const mappingContainer = settingsDialog.locator('.rounded-lg.border').filter({ hasText: aliasName })
    await expect(mappingContainer).toBeVisible()

    // Save the settings
    const saveButton = settingsDialog.getByRole('button', { name: /保存|Save/i })
    await Promise.all([
      waitForGraphQLOperation(page, 'UpdateChannel'),
      saveButton.click(),
    ])

    // Wait for dialog to close
    await expect(settingsDialog).not.toBeVisible({ timeout: 10000 })

    // Re-open model mapping dialog to verify the mapping was saved
    await actionsTrigger.click()
    const reopenMenu = page.getByRole('menu')
    await expect(reopenMenu).toBeVisible({ timeout: 5000 })
    await modelMappingOption.click()

    const reopenedDialog = page.getByRole('dialog')
    await expect(reopenedDialog).toBeVisible({ timeout: 5000 })

    // Verify the mapping still exists
    await expect(reopenedDialog).toContainText(aliasName)

    // Close the dialog via keyboard to avoid flaky button detach
    await page.keyboard.press('Escape')
    await expect(reopenedDialog).not.toBeVisible()
  })

  test('can filter channels by tags', async ({ page }) => {
    const uniqueSuffix = Date.now().toString().slice(-6)
    const tagName = `pw-tag-${uniqueSuffix}`

    // Create a channel with a specific tag
    const createButton = page.getByTestId('add-channel-button')
    await expect(createButton).toBeVisible({ timeout: 10000 })
    await createButton.click()

    const createDialog = page.getByRole('dialog')
    await createDialog.getByTestId('channel-name-input').fill(`Channel-${tagName}`)

    // Select provider - use data-testid for reliable selection
    const openaiProviderRadio = createDialog.getByTestId('provider-openai')
    await openaiProviderRadio.click()

    await createDialog.getByTestId('channel-base-url-input').fill('https://api.openai.com/v1')
    await createDialog.getByTestId('channel-api-key-input').fill('sk-test-' + uniqueSuffix)

    // Add model - wait for badge to be visible then click
    const modelBadge = createDialog.getByTestId('quick-model-gpt-6.2-sol')
    await expect(modelBadge).toBeVisible({ timeout: 5000 })
    await modelBadge.click()
    await page.waitForTimeout(300)
    
    const addSelectedButton = createDialog.getByTestId('add-selected-models-button')
    await expect(addSelectedButton).toBeEnabled({ timeout: 5000 })
    await addSelectedButton.click()
    await page.waitForTimeout(500)

    // Select Default Test Model
    const defaultTestModelSelect = createDialog.getByTestId('default-test-model-select')
    await expect(defaultTestModelSelect).toBeVisible({ timeout: 5000 })
    await defaultTestModelSelect.click()
    const firstOption = page.getByRole('option').first()
    await firstOption.click()
    await page.waitForTimeout(300)

    await Promise.all([
      waitForGraphQLOperation(page, 'CreateChannel'),
      createDialog.getByTestId('channel-submit-button').click(),
    ])

    await expect(createDialog).not.toBeVisible({ timeout: 10000 })
    await page.waitForTimeout(1000)

    // Newly created channels are disabled by default.
    // If an active status filter excludes disabled channels, include them.
    const statusBtn = page
      .locator('button')
      .filter({ hasText: /Status|状态/i })
      .and(page.locator('[aria-haspopup="dialog"]'))
      .first()
    const statusBtnText = await statusBtn.textContent()
    if (statusBtnText && /Enabled|启用/i.test(statusBtnText) && !/Disabled|禁用/i.test(statusBtnText)) {
      await statusBtn.click()
      await page.waitForTimeout(500)
      const disabledOpt = page
        .getByRole('option', { name: /Disabled|禁用/i })
        .or(page.locator('[role="option"]').filter({ hasText: /Disabled|禁用/i }))
      if ((await disabledOpt.count()) > 0) {
        await disabledOpt.first().click()
        await page.waitForTimeout(500)
      }
      await page.keyboard.press('Escape')
      await page.waitForTimeout(500)
    }

    // Look for tags filter button
    const tagsFilterButton = page
      .locator('button')
      .filter({ hasText: /Tags|标签/i })
      .and(page.locator('[aria-haspopup="dialog"]'))
      .first()

    const tagsFilterCount = await tagsFilterButton.count()
    if (tagsFilterCount === 0) {
      test.skip()
      return
    }

    await tagsFilterButton.click()
    await page.waitForTimeout(500)

    // Select the tag filter
    const tagFilter = page
      .getByRole('option', { name: new RegExp(tagName, 'i') })
      .or(page.locator('[role="option"]').filter({ hasText: new RegExp(tagName, 'i') }))

    const tagFilterCount2 = await tagFilter.count()
    if (tagFilterCount2 > 0) {
      await tagFilter.click()
      await page.waitForTimeout(1000)

      // Verify filtered results
      const channelsTable = page.locator('[data-testid="channels-table"]')
      const filteredRow = channelsTable.locator('tbody tr').filter({ hasText: `Channel-${tagName}` })
      await expect(filteredRow).toBeVisible()
    }
  })
})
