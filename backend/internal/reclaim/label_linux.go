package reclaim

import (
	"bytes"
	"errors"

	"golang.org/x/sys/unix"
)

func preserveLabel(source, output string) error {
	const key = "security.selinux"
	buf := make([]byte, 4096)
	n, err := unix.Getxattr(source, key, buf)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	if err != nil {
		return err
	}
	current := make([]byte, len(buf))
	if size, e := unix.Getxattr(output, key, current); e == nil && bytes.Equal(buf[:n], current[:size]) {
		return nil
	}
	return unix.Setxattr(output, key, buf[:n], 0)
}
