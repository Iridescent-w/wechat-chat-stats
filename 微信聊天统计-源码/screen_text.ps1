$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Graphics.Imaging.SoftwareBitmap,Windows.Foundation,ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrEngine,Windows.Foundation,ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrResult,Windows.Foundation,ContentType=WindowsRuntime]
$engine = $null
foreach ($language in [Windows.Media.Ocr.OcrEngine]::AvailableRecognizerLanguages) {
    if ($language.LanguageTag -like 'zh-*') {
        $engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromLanguage($language)
        if ($engine) { break }
    }
}
if (!$engine) { exit 4 }
$reader = [IO.BinaryReader]::new([Console]::OpenStandardInput())
$width = $reader.ReadInt32()
$height = $reader.ReadInt32()
if ($width -lt 40 -or $height -lt 32 -or $width -gt 4000 -or $height -gt 4000 -or $width*$height -gt 8000000) { exit 5 }
$bytes = $reader.ReadBytes($width*$height*4)
if ($bytes.Length -ne $width*$height*4) { exit 5 }
$buffer = [System.Runtime.InteropServices.WindowsRuntime.WindowsRuntimeBufferExtensions]::AsBuffer($bytes)
$bitmap = [Windows.Graphics.Imaging.SoftwareBitmap]::CreateCopyFromBuffer(
    $buffer, [Windows.Graphics.Imaging.BitmapPixelFormat]::Bgra8, $width, $height,
    [Windows.Graphics.Imaging.BitmapAlphaMode]::Ignore)
try {
    $async = [System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
        $_.Name -eq 'AsTask' -and $_.IsGenericMethod -and $_.GetParameters().Count -eq 1 -and
        $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation`1'
    } | Select-Object -First 1
    $task = $async.MakeGenericMethod([Windows.Media.Ocr.OcrResult]).Invoke($null, @($engine.RecognizeAsync($bitmap)))
    $result = $task.GetAwaiter().GetResult()
    $lines = [Collections.Generic.List[object]]::new()
    foreach ($line in $result.Lines) {
        $words = foreach ($word in $line.Words) {
            $rect = $word.BoundingRect
            @{text=$word.Text; x=[int]$rect.X; y=[int]$rect.Y; w=[int]$rect.Width; h=[int]$rect.Height}
        }
        if ($words) { $lines.Add(@($words)) }
    }
    [Console]::Write((ConvertTo-Json -InputObject @{lines=$lines.ToArray()} -Compress -Depth 6))
} finally {
    $bitmap.Dispose()
}
