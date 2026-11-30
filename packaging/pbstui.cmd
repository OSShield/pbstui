@echo off
rem Start menu launcher: runs pbstui from the home folder, so restores and
rem saves (relative to the current directory) land there.
title pbstui
cd /d "%USERPROFILE%"
"%~dp0pbstui.exe" %*
rem Keep the window open on errors so the message can be read.
if errorlevel 1 pause
