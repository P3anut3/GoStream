$ErrorActionPreference = 'Stop'

$projectRoot = Split-Path -Parent $PSScriptRoot
$targetPath = Join-Path $projectRoot '.env.compose'
function New-ComposeSecret {
    $secretBytes = New-Object byte[] 32
    $generator = [Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $generator.GetBytes($secretBytes)
        return [BitConverter]::ToString($secretBytes).Replace('-', '').ToLowerInvariant()
    } finally {
        $generator.Dispose()
    }
}

$encoding = New-Object System.Text.UTF8Encoding -ArgumentList $false

# An existing file keeps every setting it has. Secrets that compose.yaml has come to need since the file was
# made are added at the end. Only their names are shown.
if (Test-Path -LiteralPath $targetPath) {
    $text = [IO.File]::ReadAllText($targetPath)
    $missing = @('COMPOSE_STORAGE_SECRET_KEY') | Where-Object { $text -notmatch "(?m)^\s*$_=\S" }
    if (-not $missing) {
        Write-Output '.env.compose already exists; keeping its settings.'
        exit 0
    }
    $added = ($missing | ForEach-Object { "$_=$(New-ComposeSecret)" }) -join "`n"
    $separator = if ($text.Length -eq 0 -or $text.EndsWith("`n")) { '' } else { "`n" }
    [IO.File]::AppendAllText($targetPath, "$separator$added`n", $encoding)
    Write-Output "Added $($missing -join ', ') to .env.compose; the other settings are unchanged."
    exit 0
}

$content = @"
COMPOSE_PROJECT_NAME=gostream-dev
COMPOSE_API_PORT=19080
COMPOSE_API_DEBUG_PORTS=16060-16069
COMPOSE_GATEWAY_ADMIN_PORT=18404
COMPOSE_MYSQL_PORT=13307
COMPOSE_REDIS_PORT=16379
COMPOSE_AMQP_PORT=15673
COMPOSE_RABBITMQ_UI_PORT=15674

COMPOSE_MYSQL_ROOT_PASSWORD=$(New-ComposeSecret)
COMPOSE_MYSQL_PASSWORD=$(New-ComposeSecret)
COMPOSE_REDIS_PASSWORD=$(New-ComposeSecret)
COMPOSE_RABBITMQ_USER=gostream
COMPOSE_RABBITMQ_PASSWORD=$(New-ComposeSecret)
COMPOSE_STORAGE_SECRET_KEY=$(New-ComposeSecret)
JWT_SECRET=$(New-ComposeSecret)
GOSTREAM_FEED_CURSOR_SECRET=$(New-ComposeSecret)
"@

$bytes = $encoding.GetBytes($content)
$stream = [IO.File]::Open($targetPath, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::None)
try {
    $stream.Write($bytes, 0, $bytes.Length)
} finally {
    $stream.Dispose()
}
Write-Output 'Created .env.compose with local development credentials.'
