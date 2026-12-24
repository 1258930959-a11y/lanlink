@echo off
setlocal
cd /d "%~dp0"
echo Building LanLink.exe ...
where go >nul 2>nul
if errorlevel 1 (
  echo [ERROR] Go was not found in PATH.
  echo Install Go from https://go.dev/dl/ then run this script again.
  pause
  exit /b 1
)
go version
echo Generating icon assets...
go run tools\make_icon.go
if errorlevel 1 (
  echo [ERROR] Icon generation failed.
  pause
  exit /b 1
)
echo Downloading dependencies...
go mod download
if errorlevel 1 (
  echo [ERROR] go mod download failed. Check your network connection.
  pause
  exit /b 1
)
echo Compiling LanLink.exe...
set GOOS=windows
set GOARCH=amd64
set CGO_ENABLED=0
go build -trimpath -ldflags "-s -w -H windowsgui" -o LanLink.exe .
if errorlevel 1 (
  echo [ERROR] Build failed.
  pause
  exit /b 1
)
echo [OK] LanLink.exe built successfully.
pause
endlocal
