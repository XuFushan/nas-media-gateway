@echo off
chcp 65001 >nul
title 影视管理平台
cd /d "%~dp0"

echo ============================================
echo   影视管理平台  Windows 版
echo ============================================
echo.

if not exist "config.json" (
  echo 首次运行，将自动生成 config.json
  echo.
)

echo 启动后请用浏览器访问： http://127.0.0.1:9527
echo 关闭本窗口即停止服务
echo.

gateway.exe config.json

echo.
echo 服务已停止，按任意键退出
pause >nul
