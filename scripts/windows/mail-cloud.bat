@echo off
setlocal EnableExtensions

for %%I in ("%~dp0..\..") do set "ROOT=%%~fI"
cd /d "%ROOT%" || exit /b 1

set "ACTION=%~1"
if "%ACTION%"=="" set "ACTION=run"

if /I "%ACTION%"=="run" goto run
if /I "%ACTION%"=="build" goto build
if /I "%ACTION%"=="stop" goto stop
if /I "%ACTION%"=="build-linux" goto build_linux
if /I "%ACTION%"=="help" goto usage
if /I "%ACTION%"=="--help" goto usage

echo [mail-cloud] Unknown action: %ACTION%
goto usage_error

:ensure_go
where go.exe >nul 2>&1
if not errorlevel 1 exit /b 0
if exist "C:\Program Files\Go\bin\go.exe" set "PATH=C:\Program Files\Go\bin;%PATH%"
if exist "C:\Go\bin\go.exe" set "PATH=C:\Go\bin;%PATH%"
where go.exe >nul 2>&1
if not errorlevel 1 exit /b 0
echo [mail-cloud] Go was not found. Install it from https://go.dev/dl/
exit /b 1

:build
call :ensure_go || exit /b 1
set /p VERSION=<"VERSION"
where rsrc.exe >nul 2>&1
if not errorlevel 1 if exist "assets\icon.ico" (
  echo [mail-cloud] Updating Windows icon resource...
  rsrc.exe -ico "assets\icon.ico" -arch amd64 -o "cmd\mail-cloud\rsrc_windows_amd64.syso" || exit /b 1
)
echo [mail-cloud] Tidying modules...
go mod tidy || exit /b 1
echo [mail-cloud] Building Windows executable...
go build -trimpath -ldflags "-X main.version=%VERSION%" -o "mail-cloud.exe" ./cmd/mail-cloud || exit /b 1
echo [mail-cloud] Built: %ROOT%\mail-cloud.exe
exit /b 0

:run
if not exist "mail-cloud.exe" (
  call :build || exit /b 1
)
echo [mail-cloud] Starting http://127.0.0.1:8088
"%ROOT%\mail-cloud.exe" -config "%ROOT%\config.toml"
exit /b %ERRORLEVEL%

:stop
powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass -Command "$target=[IO.Path]::GetFullPath('%ROOT%\mail-cloud.exe'); $items=Get-Process -Name 'mail-cloud' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and [IO.Path]::GetFullPath($_.Path) -eq $target }; if(-not $items){ Write-Host '[mail-cloud] No local process is running.'; exit 0 }; foreach($item in $items){ Write-Host ('[mail-cloud] Stopping PID ' + $item.Id); Stop-Process -Id $item.Id }"
exit /b %ERRORLEVEL%

:build_linux
call :ensure_go || exit /b 1
set /p VERSION=<"VERSION"
if not exist "dist" mkdir "dist"
echo [mail-cloud] Tidying modules...
go mod tidy || exit /b 1
echo [mail-cloud] Building Linux amd64 executable...
set "GOOS=linux"
set "GOARCH=amd64"
set "CGO_ENABLED=0"
go build -trimpath -ldflags "-s -w -X main.version=%VERSION%" -o "dist\mail-cloud-linux" ./cmd/mail-cloud || exit /b 1
echo [mail-cloud] Built: %ROOT%\dist\mail-cloud-linux
exit /b 0

:usage
echo Usage: mail-cloud.bat [run^|build^|stop^|build-linux]
echo.
echo   run          Start the service. This is the default action.
echo   build        Build mail-cloud.exe.
echo   stop         Stop the instance launched from this directory.
echo   build-linux  Cross-compile dist\mail-cloud-linux.
exit /b 0

:usage_error
call :usage
exit /b 1
