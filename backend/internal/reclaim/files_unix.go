//go:build !windows

package reclaim

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func fileID(path string) (uint64, error) {
	st, err := regular(path)
	if err != nil {
		return 0, err
	}
	return uint64(st.Sys().(*syscall.Stat_t).Ino), nil
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func replaceFile(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return syncDir(filepath.Dir(to))
}

func preserve(source, output string, info os.FileInfo) error {
	src := info.Sys().(*syscall.Stat_t)
	dst, err := regular(output)
	if err != nil {
		return err
	}
	stat := dst.Sys().(*syscall.Stat_t)
	if stat.Uid != src.Uid || stat.Gid != src.Gid {
		if err = os.Chown(output, int(src.Uid), int(src.Gid)); err != nil {
			return err
		}
	}
	if err = os.Chmod(output, info.Mode().Perm()); err != nil {
		return err
	}
	return preserveLabel(source, output)
}
