package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/cloud"
	"github.com/EdgarLi-Xun/StockAI/go/internal/collectors"
	"github.com/EdgarLi-Xun/StockAI/go/internal/local"
	"golang.org/x/term"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		runHealthcheck(os.Args[2:])
		return
	}

	// Support direct offline cloud maintenance CLI subcommands:
	// stockai-server init|create-admin|status|backup|restore|rotate-key [...]
	if len(os.Args) > 1 && isCloudSubcommand(os.Args[1]) {
		cwd, _ := os.Getwd()
		cfg := cloud.ConfigFromEnv(cwd)
		res, err := cloud.RunOfflineCLI(context.Background(), cfg, os.Args[1:], promptAdminPassword)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return
	}

	mode := flag.String("mode", "local", "运行模式：local | cloud")
	host := flag.String("host", "127.0.0.1", "监听地址")
	port := flag.Int("port", 8765, "监听端口")
	dataDir := flag.String("data-dir", "", "数据目录")
	erasuresDir := flag.String("erasures-dir", "", "Cloud 模式独立注销/控制目录")
	keyFile := flag.String("key-file", "", "Cloud 模式主密钥文件 keys.json 路径")
	publicURL := flag.String("public-url", "", "Cloud 模式公开站点根 URL")
	frontendDir := flag.String("frontend-dir", "", "前端静态构建目录")
	pythonBin := flag.String("python-worker", "", "可选：外部 Python 采集回退器可执行文件路径")
	workDir := flag.String("work-dir", "", "可选：Python 采集回退器工作目录")
	devMode := flag.Bool("dev", false, "Cloud 开发模式（允许本机 HTTP）")
	desktopMode := flag.Bool("desktop", false, "桌面内嵌单机 Cloud 模式")
	desktopInst := flag.String("desktop-instance", "", "桌面实例标识（字母数字）")
	noBg := flag.Bool("no-background", false, "禁用后台调度协程")
	flag.Parse()

	cwd, _ := os.Getwd()

	switch *mode {
	case "local":
		if *dataDir == "" {
			*dataDir = os.Getenv("STOCKAI_DATA_DIR")
			if *dataDir == "" {
				*dataDir = "data"
			}
		}
		if *frontendDir == "" {
			*frontendDir = filepath.Join("frontend", "dist")
		}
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
		serveHTTP(*host, *port, srvInst, fmt.Sprintf("StockAI Go local server listening on http://%s:%d (data=%s)", *host, *port, srvInst.DataDir))

	case "cloud":
		cfg := cloud.ConfigFromEnv(cwd)
		if *dataDir != "" {
			cfg.DataDir = *dataDir
		}
		if *erasuresDir != "" {
			cfg.ErasuresDir = *erasuresDir
		}
		if *keyFile != "" {
			cfg.KeyFile = *keyFile
		}
		if *publicURL != "" {
			cfg.PublicURL = strings.TrimRight(*publicURL, "/")
		}
		if *frontendDir != "" {
			cfg.StaticDir = *frontendDir
		}
		if *pythonBin != "" {
			cfg.PythonBin = *pythonBin
		}
		if *devMode {
			cfg.DevMode = true
		}
		if *desktopMode {
			cfg.DesktopMode = true
			cfg.DevMode = true
			if *desktopInst != "" {
				cfg.DesktopInstance = *desktopInst
			} else if cfg.DesktopInstance == "" {
				cfg.DesktopInstance = "desktop1"
			}
			if *publicURL == "" {
				cfg.PublicURL = fmt.Sprintf("http://127.0.0.1:%d", *port)
			}
		}
		if *noBg {
			cfg.Background = false
		}
		rt, err := cloud.StartRuntime(context.Background(), cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer func() { _ = rt.Close() }()
		srvInst := cloud.NewServer(rt)
		serveHTTP(*host, *port, srvInst, fmt.Sprintf("StockAI Go cloud server listening on http://%s:%d (public_url=%s, routes=%d)", *host, *port, cfg.PublicURL, len(srvInst.Routes())))

	default:
		fmt.Fprintf(os.Stderr, "不支持的模式：%s（仅支持 local 或 cloud）\n", *mode)
		os.Exit(2)
	}
}

func isCloudSubcommand(s string) bool {
	switch s {
	case "init", "create-admin", "status", "backup", "restore", "rotate-key":
		return true
	}
	return false
}

func runHealthcheck(argv []string) {
	fs := flag.NewFlagSet("healthcheck", flag.ExitOnError)
	host := fs.String("host", "127.0.0.1", "探测主机")
	port := fs.Int("port", 8766, "探测端口")
	path := fs.String("path", "/api/health", "健康检查路径")
	timeout := fs.Duration("timeout", 3*time.Second, "请求超时")
	_ = fs.Parse(argv)

	target := fmt.Sprintf("http://%s:%d%s", *host, *port, *path)
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if pub := strings.TrimSpace(os.Getenv("STOCKAI_PUBLIC_URL")); pub != "" {
		if u, err := url.Parse(pub); err == nil && u.Host != "" {
			req.Host = u.Host
		}
	}
	client := &http.Client{Timeout: *timeout}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck unexpected status: %d\n", resp.StatusCode)
		os.Exit(1)
	}
}

func promptAdminPassword() (string, error) {
	if envPW := os.Getenv("STOCKAI_INIT_PASSWORD"); envPW != "" {
		return envPW, nil
	}
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "管理员密码（至少12字符）: ")
		p1, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		fmt.Fprint(os.Stderr, "再次输入: ")
		p2, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if string(p1) != string(p2) {
			return "", errors.New("两次密码不一致")
		}
		return string(p1), nil
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func serveHTTP(host string, port int, handler http.Handler, banner string) {
	addr := fmt.Sprintf("%s:%d", host, port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintln(os.Stderr, banner)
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
}
