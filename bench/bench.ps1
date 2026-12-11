# bench.ps1: the Windows twin of bench.sh. A wall-clock comparison of m314dl,
# vsd and N_m3u8DL-RE over the fixtures that bench/server serves. Each case
# runs -Runs times and the best time is reported; every output is checked
# with ffprobe, so a tool that errors out cannot look fast.
#
# Prereqs: fixtures generated (gen-fixtures.sh under Git Bash works), the
# three binaries, ffmpeg and ffprobe on PATH. With -ServerExe the latency
# server is started for the run and stopped after it.
#
#   .\bench.ps1 -Case all -Runs 11 -ServerExe .\bench-server.exe -Fixtures .\fixtures
#   .\bench.ps1 -Case public -Runs 5
param(
    [string]$Case = "all",
    [int]$Runs = 6,
    [int]$Threads = 16,
    [string]$Base = "http://127.0.0.1:8090",
    [string]$Latency = "50ms",
    # A real stream over the Internet, for a row that includes a CDN and the
    # network. Any public VOD media playlist; the default is the Mux test stream.
    [string]$Public = "https://test-streams.mux.dev/x36xhzz/url_8/193039199_mp4_h264_aac_fhd_7.m3u8",
    [string]$M314 = (Join-Path $PSScriptRoot "m314dl.exe"),
    [string]$Vsd = (Join-Path $PSScriptRoot "vsd.exe"),
    [string]$Re = (Join-Path $PSScriptRoot "N_m3u8DL-RE.exe"),
    [string]$ServerExe = "",
    [string]$Fixtures = (Join-Path $PSScriptRoot "fixtures"),
    [string]$Work = (Join-Path $env:TEMP "bench-work")
)
$ErrorActionPreference = "Continue"
$KID = "00112233445566778899aabbccddeeff"
$KEY = "0123456789abcdef0123456789abcdef"

function Valid($file) {
    if (-not (Test-Path $file)) { return $false }
    $d = & ffprobe -v error -show_entries format=duration -of csv=p=0 $file 2>$null
    return ("$d" -match "[0-9]")
}

function TimeIt($label, $out, $exe, [string[]]$arguments) {
    $best = $null
    $status = "ok"
    for ($i = 0; $i -lt $Runs; $i++) {
        Get-ChildItem $Work -Force -ErrorAction SilentlyContinue | Remove-Item -Recurse -Force -ErrorAction SilentlyContinue
        $sw = [Diagnostics.Stopwatch]::StartNew()
        & $exe @arguments *> $null
        $code = $LASTEXITCODE
        $sw.Stop()
        if ($code -ne 0) { $status = "FAILED" }
        if (-not (Valid (Join-Path $Work $out))) { $status = "INVALID" }
        $dt = $sw.Elapsed.TotalSeconds
        if ($null -eq $best -or $dt -lt $best) { $best = $dt }
    }
    "  {0,-14} {1,6:N2}s  {2}" -f $label, $best, $status
}

function Three($title, $url, [string[]]$m314Extra, [string[]]$vsdExtra, [string[]]$reExtra) {
    $title
    TimeIt "m314dl" "out.mp4" $M314 (@("-t", $Threads) + $m314Extra + @("-o", "out.mp4", $url))
    TimeIt "vsd" "v.mp4" $Vsd (@("save", "-t", $Threads) + $vsdExtra + @("-o", "v.mp4", $url))
    TimeIt "N_m3u8DL-RE" "re.mp4" $Re (@($url, "--save-dir", $Work, "--tmp-dir", "$Work\t", "--save-name", "re", "--thread-count", $Threads, "-M", "format=mp4", "--no-log") + $reExtra)
}

$server = $null
if ($ServerExe -ne "" -and $Case -ne "public") {
    $server = Start-Process -FilePath $ServerExe -ArgumentList @("-root", $Fixtures, "-port", ([uri]$Base).Port, "-latency", $Latency) -PassThru -WindowStyle Hidden
    Start-Sleep -Seconds 1
}
New-Item -ItemType Directory -Force $Work | Out-Null
Push-Location $Work
try {
    $cases = if ($Case -eq "all") { @("hls-ts", "hls-fmp4", "dash-clear", "dash-cenc", "dash-cbcs") } else { @($Case) }
    foreach ($c in $cases) {
        switch ($c) {
            "hls-ts"     { Three "HLS TS (VOD)" "$Base/hls-ts/media.m3u8" @() @() @() }
            "hls-fmp4"   { Three "HLS fMP4 (VOD)" "$Base/hls-fmp4/media.m3u8" @() @() @() }
            "dash-clear" { Three "DASH clear (VOD)" "$Base/dash-clear/manifest.mpd" @() @() @("--auto-select") }
            "dash-cenc"  { Three "DASH CENC (decrypt)" "$Base/dash-cenc/manifest.mpd" @("-key", "${KID}:${KEY}") @("--keys", "${KID}:${KEY}") @("--key", "${KID}:${KEY}", "--auto-select") }
            "dash-cbcs"  { Three "DASH cbcs (decrypt)" "$Base/dash-cbcs/manifest.mpd" @("-key", "${KID}:${KEY}") @("--keys", "${KID}:${KEY}") @("--key", "${KID}:${KEY}", "--auto-select") }
            "public"     { Three "Public HLS TS over the Internet" $Public @() @() @() }
            default      { "usage: bench.ps1 -Case hls-ts|hls-fmp4|dash-clear|dash-cenc|dash-cbcs|public|all"; exit 1 }
        }
    }
} finally {
    Pop-Location
    if ($server) { Stop-Process -Id $server.Id -Force -ErrorAction SilentlyContinue }
}
