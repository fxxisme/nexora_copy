package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/joho/godotenv"
)

func prepareRuntime() (string, error) {
	workingDir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate executable: %w", err)
	}
	root := resolveRuntimeRoot(workingDir, executable)
	if err := os.Chdir(root); err != nil {
		return "", fmt.Errorf("set runtime directory %s: %w", root, err)
	}
	log.Printf("Nexora runtime root: %s", root)
	envPath := filepath.Join(root, ".env")
	if err := godotenv.Load(envPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("load %s: %w", envPath, err)
	}
	return root, nil
}

func resolveRuntimeRoot(workingDir, executable string) string {
	if realPath, err := filepath.EvalSymlinks(executable); err == nil {
		executable = realPath
	}
	executableDir := filepath.Dir(executable)
	// Release archives keep the executable under bin/ and all runtime files
	// in its parent. Panels may launch the binary with bin/ as the working dir.
	if filepath.Base(executableDir) == "bin" {
		if root := filepath.Dir(executableDir); hasRuntimeFiles(root) {
			return root
		}
	}
	if hasRuntimeFiles(executableDir) {
		return executableDir
	}
	// go run and system-wide binaries keep using the caller's working dir.
	return workingDir
}

func hasRuntimeFiles(dir string) bool {
	for _, name := range []string{".env", ".env.example", "config.json", "VERSION", "web_dist"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
			if name == "web_dist" && info.IsDir() || name != "web_dist" && info.Mode().IsRegular() {
				return true
			}
		}
	}
	return false
}
