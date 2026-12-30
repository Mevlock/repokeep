@echo off
rem Runs repokeep on this PC for testing, without Docker.
title repokeep
cd /d "%~dp0"
if not exist local mkdir local
go build -o local\repokeep.exe . || (pause & exit /b 1)
set "REPOS_FILE=%~dp0local\repos.txt"
set "DATA_DIR=%~dp0local\data"
if not defined LISTEN set "LISTEN=127.0.0.1:8080"
local\repokeep.exe
pause
