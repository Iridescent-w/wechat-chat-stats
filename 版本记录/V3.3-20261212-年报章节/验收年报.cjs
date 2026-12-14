const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require(process.env.WECHAT_PLAYWRIGHT);

async function run() {
  const browser = await chromium.launch({executablePath: process.env.WECHAT_CHROME, headless: true});
  const errors = [];
  const page = await browser.newPage({viewport: {width: 1366, height: 900}});
  page.on('pageerror', error => errors.push(error.message));
  try {
    await page.goto('http://127.0.0.1:17880/');
    await page.getByText('QA Pair', {exact: true}).waitFor();
    await page.locator('[data-p="annual"]').click();
    await page.waitForFunction(() => document.querySelector('#annualReportContent').dataset.year === '2025');
    assert.match(await page.locator('#annualOverviewText').innerText(), /有效消息/);
    assert.match(await page.locator('#annualInteractionText').innerText(), /2 个对话段/);
    assert.equal(await page.locator('#annualMonths canvas').count(), 1);
    assert.equal(await page.locator('#annualChapterOverview').count(), 1);
    const download = page.waitForEvent('download');
    await page.locator('button', {hasText: '下载隐私分享图'}).click();
    const sharePath = await (await download).path();
    const shareBytes = fs.readFileSync(sharePath);
    assert.ok(shareBytes.length > 1000);
    assert.ok(!shareBytes.includes(Buffer.from('QA Pair')));
    assert.ok(!shareBytes.includes(Buffer.from('private body')));
    await page.evaluate(() => { const actual = window.print; window.print = () => {}; return printAnnualReport().finally(() => { window.print = actual; }); });
    assert.equal(await page.locator('.annual-print-chart').count(), 5);
    await page.pdf({path: path.join(process.env.WECHAT_QA_DIR, 'annual.pdf'), format: 'A4', printBackground: true});
    assert.equal((await page.locator('#annualExport').isDisabled()), false);
    assert.deepEqual(errors, []);
    console.log('V3.3: chapter navigation, sessions text, charts, private share PNG and print PDF verified');
  } finally { await browser.close(); }
}
run().catch(error => { console.error(error); process.exitCode = 1; });
