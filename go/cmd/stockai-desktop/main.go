package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/cloud"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/desktop"
	"github.com/EdgarLi-Xun/StockAI/go/internal/upgrades"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	wailswin "github.com/wailsapp/wails/v2/pkg/options/windows"
)

func main() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--cli":
			runDesktopCLI(os.Args[2:])
			return
		case "--upgrade-helper":
			runUpgradeHelper(os.Args[2:])
			return
		case "--upgrade-probe":
			runUpgradeProbe(os.Args[2:])
			return
		}
	}

	webOnly := flag.Bool("web", false, "打开系统浏览器，后台驻留系统托盘")
	trayOnly := flag.Bool("tray", false, "仅启动本机服务并驻留系统托盘（适合登录自启）")
	dataDir := flag.String("data-dir", "", "指定独立工作区目录")
	forceLocal := flag.Bool("local", false, "强制使用本机独立模式")
	replaceInstance := flag.Bool("replace-instance", false, "升级切换后等待旧实例退出并接管单实例管道")
	remoteURL := flag.String("remote-url", "", "仅连接指定 HTTPS 远程 Web，不启动本机后台")
	remoteAccount := flag.String("remote-account", "", "远程站点账号配置名")
	preferredPort := flag.Int("port", 8765, "首选本机端口，被占用时自动顺延")
	staticDirFlag := flag.String("frontend-dir", "", "前端静态构建目录（默认自动定位 frontend/dist-public）")
	smokeTest := flag.Bool("smoke-test", false, "运行桌面无头冒烟自检并退出")
	resultPath := flag.String("result", "", "冒烟自检 JSON 输出路径")
	flag.Parse()

	if *preferredPort < 1024 || *preferredPort > 65505 {
		fmt.Fprintln(os.Stderr, "端口须为 1024 至 65505")
		os.Exit(2)
	}

	home, err := desktop.WorkspacePath(*dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Restore persisted remote mode unless --local or --smoke-test is passed.
	if !*forceLocal && *remoteURL == "" && !*smokeTest {
		saved := desktop.ReadDesktopMode(home)
		if saved.Mode == "remote" && saved.URL != "" {
			*remoteURL = saved.URL
			*remoteAccount = saved.Account
		}
	}

	if *remoteURL != "" {
		runRemoteClient(home, *remoteURL, *remoteAccount, *smokeTest, *resultPath)
		return
	}

	staticFS := embeddedStaticFS()
	staticDir := *staticDirFlag
	if staticDir == "" && staticFS == nil {
		staticDir = resolveResourcePath("frontend", "dist-public")
	}
	if staticDir != "" {
		staticFS = nil
	}
	knowledgeBytes := embeddedKnowledgeJSON()
	knowledgeFile := ""
	if len(knowledgeBytes) == 0 {
		knowledgeFile = resolveResourcePath("config", "assistant-knowledge.json")
	}
	releaseRoot := resolveResourcePath("config", "release-root.json")

	port, err := desktop.ChoosePort(*preferredPort)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctx := context.Background()
	cfg, err := desktop.BootstrapDesktopWorkspace(ctx, home, port, !*smokeTest, staticDir, knowledgeFile, releaseRoot)
	if err != nil {
		writeJSONFile(*resultPath, map[string]any{"passed": false, "error": err.Error()})
		fmt.Fprintln(os.Stderr, "初始化桌面工作区失败:", err)
		os.Exit(1)
	}
	cfg.StaticFS = staticFS
	cfg.KnowledgeBytes = knowledgeBytes

	// Single-instance Named Pipe check (skip in --smoke-test).
	var singleInst *desktop.SingleInstance
	var appInst *DesktopApp
	if !*smokeTest {
		pipeName := "StockAI-Desktop-" + cfg.DesktopInstance
		signalMsg := "activate"
		if *webOnly {
			signalMsg = "open-web"
		}
		var already bool
		attempts := 1
		if *replaceInstance {
			attempts = 75
		}
		for i := 0; i < attempts; i++ {
			singleInst, already, err = desktop.AcquireSingleInstance(pipeName, signalMsg, func(msg string) {
				if msg == "open-web" && appInst != nil {
					_ = appInst.OpenInBrowser()
					return
				}
				if appInst != nil {
					appInst.ShowAndFocus()
				}
			})
			if !already || i == attempts-1 {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "单实例管道初始化警告:", err)
		}
		if already {
			return
		}
		defer func() { _ = singleInst.Close() }()
	}

	rt, err := cloud.StartRuntime(ctx, cfg)
	if err != nil {
		writeJSONFile(*resultPath, map[string]any{"passed": false, "error": err.Error()})
		fmt.Fprintln(os.Stderr, "启动本地后台失败:", err)
		os.Exit(1)
	}
	defer func() { _ = rt.Close() }()

	cloudSrv := cloud.NewServer(rt)
	bindHost := "127.0.0.1"
	if len(cfg.DesktopLANNetworks) > 0 {
		bindHost = "0.0.0.0"
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("%s:%d", bindHost, port))
	if err != nil {
		writeJSONFile(*resultPath, map[string]any{"passed": false, "error": err.Error()})
		fmt.Fprintln(os.Stderr, "监听本机端口失败:", err)
		os.Exit(1)
	}
	httpSrv := &http.Server{
		Handler:           cloudSrv,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() { _ = httpSrv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	localURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	if *smokeTest {
		health := desktop.HealthCheck(port)
		passed := health != nil && health["status"] == "ok" && health["edition"] == "desktop-local"
		res := map[string]any{
			"passed":    passed,
			"url":       localURL,
			"workspace": home,
			"routes":    len(cloudSrv.Routes()),
			"health":    health,
		}
		writeJSONFile(*resultPath, res)
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		if !passed {
			os.Exit(1)
		}
		return
	}

	appInst, err = NewDesktopApp(home, localURL, "", home+"|local", rt)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	rt.OnDesktopUpgrade = func(tx map[string]any) error {
		id, _ := tx["id"].(string)
		confirm, _ := tx["confirmation"].(string)
		if err := desktop.HandoffUpgrade(home, id, confirm, false, "", ""); err != nil {
			return err
		}
		go func() {
			time.Sleep(350 * time.Millisecond)
			appInst.RequestQuit()
		}()
		return nil
	}

	// Headless --tray or --web mode: run local server + system tray without spawning a WebView2 window.
	if *trayOnly || *webOnly {
		if *webOnly {
			_ = desktop.OpenExternalURL(localURL)
		}
		quitCh := make(chan struct{})
		tray := desktop.StartTray(desktop.TrayCallbacks{
			Tooltip:         "StockAI " + cloud.Version + " · 本机服务运行中",
			OnShow:          func() { _ = desktop.OpenExternalURL(localURL) },
			OnOpenBrowser:   func() { _ = desktop.OpenExternalURL(localURL) },
			IsStartupOn:     desktop.IsAutostartEnabled,
			OnToggleStartup: func() { _ = desktop.SetAutostartEnabled(!desktop.IsAutostartEnabled(), "") },
			OnQuit:          func() { close(quitCh) },
		})
		defer tray.Stop()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		select {
		case <-quitCh:
		case <-sigCh:
		}
		return
	}

	// Full Wails v2 native WebView2 desktop window + system tray sharing the same embedded HTTP server!
	tray := desktop.StartTray(desktop.TrayCallbacks{
		Tooltip:         "StockAI " + cloud.Version + " · 本地研究空间",
		OnShow:          func() { appInst.ShowAndFocus() },
		OnOpenBrowser:   func() { _ = appInst.OpenInBrowser() },
		IsStartupOn:     desktop.IsAutostartEnabled,
		OnToggleStartup: func() { _ = desktop.SetAutostartEnabled(!desktop.IsAutostartEnabled(), "") },
		OnQuit:          func() { appInst.RequestQuit() },
	})
	appInst.tray = tray
	defer tray.Stop()

	err = wails.Run(&options.App{
		Title:             "StockAI " + cloud.Version,
		Width:             1440,
		Height:            940,
		MinWidth:          1024,
		MinHeight:         680,
		HideWindowOnClose: true,
		AssetServer: &assetserver.Options{
			Handler: wailsInProcessHandler(port, cloudSrv),
		},
		OnStartup:     appInst.startup,
		OnBeforeClose: appInst.beforeClose,
		Bind:          []any{appInst},
		Windows: &wailswin.Options{
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			WebviewUserDataPath:  filepath.Join(home, "webview2-profile"),
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "Wails 桌面窗口运行失败:", err)
		os.Exit(1)
	}
}

func runRemoteClient(home, rawURL, account string, smokeTest bool, resultPath string) {
	orig, err := desktop.RemoteOrigin(rawURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	pid, err := desktop.RemoteProfileID(orig, account)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = desktop.SaveDesktopMode(home, desktop.DesktopModeConfig{Mode: "remote", URL: orig, Account: account})
	if smokeTest {
		res := map[string]any{"passed": true, "mode": "remote", "url": orig, "profile_id": pid}
		writeJSONFile(resultPath, res)
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return
	}
	appInst, err := NewDesktopApp(home, "", orig, home+"|remote|"+pid, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := runRemoteWindow(home, orig, pid, appInst); err != nil {
		fmt.Fprintln(os.Stderr, "启动远程窗口失败:", err)
		os.Exit(1)
	}
}

func runDesktopCLI(argv []string) {
	var dataDir string
	var rest []string
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--data-dir" && i+1 < len(argv) {
			dataDir = argv[i+1]
			i++
			continue
		}
		if strings.HasPrefix(argv[i], "--data-dir=") {
			dataDir = strings.TrimPrefix(argv[i], "--data-dir=")
			continue
		}
		rest = append(rest, argv[i])
	}
	home, err := desktop.WorkspacePath(dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg, err := desktop.BootstrapDesktopWorkspace(context.Background(), home, 8765, false, "", "", "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// Auto-supply local backup-identity.txt for restore subcommand just like desktop/application.py.
	if len(rest) > 0 && rest[0] == "restore" {
		hasID := false
		for _, a := range rest {
			if a == "--identity" || strings.HasPrefix(a, "--identity=") {
				hasID = true
				break
			}
		}
		idPath := filepath.Join(home, "secrets", "backup-identity.txt")
		if !hasID {
			if _, err := os.Stat(idPath); err == nil {
				rest = append(rest, "--identity", idPath)
			}
		}
	}
	res, err := cloud.RunOfflineCLI(context.Background(), cfg, rest, func() (string, error) {
		if pw := os.Getenv("STOCKAI_INIT_PASSWORD"); pw != "" {
			return pw, nil
		}
		return "", fmt.Errorf("请通过 STOCKAI_INIT_PASSWORD 提供管理员密码")
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
}

func runUpgradeHelper(argv []string) {
	fs := flag.NewFlagSet("upgrade-helper", flag.ExitOnError)
	home := fs.String("home", "", "workspace home")
	txID := fs.String("id", "", "transaction id")
	confirm := fs.String("confirmation", "", "confirmation hash")
	parentPID := fs.Int("parent", 0, "parent pid")
	_ = fs.Parse(argv)
	if *home == "" || *txID == "" || *confirm == "" {
		fmt.Fprintln(os.Stderr, "升级交接参数缺失")
		os.Exit(2)
	}
	if *parentPID > 0 && !desktop.WaitForProcessExit(*parentPID, 120*time.Second) {
		fmt.Fprintln(os.Stderr, "旧客户端尚未退出，升级未开始")
		os.Exit(1)
	}

	ctrlDir := filepath.Join(*home, "control")
	dataDir := filepath.Join(*home, "data")
	keyFile := filepath.Join(*home, "secrets", "keys.json")
	var lock *core.ProcessLock
	for i := 0; i < 240; i++ {
		l, err := core.AcquireProcessLock(filepath.Join(ctrlDir, "service.lock"), false, 500*time.Millisecond)
		if err == nil {
			lock = l
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if lock == nil {
		fmt.Fprintln(os.Stderr, "本机服务尚未停止，升级没有开始")
		os.Exit(1)
	}
	defer func() { _ = lock.Release() }()

	keys, err := core.LoadKeyring(keyFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载主密钥失败:", err)
		os.Exit(1)
	}
	store, err := cloud.OpenStore(context.Background(), cloud.Config{
		DataDir:     dataDir,
		ErasuresDir: ctrlDir,
		KeyFile:     keyFile,
		DesktopMode: true,
		DevMode:     true,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开工作区失败:", err)
		os.Exit(1)
	}
	defer func() { _ = store.Close() }()
	mgr, err := upgrades.NewManager(upgrades.ManagerConfig{
		Folder:           filepath.Join(ctrlDir, "upgrades"),
		WorkspaceDir:     dataDir,
		ControlDir:       ctrlDir,
		StateKey:         keys.LegacyUpgradeStateKey(),
		FallbackStateKey: keys.DerivedUpgradeStateKey(),
		Target: upgrades.Target{
			Component:    "desktop",
			Platform:     runtime.GOOS,
			Architecture: runtime.GOARCH,
			Form:         "exe",
			Version:      cloud.Version,
			Capabilities: map[string]int{"schema": 3, "api": 1, "sync": 1},
		},
		OnMaintenance: func(enabled bool) error {
			val := "0"
			if enabled {
				val = "1"
			}
			return store.Pool.WriteTx(context.Background(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE cloud_meta SET value=? WHERE key='maintenance'`, val)
				return err
			})
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开升级状态失败:", err)
		os.Exit(1)
	}
	txAny, ok, err := mgr.State.Get("transaction:" + *txID)
	if err != nil || !ok {
		fmt.Fprintln(os.Stderr, "升级计划不存在")
		os.Exit(1)
	}
	tx := txAny.(map[string]any)
	if tx["confirmation"] != *confirm {
		fmt.Fprintln(os.Stderr, "升级确认摘要不匹配")
		os.Exit(1)
	}
	targetVer, _ := tx["target_version"].(string)
	pkgPath := mgr.PackagePath(*txID)
	staging := filepath.Join(ctrlDir, "upgrades", "installations", *txID, "app")
	_ = os.RemoveAll(staging)

	if err := desktop.SilentInstall(pkgPath, staging); err != nil {
		mgr.MarkTransactionFailed(*txID, "PACKAGE")
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	probeCfg := filepath.Join(filepath.Dir(staging), "probe-config.json")
	probeRes := filepath.Join(filepath.Dir(staging), "probe-result.json")
	pcfgBytes, _ := json.Marshal(cloud.UpgradeProbeConfig{
		Component:       "desktop",
		Data:            dataDir,
		Erasures:        ctrlDir,
		KeyFile:         keyFile,
		PublicURL:       "http://127.0.0.1:8765",
		Dev:             true,
		ExpectedVersion: targetVer,
	})
	_ = core.AtomicPrivate(probeCfg, pcfgBytes)
	_ = os.Remove(probeRes)

	probeExe := filepath.Join(staging, "StockAI.exe")
	if err := runExternalProbe(probeExe, probeCfg, probeRes, filepath.Dir(staging)); err != nil {
		mgr.MarkTransactionFailed(*txID, "HEALTH")
		fmt.Fprintln(os.Stderr, "新版本探针未通过:", err)
		os.Exit(1)
	}
	resBytes, err := os.ReadFile(probeRes)
	if err != nil {
		mgr.MarkTransactionFailed(*txID, "HEALTH")
		os.Exit(1)
	}
	var report map[string]any
	if json.Unmarshal(resBytes, &report) != nil ||
		report["version"] != targetVer ||
		report["database"] != true ||
		report["archives"] != true ||
		report["control"] != true ||
		report["frontend"] != true ||
		report["protocol"] != true {
		mgr.MarkTransactionFailed(*txID, "HEALTH")
		os.Exit(1)
	}
	if _, err := mgr.MarkTransactionSucceeded(*txID, targetVer); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := desktop.ScheduleSwap(os.Getpid(), staging, []string{"--data-dir", *home, "--local"}); err != nil {
		fmt.Fprintln(os.Stderr, "启动程序目录切换失败:", err)
		os.Exit(1)
	}
}

func runUpgradeProbe(argv []string) {
	var configPath, resultPath, staticDir string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case arg == "--result" && i+1 < len(argv):
			resultPath = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--result="):
			resultPath = strings.TrimPrefix(arg, "--result=")
		case arg == "--frontend-dir" && i+1 < len(argv):
			staticDir = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--frontend-dir="):
			staticDir = strings.TrimPrefix(arg, "--frontend-dir=")
		case !strings.HasPrefix(arg, "-") && configPath == "":
			configPath = arg
		}
	}
	var staticFS = embeddedStaticFS()
	if staticDir != "" {
		staticFS = nil
	} else if staticFS == nil {
		staticDir = resolveResourcePath("frontend", "dist-public")
	}
	if _, err := cloud.RunUpgradeProbeWithFS(context.Background(), configPath, resultPath, staticDir, staticFS); err != nil {
		fmt.Fprintln(os.Stderr, "升级探针检查失败:", err)
		os.Exit(1)
	}
}

func runExternalProbe(exePath, configPath, resultPath, workDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exePath, "--upgrade-probe", configPath, "--result", resultPath)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "STOCKAI_CLOUD_NO_BACKGROUND=1")
	return cmd.Run()
}
