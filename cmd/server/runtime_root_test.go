package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveRuntimeRoot(t *testing.T) {
	tests := []struct {
		name       string
		marker     string
		binaryPath string
		cwd        string
		want       string
	}{
		{"bin working directory", ".env", "release/bin/nexora", "release/bin", "release"},
		{"unrelated working directory", "VERSION", "release/bin/nexora", "other", "release"},
		{"directory with another app config", "web_dist", "release/bin/nexora", "other", "release"},
		{"unconfigured release", ".env.example", "release/bin/nexora", "other", "release"},
		{"binary in root", "config.json", "release/nexora", "other", "release"},
		{"go run", "", "go-build/b001/exe/server", "source", "source"},
		{"system binary", "", "usr/local/bin/nexora", "deployment", "deployment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cwd := filepath.Join(base, tt.cwd)
			executable := filepath.Join(base, tt.binaryPath)
			if err := os.MkdirAll(cwd, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(executable), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(executable, []byte("fixture"), 0755); err != nil {
				t.Fatal(err)
			}
			if tt.marker != "" {
				path := filepath.Join(base, "release", tt.marker)
				if tt.marker == "web_dist" {
					if err := os.MkdirAll(path, 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(cwd, ".env"), []byte("OTHER_APP=true\n"), 0600); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got, want := resolveRuntimeRoot(cwd, executable), filepath.Join(base, tt.want); got != want {
				t.Fatalf("runtime root = %q, want %q", got, want)
			}
		})
	}
}

func TestResolveRuntimeRootThroughSymlink(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "release")
	executable := filepath.Join(root, "bin", "nexora")
	if err := os.MkdirAll(filepath.Dir(executable), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.3.2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, []byte("fixture"), 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "nexora-link")
	if err := os.Symlink(executable, link); err != nil {
		t.Fatal(err)
	}
	if got := resolveRuntimeRoot(base, link); got != root {
		t.Fatalf("runtime root = %q, want %q", got, root)
	}
}
