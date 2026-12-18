package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/collectors"
	"github.com/EdgarLi-Xun/StockAI/go/internal/local"
)

func main() {
	mode := flag.String("mode", "local", "运行模式：local | cloud")
	host := flag.String("host", "127.0.0.1", "监听地址")
	port := flag.Int("port", 8765, "监听端口")
	dataDir := flag.String("data-dir", "", "数据目录（默认读 STOCKAI_DATA_DIR 或 ./data）")
	frontendDir := flag.String("frontend-dir", "", "前端静态构建目录")
	pythonBin := flag.String("python-worker", "", "可选：外部 Python 采集回退器可执行文件路径")
	workDir := flag.String("work-dir", "", "可选：Python 采集回退器工作目录")
	flag.Parse()

	if *dataDir == "" {
		*dataDir = os.Getenv("STOCKAI_DATA_DIR")
		if *dataDir == "" {
			*dataDir = "data"
		}
	}
	if *frontendDir == "" {
		if *mode == "local" {
			*frontendDir = filepath.Join("frontend", "dist")
		} else {
			*frontendDir = filepath.Join("frontend", "dist-public")
		}
	}

	switch *mode {
	case "local":
		srvInst, err := local.NewServer(local.Config{
			DataDir:     *dataDir,
			FrontendDir: *frontendDir,
			BindHost:    *host,
			PythonWorker: collectors.PythonWorkerConfig{
				PythonBin: *pythonBin,
				WorkDir:   *workDir,
			},
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer func() { _ = srvInst.Close() }()

		addr := fmt.Sprintf("%s:%d", *host, *port)
		httpSrv := &http.Server{
			Addr:              addr,
			Handler:           srvInst,
			ReadHeaderTimeout: 15 * time.Second,
		}
		errCh := make(chan error, 1)
		go func() {
			fmt.Fprintf(os.Stderr, "StockAI Go local server listening on http://%s (data=%s)\n", addr, srvInst.DataDir)
			errCh <- httpSrv.ListenAndServe()
		}()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		select {
		case sig := <-sigCh:
			fmt.Fprintf(os.Stderr, "收到退出信号 %v，正在优雅停止服务...\n", sig)
			shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}

	case "cloud":
		fmt.Fprintln(os.Stderr, "cloud 模式将在 M4c 接入（当前 M4a 已完成 local 模式）")
		os.Exit(2)

	default:
		fmt.Fprintf(os.Stderr, "不支持的模式：%s（仅支持 local 或 cloud）\n", *mode)
		os.Exit(2)
	}
}
