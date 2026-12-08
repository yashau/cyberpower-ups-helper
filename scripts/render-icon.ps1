#Requires -Version 5.1
# Renders every winres/*.svg to a PNG next to it (256x256, transparent) with the
# headless Microsoft Edge that ships with Windows. Only needed after editing an SVG;
# the PNGs are committed and go-winres builds the multi-size .ico files from them.
$ErrorActionPreference = 'Stop'

$root = Resolve-Path (Join-Path $PSScriptRoot '..')
$edge = @(
    "${env:ProgramFiles(x86)}\Microsoft\Edge\Application\msedge.exe",
    "$env:ProgramFiles\Microsoft\Edge\Application\msedge.exe"
) | Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $edge) { throw 'Microsoft Edge not found' }

foreach ($svg in Get-ChildItem (Join-Path $root 'winres\*.svg')) {
    $png = [IO.Path]::ChangeExtension($svg.FullName, '.png')
    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("icon-render-" + [guid]::NewGuid())
    New-Item -ItemType Directory $tmp | Out-Null
    try {
        $html = Join-Path $tmp 'icon.html'
        $svgText = Get-Content $svg.FullName -Raw
        "<!DOCTYPE html><html><body style='margin:0;background:transparent'>$svgText</body></html>" |
            Set-Content $html -Encoding UTF8
        $shot = Join-Path $tmp 'shot.png'
        Start-Process -FilePath $edge -Wait -WindowStyle Hidden -ArgumentList @(
            '--headless=new', '--disable-gpu', '--hide-scrollbars', '--force-device-scale-factor=1',
            '--default-background-color=00000000', '--window-size=256,256',
            "--user-data-dir=`"$tmp\profile`"", "--screenshot=`"$shot`"", ([Uri]$html).AbsoluteUri)
        for ($i = 0; $i -lt 50 -and -not (Test-Path $shot); $i++) { Start-Sleep -Milliseconds 200 }
        if (-not (Test-Path $shot)) { throw "Edge did not render $($svg.Name)" }
        Copy-Item $shot $png -Force
        Write-Host "Wrote $png"
    } finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}
