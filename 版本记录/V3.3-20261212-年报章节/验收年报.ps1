$ErrorActionPreference = 'Stop'
$stage = (Resolve-Path $PSScriptRoot).Path
$qa = Join-Path $env:TEMP ('wechat-v33-qa-' + [guid]::NewGuid().ToString('N'))
$data = Join-Path $qa 'data'
New-Item -ItemType Directory -Force -Path $data | Out-Null
$rows = @(
    @{name='QA Pair'; user='id-qa'; is_self=$false; ts=1735689600; type='文本'; content='private body one'},
    @{name='QA Pair'; user='id-qa'; is_self=$true; ts=1735689900; type='文本'; content='private body two'},
    @{name='QA Pair'; user='id-qa'; is_self=$false; ts=1735776000; type='文本'; content='private body three'},
    @{name='QA Pair'; user='id-qa'; is_self=$true; ts=1735776300; type='音视频通话'; content='<msg><![CDATA[通话时长 0:01:05]]></msg>'}
) | ForEach-Object { $_ | ConvertTo-Json -Compress }
[IO.File]::WriteAllLines((Join-Path $data 'qa.jsonl'), [string[]]$rows, [Text.Encoding]::UTF8)
Copy-Item -LiteralPath (Join-Path $stage '程序\微信聊天统计.exe') -Destination $qa
$process = Start-Process -FilePath (Join-Path $qa '微信聊天统计.exe') -ArgumentList '--nobrowser','--port','17880','--data',$data -WindowStyle Hidden -PassThru -RedirectStandardOutput (Join-Path $qa 'stdout.log') -RedirectStandardError (Join-Path $qa 'stderr.log')
try {
    $ready = $false
    for ($i = 0; $i -lt 100; $i++) {
        try { $meta = Invoke-RestMethod 'http://127.0.0.1:17880/api/meta'; $ready = $true; break }
        catch { Start-Sleep -Milliseconds 200 }
    }
    if (!$ready -or $meta.version -ne '3.3.0') { throw 'V3.3 service did not start' }
    $env:WECHAT_PLAYWRIGHT = Join-Path $env:TEMP 'wechat-ui-qa/node_modules/playwright-core'
    $env:WECHAT_CHROME = 'C:\Program Files\Google\Chrome\Application\chrome.exe'
    $env:WECHAT_QA_DIR = $qa
    node (Join-Path $stage '验收年报.cjs')
    if ($LASTEXITCODE) { throw 'Browser checks failed' }
    "V3.3 browser QA passed: $qa"
} finally {
    if (!$process.HasExited) { Stop-Process -Id $process.Id -Force }
}
