$ErrorActionPreference = 'Stop'
$csc = Join-Path $env:WINDIR 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
$test = Join-Path ([IO.Path]::GetTempPath()) ("InfiniSessionTest-" + [Guid]::NewGuid() + ".exe")
try {
    & $csc /nologo /target:exe /platform:x64 /codepage:65001 /reference:Microsoft.CSharp.dll /main:SessionPolicyTests "/out:$test" "$PSScriptRoot\InfiniSession.cs" "$PSScriptRoot\SessionPolicyTests.cs"
    if ($LASTEXITCODE -ne 0) { throw 'Session test compilation failed' }
    & $test
    if ($LASTEXITCODE -ne 0) { throw 'Session policy tests failed' }
} finally {
    if (Test-Path -LiteralPath $test) { Remove-Item -LiteralPath $test }
}
