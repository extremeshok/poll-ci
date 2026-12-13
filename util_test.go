package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockfileHashIgnoresSymlinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "go.mod"), []byte("outside checkout"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"pkg": outside, "go.mod": filepath.Join(outside, "go.mod")} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if lockfileHash(dir, []string{"go.mod", "pkg/go.mod", "pkg"}) != "" {
		t.Error("read outside the checkout through symlink")
	}
}

func TestWriteTarFooterError(t *testing.T) {
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if err := writeTar(w, t.TempDir(), "repo"); err == nil {
		t.Fatal("tar footer write failure was ignored")
	}
}

func TestBoundedOutputRing(t *testing.T) {
	for _, size := range []int{0, 1, 3, 7, 15, 128} {
		b := tailBuffer{max: size}
		want := ""
		for _, part := range []string{"hello", "", "abc", "45678", "xyz", "12345", "a", "c", strings.Repeat("x", 4096), "end"} {
			if n, err := b.Write([]byte(part)); err != nil || n != len(part) {
				t.Fatalf("write %d: %v", n, err)
			}
			want += part
			want = want[max(0, len(want)-size):]
			if got := b.String(); got != want {
				t.Fatalf("size %d: got %q, want %q", size, got, want)
			}
		}
	}
}
