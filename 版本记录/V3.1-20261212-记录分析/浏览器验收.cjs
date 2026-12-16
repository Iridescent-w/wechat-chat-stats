const assert = require('node:assert/strict');
const { chromium } = require(process.env.WECHAT_PLAYWRIGHT);

async function main() {
  const browser = await chromium.launch({ executablePath: process.env.WECHAT_CHROME, headless: true });
  const page = await browser.newPage({ viewport: { width: 1440, height: 1050 } });
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  try {
    const meta = await (await page.request.get('http://127.0.0.1:7861/api/meta')).json();
    assert.equal(meta.version, '3.1.0');
    assert.equal(meta.db_count, 123456);
    await page.goto('http://127.0.0.1:7861/');
    await page.locator('[data-p="records"]').click();
    await page.waitForFunction(() => document.querySelectorAll('#recordChat option').length > 300);

    await page.locator('#kwInput').fill('示例关键词');
    await page.locator('#kwInput').press('Enter');
    await page.locator('#recordCount').waitFor();
    await page.waitForFunction(() => document.querySelectorAll('#hitList .hit').length > 0);
    assert.doesNotMatch(await page.locator('#hitList').innerText(), /undefined|null/);
    assert.equal(await page.locator('#recordSummary .card').count(), 8);
    await page.waitForFunction(() => [...document.querySelectorAll('#recordMonths canvas,#recordSenders canvas,#recordTypes canvas,#recordChats canvas')].filter(c => c.width > 10).length === 4);
    const first = await page.locator('#hitList .hit').first().innerText();
    assert.match(first, /示例关键词/);
    assert.match(first, /我|对方/);
    assert.match(first, /文本/);

    const filters = await page.request.get('http://127.0.0.1:7861/api/search_filters').then(r => r.json());
    assert(filters.chats.length > 300);
    assert(filters.types.includes('文本'));
    await page.locator('#recordChat').selectOption({ label: filters.chats.find(name => name !== '文件传输助手') });
    await page.locator('#recordChat').dispatchEvent('change');
    await page.waitForFunction(() => document.querySelector('#recordSummary .card .v')?.textContent !== '');
    const chat = await page.locator('#recordChat').inputValue();
    const filtered = await page.request.get(`http://127.0.0.1:7861/api/search?q=${encodeURIComponent('示例关键词')}&chat=${encodeURIComponent(chat)}&sender=-1` ).then(r => r.json());
    assert.equal(filtered.filters.chat, chat);
    assert.equal(filtered.analysis.total, filtered.total);

    await page.locator('#recordChat').selectOption('');
    await page.locator('#recordFrom').fill('2026-01-01');
    await page.locator('#recordTo').fill('2026-12-31');
    await page.locator('#recordFrom').dispatchEvent('change');
    await page.locator('#recordTo').dispatchEvent('change');
    const bounded = await page.request.get('http://127.0.0.1:7861/api/search?q=%E5%8D%81%E5%88%86%E6%8A%B1%E6%AD%89&from=2026-01-01&to=2026-12-31').then(r => r.json());
    assert(bounded.msgs.every(msg => msg.ts >= Date.parse('2026-01-01T00:00:00') / 1000 && msg.ts < Date.parse('2027-01-01T00:00:00') / 1000));
    assert.deepEqual(errors, []);
    console.log(JSON.stringify({ version: meta.version, messages: meta.db_count, filterChats: filters.chats.length, filterTypes: filters.types.length, query: '示例关键词', matches: filtered.total, firstResult: first.slice(0, 130), charts: 4, browserErrors: errors.length }));
  } finally {
    await browser.close();
  }
}

main().catch(error => { console.error(error); process.exitCode = 1; });
