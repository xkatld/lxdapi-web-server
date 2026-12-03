package fileperm

import (
	"fmt"
	"os"
	"path/filepath"
)

func SecureDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("运行目录无效")
	}
	return os.Chmod(path, 0700)
}

func WritePrivateFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".lxdapi-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, write_err := file.Write(data)
	close_err := file.Close()
	if write_err != nil {
		return write_err
	}
	if close_err != nil {
		return close_err
	}
	return os.Rename(file.Name(), path)
}
