package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/hub"
	"golang.org/x/term"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: stockai-hub <serve|create-user|disable-user|status|healthcheck> [flags]")
		os.Exit(2)
	}
	action := os.Args[1]
	fs := flag.NewFlagSet(action, flag.ExitOnError)
	email := fs.String("email", "", "Hub 用户邮箱")
	host := fs.String("host", "127.0.0.1", "监听地址")
	port := fs.Int("port", 8770, "监听端口")
	passwordEnv := fs.String("password-env", "", "可选：从指定环境变量读取密码（非交互场景）")
	_ = fs.Parse(os.Args[2:])

	if action == "healthcheck" {
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(fmt.Sprintf("http://%s:%d/v1/health", *host, *port))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "hub healthcheck unexpected status: %d\n", resp.StatusCode)
			os.Exit(1)
		}
		return
	}

	cfg := hub.ConfigFromEnv()
	lockPath := filepath.Join(cfg.ControlDir, "service.lock")
	lock, err := core.AcquireProcessLock(lockPath, false, 8*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = lock.Release() }()

	store, err := hub.OpenStore(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	switch action {
	case "serve":
		addr := fmt.Sprintf("%s:%d", *host, *port)
		srv := &http.Server{
			Addr:              addr,
			Handler:           hub.NewServer(store),
			ReadHeaderTimeout: 15 * time.Second,
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.ListenAndServe()
		}()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		select {
		case sig := <-sigCh:
			fmt.Fprintf(os.Stderr, "收到退出信号 %v，正在优雅停止 Hub...\n", sig)
			shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}

	case "create-user":
		if strings.TrimSpace(*email) == "" {
			fmt.Fprintln(os.Stderr, "需要 --email")
			os.Exit(2)
		}
		password, err := readPassword(*passwordEnv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		id, err := store.CreateUser(ctx, *email, password)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("已创建 Hub 用户：" + id)

	case "disable-user":
		if strings.TrimSpace(*email) == "" {
			fmt.Fprintln(os.Stderr, "需要 --email")
			os.Exit(2)
		}
		res, err := store.DisableUser(ctx, *email)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		out, _ := json.Marshal(res)
		fmt.Println(string(out))

	case "status":
		users, spaces, err := store.Stats(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		out, _ := json.Marshal(map[string]any{
			"component": "hub",
			"version":   hub.Version,
			"users":     users,
			"spaces":    spaces,
			"protocol":  1,
		})
		fmt.Println(string(out))

	default:
		fmt.Fprintf(os.Stderr, "不支持的操作：%s\n", action)
		os.Exit(2)
	}
}

func readPassword(envName string) (string, error) {
	if envName != "" {
		pw := os.Getenv(envName)
		if pw == "" {
			return "", fmt.Errorf("环境变量 %s 未设置或为空", envName)
		}
		return pw, nil
	}
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "Hub 账号密码（至少12位）: ")
		p1, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		fmt.Fprint(os.Stderr, "再次输入密码: ")
		p2, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if string(p1) != string(p2) {
			return "", fmt.Errorf("密码不一致")
		}
		return string(p1), nil
	}
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		return "", fmt.Errorf("未读取到密码")
	}
	return strings.TrimRight(sc.Text(), "\r\n"), nil
}
