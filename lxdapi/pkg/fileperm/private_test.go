package fileperm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrivate_file_replaces_symlink_without_following_it(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")
	if err := SecureDir(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("私有目录权限错误: %v %v", info, err)
	}
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := SecureDir(link); err == nil {
		t.Fatal("符号链接被接受为私有目录")
	}
	if err := WritePrivateFile(link, []byte("private")); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "unchanged" {
		t.Fatal("写入跟随了符号链接")
	}
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("私有文件类型或权限错误: %v %v", info, err)
	}
}
