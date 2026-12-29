import assert from 'node:assert/strict';
import { mkdirSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { build } from 'vite';
import tailwindcss from '@tailwindcss/vite';
import { chromium, expect as playwrightExpect } from '@playwright/test';
import ts from 'typescript';
import { readFileSync } from 'node:fs';
const expect = playwrightExpect.configure({ timeout: 3000 });
const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, '../..');
const evidenceDir = process.env.PRICE_DRAFT_EVIDENCE_DIR;
if (evidenceDir) mkdirSync(evidenceDir, { recursive: true });
const mocks = {
  '@/features/models/data/providers': `export const useProvidersData=()=>({data:{providers:{deepseek:{models:[{id:'deepseek-model',cost:{input:1.5,output:2}},{id:'ambiguous',cost:{input:2}}]},anthropic:{models:[{id:'ambiguous',cost:{input:3}}]}}}});`,
  '@/features/system/data/reference-prices': `export const useReferencePriceCatalog=()=>({catalog:{},isOwner:false});`,
  '@/features/system/data/system': `export const useGeneralSettings=()=>({data:{currencyCode:'USD',timezone:'UTC'}});`,
};
const channelFile = path.join(root, 'src/features/channels/data/channels.ts').replaceAll('\\', '/');
const boundaryMocks = Object.fromEntries(Object.entries(mocks).map(([name, body]) => [path.join(root, 'src', name.slice(2)).replaceAll('\\', '/'), body]));
console.log('Preparing isolated price component bundle');
const bundle = await build({
  root, configFile: false, envDir: false, publicDir: false, logLevel: 'error',
  plugins: [{ name: 'price-fixture-boundaries', enforce: 'pre', resolveId(id) { const body = mocks[id] || boundaryMocks[id.replaceAll('\\', '/')]; if (body) return '\0price:' + body; }, load(id) {
    if (id.startsWith('\0price:')) return id.slice(7);
    if (id.replaceAll('\\', '/') === channelFile) {
      const source = readFileSync(channelFile, 'utf8');
      const parsed = ts.createSourceFile(channelFile, source, ts.ScriptTarget.Latest, true);
      const names = new Set(['GET_CHANNEL_MODEL_PRICES_QUERY', 'SAVE_CHANNEL_MODEL_PRICES_MUTATION', 'useChannelModelPrices', 'useSaveChannelModelPrices']);
      const selected = parsed.statements.filter(s => ts.isFunctionDeclaration(s) ? names.has(s.name?.text) : ts.isVariableStatement(s) && s.declarationList.declarations.some(d => names.has(d.name.getText(parsed)))).map(s => s.getText(parsed)).join('\n');
      return `import {useQuery,useMutation,useQueryClient} from '@tanstack/react-query'; import {graphqlRequest} from '@/gql/graphql'; import {useTranslation} from 'react-i18next'; import {toast} from 'sonner'; import {useErrorHandler} from '@/hooks/use-error-handler'; import {channelModelPriceSchema} from './schema';\n${selected}`;
    }
  } }, tailwindcss()],
  resolve: { alias: { '@': path.join(root, 'src') } }, define: { 'process.env.NODE_ENV': JSON.stringify('production') },
  esbuild: { jsx: 'automatic' }, css: { postcss: {} },
  build: { write: false, target: 'esnext', minify: false, cssMinify: false, lib: { entry: path.join(here, 'fixture.tsx'), formats: ['es'], fileName: 'fixture' }, rollupOptions: { output: { inlineDynamicImports: true } } },
});
console.log('Isolated price bundle ready');
const outputs = (Array.isArray(bundle) ? bundle : [bundle]).flatMap(item=>item.output);
const script = outputs.find(item=>item.type==='chunk');
const css = outputs.find(item=>item.type==='asset'&&item.fileName.endsWith('.css'));
const origin = 'http://price-fixture.invalid';
const assets = new Map([
  ['/',{contentType:'text/html',body:'<!doctype html><html><head><meta charset="UTF-8"><link rel="icon" href="data:,"><link rel="stylesheet" href="/fixture.css"></head><body><div id="root"></div><script type="module" src="/fixture.js"></script></body></html>'}],
  ['/fixture.js',{contentType:'text/javascript',body:script.code}], ['/fixture.css',{contentType:'text/css',body:css.source}],
]);
const row=(id,modelID,rate,referenceID='v1')=>({id,modelID,referenceID,price:{items:[{itemCode:'prompt_tokens',pricing:{mode:'usage_per_unit',usagePerUnit:rate}}]}});
const groups=new Map([['project-1/channel-a',[row('A','model-a','1'),row('B','model-b','2')]],['project-1/channel-b',[]],['project-2/channel-a',[]]]);
const writes=[],unexpected=[],errors=[]; let revision=1, conflicts=0;
const snapshot=rows=>rows.map(({id,modelID,referenceID})=>({id,modelId:modelID,referenceId:referenceID})).sort((a,b)=>a.id.localeCompare(b.id));
let browser;
const notes=[];
try {
  browser=await chromium.launch({executablePath:process.env.CHROME_PATH,headless:true,args:['--window-position=-32000,-32000','--no-proxy-server']});
  const context=await browser.newContext({viewport:{width:1280,height:1000},serviceWorkers:'block'});
  context.setDefaultTimeout(3000);
  await context.routeWebSocket('**/*',s=>{unexpected.push(s.url());s.close();});
  await context.route('**/*',async route=>{
    try {
      const req=route.request(),url=new URL(req.url()); assert.equal(url.origin,origin); assert.equal(req.headers().authorization,undefined);
      const asset=assets.get(url.pathname); if(asset){await route.fulfill({status:200,...asset});return;}
      assert.equal(url.pathname,'/admin/graphql'); const {operationName,variables:v}=req.postDataJSON();
      const project=req.headers()['x-project-id']||'project-1', key=project+'/'+(v.id||v.channelId);
      let data;
      if(operationName==='GetChannelModelPrices') data={node:{id:v.id,channelModelPrices:structuredClone(groups.get(key)||[])}};
      else if(operationName==='SaveChannelModelPrices') {
        if(JSON.stringify([...v.expectedPrices].sort((a,b)=>a.id.localeCompare(b.id)))!==JSON.stringify(snapshot(groups.get(key)||[]))){conflicts++;await route.fulfill({json:{errors:[{message:'CHANNEL_MODEL_PRICES_STALE'}]}});return;}
        const prices=v.input.map(input=>row((groups.get(key)||[]).find(p=>p.modelID===input.modelId)?.id||'new-'+input.modelId,input.modelId,'0','v'+(++revision))).map((p,i)=>({...p,price:v.input[i].price}));
        groups.set(key,prices);writes.push({key,input:v.input});data={saveChannelModelPrices:prices};
      } else throw Error('Unexpected '+operationName);
      await route.fulfill({json:{data}});
    } catch(error){unexpected.push(String(error));await route.abort();}
  });
  const page=await context.newPage();page.on('pageerror',e=>errors.push(e.message));await page.goto(origin);
  const dialog=()=>page.getByRole('dialog');
  const save=()=>dialog().getByRole('button',{name:'Save',exact:true});
  const cancel=()=>dialog().getByRole('button',{name:'Cancel',exact:true});
  const rates=()=>dialog().locator('input[placeholder="0.00"]');
  await page.getByRole('button',{name:'Seed stale A',exact:true}).click();
  await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates()).toHaveCount(2);await rates().nth(0).fill('4');await save().click();await expect(dialog()).toHaveCount(0);
  assert.deepEqual(groups.get('project-1/channel-a').map(p=>p.modelID),['model-a','model-b']); notes.push('cached A -> fresh A,B -> edited A saved without deleting B');
  await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates()).toHaveCount(2);await rates().nth(0).fill('7');
  const second=await context.newPage();second.on('pageerror',e=>errors.push(e.message));await second.goto(origin);await second.getByRole('button',{name:'Open A',exact:true}).click();await second.getByRole('dialog').locator('input[placeholder="0.00"]').nth(0).fill('9');await second.getByRole('dialog').getByRole('button',{name:'Save',exact:true}).click();await expect(second.getByRole('dialog')).toHaveCount(0);
  await save().click();await expect(dialog().getByRole('alert')).toContainText('Channel prices have changed');await expect(rates().nth(0)).toHaveValue('7');await expect(save()).toBeDisabled();assert.equal(conflicts,1);
  if(evidenceDir) await page.screenshot({path:path.join(evidenceDir,'stale-draft-preserved.png')});
  page.once('dialog',d=>d.accept());await dialog().getByRole('button',{name:'Reload prices',exact:true}).click();await expect(rates().nth(0)).toHaveValue('9');await expect(save()).toBeEnabled();notes.push('two edit sessions: stale save rejected, typed 7 preserved, explicit reload accepted 9');
  await page.bringToFront();
  await rates().nth(0).fill('10');
  await second.bringToFront();await second.getByRole('button',{name:'Open A',exact:true}).click();await expect(second.getByRole('dialog').getByRole('button',{name:'Save',exact:true})).toBeEnabled();await second.getByRole('dialog').locator('input[placeholder="0.00"]').nth(0).fill('12');await second.getByRole('dialog').getByRole('button',{name:'Save',exact:true}).click();await expect(second.getByRole('dialog')).toHaveCount(0);
  await page.bringToFront();await page.keyboard.press('Alt+r');await expect(dialog().getByRole('alert')).toContainText('Channel prices have changed');await expect(rates().nth(0)).toHaveValue('10');await expect(save()).toBeDisabled();
  page.once('dialog',d=>d.accept());await dialog().getByRole('button',{name:'Reload prices',exact:true}).click();await expect(rates().nth(0)).toHaveValue('12');notes.push('background fresh data cannot overwrite a dirty draft');
  await rates().nth(0).fill('11');await page.keyboard.press('Alt+2');await expect(rates()).toHaveCount(0);await expect(save()).toBeEnabled();await page.keyboard.press('Alt+1');await expect(rates().nth(0)).toHaveValue('11');
  await page.keyboard.press('Alt+b');await expect(dialog()).toHaveCount(0);await page.getByRole('button',{name:'Details ready',exact:true}).click();await expect(save()).toBeEnabled();await expect(rates()).toHaveCount(0);await cancel().click();await expect(dialog()).toHaveCount(0);await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates().nth(0)).toHaveValue('11');notes.push('live project switch and partial-detail gate keep scoped drafts');
  await rates().nth(0).fill('11');await cancel().click();await expect(dialog()).toHaveCount(0);await page.getByRole('button',{name:'Open B',exact:true}).click();await expect(rates()).toHaveCount(0);await cancel().click();await expect(dialog()).toHaveCount(0);await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates().nth(0)).toHaveValue('11');await cancel().click();await expect(dialog()).toHaveCount(0);
  await page.getByRole('button',{name:'Project 2',exact:true}).click();await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates()).toHaveCount(0);await cancel().click();await expect(dialog()).toHaveCount(0);await page.getByRole('button',{name:'Project 1',exact:true}).click();await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates().nth(0)).toHaveValue('11');notes.push('channel/project/close reopening preserves the correct draft');await cancel().click();await expect(dialog()).toHaveCount(0);
  await page.getByRole('button',{name:'Open B',exact:true}).click();await expect(save()).toBeEnabled();await dialog().getByRole('button',{name:'Add Price',exact:true}).click();
  await expect(rates()).toHaveCount(1);await expect(rates().nth(0)).toHaveValue('');
  const selectModel=async name=>{await dialog().locator('button[role="combobox"]').filter({hasText:/Model|unpriced|ambiguous|deepseek-model/}).last().click();await page.getByRole('option',{name,exact:true}).click();};
  await selectModel('unpriced');await save().click();await expect(rates().nth(0)).toHaveValue('');assert.equal(writes.length,3);
  await selectModel('ambiguous');await save().click();await expect(rates().nth(0)).toHaveValue('');assert.equal(writes.length,3);
  await selectModel('deepseek-model');await expect(rates()).toHaveCount(2);await expect(rates().nth(0)).toHaveValue('1.5000');await rates().nth(0).fill('0');await dialog().getByTestId('channel-price-match').click();await expect(rates().nth(0)).toHaveValue('0');
  const modelChangeDialogs = [];
  const recordModelChangeDialog = async (dialog) => { modelChangeDialogs.push(dialog.type()); await dialog.dismiss(); };
  page.on('dialog', recordModelChangeDialog);
  await selectModel('unpriced');
  await expect(dialog().locator('button[role="combobox"]').filter({hasText:'unpriced'})).toBeVisible();
  await expect(rates()).toHaveCount(2);
  await expect(rates().nth(0)).toHaveValue('0');
  await expect(rates().nth(1)).toHaveValue('2.0000');
  await save().click();await expect(dialog()).toHaveCount(0);
  const savedUnpriced = groups.get('project-1/channel-b')[0];
  assert.equal(savedUnpriced.modelID, 'unpriced');
  assert.equal(savedUnpriced.price.items[0].pricing.usagePerUnit, '0');

  const schedule = {
    timezone: 'UTC',
    overrides: [{ name: 'Night rate', priority: 0, when: { dailyTime: { start: '01:00', end: '07:00' }, weekdays: null, dateRange: null },
      items: [{ itemCode: 'prompt_tokens', pricing: { mode: 'usage_per_unit', flatFee: null, usagePerUnit: '0.053', usageTiered: { tiers: [] } } }] }],
  };
  const existing = row(savedUnpriced.id, 'unpriced', '0.117', 'scheduled-version');
  groups.set('project-1/channel-b', [{ ...existing, price: { ...existing.price, schedule } }]);
  await page.getByRole('button',{name:'Open B',exact:true}).click();
  await expect(dialog().getByPlaceholder('e.g. Night Discount')).toHaveValue('Night rate');
  await selectModel('deepseek-model');
  await expect(dialog().locator('button[role="combobox"]').filter({hasText:'deepseek-model'})).toBeVisible();
  await expect(dialog().getByPlaceholder('e.g. Night Discount')).toHaveValue('Night rate');
  await expect(rates().nth(0)).toHaveValue('0.117');
  if(evidenceDir) await page.screenshot({path:path.join(evidenceDir,'model-change-keeps-pricing.png')});
  await save().click();await expect(dialog()).toHaveCount(0);
  page.off('dialog', recordModelChangeDialog);
  assert.deepEqual(modelChangeDialogs, []);
  const [movedQuote] = groups.get('project-1/channel-b');
  assert.equal(movedQuote.modelID, 'deepseek-model');
  assert.deepEqual(movedQuote.price.items.map(item => [item.itemCode, item.pricing.usagePerUnit]), [['prompt_tokens', '0.117']]);
  assert.deepEqual(movedQuote.price.schedule, schedule);
  notes.push('switching to either an unpriced model or a catalog-priced model preserves base rates, deliberate zero, and the schedule without a popup; saving uses the new model ID');
  await page.getByRole('button',{name:'Open A',exact:true}).click();await expect(rates()).toHaveCount(2);
  const cards=dialog().locator('[data-index]');await cards.nth(1).locator('button.text-destructive:visible').first().click();await save().click();await expect(dialog()).toHaveCount(0);assert.deepEqual(groups.get('project-1/channel-a').map(p=>p.modelID),['model-a']);notes.push('deliberate full-group deletion remains supported');
  assert.deepEqual(unexpected,[]);assert.deepEqual(errors,[]);console.log(JSON.stringify({notes,writes,conflicts,unexpected,errors},null,2));
  if(evidenceDir)writeFileSync(path.join(evidenceDir,'browser-evidence.json'),JSON.stringify({notes,writes,conflicts,unexpected,errors},null,2));
} catch(error) {
  console.error('Completed scenarios:',notes,'Browser errors:',errors,'Unexpected network:',unexpected);
  throw error;
} finally {if(browser)await browser.close();}
