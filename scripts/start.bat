@echo off
REM ============================================================
REM  simple-llm-router 一键启动 (Windows)
REM
REM  用法: 双击本文件, 或在命令行执行 scripts\start.bat
REM
REM  首次使用先构建:
REM      go build -o simple-llm-router.exe .\cmd\simple-llm-router
REM  再在实例目录放一份 .env, 内容参考 .env.example
REM
REM  这个脚本只负责找到 exe 并原样转发参数。读 .env、解析默认值、绑端口
REM  全都由程序自己做 —— 自启和双击走的是同一条路径。
REM ============================================================
setlocal
cd /d "%~dp0.."

if "%PROXY_BIN%"=="" set "PROXY_BIN=%~dp0..\simple-llm-router.exe"

if exist "%PROXY_BIN%" goto run
where go >nul 2>nul
if errorlevel 1 (
    echo 错误: 找不到 %PROXY_BIN%
    echo       请先安装 Go 1.26+ 并执行:
    echo       go build -o simple-llm-router.exe .\cmd\simple-llm-router
    pause
    exit /b 1
)
echo [info] 没有找到 %PROXY_BIN%, 正在构建...
go build -o simple-llm-router.exe .\cmd\simple-llm-router
if errorlevel 1 (
    echo 构建失败, 请检查上面的输出
    pause
    exit /b 1
)

:run
echo.
echo 正在启动 simple-llm-router ...
echo   实例目录: %CD%
echo   本窗口需保持开启; 关闭窗口即停止服务。
echo   真实的监听地址与端口见下面横幅 (端口可能来自 .env 或 --port)。
echo.
"%PROXY_BIN%" %*

echo.
echo [proxy] 已退出, 按任意键关闭
pause >nul
