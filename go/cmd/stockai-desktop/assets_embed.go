package main

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed all:assets
var embeddedAssets embed.FS

func fallbackAssetsFS() fs.FS {
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		return embeddedAssets
	}
	return sub
}

// resolveResourcePath searches next to executable, then repository root relative paths.
func resolveResourcePath(relParts ...string) string {
	exe, err := os.Executable()
	if err == nil {
		exeDir := filepath.Dir(exe)
		cand := filepath.Join(append([]string{exeDir}, relParts...)...)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
		// Walk up up to 3 parent directories for dev builds under go/ or scratch/.
		cur := exeDir
		for i := 0; i < 3; i++ {
			cur = filepath.Dir(cur)
			cand2 := filepath.Join(append([]string{cur}, relParts...)...)
			if _, err := os.Stat(cand2); err == nil {
				return cand2
			}
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		for _, base := range []string{cwd, filepath.Dir(cwd)} {
			cand := filepath.Join(append([]string{base}, relParts...)...)
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
	}
	return filepath.Join(relParts...)
}
