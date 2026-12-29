package maintenance

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

func diskAvailable(dir string) (uint64, error) {
	path, err := filepath.Abs(dir)
	if err != nil {
		return 0, err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(ptr, &free, nil, nil)
	return free, err
}
