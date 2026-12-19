package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/tc-hib/winres"
	winver "github.com/tc-hib/winres/version"
)

func parseQuadVersion(ver string) [4]uint16 {
	core := strings.SplitN(ver, "-", 2)[0]
	parts := strings.Split(core, ".")
	var quad [4]uint16
	for i := 0; i < 4 && i < len(parts); i++ {
		if n, err := strconv.Atoi(parts[i]); err == nil && n >= 0 && n <= 65535 {
			quad[i] = uint16(n)
		}
	}
	return quad
}

func main() {
	iconPath := flag.String("icon", "", "path to StockAI.ico")
	outPath := flag.String("out", "", "output .syso path")
	appVer := flag.String("version", "4.0.1", "application version (SemVer)")
	flag.Parse()

	if *iconPath == "" || *outPath == "" {
		fmt.Fprintln(os.Stderr, "usage: gen-winres -icon <StockAI.ico> -out <rsrc_windows_amd64.syso> -version <4.0.1>")
		os.Exit(2)
	}

	rs := winres.ResourceSet{}

	icoFile, err := os.Open(*iconPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open icon:", err)
		os.Exit(1)
	}
	icon, err := winres.LoadICO(icoFile)
	_ = icoFile.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, "load ico:", err)
		os.Exit(1)
	}
	// Resource ID 1 is used by Explorer, Taskbar, Wails, and desktop tray LoadImageW(hInst, 1, ...).
	if err := rs.SetIcon(winres.ID(1), icon); err != nil {
		fmt.Fprintln(os.Stderr, "set icon:", err)
		os.Exit(1)
	}

	quad := parseQuadVersion(*appVer)
	vi := winver.Info{
		FileVersion:    quad,
		ProductVersion: quad,
		Type:           winver.App,
	}
	if strings.Contains(*appVer, "-") {
		vi.Flags.Prerelease = true
	}
	for _, lang := range []uint16{winver.LangDefault, 0x0804} {
		vi.Set(lang, winver.CompanyName, "StockAI")
		vi.Set(lang, winver.ProductName, "StockAI")
		vi.Set(lang, winver.FileDescription, "StockAI 桌面与 Web 研究工作台")
		vi.Set(lang, winver.FileVersion, *appVer)
		vi.Set(lang, winver.ProductVersion, *appVer)
		vi.Set(lang, winver.OriginalFilename, "StockAI.exe")
		vi.Set(lang, winver.InternalName, "StockAI")
		vi.Set(lang, winver.LegalCopyright, "Copyright © StockAI")
	}
	rs.SetVersionInfo(vi)

	rs.SetManifest(winres.AppManifest{
		Description:         "StockAI Desktop Workbench",
		Compatibility:       winres.Win10AndAbove,
		ExecutionLevel:      winres.AsInvoker,
		DPIAwareness:        winres.DPIPerMonitorV2,
		LongPathAware:       true,
		UseCommonControlsV6: true,
	})

	out, err := os.Create(*outPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "create syso:", err)
		os.Exit(1)
	}
	if err := rs.WriteObject(out, winres.ArchAMD64); err != nil {
		_ = out.Close()
		fmt.Fprintln(os.Stderr, "write syso:", err)
		os.Exit(1)
	}
	if err := out.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "close syso:", err)
		os.Exit(1)
	}
	fmt.Printf("generated %s (version=%s)\n", *outPath, *appVer)
}
