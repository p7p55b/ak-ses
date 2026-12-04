param(
    [string]$Version = "v1.2.0",
    [string]$Arch = "amd64",
    [string]$OutDir = "..\bin",
    [string]$CertThumbprint = ""
)

$ErrorActionPreference = "Stop"
Push-Location $PSScriptRoot

try {
    $resolvedOut = Resolve-Path -Path $OutDir -ErrorAction SilentlyContinue
    if (-not $resolvedOut) {
        New-Item -ItemType Directory -Path $OutDir -Force | Out-Null
        $resolvedOut = Resolve-Path -Path $OutDir
    }
    $outExe = Join-Path $resolvedOut.Path "ak-ses-agent.exe"
    $outSha = "$outExe.sha256"

    # 1. Embarquer les metadonnees Windows (versioninfo.json + manifest + icon.ico si present)
    $gvi = Get-Command "goversioninfo" -ErrorAction SilentlyContinue
    if ($gvi) {
        $gviArgs = @("-o", "resource_windows_$Arch.syso", "versioninfo.json")
        if ($Arch -eq "amd64") { $gviArgs = @("-64") + $gviArgs }
        if (Test-Path ".\icon.ico") { $gviArgs = @("-icon=icon.ico") + $gviArgs }
        Write-Host "[*] Generation des ressources Windows (.syso)..."
        & $gvi.Source @gviArgs
    } else {
        Write-Warning "goversioninfo introuvable. Installez-le pour embarquer les metadonnees Windows : go install github.com/josephspurrier/goversioninfo/cmd/goversioninfo@latest"
    }

    # 2. Compilation d'un binaire fixe immuable (sans -s -w pour reduire les faux positifs)
    Write-Host "[*] Compilation de ak-ses-agent.exe ($Version, windows/$Arch)..."
    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = $Arch
    $ldflags = "-X 'main.agentVersion=$Version' -H=windowsgui"
    & go build -ldflags $ldflags -o $outExe .

    # 3. Signature Authenticode optionnelle (fournir le thumbprint d'un vrai certificat CA / Trusted Signing)
    if ($CertThumbprint -ne "") {
        $cert = Get-ChildItem -Path Cert:\CurrentUser\My\$CertThumbprint -ErrorAction Stop
        Write-Host "[*] Signature Authenticode avec le certificat $CertThumbprint..."
        Set-AuthenticodeSignature -FilePath $outExe -Certificate $cert -HashAlgorithm SHA256 -TimestampServer "http://timestamp.digicert.com" | Out-Null
    }

    # 4. Generation du fichier SHA-256
    $hash = (Get-FileHash -Path $outExe -Algorithm SHA256).Hash.ToLower()
    "$hash  ak-ses-agent.exe" | Set-Content -Path $outSha -Encoding ASCII -NoNewline

    Write-Host "[+] Build termine : $outExe"
    Write-Host "[+] SHA-256       : $hash"
}
finally {
    Pop-Location
}
