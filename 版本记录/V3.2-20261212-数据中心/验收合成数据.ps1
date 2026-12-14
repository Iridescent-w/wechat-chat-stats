$ErrorActionPreference = 'Stop'
$stage = (Resolve-Path $PSScriptRoot).Path
$qa = Join-Path $env:TEMP ('wechat-v32-qa-' + [guid]::NewGuid().ToString('N'))
$data = Join-Path $qa 'data'
New-Item -ItemType Directory -Force -Path $data | Out-Null

$goodRows = @(
    @{name='QA Pair'; user='id-qa'; is_self=$false; ts=1704067200; type='文本'; content='第一条消息'},
    @{name='QA Pair'; user='id-qa'; is_self=$true; ts=1735689600; type='文本'; content='第二条消息'},
    @{name='QA Pair'; user='id-qa'; ts=1735689601; type='文本'; content='缺发送方'},
    @{name='QA Pair'; user='id-qa'; is_self=$true; type='文本'; content='缺时间'}
) | ForEach-Object { $_ | ConvertTo-Json -Compress }
$badRows = @(@{name='QA Pair'; type='文本'; content='bad'} | ForEach-Object { $_ | ConvertTo-Json -Compress })
[IO.File]::WriteAllLines((Join-Path $qa 'qa.jsonl'), [string[]]$goodRows, [Text.Encoding]::UTF8)
[IO.File]::WriteAllLines((Join-Path $qa 'bad.jsonl'), [string[]]$badRows, [Text.Encoding]::UTF8)
Copy-Item -LiteralPath (Join-Path $stage '程序\微信聊天统计.exe') -Destination $qa
$process = Start-Process -FilePath (Join-Path $qa '微信聊天统计.exe') -ArgumentList '--nobrowser','--port','17872','--data',$data -WindowStyle Hidden -PassThru -RedirectStandardOutput (Join-Path $qa 'stdout.log') -RedirectStandardError (Join-Path $qa 'stderr.log')
try {
    $ready = $false
    for ($i=0; $i -lt 50; $i++) {
        try { $meta = Invoke-RestMethod 'http://127.0.0.1:17872/api/meta'; $ready=$true; break }
        catch { Start-Sleep -Milliseconds 200 }
    }
    if (!$ready -or $meta.version -ne '3.2.0') { throw 'V3.2 service did not start' }

    Invoke-RestMethod -Uri 'http://127.0.0.1:17872/api/import_upload' -Method Post -Form @{files=Get-Item (Join-Path $qa 'qa.jsonl')} | Out-Null
    for ($i=0; $i -lt 100; $i++) {
        $status = Invoke-RestMethod 'http://127.0.0.1:17872/api/status'
        if (!$status.indexing) { break }
        Start-Sleep -Milliseconds 200
    }
    if ($status.count -ne 2 -or $status.import.valid -ne 2 -or $status.import.missing_sender -ne 1 -or $status.import.missing_timestamp -ne 1) {
        throw "Unexpected valid import result: $($status | ConvertTo-Json -Depth 6 -Compress)"
    }
    $summary = (Invoke-RestMethod 'http://127.0.0.1:17872/api/sources').summary
    if ($summary.oldest -ne 1704067200 -or $summary.newest -ne 1735689600 -or !$summary.last_import) { throw 'Coverage summary is incorrect' }

    Invoke-RestMethod -Uri 'http://127.0.0.1:17872/api/import_upload' -Method Post -Form @{files=Get-Item (Join-Path $qa 'bad.jsonl')} | Out-Null
    for ($i=0; $i -lt 100; $i++) {
        $status = Invoke-RestMethod 'http://127.0.0.1:17872/api/status'
        if (!$status.indexing) { break }
        Start-Sleep -Milliseconds 200
    }
    if ($status.count -ne 2 -or $status.import.missing_timestamp -lt 1) { throw 'Missing-timestamp source changed the index or was not reported' }
    "V3.2 upload and replacement passed: count=$($status.count), missing timestamps=$($status.import.missing_timestamp)."
    "Synthetic QA directory: $qa"
} finally {
    if (!$process.HasExited) { Stop-Process -Id $process.Id -Force }
}
